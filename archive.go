package main

import (
	"archive/tar"
	"archive/zip"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const maxArchiveMounts = 8

// archiveSuffixes lists recognized archive extensions, longest first so compound
// extensions like ".tar.gz" match before ".gz" or ".tar".
var archiveSuffixes = []string{
	".tar.gz", ".tar.bz2", ".tar.xz", ".tar.zst",
	".tgz", ".tbz2", ".tbz", ".txz", ".tzst",
	".tar", ".zip", ".jar", ".whl", ".7z", ".rar",
}

// isBrowsableArchive reports whether name is an archive format we can browse
// and extract (excludes comic-book containers like .cbz/.cbr so Enter still
// opens them in a reader).
func isBrowsableArchive(name, ctype string) bool {
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".cbz") || strings.HasSuffix(lower, ".cbr") {
		return false
	}
	return archiveFormat(name, ctype) != ""
}

// archiveBaseName strips the archive extension(s) from name to form a clean
// destination folder name (e.g. "app-1.0.tar.gz" -> "app-1.0").
func archiveBaseName(name string) string {
	lower := strings.ToLower(name)
	for _, suf := range archiveSuffixes {
		if strings.HasSuffix(lower, suf) {
			if base := strings.TrimSpace(name[:len(name)-len(suf)]); base != "" && base != "." && base != ".." {
				return base
			}
		}
	}
	if ext := filepath.Ext(name); ext != "" && len(ext) < len(name) {
		if base := strings.TrimSpace(name[:len(name)-len(ext)]); base != "" && base != "." && base != ".." {
			return base
		}
	}
	return name + "_extracted"
}

// safeArchiveTarget validates an archive member path and resolves it inside
// dstDir, preventing path traversal ("zip-slip") outside dstDir.
// Returns ("", nil) for benign root entries like "." or "./".
func safeArchiveTarget(dstDir, member string) (string, error) {
	m := strings.ReplaceAll(member, "\\", "/")
	m = strings.TrimLeft(m, "/")
	clean := filepath.Clean(m)
	if clean == "" || clean == "." {
		return "", nil
	}
	if clean == ".." || strings.HasPrefix(clean, "../") || filepath.IsAbs(clean) {
		return "", fmt.Errorf("unsafe archive path %q", member)
	}
	dst := filepath.Join(dstDir, clean)
	if !isInside(dst, dstDir) {
		return "", fmt.Errorf("unsafe archive path %q", member)
	}
	return dst, nil
}

// isSafeSymlinkTarget reports whether a symlink at dst pointing to target
// stays strictly inside dstDir.
func isSafeSymlinkTarget(dstDir, dst, target string) bool {
	if target == "" || filepath.IsAbs(target) {
		return false
	}
	resolved := filepath.Clean(filepath.Join(filepath.Dir(dst), target))
	return resolved == dstDir || isInside(resolved, dstDir)
}

// extractArchive unpacks archivePath into dstDir (which must already exist).
// Supports native Go extraction for zip, tar, tar.gz, and tar.bz2, and falls
// back to bsdtar, tar, or 7z for tar.xz, tar.zst, 7z, and rar.
func extractArchive(ctx context.Context, archivePath, ctype, dstDir string) error {
	format := archiveFormat(filepath.Base(archivePath), ctype)
	switch format {
	case "zip":
		return extractZip(ctx, archivePath, dstDir)
	case "tar":
		return extractTar(ctx, archivePath, "", dstDir)
	case "tar.gz":
		return extractTar(ctx, archivePath, "gz", dstDir)
	case "tar.bz2":
		return extractTar(ctx, archivePath, "bz2", dstDir)
	case "tar.xz", "tar.zst", "7z", "rar":
		return extractExternal(ctx, archivePath, format, dstDir)
	default:
		return fmt.Errorf("unsupported archive format")
	}
}

func extractZip(ctx context.Context, archivePath, dstDir string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer zr.Close()

	buf := make([]byte, 32*1024)
	for _, f := range zr.File {
		if ctx.Err() != nil {
			return errCancelled
		}
		dst, err := safeArchiveTarget(dstDir, f.Name)
		if err != nil {
			return err
		}
		if dst == "" {
			continue
		}
		mode := f.Mode()
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(dst, (mode.Perm()&0o777)|0o700); err != nil {
				return err
			}
			continue
		}
		if err := ensureParentDirs(dstDir, dst); err != nil {
			return err
		}
		if mode&os.ModeSymlink != 0 {
			rc, err := f.Open()
			if err != nil {
				return err
			}
			linkBytes, rerr := io.ReadAll(io.LimitReader(rc, 4096))
			rc.Close()
			if rerr != nil {
				return rerr
			}
			target := string(linkBytes)
			if isSafeSymlinkTarget(dstDir, dst, target) {
				_ = os.Remove(dst)
				if err := os.Symlink(target, dst); err != nil {
					return err
				}
			}
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		err = writeExtractedFile(ctx, dst, rc, (mode.Perm()&0o777)|0o600, f.Modified, buf)
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func extractTar(ctx context.Context, archivePath, comp, dstDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	var r io.Reader = f
	switch comp {
	case "gz":
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer gz.Close()
		r = gz
	case "bz2":
		r = bzip2.NewReader(f)
	}

	tr := tar.NewReader(r)
	buf := make([]byte, 32*1024)
	for {
		if ctx.Err() != nil {
			return errCancelled
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		// Skip PAX extended headers and GNU metadata pseudo-entries.
		if hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeXGlobalHeader ||
			hdr.Typeflag == tar.TypeGNULongName || hdr.Typeflag == tar.TypeGNULongLink {
			continue
		}
		dst, err := safeArchiveTarget(dstDir, hdr.Name)
		if err != nil {
			return err
		}
		if dst == "" {
			continue
		}
		mode := os.FileMode(hdr.Mode).Perm()
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, (mode&0o777)|0o700); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := ensureParentDirs(dstDir, dst); err != nil {
				return err
			}
			if err := writeExtractedFile(ctx, dst, tr, (mode&0o777)|0o600, hdr.ModTime, buf); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := ensureParentDirs(dstDir, dst); err != nil {
				return err
			}
			if isSafeSymlinkTarget(dstDir, dst, hdr.Linkname) {
				_ = os.Remove(dst)
				if err := os.Symlink(hdr.Linkname, dst); err != nil {
					return err
				}
			}
		case tar.TypeLink:
			linkDst, err := safeArchiveTarget(dstDir, hdr.Linkname)
			if err != nil || linkDst == "" {
				continue
			}
			if err := ensureParentDirs(dstDir, dst); err != nil {
				return err
			}
			if info, err := os.Lstat(linkDst); err == nil && info.Mode().IsRegular() {
				_ = os.Remove(dst)
				if err := os.Link(linkDst, dst); err != nil {
					return err
				}
			}
		}
	}
}

// ensureParentDirs creates parent directories of dst inside dstDir, rejecting
// any intermediate symlink so extracted files cannot follow a symlink out of dstDir.
func ensureParentDirs(dstDir, dst string) error {
	parent := filepath.Dir(dst)
	if parent == dstDir {
		return nil
	}
	rel, err := filepath.Rel(dstDir, parent)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return fmt.Errorf("unsafe archive directory %q", parent)
	}
	cur := dstDir
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		if info, err := os.Lstat(cur); err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("archive path traverses symlink %q", part)
			}
			if !info.IsDir() {
				if err := os.Remove(cur); err != nil {
					return err
				}
				if err := os.Mkdir(cur, 0o755); err != nil {
					return err
				}
			}
		} else if errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(cur, 0o755); err != nil {
				return err
			}
		} else {
			return err
		}
	}
	return nil
}

func writeExtractedFile(ctx context.Context, dst string, src io.Reader, perm os.FileMode, mtime time.Time, buf []byte) error {
	_ = os.Remove(dst)
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	for {
		if ctx.Err() != nil {
			out.Close()
			os.Remove(dst)
			return errCancelled
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				out.Close()
				os.Remove(dst)
				return werr
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			out.Close()
			os.Remove(dst)
			return rerr
		}
	}
	if err := out.Close(); err != nil {
		os.Remove(dst)
		return err
	}
	if !mtime.IsZero() {
		_ = os.Chtimes(dst, mtime, mtime)
	}
	return nil
}

func extractExternal(ctx context.Context, archivePath, format, dstDir string) error {
	var name string
	var args []string
	switch {
	case hasTool("bsdtar"):
		name = "bsdtar"
		args = []string{"-x", "-f", archivePath, "-C", dstDir}
	case (format == "tar.xz" || format == "tar.zst") && hasTool("tar"):
		name = "tar"
		args = []string{"--no-same-owner", "-xf", archivePath, "-C", dstDir}
	case hasTool("7z"):
		name = "7z"
		args = []string{"x", "-y", "-o" + dstDir, archivePath}
	default:
		return fmt.Errorf("need bsdtar or 7z to extract %s archives", format)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return errCancelled
	}
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			if i := strings.IndexByte(msg, '\n'); i >= 0 {
				msg = msg[:i]
			}
			return fmt.Errorf("%s: %s", name, msg)
		}
		return err
	}
	return nil
}

func hasTool(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// stageExtract unpacks archivePath into a hidden temp directory inside dstDir
// and decides what should be moved out into dstDir:
//   - If the archive contains a single top-level folder, returns that folder
//     and its name.
//   - Otherwise, returns the staging directory itself with a target name
//     derived from the archive's filename.
//
// The caller must always remove stageDir when done (e.g. defer os.RemoveAll(stageDir)).
func stageExtract(ctx context.Context, archivePath, ctype, dstDir string) (stageDir, srcPath, targetName string, err error) {
	stageDir, err = os.MkdirTemp(dstDir, ".foonfiles-extract-*")
	if err != nil {
		return "", "", "", err
	}
	if err := extractArchive(ctx, archivePath, ctype, stageDir); err != nil {
		return stageDir, "", "", err
	}
	des, err := os.ReadDir(stageDir)
	if err != nil {
		return stageDir, "", "", err
	}
	if len(des) == 1 && des[0].IsDir() {
		name := des[0].Name()
		return stageDir, filepath.Join(stageDir, name), name, nil
	}
	// Make the staging folder normal permissions before moving it into place.
	_ = os.Chmod(stageDir, 0o755)
	return stageDir, stageDir, archiveBaseName(filepath.Base(archivePath)), nil
}

// chmodTreeWritable ensures directories in root have owner rwx so os.RemoveAll
// can clean up archives that contained read-only folders.
func chmodTreeWritable(root string) {
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
}

func removeTreeForce(root string) {
	if root == "" {
		return
	}
	if err := os.RemoveAll(root); err != nil {
		chmodTreeWritable(root)
		_ = os.RemoveAll(root)
	}
}

// ---- virtual archive mounts (read-only browsing) ----------------------------

type archiveMountKey struct {
	path  string
	size  int64
	mtime int64
}

func makeArchiveMountKey(e Entry) archiveMountKey {
	return archiveMountKey{
		path:  e.Path,
		size:  e.Size,
		mtime: e.Mtime.UnixNano(),
	}
}

// archiveMount maps an extracted temp folder back to the archive file it came
// from so normalUI can display virtual paths, navigate up to the archive's
// containing folder, and mark the view read-only.
type archiveMount struct {
	key         archiveMountKey
	archivePath string // real path of the archive file on disk
	virtualRoot string // display path (handles nested archives cleanly)
	tempDir     string // real extracted directory under os.TempDir()
}

// archiveMounts is a main-thread-only LRU list of mounted archives.
var archiveMounts []*archiveMount

func lookupArchiveMount(key archiveMountKey) *archiveMount {
	for i, m := range archiveMounts {
		if m.key == key {
			if info, err := os.Stat(m.tempDir); err == nil && info.IsDir() {
				if i > 0 {
					copy(archiveMounts[1:i+1], archiveMounts[0:i])
					archiveMounts[0] = m
				}
				return m
			}
			// Temp dir disappeared externally; drop stale entry.
			archiveMounts = append(archiveMounts[:i], archiveMounts[i+1:]...)
			return nil
		}
	}
	return nil
}

// registerArchiveMount adds m to the LRU cache and evicts old unused mounts.
func registerArchiveMount(m *archiveMount, inUse func(tempDir string) bool) {
	for i, existing := range archiveMounts {
		if existing.key == m.key {
			if existing.tempDir != m.tempDir && (inUse == nil || !inUse(existing.tempDir)) {
				go removeTreeForce(existing.tempDir)
			}
			archiveMounts[i] = m
			if i > 0 {
				copy(archiveMounts[1:i+1], archiveMounts[0:i])
				archiveMounts[0] = m
			}
			return
		}
	}
	archiveMounts = append([]*archiveMount{m}, archiveMounts...)
	// Evict least-recently-used mounts that no window currently references.
	for len(archiveMounts) > maxArchiveMounts {
		evicted := false
		for i := len(archiveMounts) - 1; i >= 0; i-- {
			cand := archiveMounts[i]
			if inUse == nil || !inUse(cand.tempDir) {
				archiveMounts = append(archiveMounts[:i], archiveMounts[i+1:]...)
				go removeTreeForce(cand.tempDir)
				evicted = true
				break
			}
		}
		if !evicted {
			break
		}
	}
}

func cleanupAllArchiveMounts() {
	for _, m := range archiveMounts {
		removeTreeForce(m.tempDir)
	}
	archiveMounts = nil
}

func findMountByTempRoot(dir string) *archiveMount {
	clean := filepath.Clean(dir)
	for _, m := range archiveMounts {
		if m.tempDir == clean {
			return m
		}
	}
	return nil
}

func findMountContaining(path string) *archiveMount {
	clean := filepath.Clean(path)
	var best *archiveMount
	for _, m := range archiveMounts {
		if clean == m.tempDir || isInside(clean, m.tempDir) {
			if best == nil || len(m.tempDir) > len(best.tempDir) {
				best = m
			}
		}
	}
	return best
}

func isInArchive(path string) bool {
	return findMountContaining(path) != nil
}

// virtualPath maps a real filesystem path inside a mounted archive temp folder
// back to its user-facing virtual path (e.g. "/home/u/a.zip/src/main.go").
func virtualPath(realPath string) string {
	m := findMountContaining(realPath)
	if m == nil {
		return realPath
	}
	clean := filepath.Clean(realPath)
	if clean == m.tempDir {
		return m.virtualRoot
	}
	rel, err := filepath.Rel(m.tempDir, clean)
	if err != nil {
		return realPath
	}
	return filepath.Join(m.virtualRoot, rel)
}

// realPathFromVirtual maps a user-entered virtual path (inside a mounted
// archive) back to the real temp directory path on disk.
func realPathFromVirtual(vpath string) (string, bool) {
	clean := filepath.Clean(vpath)
	var best *archiveMount
	for _, m := range archiveMounts {
		if clean == m.virtualRoot || isInside(clean, m.virtualRoot) {
			if best == nil || len(m.virtualRoot) > len(best.virtualRoot) {
				best = m
			}
		}
	}
	if best == nil {
		return "", false
	}
	if clean == best.virtualRoot {
		return best.tempDir, true
	}
	rel, err := filepath.Rel(best.virtualRoot, clean)
	if err != nil {
		return "", false
	}
	return filepath.Join(best.tempDir, rel), true
}

// parentDir returns the logical parent directory of dir and the child path to
// highlight when navigating up. At the root of a mounted archive, the parent
// is the folder containing the archive file (not os.TempDir()).
func parentDir(dir string) (parent, child string) {
	if m := findMountByTempRoot(dir); m != nil {
		return filepath.Dir(m.archivePath), m.archivePath
	}
	return filepath.Dir(dir), dir
}

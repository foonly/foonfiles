package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestArchiveBaseName(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"foonmail_v1.0.0_linux_amd64.tar.gz", "foonmail_v1.0.0_linux_amd64"},
		{"backup.tar.bz2", "backup"},
		{"data.tar.xz", "data"},
		{"logs.tar.zst", "logs"},
		{"src.tgz", "src"},
		{"photos.zip", "photos"},
		{"bundle.7z", "bundle"},
		{"archive.RAR", "archive"},
		{"plain.tar", "plain"},
		{".zip", ".zip_extracted"},
	}
	for _, tc := range cases {
		if got := archiveBaseName(tc.in); got != tc.want {
			t.Errorf("archiveBaseName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestIsBrowsableArchive(t *testing.T) {
	if !isBrowsableArchive("app.tar.gz", "application/x-compressed-tar") {
		t.Errorf("expected .tar.gz to be browsable")
	}
	if !isBrowsableArchive("docs.zip", "application/zip") {
		t.Errorf("expected .zip to be browsable")
	}
	if isBrowsableArchive("comic.cbz", "application/zip") {
		t.Errorf("expected .cbz comic book not to hijack Enter")
	}
	if isBrowsableArchive("comic.cbr", "application/vnd.rar") {
		t.Errorf("expected .cbr comic book not to hijack Enter")
	}
	if isBrowsableArchive("readme.txt", "text/plain") {
		t.Errorf("expected .txt not to be browsable archive")
	}
}

func TestSafeArchiveTargetAndSymlinks(t *testing.T) {
	root := "/tmp/dst"
	if got, err := safeArchiveTarget(root, "a/b/c.txt"); err != nil || got != "/tmp/dst/a/b/c.txt" {
		t.Errorf("normal path = (%q, %v)", got, err)
	}
	if got, err := safeArchiveTarget(root, `win\dir\file.txt`); err != nil || got != "/tmp/dst/win/dir/file.txt" {
		t.Errorf("windows path = (%q, %v)", got, err)
	}
	if got, err := safeArchiveTarget(root, "./"); err != nil || got != "" {
		t.Errorf("root dot entry = (%q, %v), want empty", got, err)
	}
	for _, bad := range []string{"../evil.txt", "a/../../evil.txt", ".."} {
		if _, err := safeArchiveTarget(root, bad); err == nil {
			t.Errorf("expected error for zip-slip path %q", bad)
		}
	}

	if !isSafeSymlinkTarget(root, "/tmp/dst/a/link", "../b/file") {
		t.Errorf("relative symlink staying inside root should be allowed")
	}
	if isSafeSymlinkTarget(root, "/tmp/dst/a/link", "../../etc/passwd") {
		t.Errorf("escaping relative symlink should be rejected")
	}
	if isSafeSymlinkTarget(root, "/tmp/dst/a/link", "/etc/passwd") {
		t.Errorf("absolute symlink should be rejected")
	}
}

func makeTestZip(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range files {
		if strings.HasSuffix(name, "/") {
			if _, err := zw.Create(name); err != nil {
				t.Fatal(err)
			}
			continue
		}
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func makeTestTarGz(t *testing.T, path string, files map[string]string, symlinks map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	now := time.Now().Truncate(time.Second)
	for name, body := range files {
		hdr := &tar.Header{
			Name:    name,
			Mode:    0o644,
			Size:    int64(len(body)),
			ModTime: now,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range symlinks {
		hdr := &tar.Header{
			Name:     name,
			Typeflag: tar.TypeSymlink,
			Linkname: target,
			Mode:     0o777,
			ModTime:  now,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestJobExtractSingleFolderUnwraps(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "release-v1.zip")
	makeTestZip(t, zipPath, map[string]string{
		"myproject/README.md":  "hello",
		"myproject/src/app.go": "package main",
	})

	job := &Job{Kind: JobExtract, Srcs: []string{zipPath}, DstDir: dir}
	res := job.Run()
	if len(res.Errors) > 0 || res.Cancelled {
		t.Fatalf("unexpected extract result: %+v", res)
	}
	wantDir := filepath.Join(dir, "myproject")
	if len(res.Created) != 1 || res.Created[0] != wantDir {
		t.Fatalf("Created = %v, want [%s]", res.Created, wantDir)
	}
	got, err := os.ReadFile(filepath.Join(wantDir, "src", "app.go"))
	if err != nil || string(got) != "package main" {
		t.Errorf("extracted content = (%q, %v)", string(got), err)
	}
}

func TestJobExtractMultipleCreatesArchiveNamedFolder(t *testing.T) {
	dir := t.TempDir()
	tgzPath := filepath.Join(dir, "bundle_1.0.tar.gz")
	makeTestTarGz(t, tgzPath, map[string]string{
		"README.md":       "docs",
		"bin/tool":        "binary",
		"config/app.toml": "ok = true",
	}, map[string]string{
		"bin/latest": "tool",             // safe relative symlink
		"evil_link":  "../../../etc/foo", // escaping symlink (must be skipped)
	})

	job := &Job{Kind: JobExtract, Srcs: []string{tgzPath}, DstDir: dir}
	res := job.Run()
	if len(res.Errors) > 0 || res.Cancelled {
		t.Fatalf("unexpected extract result: %+v", res)
	}
	wantDir := filepath.Join(dir, "bundle_1.0")
	if len(res.Created) != 1 || res.Created[0] != wantDir {
		t.Fatalf("Created = %v, want [%s]", res.Created, wantDir)
	}
	if data, err := os.ReadFile(filepath.Join(wantDir, "README.md")); err != nil || string(data) != "docs" {
		t.Errorf("README.md = (%q, %v)", string(data), err)
	}
	if target, err := os.Readlink(filepath.Join(wantDir, "bin", "latest")); err != nil || target != "tool" {
		t.Errorf("safe symlink = (%q, %v), want tool", target, err)
	}
	if _, err := os.Lstat(filepath.Join(wantDir, "evil_link")); err == nil {
		t.Errorf("escaping symlink should not have been created")
	}
}

func TestJobExtractSingleFileWrapsInArchiveFolder(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "notes.zip")
	makeTestZip(t, zipPath, map[string]string{
		"todo.txt": "buy milk",
	})

	job := &Job{Kind: JobExtract, Srcs: []string{zipPath}, DstDir: dir}
	res := job.Run()
	if len(res.Errors) > 0 {
		t.Fatalf("unexpected errors: %v", res.Errors)
	}
	wantDir := filepath.Join(dir, "notes")
	if len(res.Created) != 1 || res.Created[0] != wantDir {
		t.Fatalf("Created = %v, want [%s]", res.Created, wantDir)
	}
	if data, err := os.ReadFile(filepath.Join(wantDir, "todo.txt")); err != nil || string(data) != "buy milk" {
		t.Errorf("todo.txt = (%q, %v)", string(data), err)
	}
}

func TestJobExtractConflictKeepBothAndMerge(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "app.zip")
	makeTestZip(t, zipPath, map[string]string{
		"app/new.txt": "new",
	})

	// Pre-create app/old.txt so extracting app.zip hits a folder conflict.
	existing := filepath.Join(dir, "app")
	if err := os.MkdirAll(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(existing, "old.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Keep Both -> creates "app (2)"
	job := &Job{
		Kind:   JobExtract,
		Srcs:   []string{zipPath},
		DstDir: dir,
		Ask:    func(Conflict) (ConflictChoice, bool) { return ConflictKeepBoth, false },
	}
	res := job.Run()
	if len(res.Errors) > 0 || len(res.Created) != 1 || res.Created[0] != filepath.Join(dir, "app (2)") {
		t.Fatalf("KeepBoth result = %+v", res)
	}

	// Merge -> merges new.txt into existing app/ while preserving old.txt
	job2 := &Job{
		Kind:   JobExtract,
		Srcs:   []string{zipPath},
		DstDir: dir,
		Ask:    func(Conflict) (ConflictChoice, bool) { return ConflictReplace, false },
	}
	res2 := job2.Run()
	if len(res2.Errors) > 0 || len(res2.Created) != 1 || res2.Created[0] != existing {
		t.Fatalf("Merge result = %+v", res2)
	}
	if _, err := os.Stat(filepath.Join(existing, "old.txt")); err != nil {
		t.Errorf("old.txt missing after merge")
	}
	if _, err := os.Stat(filepath.Join(existing, "new.txt")); err != nil {
		t.Errorf("new.txt missing after merge")
	}
}

func TestJobExtractRejectsZipSlip(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "evil.zip")
	makeTestZip(t, zipPath, map[string]string{
		"../escaped.txt": "pwned",
	})

	job := &Job{Kind: JobExtract, Srcs: []string{zipPath}, DstDir: dir}
	res := job.Run()
	if len(res.Errors) == 0 {
		t.Fatalf("expected error on zip-slip archive")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "escaped.txt")); err == nil {
		t.Fatalf("zip-slip file escaped destination directory")
	}
	// Ensure no leftover staging temp directories remain.
	des, _ := os.ReadDir(dir)
	for _, de := range des {
		if strings.HasPrefix(de.Name(), ".foonfiles-extract-") {
			t.Errorf("leftover staging dir %q", de.Name())
		}
	}
}

func TestExtractExternalTarXz(t *testing.T) {
	if _, err := exec.LookPath("bsdtar"); err != nil {
		t.Skip("bsdtar not installed")
	}
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(filepath.Join(srcDir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "pkg", "hello.txt"), []byte("xz-ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	txz := filepath.Join(dir, "sample.tar.xz")
	if out, err := exec.Command("bsdtar", "-cJf", txz, "-C", srcDir, "pkg").CombinedOutput(); err != nil {
		t.Skipf("bsdtar failed creating tar.xz: %v (%s)", err, out)
	}

	outDir := filepath.Join(dir, "out")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := extractArchive(context.Background(), txz, "", outDir); err != nil {
		t.Fatalf("extractArchive(tar.xz): %v", err)
	}
	got, err := os.ReadFile(filepath.Join(outDir, "pkg", "hello.txt"))
	if err != nil || string(got) != "xz-ok" {
		t.Errorf("extracted tar.xz content = (%q, %v)", string(got), err)
	}
}

func TestArchiveVirtualMountsAndNested(t *testing.T) {
	archiveMounts = nil
	t.Cleanup(cleanupAllArchiveMounts)

	outerTemp := t.TempDir()
	innerTemp := t.TempDir()

	outer := &archiveMount{
		key:         archiveMountKey{path: "/home/alice/Downloads/outer.tar.gz", size: 100},
		archivePath: "/home/alice/Downloads/outer.tar.gz",
		virtualRoot: "/home/alice/Downloads/outer.tar.gz",
		tempDir:     outerTemp,
	}
	registerArchiveMount(outer, nil)

	innerArchiveReal := filepath.Join(outerTemp, "nested", "inner.zip")
	inner := &archiveMount{
		key:         archiveMountKey{path: innerArchiveReal, size: 50},
		archivePath: innerArchiveReal,
		virtualRoot: virtualPath(innerArchiveReal),
		tempDir:     innerTemp,
	}
	registerArchiveMount(inner, nil)

	if inner.virtualRoot != "/home/alice/Downloads/outer.tar.gz/nested/inner.zip" {
		t.Fatalf("nested virtualRoot = %q", inner.virtualRoot)
	}
	if !isInArchive(outerTemp) || !isInArchive(filepath.Join(outerTemp, "sub")) || !isInArchive(innerTemp) {
		t.Errorf("isInArchive should be true inside mounted temp dirs")
	}
	if isInArchive("/home/alice/Downloads") {
		t.Errorf("regular directory should not report isInArchive")
	}

	// Virtual <-> real path mapping.
	deepReal := filepath.Join(innerTemp, "docs", "readme.txt")
	wantVirt := "/home/alice/Downloads/outer.tar.gz/nested/inner.zip/docs/readme.txt"
	if got := virtualPath(deepReal); got != wantVirt {
		t.Errorf("virtualPath = %q, want %q", got, wantVirt)
	}
	if got, ok := realPathFromVirtual(wantVirt); !ok || got != deepReal {
		t.Errorf("realPathFromVirtual = (%q, %v), want (%q, true)", got, ok, deepReal)
	}

	// parentDir & selectIfChild at outer root and inner root.
	p, child := parentDir(outerTemp)
	if p != "/home/alice/Downloads" || child != "/home/alice/Downloads/outer.tar.gz" {
		t.Errorf("parentDir(outerTemp) = (%q, %q)", p, child)
	}
	if sel := selectIfChild(outerTemp, "/home/alice/Downloads"); len(sel) != 1 || sel[0] != "/home/alice/Downloads/outer.tar.gz" {
		t.Errorf("selectIfChild(outerTemp) = %v", sel)
	}

	ip, ichild := parentDir(innerTemp)
	if ip != filepath.Join(outerTemp, "nested") || ichild != innerArchiveReal {
		t.Errorf("parentDir(innerTemp) = (%q, %q)", ip, ichild)
	}
	if sel := selectIfChild(innerTemp, filepath.Join(outerTemp, "nested")); len(sel) != 1 || sel[0] != innerArchiveReal {
		t.Errorf("selectIfChild(innerTemp) = %v", sel)
	}
}

func TestArchiveMountLRUEvictionRespectsInUse(t *testing.T) {
	archiveMounts = nil
	t.Cleanup(cleanupAllArchiveMounts)

	pinned := t.TempDir()
	registerArchiveMount(&archiveMount{
		key:         archiveMountKey{path: "/p/pinned.zip", size: 1},
		archivePath: "/p/pinned.zip",
		virtualRoot: "/p/pinned.zip",
		tempDir:     pinned,
	}, nil)

	inUse := func(td string) bool { return td == pinned }

	for i := 0; i < maxArchiveMounts+2; i++ {
		td := t.TempDir()
		registerArchiveMount(&archiveMount{
			key:         archiveMountKey{path: filepath.Join("/p", string(rune('a'+i))+".zip"), size: int64(i)},
			archivePath: filepath.Join("/p", string(rune('a'+i))+".zip"),
			virtualRoot: filepath.Join("/p", string(rune('a'+i))+".zip"),
			tempDir:     td,
		}, inUse)
	}

	if len(archiveMounts) != maxArchiveMounts {
		t.Fatalf("len(archiveMounts) = %d, want %d", len(archiveMounts), maxArchiveMounts)
	}
	if lookupArchiveMount(archiveMountKey{path: "/p/pinned.zip", size: 1}) == nil {
		t.Errorf("in-use mount should not have been evicted")
	}
}

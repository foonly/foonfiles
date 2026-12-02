package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
)

// JobKind is what a Job does with its sources.
type JobKind int

const (
	JobCopy    JobKind = iota // copy Srcs into DstDir
	JobMove                   // move Srcs into DstDir
	JobTrash                  // move Srcs to the trash
	JobDelete                 // delete Srcs permanently
	JobExtract                // extract archive Srcs into DstDir (or each Src's folder)
)

func (k JobKind) verb() string {
	return [...]string{"Copying", "Moving", "Moving to trash", "Deleting", "Extracting"}[k]
}

// ConflictChoice is the answer to "the target already exists".
type ConflictChoice int

const (
	// ConflictReplace overwrites a file, or merges two folders (their
	// contents are copied/moved in, asking again for conflicts inside).
	ConflictReplace ConflictChoice = iota
	ConflictKeepBoth
	ConflictSkip
	ConflictCancel
)

// Conflict describes a source whose target path already exists.
type Conflict struct {
	Src, Dst          string
	SrcIsDir          bool
	DstIsDir          bool
	CanReplace        bool // false when one is a folder and the other isn't
	ReplaceMeansMerge bool // both are folders
}

// Job is one copy/move/trash/delete operation on a list of paths. Run it on
// a background goroutine; the callbacks are called from that goroutine.
type Job struct {
	Kind   JobKind
	Srcs   []string
	DstDir string // for JobCopy and JobMove

	// Ask resolves a conflict. all=true applies the answer to later
	// conflicts of the same kind (file or folder) in this job. A nil Ask
	// skips conflicts.
	Ask func(Conflict) (choice ConflictChoice, all bool)
	// Progress is called before each top-level source is processed.
	Progress func(done, total int, name string)
	// Trash moves one path to the trash (JobTrash).
	Trash func(path string) error

	cancelled  atomic.Bool
	cancelMu   sync.Mutex
	cancelFn   context.CancelFunc
	fileAnswer *ConflictChoice // "apply to all" answers
	dirAnswer  *ConflictChoice
	buf        []byte // reused across copyFile calls
}

// JobResult reports what a finished Job did.
type JobResult struct {
	Created   []string // top-level paths created in DstDir (copy/move/extract)
	Errors    []error
	Cancelled bool
}

var errCancelled = errors.New("cancelled")

// Cancel asks a running job to stop as soon as possible. Safe from any
// goroutine.
func (j *Job) Cancel() {
	j.cancelled.Store(true)
	j.cancelMu.Lock()
	fn := j.cancelFn
	j.cancelMu.Unlock()
	if fn != nil {
		fn()
	}
}

func (j *Job) jobContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	j.cancelMu.Lock()
	j.cancelFn = cancel
	alreadyCancelled := j.cancelled.Load()
	j.cancelMu.Unlock()
	if alreadyCancelled {
		cancel()
	}
	return ctx, func() {
		cancel()
		j.cancelMu.Lock()
		j.cancelFn = nil
		j.cancelMu.Unlock()
	}
}

// Run performs the job and returns its result.
func (j *Job) Run() JobResult {
	var res JobResult
	for i, src := range j.Srcs {
		if j.cancelled.Load() {
			res.Cancelled = true
			break
		}
		if j.Progress != nil {
			j.Progress(i, len(j.Srcs), filepath.Base(src))
		}
		var err error
		switch j.Kind {
		case JobCopy, JobMove:
			var created string
			created, err = j.transfer(src, filepath.Join(j.DstDir, filepath.Base(src)))
			if created != "" && err == nil {
				res.Created = append(res.Created, created)
			}
		case JobTrash:
			if j.Trash == nil {
				err = errors.New("trash is not available")
			} else {
				err = j.Trash(src)
			}
		case JobDelete:
			err = os.RemoveAll(src)
		case JobExtract:
			var created string
			created, err = j.extract(src)
			if created != "" && err == nil {
				res.Created = append(res.Created, created)
			}
		}
		if errors.Is(err, errCancelled) {
			res.Cancelled = true
			break
		}
		if err != nil {
			res.Errors = append(res.Errors, fmt.Errorf("%s: %w", filepath.Base(src), err))
		}
	}
	if j.Progress != nil && !res.Cancelled {
		j.Progress(len(j.Srcs), len(j.Srcs), "")
	}
	return res
}

// extract unpacks archive src into DstDir (defaulting to src's folder),
// unwrapping a single top-level folder or placing multiple entries in a folder
// named after the archive.
func (j *Job) extract(src string) (string, error) {
	dstDir := j.DstDir
	if dstDir == "" {
		dstDir = filepath.Dir(src)
	}
	ctx, done := j.jobContext()
	defer done()

	stageDir, srcPath, targetName, err := stageExtract(ctx, src, "", dstDir)
	if stageDir != "" {
		defer removeTreeForce(stageDir)
	}
	if err != nil {
		return "", err
	}
	return j.transfer(srcPath, filepath.Join(dstDir, targetName))
}

// transfer copies or moves src to dst, resolving conflicts. It returns the
// path it actually created ("" if skipped).
func (j *Job) transfer(src, dst string) (string, error) {
	move := j.Kind == JobMove || j.Kind == JobExtract
	srcInfo, err := os.Lstat(src)
	if err != nil {
		return "", err
	}
	srcIsDir := srcInfo.IsDir()

	if dstInfo, err := os.Lstat(dst); err == nil {
		if sameFile(src, dst) {
			if move {
				return "", nil // moving onto itself: nothing to do
			}
			dst, err = uniquePath(dst, srcIsDir) // paste a copy next to the original
			if err != nil {
				return "", err
			}
		} else {
			c := Conflict{
				Src: src, Dst: dst,
				SrcIsDir: srcIsDir, DstIsDir: dstInfo.IsDir(),
			}
			c.CanReplace = c.SrcIsDir == c.DstIsDir
			c.ReplaceMeansMerge = c.SrcIsDir && c.DstIsDir
			switch j.resolve(c) {
			case ConflictCancel:
				return "", errCancelled
			case ConflictSkip:
				return "", nil
			case ConflictKeepBoth:
				dst, err = uniquePath(dst, srcIsDir)
				if err != nil {
					return "", err
				}
			case ConflictReplace:
				if c.ReplaceMeansMerge {
					return dst, j.merge(src, dst)
				}
				// files: the copy/rename below replaces dst atomically
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	if srcIsDir && isInside(dst, src) {
		return "", errors.New("can't put a folder inside itself")
	}

	if move {
		err := os.Rename(src, dst)
		if err == nil {
			return dst, nil
		}
		if !errors.Is(err, syscall.EXDEV) {
			return "", err
		}
		// different filesystem: copy, then delete the original
		if err := j.copyTree(src, dst); err != nil {
			return "", err
		}
		return dst, os.RemoveAll(src)
	}
	return dst, j.copyTree(src, dst)
}

// merge moves/copies the contents of folder src into existing folder dst.
func (j *Job) merge(src, dst string) error {
	des, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, de := range des {
		if j.cancelled.Load() {
			return errCancelled
		}
		if _, err := j.transfer(filepath.Join(src, de.Name()), filepath.Join(dst, de.Name())); err != nil {
			return err
		}
	}
	if j.Kind == JobMove || j.Kind == JobExtract {
		// remove the source folder if everything got moved out of it
		if left, err := os.ReadDir(src); err == nil && len(left) == 0 {
			return os.Remove(src)
		}
	}
	return nil
}

// resolve answers a conflict, using a remembered "apply to all" answer when
// there is one that fits.
func (j *Job) resolve(c Conflict) ConflictChoice {
	remembered := &j.fileAnswer
	if c.SrcIsDir && c.DstIsDir {
		remembered = &j.dirAnswer
	}
	if *remembered != nil && (**remembered != ConflictReplace || c.CanReplace) {
		return **remembered
	}
	if j.Ask == nil {
		return ConflictSkip
	}
	choice, all := j.Ask(c)
	if choice == ConflictReplace && !c.CanReplace {
		choice = ConflictSkip
	}
	if all {
		*remembered = &choice
	}
	return choice
}

// copyTree copies src (file, folder or symlink) to dst, which must not
// exist unless src is a file (then it is replaced atomically).
func (j *Job) copyTree(src, dst string) error {
	if j.cancelled.Load() {
		return errCancelled
	}
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	switch mode := info.Mode(); {
	case mode&os.ModeSymlink != 0:
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		return copySymlink(target, dst)
	case mode.IsDir():
		if err := os.Mkdir(dst, mode.Perm()|0o700); err != nil {
			return err
		}
		des, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, de := range des {
			if err := j.copyTree(filepath.Join(src, de.Name()), filepath.Join(dst, de.Name())); err != nil {
				return err
			}
		}
		if err := os.Chmod(dst, mode.Perm()); err != nil {
			return err
		}
		return os.Chtimes(dst, info.ModTime(), info.ModTime())
	case mode.IsRegular():
		return j.copyFile(src, dst, info)
	default:
		return fmt.Errorf("%s: can't copy special file", filepath.Base(src))
	}
}

// copySymlink creates a symlink at dst pointing to target, replacing an
// existing entry atomically via rename so dst is never lost on failure.
func copySymlink(target, dst string) error {
	err := os.Symlink(target, dst)
	if err == nil || !errors.Is(err, os.ErrExist) {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".foonfiles-link-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	tmp.Close()
	os.Remove(tmpName)
	if err := os.Symlink(target, tmpName); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

// copyFile copies a regular file via a temporary file in dst's folder, so a
// failed or cancelled copy never leaves a half-written dst behind.
func (j *Job) copyFile(src, dst string, info os.FileInfo) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".foonfiles-copy-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			tmp.Close()
			os.Remove(tmpName)
		}
	}()

	if j.buf == nil {
		j.buf = make([]byte, 1<<20)
	}
	buf := j.buf
	for {
		if j.cancelled.Load() {
			return errCancelled
		}
		n, rerr := in.Read(buf)
		if n > 0 {
			if _, err := tmp.Write(buf[:n]); err != nil {
				return err
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if err := tmp.Chmod(info.Mode().Perm()); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chtimes(tmpName, info.ModTime(), info.ModTime()); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return err
	}
	ok = true
	return nil
}

// uniquePath returns "name (2).ext", "name (3).ext", … next to path, the
// first that doesn't exist. Folders get no extension split.
func uniquePath(path string, isDir bool) (string, error) {
	dir, name := filepath.Split(path)
	base, ext := name, ""
	if !isDir {
		if e := filepath.Ext(name); e != "" && e != name {
			base, ext = strings.TrimSuffix(name, e), e
		}
	}
	// "name (2)" -> continue counting from 2 instead of "name (2) (2)"
	n := 2
	if i := strings.LastIndex(base, " ("); i > 0 && strings.HasSuffix(base, ")") {
		var k int
		if _, err := fmt.Sscanf(base[i:], " (%d)", &k); err == nil && k >= 2 {
			base, n = base[:i], k+1
		}
	}
	for ; ; n++ {
		p := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", base, n, ext))
		_, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			return p, nil
		}
		if err != nil {
			return "", err
		}
	}
}

// isInside reports whether path is dir or somewhere below it, resolving
// symlinks on existing ancestors so symlinked destinations inside dir are
// caught too.
func isInside(path, dir string) bool {
	resolve := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		if parent, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
			return filepath.Join(parent, filepath.Base(p))
		}
		return filepath.Clean(p)
	}
	path, dir = resolve(path), resolve(dir)
	if dir == string(filepath.Separator) {
		return strings.HasPrefix(path, dir)
	}
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}

func sameFile(a, b string) bool {
	ia, err1 := os.Lstat(a)
	ib, err2 := os.Lstat(b)
	return err1 == nil && err2 == nil && os.SameFile(ia, ib)
}

// newFolder creates a folder named name (or "name (2)", …) in dir and
// returns its path.
func newFolder(dir, name string) (string, error) {
	p := filepath.Join(dir, name)
	if _, err := os.Lstat(p); err == nil {
		p, err = uniquePath(p, true)
		if err != nil {
			return "", err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return p, os.Mkdir(p, 0o755)
}

// renameEntry renames path to newName in the same folder. It refuses names
// with a "/" and never overwrites an existing entry.
func renameEntry(path, newName string) (string, error) {
	newName = strings.TrimSpace(newName)
	switch {
	case newName == "" || newName == "." || newName == "..":
		return "", errors.New("invalid name")
	case strings.ContainsRune(newName, '/'):
		return "", errors.New(`names can't contain "/"`)
	}
	dst := filepath.Join(filepath.Dir(path), newName)
	if dst == path {
		return path, nil
	}
	if _, err := os.Lstat(dst); err == nil && !sameFile(path, dst) {
		// (sameFile: a case-only rename on a case-insensitive filesystem)
		return "", fmt.Errorf("%q already exists", newName)
	}
	return dst, os.Rename(path, dst)
}

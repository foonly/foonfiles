package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// always answers every conflict with choice and records the conflicts.
func always(choice ConflictChoice, all bool, seen *[]Conflict) func(Conflict) (ConflictChoice, bool) {
	return func(c Conflict) (ConflictChoice, bool) {
		if seen != nil {
			*seen = append(*seen, c)
		}
		return choice, all
	}
}

func TestCopyFilesAndFolders(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	mkTree(t, src, "a.txt", "dir/b.txt", "dir/sub/c.txt")
	os.Symlink("a.txt", filepath.Join(src, "link"))

	j := &Job{Kind: JobCopy, Srcs: []string{
		filepath.Join(src, "a.txt"), filepath.Join(src, "dir"), filepath.Join(src, "link"),
	}, DstDir: dst}
	res := j.Run()
	if len(res.Errors) != 0 || res.Cancelled {
		t.Fatalf("result: %+v", res)
	}
	want := []string{filepath.Join(dst, "a.txt"), filepath.Join(dst, "dir"), filepath.Join(dst, "link")}
	if !reflect.DeepEqual(res.Created, want) {
		t.Errorf("created %v, want %v", res.Created, want)
	}
	if readFile(t, filepath.Join(dst, "dir/sub/c.txt")) != "x" {
		t.Error("nested file not copied")
	}
	if target, _ := os.Readlink(filepath.Join(dst, "link")); target != "a.txt" {
		t.Errorf("symlink target = %q", target)
	}
	if !exists(filepath.Join(src, "dir/b.txt")) {
		t.Error("copy removed the source")
	}
	// no temp files left behind
	if m, _ := filepath.Glob(filepath.Join(dst, ".*foonfiles-*")); len(m) != 0 {
		t.Errorf("temp files left: %v", m)
	}

	// replacing an existing symlink atomically
	os.Remove(filepath.Join(src, "link"))
	os.Symlink("updated.txt", filepath.Join(src, "link"))
	res = (&Job{Kind: JobCopy, Srcs: []string{filepath.Join(src, "link")}, DstDir: dst, Ask: always(ConflictReplace, false, nil)}).Run()
	if len(res.Errors) != 0 {
		t.Fatalf("replace symlink: %+v", res)
	}
	if target, _ := os.Readlink(filepath.Join(dst, "link")); target != "updated.txt" {
		t.Errorf("replaced symlink target = %q, want updated.txt", target)
	}
}

func TestMove(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	mkTree(t, src, "a.txt", "dir/b.txt")
	res := (&Job{Kind: JobMove, Srcs: []string{filepath.Join(src, "a.txt"), filepath.Join(src, "dir")}, DstDir: dst}).Run()
	if len(res.Errors) != 0 {
		t.Fatal(res.Errors)
	}
	if exists(filepath.Join(src, "a.txt")) || exists(filepath.Join(src, "dir")) {
		t.Error("sources still exist after move")
	}
	if !exists(filepath.Join(dst, "dir/b.txt")) {
		t.Error("moved folder content missing")
	}
}

func TestCopyIntoSameFolderMakesDuplicate(t *testing.T) {
	dir := t.TempDir()
	mkTree(t, dir, "report.pdf", "photos/")
	var seen []Conflict
	j := &Job{Kind: JobCopy, Srcs: []string{filepath.Join(dir, "report.pdf"), filepath.Join(dir, "photos")}, DstDir: dir,
		Ask: always(ConflictReplace, false, &seen)}
	res := j.Run()
	if len(seen) != 0 {
		t.Errorf("pasting a copy next to the original should not ask, asked %v", seen)
	}
	want := []string{filepath.Join(dir, "report (2).pdf"), filepath.Join(dir, "photos (2)")}
	if !reflect.DeepEqual(res.Created, want) {
		t.Errorf("created %v, want %v", res.Created, want)
	}
	// moving onto itself is a no-op
	res = (&Job{Kind: JobMove, Srcs: []string{filepath.Join(dir, "report.pdf")}, DstDir: dir}).Run()
	if len(res.Errors) != 0 || !exists(filepath.Join(dir, "report.pdf")) {
		t.Errorf("move onto itself: %+v", res)
	}
}

func TestConflicts(t *testing.T) {
	setup := func(t *testing.T) (src, dst string) {
		src, dst = t.TempDir(), t.TempDir()
		mkTree(t, src, "f.txt", "d/new.txt", "d/both.txt")
		writeFile(t, filepath.Join(src, "f.txt"), "new")
		writeFile(t, filepath.Join(src, "d/both.txt"), "new")
		mkTree(t, dst, "f.txt", "d/old.txt", "d/both.txt")
		writeFile(t, filepath.Join(dst, "f.txt"), "old")
		writeFile(t, filepath.Join(dst, "d/both.txt"), "old")
		return
	}
	srcs := func(src string) []string { return []string{filepath.Join(src, "f.txt"), filepath.Join(src, "d")} }

	t.Run("skip", func(t *testing.T) {
		src, dst := setup(t)
		res := (&Job{Kind: JobCopy, Srcs: srcs(src), DstDir: dst, Ask: always(ConflictSkip, false, nil)}).Run()
		if readFile(t, filepath.Join(dst, "f.txt")) != "old" || exists(filepath.Join(dst, "d/new.txt")) || len(res.Created) != 0 {
			t.Errorf("skip changed something: %+v", res)
		}
	})

	t.Run("keep both", func(t *testing.T) {
		src, dst := setup(t)
		(&Job{Kind: JobCopy, Srcs: srcs(src), DstDir: dst, Ask: always(ConflictKeepBoth, false, nil)}).Run()
		if readFile(t, filepath.Join(dst, "f.txt")) != "old" || readFile(t, filepath.Join(dst, "f (2).txt")) != "new" {
			t.Error("file keep-both wrong")
		}
		if !exists(filepath.Join(dst, "d (2)/new.txt")) || exists(filepath.Join(dst, "d/new.txt")) {
			t.Error("folder keep-both wrong")
		}
	})

	t.Run("replace and merge", func(t *testing.T) {
		src, dst := setup(t)
		var seen []Conflict
		(&Job{Kind: JobMove, Srcs: srcs(src), DstDir: dst, Ask: always(ConflictReplace, false, &seen)}).Run()
		if readFile(t, filepath.Join(dst, "f.txt")) != "new" {
			t.Error("file not replaced")
		}
		// folder merged: old file kept, new file added, clashing file asked about and replaced
		if !exists(filepath.Join(dst, "d/old.txt")) || !exists(filepath.Join(dst, "d/new.txt")) ||
			readFile(t, filepath.Join(dst, "d/both.txt")) != "new" {
			t.Error("folder not merged correctly")
		}
		if len(seen) != 3 || !seen[1].ReplaceMeansMerge {
			t.Errorf("conflicts asked: %+v", seen)
		}
		if exists(filepath.Join(src, "d")) {
			t.Error("emptied source folder should be removed after a merge-move")
		}
	})

	t.Run("apply to all", func(t *testing.T) {
		src, dst := setup(t)
		var seen []Conflict
		(&Job{Kind: JobCopy, Srcs: srcs(src), DstDir: dst, Ask: always(ConflictReplace, true, &seen)}).Run()
		// f.txt (file, remembered) -> d (folder: asked, remembered) -> d/both.txt uses the file answer
		if len(seen) != 2 {
			t.Errorf("asked %d times, want 2: %+v", len(seen), seen)
		}
	})

	t.Run("cancel", func(t *testing.T) {
		src, dst := setup(t)
		res := (&Job{Kind: JobCopy, Srcs: srcs(src), DstDir: dst, Ask: always(ConflictCancel, false, nil)}).Run()
		if !res.Cancelled || exists(filepath.Join(dst, "d/new.txt")) {
			t.Errorf("cancel: %+v", res)
		}
	})
}

func TestFileAndFolderCantReplaceEachOther(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	mkTree(t, src, "x")      // a file
	mkTree(t, dst, "x/keep") // a folder
	var seen []Conflict
	(&Job{Kind: JobCopy, Srcs: []string{filepath.Join(src, "x")}, DstDir: dst, Ask: always(ConflictReplace, false, &seen)}).Run()
	if len(seen) != 1 || seen[0].CanReplace {
		t.Errorf("conflict: %+v", seen)
	}
	if !exists(filepath.Join(dst, "x/keep")) {
		t.Error("folder was replaced by a file")
	}
}

func TestCopyFolderIntoItself(t *testing.T) {
	dir := t.TempDir()
	mkTree(t, dir, "a/b/")
	res := (&Job{Kind: JobCopy, Srcs: []string{filepath.Join(dir, "a")}, DstDir: filepath.Join(dir, "a/b")}).Run()
	if len(res.Errors) != 1 || exists(filepath.Join(dir, "a/b/a")) {
		t.Errorf("copy into itself: %+v", res)
	}

	// Symlinked destination pointing inside src must also be rejected.
	link := filepath.Join(dir, "link-to-b")
	if err := os.Symlink(filepath.Join(dir, "a/b"), link); err != nil {
		t.Fatal(err)
	}
	res = (&Job{Kind: JobCopy, Srcs: []string{filepath.Join(dir, "a")}, DstDir: link}).Run()
	if len(res.Errors) != 1 || exists(filepath.Join(dir, "a/b/a")) {
		t.Errorf("copy into itself via symlink: %+v", res)
	}

	if !isInside("/foo", "/") {
		t.Error("isInside(/foo, /) should be true")
	}
}

func TestCopyLongFilename(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	longName := strings.Repeat("a", 246) + ".txt" // 250 bytes, near NAME_MAX (255)
	mkTree(t, src, longName)
	res := (&Job{Kind: JobCopy, Srcs: []string{filepath.Join(src, longName)}, DstDir: dst}).Run()
	if len(res.Errors) != 0 || !exists(filepath.Join(dst, longName)) {
		t.Fatalf("copy long filename: %+v", res)
	}
}

func TestDeleteAndTrash(t *testing.T) {
	dir := t.TempDir()
	mkTree(t, dir, "a.txt", "d/b.txt")
	res := (&Job{Kind: JobDelete, Srcs: []string{filepath.Join(dir, "a.txt"), filepath.Join(dir, "d")}}).Run()
	if len(res.Errors) != 0 || exists(filepath.Join(dir, "a.txt")) || exists(filepath.Join(dir, "d")) {
		t.Errorf("delete: %+v", res)
	}

	var trashed []string
	mkTree(t, dir, "c.txt")
	(&Job{Kind: JobTrash, Srcs: []string{filepath.Join(dir, "c.txt")}, Trash: func(p string) error {
		trashed = append(trashed, p)
		return nil
	}}).Run()
	if len(trashed) != 1 {
		t.Errorf("trash func called %d times", len(trashed))
	}
}

func TestUniquePath(t *testing.T) {
	dir := t.TempDir()
	mkTree(t, dir, "a.txt", "a (2).txt", "folder.d/", ".bashrc", "x (2)")
	for in, want := range map[string]string{
		"a.txt":     "a (3).txt",
		"a (2).txt": "a (3).txt",
		"folder.d":  "folder.d (2)", // folders: no extension split
		".bashrc":   ".bashrc (2)",
		"x (2)":     "x (3)",
	} {
		isDir := in == "folder.d"
		got, err := uniquePath(filepath.Join(dir, in), isDir)
		if err != nil {
			t.Fatalf("uniquePath(%q): %v", in, err)
		}
		if filepath.Base(got) != want {
			t.Errorf("uniquePath(%q) = %q, want %q", in, filepath.Base(got), want)
		}
	}

	// Non-ENOENT errors (e.g. ENOTDIR, ENAMETOOLONG) must return an error rather than loop forever.
	if _, err := uniquePath(filepath.Join(dir, "a.txt", "child"), false); err == nil {
		t.Error("uniquePath under a regular file should return an error")
	}
	if _, err := uniquePath(filepath.Join(dir, strings.Repeat("x", 300)), false); err == nil {
		t.Error("uniquePath with an overly long name should return an error")
	}
}

func TestRenameAndNewFolder(t *testing.T) {
	dir := t.TempDir()
	mkTree(t, dir, "a.txt", "b.txt")
	if p, err := renameEntry(filepath.Join(dir, "a.txt"), "  c.txt "); err != nil || p != filepath.Join(dir, "c.txt") {
		t.Errorf("rename: %v %v", p, err)
	}
	for _, bad := range []string{"b.txt", "x/y", "", "..", "."} {
		if _, err := renameEntry(filepath.Join(dir, "c.txt"), bad); err == nil {
			t.Errorf("rename to %q should fail", bad)
		}
	}
	p1, err1 := newFolder(dir, "New Folder")
	p2, err2 := newFolder(dir, "New Folder")
	if err1 != nil || err2 != nil || filepath.Base(p1) != "New Folder" || filepath.Base(p2) != "New Folder (2)" {
		t.Errorf("newFolder: %v %v %v %v", p1, err1, p2, err2)
	}
}

func TestCancelStopsJob(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	mkTree(t, src, "a", "b", "c")
	j := &Job{Kind: JobCopy, Srcs: []string{filepath.Join(src, "a"), filepath.Join(src, "b"), filepath.Join(src, "c")}, DstDir: dst}
	j.Progress = func(done, total int, name string) {
		if done == 1 {
			j.Cancel()
		}
	}
	res := j.Run()
	if !res.Cancelled || len(res.Created) != 1 {
		t.Errorf("result: %+v", res)
	}
}

func TestMoveAcrossFilesystems(t *testing.T) {
	src := t.TempDir() // usually /tmp
	dst, err := os.MkdirTemp(".", ".movetest-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dst)
	dst, _ = filepath.Abs(dst)
	si, _ := os.Stat(src)
	di, _ := os.Stat(dst)
	if si.Sys().(*syscall.Stat_t).Dev == di.Sys().(*syscall.Stat_t).Dev {
		t.Skip("temp dir and working dir are on the same filesystem")
	}
	mkTree(t, src, "d/a.txt", "f.txt")
	res := (&Job{Kind: JobMove, Srcs: []string{filepath.Join(src, "d"), filepath.Join(src, "f.txt")}, DstDir: dst}).Run()
	if len(res.Errors) != 0 {
		t.Fatal(res.Errors)
	}
	if exists(filepath.Join(src, "d")) || exists(filepath.Join(src, "f.txt")) {
		t.Error("sources not removed after cross-filesystem move")
	}
	if !exists(filepath.Join(dst, "d/a.txt")) || !exists(filepath.Join(dst, "f.txt")) {
		t.Error("moved files missing")
	}
}

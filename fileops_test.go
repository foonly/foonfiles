package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestListDirSortsDirsFirst(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"zeta.txt", "alpha", "Beta.txt", "gamma"} {
		p := filepath.Join(dir, n)
		if n == "alpha" || n == "gamma" {
			if err := os.Mkdir(p, 0o755); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(p, []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	entries, err := listDir(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 4 {
		t.Fatalf("got %d entries, want 4", len(entries))
	}
	// dirs first (alpha, gamma), then files case-insensitively (Beta.txt, zeta.txt)
	want := []string{"alpha", "gamma", "Beta.txt", "zeta.txt"}
	for i, w := range want {
		if entries[i].Name != w {
			t.Errorf("entry %d = %q, want %q", i, entries[i].Name, w)
		}
	}
	if !entries[0].IsDir || entries[2].IsDir {
		t.Errorf("IsDir flags wrong: %+v", entries)
	}
}

func TestListDirSymlinks(t *testing.T) {
	dir := t.TempDir()
	targetDir := t.TempDir()
	if err := os.Symlink(targetDir, filepath.Join(dir, "dirlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, "broken")); err != nil {
		t.Fatal(err)
	}

	entries, err := listDir(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("got %d entries, want 2: %+v", len(entries), entries)
	}
	if entries[0].Name != "dirlink" || !entries[0].IsDir {
		t.Errorf("dirlink = %+v, want IsDir=true and sorted first", entries[0])
	}
	if entries[1].Name != "broken" || entries[1].IsDir {
		t.Errorf("broken = %+v, want IsDir=false", entries[1])
	}
}

func TestListDirHidden(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".secret-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "visible-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".secret-file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "visible-file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	hidden, err := listDir(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	wantHidden := []string{"visible-dir", "visible-file"}
	if len(hidden) != len(wantHidden) {
		t.Fatalf("showHidden=false: got %d entries (%+v), want %d", len(hidden), hidden, len(wantHidden))
	}
	for i, w := range wantHidden {
		if hidden[i].Name != w {
			t.Errorf("showHidden=false entry %d = %q, want %q", i, hidden[i].Name, w)
		}
	}

	shown, err := listDir(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	wantShown := []string{".secret-dir", "visible-dir", ".secret-file", "visible-file"}
	if len(shown) != len(wantShown) {
		t.Fatalf("showHidden=true: got %d entries (%+v), want %d", len(shown), shown, len(wantShown))
	}
	for i, w := range wantShown {
		if shown[i].Name != w {
			t.Errorf("showHidden=true entry %d = %q, want %q", i, shown[i].Name, w)
		}
	}
}

func TestSearchRanksPrefixFirstAndSkipsHidden(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".hidden"), 0o755)
	os.WriteFile(filepath.Join(root, ".hidden", "needle.txt"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, "needle-file.txt"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, "my-needle-2.txt"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, "unrelated.txt"), []byte("x"), 0o644)

	idx := testIndex(root)
	if idx.Len() != 3 {
		t.Fatalf("index has %d entries, want 3 (hidden dir must be skipped)", idx.Len())
	}
	got := idx.Search("needle", 10, nil)
	if len(got) != 2 {
		t.Fatalf("got %d results, want 2 (hidden dir must be skipped): %+v", len(got), got)
	}
	if got[0].Name != "needle-file.txt" {
		t.Errorf("first result = %q, want prefix match first", got[0].Name)
	}

	if r := idx.Search("", 10, nil); r != nil {
		t.Errorf("empty query should give nil, got %+v", r)
	}
}

func TestFormatSize(t *testing.T) {
	cases := map[int64]string{0: "0 B", 512: "512 B", 2048: "2.0 KB", 5 << 20: "5.0 MB"}
	for in, want := range cases {
		if got := formatSize(in); got != want {
			t.Errorf("formatSize(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestSearchMatchesPathAndIsCaseInsensitive(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "Projects", "Foo"), 0o755)
	os.WriteFile(filepath.Join(root, "Projects", "Foo", "main.go"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, "FOOBAR.md"), []byte("x"), 0o644)

	got := testIndex(root).Search("foo", 10, nil)
	// name-prefix matches (the Foo folder, FOOBAR.md) beat main.go, which only
	// matches through its directory path
	want := []struct {
		name  string
		isDir bool
	}{{"Foo", true}, {"FOOBAR.md", false}, {"main.go", false}}
	if len(got) != len(want) {
		t.Fatalf("got %d results, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].Name != w.name || got[i].IsDir != w.isDir {
			t.Errorf("result %d = %q (dir=%v), want %q (dir=%v)", i, got[i].Name, got[i].IsDir, w.name, w.isDir)
		}
	}

	cancel := make(chan struct{})
	close(cancel)
	if r := testIndex(root).Search("foo", 10, cancel); r != nil {
		t.Errorf("cancelled search should give nil, got %+v", r)
	}
}

func TestSearchPrefersExactAndShallowMatches(t *testing.T) {
	root := t.TempDir()
	// Lots of deep "documents" folders that sort before "Documents" in walk
	// order, more than the result limit.
	for i := 0; i < 20; i++ {
		os.MkdirAll(filepath.Join(root, "Apps", fmt.Sprintf("app%02d", i), "client", "documents"), 0o755)
	}
	os.MkdirAll(filepath.Join(root, "Documents"), 0o755)
	os.WriteFile(filepath.Join(root, "documents-old.zip"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, "my-documents.txt"), []byte("x"), 0o644)

	got := testIndex(root).Search("Documents", 5, nil)
	if len(got) != 5 {
		t.Fatalf("got %d results, want 5: %+v", len(got), got)
	}
	if got[0].Path != filepath.Join(root, "Documents") || !got[0].IsDir {
		t.Errorf("first result = %s, want the top-level Documents folder", got[0].Path)
	}
	// the remaining exact matches are the deep folders, ahead of prefix and
	// substring matches
	for _, r := range got[1:] {
		if r.Name != "documents" {
			t.Errorf("expected only exact-name matches after the first, got %s", r.Path)
		}
	}

	got = testIndex(root).Search("documents-", 5, nil)
	if len(got) != 1 || got[0].Name != "documents-old.zip" {
		t.Errorf("prefix search: got %+v", got)
	}
}

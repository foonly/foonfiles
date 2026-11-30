package main

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"testing"
)

// testIndex indexes root with the default settings but no global ignore list.
func testIndex(root string) *Index {
	return buildIndex(Config{Roots: []string{root}, Gitignore: true})
}

// mkTree creates files (and their parent folders) under root; names ending
// in "/" are created as empty folders.
func mkTree(t *testing.T, root string, paths ...string) {
	t.Helper()
	for _, p := range paths {
		full := filepath.Join(root, filepath.FromSlash(p))
		if strings.HasSuffix(p, "/") {
			if err := os.MkdirAll(full, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// indexed returns the root-relative, slash-separated paths in ix, sorted.
func indexed(ix *Index, root string) []string {
	var out []string
	for _, it := range ix.items {
		rel, _ := filepath.Rel(root, it.path)
		out = append(out, filepath.ToSlash(rel))
	}
	sort.Strings(out)
	return out
}

func TestIndexHonoursNestedGitignore(t *testing.T) {
	root := t.TempDir()
	mkTree(t, root,
		"proj/main.go",
		"proj/build/out.bin",
		"proj/debug.log",
		"proj/keep.log",
		"proj/sub/notes.txt",
		"proj/sub/tmp/x",
		"other/build/kept.txt", // proj's .gitignore must not apply here
	)
	writeFile(t, filepath.Join(root, "proj", ".gitignore"), "build/\n*.log\n!keep.log\n")
	writeFile(t, filepath.Join(root, "proj", "sub", ".gitignore"), "/tmp\n")

	got := indexed(testIndex(root), root)
	want := []string{
		"other", "other/build", "other/build/kept.txt",
		"proj", "proj/keep.log", "proj/main.go", "proj/sub", "proj/sub/notes.txt",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("indexed:\n got %v\nwant %v", got, want)
	}

	// with gitignore = false everything (except hidden .gitignore files) is in
	all := indexed(buildIndex(Config{Roots: []string{root}}), root)
	if len(all) != 13 {
		t.Errorf("gitignore=false: got %d entries, want 13: %v", len(all), all)
	}
}

func TestIndexGlobalIgnoreAndHidden(t *testing.T) {
	root := t.TempDir()
	mkTree(t, root,
		"go/pkg/mod/x.go",
		"src/go/pkg/kept.go", // "/go/pkg/" is anchored to the root
		"web/node_modules/a.js",
		".bashrc",
		".config/app.conf",
		".git/HEAD",
	)
	cfg := Config{
		Roots:  []string{root},
		Ignore: strings.Split(defaultIgnoreFile, "\n"),
	}

	got := indexed(buildIndex(cfg), root)
	want := []string{"go", "src", "src/go", "src/go/pkg", "src/go/pkg/kept.go", "web"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("hidden=false:\n got %v\nwant %v", got, want)
	}

	// hidden = true: dot-files appear, but the ignore list still drops .git and .config
	cfg.Hidden = true
	got = indexed(buildIndex(cfg), root)
	want = []string{".bashrc", "go", "src", "src/go", "src/go/pkg", "src/go/pkg/kept.go", "web"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("hidden=true:\n got %v\nwant %v", got, want)
	}
}

func TestIndexMultipleRoots(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	mkTree(t, a, "one.txt", "sub/nested.txt")
	mkTree(t, b, "two.txt")
	// Duplicate and nested roots must not produce duplicate entries.
	ix := buildIndex(Config{Roots: []string{filepath.Join(a, "sub"), a, b, a}})
	if ix.Len() != 4 {
		t.Fatalf("got %d entries, want 4", ix.Len())
	}
	if r := ix.Search("two", 5, nil); len(r) != 1 || r[0].Path != filepath.Join(b, "two.txt") {
		t.Errorf("search across roots: %+v", r)
	}
	if r := ix.Search("nested", 5, nil); len(r) != 1 {
		t.Errorf("nested root should not duplicate entries: %+v", r)
	}
}

func TestIndexUnicodeCaseFolding(t *testing.T) {
	root := t.TempDir()
	// "İ" (U+0130, 2 UTF-8 bytes) lowercases to "i\u0307" (3 UTF-8 bytes).
	mkTree(t, root, "İzmir/README.md", "İstanbul.txt")
	ix := testIndex(root)
	if r := ix.Search("readme", 5, nil); len(r) != 1 || r[0].Name != "README.md" {
		t.Errorf("Search(readme) under İ folder = %+v", r)
	}
	if r := ix.Search("İSTANBUL", 5, nil); len(r) != 1 || r[0].Name != "İstanbul.txt" {
		t.Errorf("Search(İSTANBUL) = %+v", r)
	}
}

func TestIndexSkipsSpecialGitignore(t *testing.T) {
	root := t.TempDir()
	mkTree(t, root, "keep.txt")
	fifo := filepath.Join(root, ".gitignore")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo not supported: %v", err)
	}
	ix := testIndex(root)
	if ix.Len() != 1 || ix.items[0].name() != "keep.txt" {
		t.Errorf("got %d entries, want only keep.txt", ix.Len())
	}
}

func TestParseConfig(t *testing.T) {
	home := "/home/u"
	cfg, warns := parseConfig(defaultConfigFile, home)
	if len(warns) != 0 {
		t.Errorf("default config gave warnings: %v", warns)
	}
	want := Config{Roots: []string{home}, Hidden: false, Gitignore: true}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("default config = %+v, want %+v", cfg, want)
	}

	cfg, warns = parseConfig(`
root = ~/Documents
root = /mnt/data/
root = Projects
hidden = yes
gitignore = false
colour = blue
bogus
`, home)
	wantRoots := []string{"/home/u/Documents", "/mnt/data", "/home/u/Projects"}
	if !reflect.DeepEqual(cfg.Roots, wantRoots) || cfg.Gitignore {
		t.Errorf("parsed = %+v", cfg)
	}
	// "yes" is not a valid bool, plus the unknown key and the malformed line
	if len(warns) != 3 {
		t.Errorf("got %d warnings, want 3: %v", len(warns), warns)
	}
}

func TestLoadConfigCreatesDefaults(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg, warns := loadConfig()
	if len(warns) != 0 {
		t.Fatalf("warnings: %v", warns)
	}
	for _, f := range []string{"config", "ignore"} {
		if _, err := os.Stat(filepath.Join(configDir(), f)); err != nil {
			t.Errorf("%s not created: %v", f, err)
		}
	}
	if !cfg.Gitignore || cfg.Hidden || len(cfg.Ignore) == 0 {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
}

func TestDisplayPath(t *testing.T) {
	for in, want := range map[string]string{
		"/home/u":         "~",
		"/home/u/Docs":    "~/Docs",
		"/home/user2/x":   "/home/user2/x",
		"/mnt/data/stuff": "/mnt/data/stuff",
	} {
		if got := displayPath(in, "/home/u"); got != want {
			t.Errorf("displayPath(%q) = %q, want %q", in, got, want)
		}
	}
	if got := displayPath("/etc/hosts", ""); got != "/etc/hosts" {
		t.Errorf("displayPath with empty home = %q", got)
	}
	if got := displayPath("/etc/hosts", "/"); got != "/etc/hosts" {
		t.Errorf("displayPath with root home = %q", got)
	}
}

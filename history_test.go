package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func names(es []Entry) []string {
	var out []string
	for _, e := range es {
		out = append(out, e.Name)
	}
	return out
}

func TestSearchMultiWord(t *testing.T) {
	root := t.TempDir()
	mkTree(t, root,
		"Projects/Go/foonfiles/main.go",
		"Projects/Go/other/main.go",
		"Projects/Go/foonfiles/launcher.go",
	)
	ix := testIndex(root)

	for _, q := range []string{"foon main", "main foon", "  MAIN   foonfiles "} {
		got := ix.Search(q, 10, nil)
		if len(got) != 1 || got[0].Path != filepath.Join(root, "Projects/Go/foonfiles/main.go") {
			t.Errorf("Search(%q) = %v, want only foonfiles/main.go", q, got)
		}
	}
	// every word must match
	if got := ix.Search("foon nothere", 10, nil); len(got) != 0 {
		t.Errorf("unmatched word should give no results, got %v", got)
	}
	// "go main": both main.go files match "main" by name prefix (tier 1), and
	// the Go folder matches "go" exactly (tier 0) but not "main", so it's out
	got := ix.Search("go main", 10, nil)
	if len(got) != 2 || got[0].Name != "main.go" || got[1].Name != "main.go" {
		t.Errorf("Search(go main) = %v", names(got))
	}
}

func TestSearchBoostWithinTierOnly(t *testing.T) {
	root := t.TempDir()
	mkTree(t, root, "notes.txt", "deep/er/notes-old.txt", "a/b/c/notes-2024.txt", "x/notes/readme.md")
	ix := testIndex(root)

	// without history: the exact-name folder x/notes, then prefix matches by
	// depth, then readme.md, which only matches through its folder
	if got := names(ix.Search("notes", 10, nil)); fmt.Sprint(got) != "[notes notes.txt notes-old.txt notes-2024.txt readme.md]" {
		t.Fatalf("baseline order = %v", got)
	}

	ix.boost = map[string]float64{
		filepath.Join(root, "a/b/c/notes-2024.txt"): 8,
		filepath.Join(root, "x/notes/readme.md"):    100, // path-only match
	}
	got := names(ix.Search("notes", 10, nil))
	// notes-2024.txt jumps ahead of the other prefix matches, but not ahead of
	// the exact match; readme.md stays last despite its huge boost
	want := "[notes notes-2024.txt notes.txt notes-old.txt readme.md]"
	if fmt.Sprint(got) != want {
		t.Errorf("boosted order = %v, want %v", got, want)
	}
}

func TestHistoryRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "history")
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	h, err := loadHistory(path) // missing file is fine
	if err != nil || len(h.entries) != 0 {
		t.Fatalf("loadHistory(missing) = %v, %v", h.entries, err)
	}
	h.Record("/home/u/Documents", now)
	h.Record("/home/u/Documents", now)
	h.Record("/home/u/old.txt", now.Add(-60*24*time.Hour))
	h.Record("/home/u/bad\rname", now)
	if err := h.Save(now); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil {
		t.Fatal(err)
	} else if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("history permissions = %o, want 0600", perm)
	}
	if m, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".history-*.tmp")); len(m) != 0 {
		t.Errorf("temp files left behind: %v", m)
	}

	h2, err := loadHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	if h2.entries["/home/u/bad\rname"] != nil {
		t.Error("path containing CR should not be persisted")
	}
	s := h2.Scores(now)
	if s["/home/u/Documents"] != 8 { // 2 opens × 4 (today)
		t.Errorf("Documents score = %v, want 8", s["/home/u/Documents"])
	}
	if s["/home/u/old.txt"] != 0.5 { // 1 open × 0.5 (older than a month)
		t.Errorf("old.txt score = %v, want 0.5", s["/home/u/old.txt"])
	}
}

func TestHistoryPrunesAndSkipsBadLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history")
	writeFile(t, path, "3\t1700000000\t/a\nnot a line\n-1\t5\t/neg\n2\tx\t/b\n")
	h, err := loadHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(h.entries) != 1 || h.entries["/a"] == nil {
		t.Errorf("entries = %v, want only /a", h.entries)
	}

	now := time.Now()
	for i := 0; i < historyMax+20; i++ {
		h.Record(fmt.Sprintf("/f%d", i), now)
	}
	h.Record("/f0", now) // the one opened twice must survive pruning
	if err := h.Save(now); err != nil {
		t.Fatal(err)
	}
	h2, _ := loadHistory(path)
	if len(h2.entries) != historyMax {
		t.Errorf("kept %d entries, want %d", len(h2.entries), historyMax)
	}
	if h2.entries["/f0"] == nil || h2.entries["/f0"].count != 2 {
		t.Errorf("/f0 should be kept with count 2: %+v", h2.entries["/f0"])
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("temp file left behind")
	}
}

func TestHistoryTopAndExisting(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	h := &History{entries: map[string]*histEntry{}}
	h.Record("/old-but-frequent", now.Add(-40*24*time.Hour)) // 5 × 0.5 = 2.5
	for i := 0; i < 4; i++ {
		h.Record("/old-but-frequent", now.Add(-40*24*time.Hour))
	}
	h.Record("/today", now)                          // 1 × 4 = 4
	h.Record("/this-week", now.Add(-3*24*time.Hour)) // 1 × 2 = 2

	if got := fmt.Sprint(h.Top(10, now)); got != "[/today /old-but-frequent /this-week]" {
		t.Errorf("Top = %v", got)
	}
	if got := h.Top(1, now); len(got) != 1 || got[0] != "/today" {
		t.Errorf("Top(1) = %v", got)
	}

	dir := t.TempDir()
	mkTree(t, dir, "file.txt", "folder/")
	got := existingEntries([]string{
		filepath.Join(dir, "gone.txt"),
		filepath.Join(dir, "folder"),
		filepath.Join(dir, "file.txt"),
	})
	if len(got) != 2 || got[0].Name != "folder" || !got[0].IsDir || got[1].Name != "file.txt" || got[1].IsDir {
		t.Errorf("existingEntries = %+v", got)
	}
}

package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// History remembers what the user opens from the launcher, so frequently and
// recently used entries rank higher. It is stored as tab-separated lines
// ("count<TAB>last-opened-unix<TAB>path") in
// $XDG_STATE_HOME/foonfiles/history (default ~/.local/state/foonfiles/history).
type History struct {
	path    string
	entries map[string]*histEntry
}

type histEntry struct {
	count int
	last  time.Time
}

// historyMax is how many entries are kept; the lowest-scoring are dropped.
const historyMax = 500

func historyPath() string {
	if d := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(d) {
		return filepath.Join(d, "foonfiles", "history")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "state", "foonfiles", "history")
	}
	return filepath.Join(os.TempDir(), "foonfiles", "history")
}

// loadHistory reads the history file. A missing file gives an empty history;
// malformed lines are skipped.
func loadHistory(path string) (*History, error) {
	h := &History{path: path, entries: map[string]*histEntry{}}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return h, nil
	}
	if err != nil {
		return h, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		parts := strings.SplitN(sc.Text(), "\t", 3)
		if len(parts) != 3 || parts[2] == "" {
			continue
		}
		count, err1 := strconv.Atoi(parts[0])
		last, err2 := strconv.ParseInt(parts[1], 10, 64)
		if err1 != nil || err2 != nil || count <= 0 {
			continue
		}
		h.entries[parts[2]] = &histEntry{count: count, last: time.Unix(last, 0)}
	}
	return h, sc.Err()
}

// Record notes that path was opened now.
func (h *History) Record(path string, now time.Time) {
	e := h.entries[path]
	if e == nil {
		e = &histEntry{}
		h.entries[path] = e
	}
	e.count++
	e.last = now
}

// frecency weighs how often an entry was opened by how recently.
func (e *histEntry) frecency(now time.Time) float64 {
	age := now.Sub(e.last)
	w := 0.5
	switch {
	case age < 24*time.Hour:
		w = 4
	case age < 7*24*time.Hour:
		w = 2
	case age < 30*24*time.Hour:
		w = 1
	}
	return float64(e.count) * w
}

// Top returns up to n remembered paths, most frecent first.
func (h *History) Top(n int, now time.Time) []string {
	paths := h.sorted(now)
	return paths[:min(n, len(paths))]
}

// sorted returns all remembered paths, most frecent first (ties by path).
func (h *History) sorted(now time.Time) []string {
	paths := make([]string, 0, len(h.entries))
	for p := range h.entries {
		paths = append(paths, p)
	}
	sort.Slice(paths, func(i, j int) bool {
		fi, fj := h.entries[paths[i]].frecency(now), h.entries[paths[j]].frecency(now)
		if fi != fj {
			return fi > fj
		}
		return paths[i] < paths[j]
	})
	return paths
}

// Scores returns the frecency of every remembered path, for Index.boost.
func (h *History) Scores(now time.Time) map[string]float64 {
	m := make(map[string]float64, len(h.entries))
	for p, e := range h.entries {
		m[p] = e.frecency(now)
	}
	return m
}

// Save writes the history, keeping the historyMax highest-scoring entries.
// The file is replaced atomically.
func (h *History) Save(now time.Time) error {
	paths := h.sorted(now)
	if len(paths) > historyMax {
		for _, p := range paths[historyMax:] {
			delete(h.entries, p)
		}
		paths = paths[:historyMax]
	}

	var b strings.Builder
	for _, p := range paths {
		if strings.ContainsAny(p, "\t\n\r") {
			continue // can't be stored in this format
		}
		e := h.entries[p]
		fmt.Fprintf(&b, "%d\t%d\t%s\n", e.count, e.last.Unix(), p)
	}
	dir := filepath.Dir(h.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".history-*.tmp")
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
	if _, err := tmp.WriteString(b.String()); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, h.path); err != nil {
		return err
	}
	ok = true
	return nil
}

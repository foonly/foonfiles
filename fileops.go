package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Entry is one row in a file list.
type Entry struct {
	Name  string
	Path  string
	IsDir bool
	Size  int64
	Mtime time.Time
}

// listDir returns the entries of dir, sorted folders-first then by name.
// When showHidden is false, entries whose names start with "." are omitted.
func listDir(dir string, showHidden bool) ([]Entry, error) {
	des, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	entries := make([]Entry, 0, len(des))
	for _, de := range des {
		if !showHidden && strings.HasPrefix(de.Name(), ".") {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		full := filepath.Join(dir, de.Name())
		isDir := de.IsDir()
		if !isDir && de.Type()&os.ModeSymlink != 0 {
			if target, err := os.Stat(full); err == nil && target.IsDir() {
				isDir = true
			}
		}
		entries = append(entries, Entry{
			Name:  de.Name(),
			Path:  full,
			IsDir: isDir,
			Size:  info.Size(),
			Mtime: info.ModTime(),
		})
	}
	sortEntries(entries)
	return entries, nil
}

func sortEntries(entries []Entry) {
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
}

// formatSize renders a byte count in a short human-readable form.
func formatSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

// openPath launches the system default handler for path (xdg-open). extraEnv
// entries ("KEY=value") are added to its environment.
//
// The process is started synchronously so it is already running if the caller
// exits right afterwards (the launcher closes immediately); it is reaped in the
// background to avoid zombies.
func openPath(path string, extraEnv ...string) {
	spawn("xdg-open", []string{path}, extraEnv)
}

// spawn starts name with args and reaps it in the background.
func spawn(name string, args, extraEnv []string) {
	cmd := exec.Command(name, args...)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "foonfiles: %s %v: %v\n", name, args, err)
		return
	}
	go cmd.Wait()
}

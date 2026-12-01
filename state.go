package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// uiState holds persistent normal-mode UI preferences stored in
// $XDG_STATE_HOME/foonfiles/state (default ~/.local/state/foonfiles/state).
type uiState struct {
	Preview bool
}

func statePath() string {
	if d := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(d) {
		return filepath.Join(d, "foonfiles", "state")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "state", "foonfiles", "state")
	}
	return filepath.Join(os.TempDir(), "foonfiles", "state")
}

// loadUIState reads persistent UI preferences. Missing or unreadable files
// return the default zero value.
func loadUIState(path string) uiState {
	data, err := os.ReadFile(path)
	if err != nil {
		return uiState{}
	}
	return parseUIState(string(data))
}

func parseUIState(text string) uiState {
	var s uiState
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key, val = strings.TrimSpace(key), strings.TrimSpace(val)
		switch key {
		case "preview":
			if b, err := strconv.ParseBool(val); err == nil {
				s.Preview = b
			}
		}
	}
	return s
}

// saveUIState writes s to path atomically.
func saveUIState(path string, s uiState) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".state-*.tmp")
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
	if _, err := fmt.Fprintf(tmp, "preview = %t\n", s.Preview); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	ok = true
	return nil
}

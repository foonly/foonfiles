package main

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config controls what the launcher indexes. It is read from
// $XDG_CONFIG_HOME/foonfiles/config (default ~/.config/foonfiles/config) and
// the ignore file next to it.
type Config struct {
	Roots     []string // absolute folders to index
	Hidden    bool     // index names starting with "."
	Gitignore bool     // honour .gitignore files found while indexing
	Ignore    []string // extra .gitignore-syntax lines, relative to each root
}

const defaultConfigFile = `# foonfiles configuration
#
# Folders the launcher indexes, one "root =" line each. ~ is your home folder.
root = ~

# Index hidden files and folders (names starting with ".").
hidden = false

# Skip whatever a folder's .gitignore file ignores.
gitignore = true

# Further exclusions live in the "ignore" file next to this one.
`

const defaultIgnoreFile = `# Files and folders the foonfiles launcher never indexes, in .gitignore syntax.
# Patterns are relative to each search root: "name" matches at any depth,
# "/some/path" only directly under a root, and a trailing "/" matches folders.
# "!pattern" re-includes something an earlier line excluded.

# dependencies and build output
node_modules/
vendor/
target/
__pycache__/
venv/

# Go module and build cache
/go/pkg/

# These only matter with "hidden = true" (hidden entries are skipped otherwise).
.git/
.hg/
.svn/
.cache/
.local/
.config/
.mozilla/
.npm/
.yarn/
.venv/
.vscode/
`

func configDir() string {
	if d := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(d) {
		return filepath.Join(d, "foonfiles")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", "foonfiles")
	}
	return filepath.Join(os.TempDir(), "foonfiles", "config")
}

// loadConfig reads the config and ignore files, creating them with the
// defaults if they don't exist yet. Problems are reported as warnings; the
// returned Config is always usable.
func loadConfig() (Config, []error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = "/"
	}
	dir := configDir()
	var warns []error

	text, err := readOrCreate(filepath.Join(dir, "config"), defaultConfigFile)
	if err != nil {
		warns = append(warns, err)
	}
	cfg, perr := parseConfig(text, home)
	warns = append(warns, perr...)

	ignore, err := readOrCreate(filepath.Join(dir, "ignore"), defaultIgnoreFile)
	if err != nil {
		warns = append(warns, err)
	}
	cfg.Ignore = strings.Split(ignore, "\n")
	return cfg, warns
}

// readOrCreate returns the file's contents, writing def to it first if it
// doesn't exist. If it can't be read or written, def is returned with an error.
func readOrCreate(path, def string) (string, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		return string(data), nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return def, fmt.Errorf("reading %s: %w (using defaults)", path, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return def, fmt.Errorf("creating %s: %w", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(def), 0o644); err != nil {
		return def, fmt.Errorf("writing %s: %w", path, err)
	}
	return def, nil
}

// parseConfig parses "key = value" lines. Unknown keys and bad values are
// reported and skipped. With no root lines, the home folder is the only root.
func parseConfig(text, home string) (Config, []error) {
	cfg := Config{Gitignore: true}
	var warns []error
	sc := bufio.NewScanner(strings.NewReader(text))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		key, val = strings.TrimSpace(key), strings.TrimSpace(val)
		if !ok || val == "" {
			warns = append(warns, fmt.Errorf("config line %d: expected \"key = value\": %q", n, line))
			continue
		}
		switch key {
		case "root":
			cfg.Roots = append(cfg.Roots, expandHome(val, home))
		case "hidden", "gitignore":
			b, err := strconv.ParseBool(val)
			if err != nil {
				warns = append(warns, fmt.Errorf("config line %d: %s must be true or false, got %q", n, key, val))
				continue
			}
			if key == "hidden" {
				cfg.Hidden = b
			} else {
				cfg.Gitignore = b
			}
		default:
			warns = append(warns, fmt.Errorf("config line %d: unknown setting %q", n, key))
		}
	}
	if err := sc.Err(); err != nil {
		warns = append(warns, fmt.Errorf("reading config: %w", err))
	}
	if len(cfg.Roots) == 0 {
		cfg.Roots = []string{home}
	}
	return cfg, warns
}

// expandHome turns "~" and "~/x" into absolute paths; other relative paths
// are taken relative to home.
func expandHome(p, home string) string {
	switch {
	case p == "~":
		return home
	case strings.HasPrefix(p, "~/"):
		return filepath.Join(home, p[2:])
	case filepath.IsAbs(p):
		return filepath.Clean(p)
	default:
		return filepath.Join(home, p)
	}
}

// displayPath shortens paths under home to "~/…".
func displayPath(p, home string) string {
	if home == "" || home == string(filepath.Separator) {
		return p
	}
	home = strings.TrimSuffix(home, string(filepath.Separator))
	if p == home {
		return "~"
	}
	if rel, ok := strings.CutPrefix(p, home+string(filepath.Separator)); ok {
		return "~/" + rel
	}
	return p
}

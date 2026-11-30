package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/format/gitignore"
)

// Index is an in-memory list of the files and folders under the configured
// roots, built once and then searched without touching the disk. It is
// immutable after buildIndex returns, so it can be searched from several
// goroutines.
type Index struct {
	items []indexItem

	// boost ranks entries the user opens often higher (see History.Scores).
	// Set it before the index is shared; it is read-only afterwards.
	boost map[string]float64
}

type indexItem struct {
	path    string // as on disk
	lpath   string // lower-cased, for case-insensitive matching
	nameOff int    // the file name is path[nameOff:]
	depth   int32  // number of directories between the index root and this entry
	isDir   bool
}

func (it *indexItem) name() string  { return it.path[it.nameOff:] }
func (it *indexItem) lname() string { return it.lpath[it.nameOff:] }

// Len returns the number of indexed files and folders.
func (ix *Index) Len() int { return len(ix.items) }

// ignoreRule is one .gitignore-syntax pattern.
//
// The walk never descends into an excluded folder (as in git, a file inside an
// excluded folder cannot be re-included), so a pattern without a "/" only
// needs to be checked against an entry's own name. That is much cheaper than
// matching every path component, which matters with ~10^6 entries. Patterns
// containing a "/" are matched against the path relative to the root.
type ignoreRule struct {
	p        gitignore.Pattern
	pathRule bool
}

// parseIgnore parses .gitignore-syntax lines. domain is the folder (relative
// to the root, as path components) the file lives in; patterns containing a
// "/" are anchored there.
func parseIgnore(lines []string, domain []string) []ignoreRule {
	var rules []ignoreRule
	for _, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		body := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(line), "!"), "/")
		if strings.Contains(body, "/") {
			rules = append(rules, ignoreRule{gitignore.ParsePattern(line, domain), true})
		} else {
			rules = append(rules, ignoreRule{gitignore.ParsePattern(line, nil), false})
		}
	}
	return rules
}

// ignored applies rules (later ones win, as in git) to the entry whose path
// relative to the root is rel.
func ignored(rules []ignoreRule, rel []string, isDir bool) bool {
	name := rel[len(rel)-1:]
	for i := len(rules) - 1; i >= 0; i-- {
		r := rules[i]
		var m gitignore.MatchResult
		if r.pathRule {
			m = r.p.Match(rel, isDir)
		} else {
			m = r.p.Match(name, isDir)
		}
		if m != gitignore.NoMatch {
			return m == gitignore.Exclude
		}
	}
	return false
}

// buildIndex walks every root in cfg and records the files and folders that
// aren't hidden (unless cfg.Hidden) or ignored by cfg.Ignore or, if
// cfg.Gitignore, by .gitignore files along the way. Symlinks are listed but
// not followed.
func buildIndex(cfg Config) *Index {
	ix := &Index{}
	global := parseIgnore(cfg.Ignore, nil)
	seen := map[string]bool{}

	var walk func(dir string, rel []string, rules []ignoreRule)
	walk = func(dir string, rel []string, rules []ignoreRule) {
		des, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		if cfg.Gitignore {
			if data, err := os.ReadFile(filepath.Join(dir, ".gitignore")); err == nil {
				extra := parseIgnore(strings.Split(string(data), "\n"), rel)
				// copy so sibling folders don't see each other's rules
				rules = append(append([]ignoreRule(nil), rules...), extra...)
			}
		}
		for _, de := range des {
			name := de.Name()
			if !cfg.Hidden && strings.HasPrefix(name, ".") {
				continue
			}
			isDir := de.IsDir()
			childRel := append(rel[:len(rel):len(rel)], name)
			if ignored(rules, childRel, isDir) {
				continue
			}
			path := filepath.Join(dir, name)
			lpath := strings.ToLower(path)
			if len(lpath) != len(path) {
				// lower-casing changed the byte length (rare non-ASCII case);
				// fall back to the original so offsets stay valid
				lpath = path
			}
			ix.items = append(ix.items, indexItem{
				path:    path,
				lpath:   lpath,
				nameOff: len(path) - len(name),
				depth:   int32(len(childRel) - 1),
				isDir:   isDir,
			})
			if isDir {
				walk(path, childRel, rules)
			}
		}
	}

	for _, root := range cfg.Roots {
		root = filepath.Clean(root)
		if seen[root] {
			continue
		}
		seen[root] = true
		walk(root, nil, global)
	}
	return ix
}

// Search returns up to limit files and folders matching query
// (case-insensitive). The query is split into words; every word must appear
// somewhere in the entry's path, in any order ("foon main" finds
// foonfiles/main.go). Results are ranked by how well the best word matches the
// entry's name:
//
//  0. the name equals the word
//  1. the name starts with the word
//  2. the name contains the word
//  3. the words only match elsewhere in the path
//
// Within a tier, entries the user opens often (ix.boost) come first, then
// entries closer to their root (so ~/Documents beats ~/Apps/x/y/documents),
// then shorter names, then alphabetical order. The cancel channel (may be nil)
// aborts the search, in which case nil is returned.
func (ix *Index) Search(query string, limit int, cancel <-chan struct{}) []Entry {
	words := strings.Fields(strings.ToLower(query))
	if ix == nil || len(words) == 0 || limit <= 0 {
		return nil
	}

	type scored struct {
		it    *indexItem
		tier  int
		boost float64
	}
	less := func(a, b scored) bool {
		if a.tier != b.tier {
			return a.tier < b.tier
		}
		if a.boost != b.boost {
			return a.boost > b.boost
		}
		if a.it.depth != b.it.depth {
			return a.it.depth < b.it.depth
		}
		an, bn := a.it.lname(), b.it.lname()
		if len(an) != len(bn) {
			return len(an) < len(bn)
		}
		if an != bn {
			return an < bn
		}
		return a.it.path < b.it.path
	}

	// best holds the top results seen so far, sorted, at most limit long.
	// Most candidates lose against the current worst one, so this is far
	// cheaper than collecting and sorting every match.
	best := make([]scored, 0, limit+1)
outer:
	for i := range ix.items {
		if i%4096 == 0 && cancel != nil {
			select {
			case <-cancel:
				return nil
			default:
			}
		}
		it := &ix.items[i]
		lname := it.lname()
		tier := 3
		for _, w := range words {
			switch {
			case lname == w:
				tier = 0
			case strings.HasPrefix(lname, w):
				tier = min(tier, 1)
			case strings.Contains(lname, w):
				tier = min(tier, 2)
			case !strings.Contains(it.lpath, w):
				continue outer // every word must match somewhere
			}
		}
		c := scored{it: it, tier: tier}
		if ix.boost != nil {
			c.boost = ix.boost[it.path]
		}
		if len(best) == limit && !less(c, best[len(best)-1]) {
			continue
		}
		pos := sort.Search(len(best), func(j int) bool { return less(c, best[j]) })
		best = append(best, scored{})
		copy(best[pos+1:], best[pos:])
		best[pos] = c
		if len(best) > limit {
			best = best[:limit]
		}
	}

	out := make([]Entry, len(best))
	for i, b := range best {
		out[i] = Entry{Name: b.it.name(), Path: b.it.path, IsDir: b.it.isDir}
	}
	return out
}

// Package ignore matches gitignore-like patterns against paths relative to a
// tree root (see docs/DESIGN.md §4.1).
//
//   - `*` matches any run of characters except '/'
//   - `**` matches across segments (`a/**/b`, `**/x`, `x/**`)
//   - `?` matches one character except '/', `[...]` is a character class
//   - a pattern without '/' (other than a trailing one) matches the base name at any depth
//   - a leading '/' anchors the pattern to the tree root
//   - a trailing '/' matches directories only
//   - a leading '!' re-includes a path excluded by an earlier pattern
package ignore

import (
	"fmt"
	"path"
	"strings"
)

type rule struct {
	segs    []string // pattern split on '/'
	dirOnly bool
	negate  bool
	base    bool // match against base name only
}

// Matcher is a compiled list of patterns. The zero value matches nothing.
type Matcher struct {
	rules []rule
}

// New compiles patterns. Empty and comment (#) lines are skipped.
func New(patterns ...[]string) (*Matcher, error) {
	m := &Matcher{}
	for _, list := range patterns {
		for _, p := range list {
			p = strings.TrimSpace(p)
			if p == "" || strings.HasPrefix(p, "#") {
				continue
			}
			r := rule{}
			if strings.HasPrefix(p, "!") {
				r.negate = true
				p = p[1:]
			}
			if strings.HasSuffix(p, "/") {
				r.dirOnly = true
				p = strings.TrimRight(p, "/")
			}
			anchored := strings.HasPrefix(p, "/")
			p = strings.TrimLeft(p, "/")
			if p == "" {
				return nil, fmt.Errorf("ignore: invalid pattern %q", p)
			}
			if !anchored && !strings.Contains(p, "/") {
				r.base = true
			}
			r.segs = strings.Split(p, "/")
			for _, s := range r.segs {
				if s == "**" {
					continue
				}
				if _, err := path.Match(s, ""); err != nil {
					return nil, fmt.Errorf("ignore: invalid pattern %q: %w", p, err)
				}
			}
			m.rules = append(m.rules, r)
		}
	}
	return m, nil
}

// Empty reports whether the matcher has no rules.
func (m *Matcher) Empty() bool { return m == nil || len(m.rules) == 0 }

// Match reports whether rel (relative to the tree root, '/'-separated, no
// leading slash) is ignored. isDir tells whether the entry is a directory.
// Ancestors are not checked here; use MatchPath for that.
func (m *Matcher) Match(rel string, isDir bool) bool {
	if m == nil {
		return false
	}
	ignored := false
	segs := strings.Split(rel, "/")
	for _, r := range m.rules {
		if r.dirOnly && !isDir {
			continue
		}
		var ok bool
		if r.base {
			ok, _ = path.Match(r.segs[0], segs[len(segs)-1])
		} else {
			ok = matchSegs(r.segs, segs)
		}
		if ok {
			ignored = !r.negate
		}
	}
	return ignored
}

// MatchPath reports whether rel or any of its ancestor directories is ignored.
func (m *Matcher) MatchPath(rel string, isDir bool) bool {
	if m.Empty() || rel == "" || rel == "." {
		return false
	}
	segs := strings.Split(rel, "/")
	for i := 1; i < len(segs); i++ {
		if m.Match(strings.Join(segs[:i], "/"), true) {
			return true
		}
	}
	return m.Match(rel, isDir)
}

// Rel returns path relative to root (” for the root itself) and whether
// path is inside root.
func Rel(root, p string) (string, bool) {
	if p == root {
		return "", true
	}
	if root == "/" {
		if strings.HasPrefix(p, "/") {
			return p[1:], true
		}
		return "", false
	}
	if strings.HasPrefix(p, root+"/") {
		return p[len(root)+1:], true
	}
	return "", false
}

func matchSegs(pat, segs []string) bool {
	if len(pat) == 0 {
		return len(segs) == 0
	}
	if pat[0] == "**" {
		if len(pat) == 1 {
			return true
		}
		for i := 0; i <= len(segs); i++ {
			if matchSegs(pat[1:], segs[i:]) {
				return true
			}
		}
		return false
	}
	if len(segs) == 0 {
		return false
	}
	ok, _ := path.Match(pat[0], segs[0])
	return ok && matchSegs(pat[1:], segs[1:])
}

package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/daropotter/index-watcher/internal/access"
	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/model"
)

// LiveInfo is the live permission state of a path above the trees.
type LiveInfo struct {
	Perm    access.Perm
	Symlink bool
}

// LiveStatFunc returns the live state of path without following a final
// symlink (lstat). It is used for ancestors above the trees (/, /home, …).
type LiveStatFunc func(path string) (*LiveInfo, error)

// errUnknownPath denies access to paths the database knows nothing about.
var errUnknownPath = errors.New("path unknown")

// queryer is the subset of *sql.Tx / *sql.DB used for reads.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// permSource resolves permission state for the access.Checker of one request:
//   - paths inside a tree (configured or recorded in the trees table): the
//     latest known state in the database (live entry preferred, else the most
//     recently deleted one, else the latest version recorded at that path,
//     e.g. a directory that was moved away). Unknown paths are denied, except
//     the tree root itself, which falls back to live lstat;
//   - paths above the trees: live lstat. A symlink there is followed one
//     link at a time, and only if the caller may search every directory
//     leading to each link's target.
//
// It also answers visibleAt, the visibility of a path at a past time
// (ancestors inside a tree as recorded at that time).
type permSource struct {
	ctx      context.Context
	q        queryer
	trees    []string
	live     LiveStatFunc
	readlink func(string) (string, error)
	k        *access.Checker
	hist     map[string][]permVersion // versions recorded at a path, by valid_from
}

// permVersion is the recorded permission state of a path during
// [from, to] (to = math.MaxInt64 while current).
type permVersion struct {
	from, to int64
	perm     access.Perm
	acl      string // raw acl column, to compare states
}

func (v *permVersion) samePerm(o *permVersion) bool {
	return v.perm.Mode == o.perm.Mode && v.perm.UID == o.perm.UID && v.perm.GID == o.perm.GID && v.acl == o.acl
}

func newPermSource(ctx context.Context, q queryer, cfg *config.Config, live LiveStatFunc,
	readlink func(string) (string, error)) (*permSource, error) {
	ps := &permSource{ctx: ctx, q: q, live: live, readlink: readlink, hist: map[string][]permVersion{}}
	seen := map[string]bool{}
	for _, t := range cfg.Trees {
		if !seen[t.Path] {
			seen[t.Path] = true
			ps.trees = append(ps.trees, t.Path)
		}
	}
	rows, err := q.QueryContext(ctx, `SELECT path FROM trees`)
	if err != nil {
		return nil, fmt.Errorf("list trees: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("list trees: %w", err)
		}
		if !seen[p] {
			seen[p] = true
			ps.trees = append(ps.trees, p)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list trees: %w", err)
	}
	return ps, nil
}

// treeOf returns the tree root containing p, or "".
func (ps *permSource) treeOf(p string) string {
	best := ""
	for _, t := range ps.trees {
		if config.IsUnder(p, t) && len(t) > len(best) {
			best = t
		}
	}
	return best
}

// parseACL decodes the acl column (empty = no ACL).
func parseACL(s string) (*model.ACL, error) {
	if s == "" {
		return nil, nil
	}
	var a model.ACL
	if err := json.Unmarshal([]byte(s), &a); err != nil {
		return nil, fmt.Errorf("invalid acl %q: %w", s, err)
	}
	return &a, nil
}

func (ps *permSource) dbLookup(p string) (*access.Perm, error) {
	var (
		mode     int64
		uid, gid int64
		aclJSON  string
	)
	err := ps.q.QueryRowContext(ps.ctx, `
		SELECT v.mode, v.uid, v.gid, v.acl
		FROM entries e JOIN versions v ON v.id = e.current_version_id
		WHERE e.path = ?
		ORDER BY e.deleted_ns IS NOT NULL, e.deleted_ns DESC, e.id DESC
		LIMIT 1`, p).Scan(&mode, &uid, &gid, &aclJSON)
	if errors.Is(err, sql.ErrNoRows) {
		err = ps.q.QueryRowContext(ps.ctx, `
			SELECT mode, uid, gid, acl FROM versions WHERE path = ?
			ORDER BY valid_from_ns DESC, id DESC LIMIT 1`, p).Scan(&mode, &uid, &gid, &aclJSON)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errUnknownPath
	}
	if err != nil {
		return nil, fmt.Errorf("lookup %s: %w", p, err)
	}
	a, err := parseACL(aclJSON)
	if err != nil {
		return nil, err
	}
	return &access.Perm{Mode: uint32(mode), UID: uint32(uid), GID: uint32(gid), ACL: a}, nil
}

// maxSymlinkHops is the longest symlink chain followed (Linux MAXSYMLINKS).
const maxSymlinkHops = 40

// liveLookup returns the live state of p (above the trees). The caller has
// already been granted search permission on every directory leading to p
// (the Checker looks a directory up only after its parent was found
// searchable). If p is a symlink, the chain is followed one link at a time
// like the kernel does: each target is resolved against the physical
// directory of its link, and the caller must be able to search every
// directory leading to that target (Searchable, which in turn follows
// symlinked components with the same checks) before it is looked at.
func (ps *permSource) liveLookup(p string) (*access.Perm, error) {
	if ps.live == nil {
		return nil, errors.ErrUnsupported
	}
	cur := p
	for hops := 0; ; hops++ {
		li, err := ps.live(cur)
		if err != nil {
			return nil, err
		}
		if !li.Symlink {
			perm := li.Perm
			return &perm, nil
		}
		if hops == maxSymlinkHops {
			return nil, fmt.Errorf("resolve %s: too many levels of symbolic links", p)
		}
		next, err := ps.linkTarget(cur)
		if err != nil {
			return nil, fmt.Errorf("resolve %s: %w", p, err)
		}
		if ps.k == nil || !ps.k.Searchable(filepath.Dir(next)) {
			return nil, fs.ErrPermission
		}
		cur = next
	}
}

// linkTarget returns the absolute, clean path a symlink at link points to.
// A relative target is resolved against the physical directory of the link
// (its directory may be reached through symlinks itself; the caller has
// been checked for each of them). The result is accepted only if it names
// the same object as the kernel's resolution of the link: lexical cleaning
// of ".." after a symlinked component of the target could otherwise pick a
// different directory than the one the kernel would traverse.
func (ps *permSource) linkTarget(link string) (string, error) {
	rl := ps.readlink
	if rl == nil {
		rl = os.Readlink
	}
	target, err := rl(link)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(target) {
		dir, err := filepath.EvalSymlinks(filepath.Dir(link))
		if err != nil {
			return "", err
		}
		target = filepath.Join(dir, target)
	}
	next := filepath.Clean(target)
	want, err1 := filepath.EvalSymlinks(link)
	got, err2 := filepath.EvalSymlinks(next)
	if err1 != nil || err2 != nil || want != got {
		return "", fmt.Errorf("symlink %s -> %s does not resolve consistently", link, target)
	}
	return next, nil
}

// lookup implements access.LookupFunc.
func (ps *permSource) lookup(p string) (*access.Perm, error) {
	if err := ps.ctx.Err(); err != nil {
		return nil, err
	}
	t := ps.treeOf(p)
	if t == "" {
		return ps.liveLookup(p)
	}
	perm, err := ps.dbLookup(p)
	if errors.Is(err, errUnknownPath) && p == t {
		return ps.liveLookup(p)
	}
	return perm, err
}

// versionsAt returns the permission states recorded at path p (by any
// entry), ordered by valid_from. Consecutive versions with the same
// permission state are merged: a directory gets a new version whenever its
// mtime changes, but its permissions rarely change. The result is cached
// per request.
func (ps *permSource) versionsAt(p string) ([]permVersion, error) {
	if vs, ok := ps.hist[p]; ok {
		return vs, nil
	}
	rows, err := ps.q.QueryContext(ps.ctx, `
		SELECT valid_from_ns, coalesce(valid_to_ns, 9223372036854775807), mode, uid, gid, acl
		FROM versions WHERE path = ? ORDER BY valid_from_ns, id`, p)
	if err != nil {
		return nil, fmt.Errorf("versions of %s: %w", p, err)
	}
	defer rows.Close()
	var vs []permVersion
	for rows.Next() {
		var (
			v             permVersion
			mode, uid, gd int64
			aclJSON       string
		)
		if err := rows.Scan(&v.from, &v.to, &mode, &uid, &gd, &aclJSON); err != nil {
			return nil, fmt.Errorf("versions of %s: %w", p, err)
		}
		a, err := parseACL(aclJSON)
		if err != nil {
			return nil, err
		}
		v.perm = access.Perm{Mode: uint32(mode), UID: uint32(uid), GID: uint32(gd), ACL: a}
		v.acl = aclJSON
		if n := len(vs); n > 0 && vs[n-1].samePerm(&v) && v.from <= vs[n-1].to {
			vs[n-1].to = max(vs[n-1].to, v.to)
			continue
		}
		vs = append(vs, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("versions of %s: %w", p, err)
	}
	ps.hist[p] = vs
	return vs, nil
}

// permsAt returns the recorded states of path p relevant at time t: every
// version valid at t (the interval is closed, so at a change both the old
// and the new state apply). If none was valid at t, the nearest recorded
// states before and after t apply (a rescan may record a directory later
// than the live events below it; a deleted directory is judged by its last
// version). errUnknownPath if nothing was ever recorded at p.
func (ps *permSource) permsAt(p string, t int64) ([]access.Perm, error) {
	vs, err := ps.versionsAt(p)
	if err != nil {
		return nil, err
	}
	if len(vs) == 0 {
		return nil, errUnknownPath
	}
	var out []access.Perm
	for _, v := range vs {
		if v.from <= t && t <= v.to {
			out = append(out, v.perm)
		}
	}
	if len(out) > 0 {
		return out, nil
	}
	var before, after *permVersion
	for i := range vs {
		v := &vs[i]
		if v.to < t && (before == nil || v.to > before.to) {
			before = v
		}
		if v.from > t && (after == nil || v.from < after.from) {
			after = v
		}
	}
	for _, v := range []*permVersion{before, after} {
		if v != nil {
			out = append(out, v.perm)
		}
	}
	return out, nil
}

// visibleAt reports whether path p was visible to the caller at time t:
// search permission on every ancestor and read permission on the parent,
// with the ancestors inside p's tree in the state recorded at t (permsAt;
// every applicable state must grant). Ancestors above the tree have no
// recorded history and use the live state, as for the current view. Paths
// outside every tree and tree roots themselves (whose parent lies above the
// tree) are judged by their current visibility.
//
// It complements Checker.Visible (the latest state): rows describing the
// past require both, so that neither a directory that is open now but was
// private then, nor one that was open then but is private now, discloses
// them (docs/DESIGN.md §10).
func (ps *permSource) visibleAt(p string, t int64) (bool, error) {
	p = path.Clean(p)
	root := ps.treeOf(p)
	if root == "" || p == root {
		return ps.k.Visible(p), nil
	}
	if root != "/" && !ps.k.Searchable(path.Dir(root)) {
		return false, nil
	}
	parent := path.Dir(p)
	var chain []string // parent up to the tree root
	for d := parent; ; d = path.Dir(d) {
		chain = append(chain, d)
		if d == root || d == "/" {
			break
		}
	}
	creds := ps.k.Creds()
	for i := len(chain) - 1; i >= 0; i-- {
		d := chain[i]
		perms, err := ps.permsAt(d, t)
		switch {
		case errors.Is(err, errUnknownPath) && d == root:
			// A tree root the database has no version of: its current
			// state (with the live fallback) is all there is. Any failure
			// there denies, as in the Checker.
			cur, lerr := ps.lookup(d)
			if lerr != nil || cur == nil {
				return false, nil
			}
			perms = []access.Perm{*cur}
		case errors.Is(err, errUnknownPath):
			return false, nil // paths inside a tree the database does not know are denied
		case err != nil:
			return false, err
		}
		want := access.X
		if i == 0 {
			want |= access.R
		}
		for _, perm := range perms {
			if !perm.IsDir() || !access.Allowed(creds, perm, want) {
				return false, nil
			}
		}
	}
	return true, nil
}

// newChecker builds the per-request permission checker.
func newChecker(c access.Creds, ps *permSource) *access.Checker {
	k := access.NewChecker(c, ps.lookup)
	ps.k = k
	return k
}

// isUnderAny reports whether p is inside one of roots.
func isUnderAny(p string, roots []string) bool {
	for _, r := range roots {
		if config.IsUnder(p, r) {
			return true
		}
	}
	return false
}

// cleanAbs validates and cleans a request path.
func cleanAbs(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("path %q must be absolute", p)
	}
	return filepath.Clean(p), nil
}

// Package access evaluates filesystem permissions for query callers.
//
// It mirrors the Linux permission algorithm (owner, POSIX ACL named users,
// group class with mask, other) on recorded or live permission state, so that
// a non-root caller of the query engine only learns about files it could see
// on the filesystem itself (see docs/DESIGN.md §10).
package access

import (
	"path"
	"slices"

	"github.com/daropotter/index-watcher/internal/model"
)

// Creds identifies the caller.
type Creds struct {
	UID, GID uint32
	Groups   []uint32 // supplementary groups
	PID      int32
}

// Root is the credentials of uid 0.
var Root = Creds{}

// IsRoot reports uid 0.
func (c Creds) IsRoot() bool { return c.UID == 0 }

// InGroup reports whether gid is the caller's primary or a supplementary group.
func (c Creds) InGroup(gid uint32) bool {
	return c.GID == gid || slices.Contains(c.Groups, gid)
}

// Perm is the permission-relevant state of a filesystem object.
type Perm struct {
	Mode     uint32 // full st_mode (type bits + permission bits)
	UID, GID uint32
	ACL      *model.ACL // parsed system.posix_acl_access; nil = none
}

// Permission bits for Allowed.
const (
	R uint32 = 4
	W uint32 = 2
	X uint32 = 1
)

// File type bits of st_mode.
const (
	modeTypeMask uint32 = 0o170000
	modeDir      uint32 = 0o040000
)

// IsDir reports whether the mode's type bits say directory.
func (p Perm) IsDir() bool { return p.Mode&modeTypeMask == modeDir }

// ACL entry tags as stored in model.ACLEntry.Tag.
const (
	TagUserObj  = "user_obj"
	TagUser     = "user"
	TagGroupObj = "group_obj"
	TagGroup    = "group"
	TagMask     = "mask"
	TagOther    = "other"
)

// Allowed evaluates access like the kernel's generic_permission /
// posix_acl_permission: owner, then ACL named users, then the group class
// (owning group and ACL named groups, limited by the mask), then other.
//
// uid 0 is always allowed. No other capabilities are considered.
//
// When an ACL is present, the owner, owning-group/mask and other permissions
// are taken from both the ACL entries and the mode bits and the stricter of
// the two is used. The kernel keeps them in sync, so normally this changes
// nothing; if the recorded values disagree, the conservative answer wins.
func Allowed(c Creds, p Perm, want uint32) bool {
	if c.IsRoot() {
		return true
	}
	want &= R | W | X
	if want == 0 {
		return true
	}
	owner := (p.Mode >> 6) & 7
	group := (p.Mode >> 3) & 7
	other := p.Mode & 7
	grants := func(perm uint32) bool { return perm&want == want }

	if p.ACL == nil || len(p.ACL.Entries) == 0 {
		switch {
		case c.UID == p.UID:
			return grants(owner)
		case c.InGroup(p.GID):
			return grants(group)
		default:
			return grants(other)
		}
	}

	// Extended (or minimal) ACL.
	var (
		mask     = uint32(7)
		hasMask  bool
		groupObj = group
	)
	for _, e := range p.ACL.Entries {
		switch e.Tag {
		case TagUserObj:
			owner &= e.Perm & 7
		case TagOther:
			other &= e.Perm & 7
		case TagMask:
			hasMask = true
			mask = e.Perm & 7
		case TagGroupObj:
			groupObj = e.Perm & 7
		}
	}
	if hasMask {
		// With a mask entry the mode's group bits mirror the mask.
		mask &= group
	} else {
		// Minimal ACL: the mode's group bits mirror ACL_GROUP_OBJ.
		groupObj &= group
	}

	if c.UID == p.UID {
		return grants(owner)
	}
	for _, e := range p.ACL.Entries {
		if e.Tag == TagUser && e.ID == c.UID {
			return grants(e.Perm & mask)
		}
	}
	matched := false
	if c.InGroup(p.GID) {
		matched = true
		if grants(groupObj & mask) {
			return true
		}
	}
	for _, e := range p.ACL.Entries {
		if e.Tag == TagGroup && c.InGroup(e.ID) {
			matched = true
			if grants(e.Perm & mask) {
				return true
			}
		}
	}
	if matched {
		// A matching group entry that does not grant the access denies it;
		// the kernel does not fall through to "other".
		return false
	}
	return grants(other)
}

// LookupFunc returns the permission state of a path; (nil, err) or (nil, nil)
// when unknown, which denies access.
type LookupFunc func(path string) (*Perm, error)

type lookupResult struct {
	perm *Perm
	ok   bool
}

// Checker evaluates visibility and content permission for one request and
// caches directory decisions. It is not safe for concurrent use; the lookup
// function may call back into the Checker (for example Searchable when it
// resolves symlinked ancestors).
type Checker struct {
	creds  Creds
	lookup LookupFunc

	dirs       map[string]lookupResult // cached lookups of directories
	searchable map[string]bool         // x on every directory from "/" to key, inclusive
	listable   map[string]bool         // searchable(key) and r on key
	resolving  map[string]bool         // guards against lookup recursion cycles
}

// NewChecker creates a checker for caller c. lookup supplies the permission
// state of paths (the latest recorded state inside trees, live lstat above
// them).
func NewChecker(c Creds, lookup LookupFunc) *Checker {
	return &Checker{
		creds:      c,
		lookup:     lookup,
		dirs:       map[string]lookupResult{},
		searchable: map[string]bool{},
		listable:   map[string]bool{},
		resolving:  map[string]bool{},
	}
}

// Creds returns the caller the checker evaluates for.
func (k *Checker) Creds() Creds { return k.creds }

// normalize returns the clean absolute form of p, or "" if p is not absolute.
func normalize(p string) string {
	if p == "" || p[0] != '/' {
		return ""
	}
	return path.Clean(p)
}

// dir looks up a directory, caching the result. Anything that is not a
// directory (or cannot be looked up) yields ok=false.
func (k *Checker) dir(p string) (*Perm, bool) {
	if r, ok := k.dirs[p]; ok {
		return r.perm, r.ok
	}
	if k.resolving[p] {
		return nil, false
	}
	k.resolving[p] = true
	perm, err := k.lookup(p)
	delete(k.resolving, p)
	r := lookupResult{perm: perm, ok: err == nil && perm != nil && perm.IsDir()}
	k.dirs[p] = r
	return r.perm, r.ok
}

// Searchable reports whether the caller has search (x) permission on every
// directory from "/" down to dir, inclusive.
func (k *Checker) Searchable(dir string) bool {
	if k.creds.IsRoot() {
		return true
	}
	dir = normalize(dir)
	if dir == "" {
		return false
	}
	if v, ok := k.searchable[dir]; ok {
		return v
	}
	ok := true
	if dir != "/" {
		ok = k.Searchable(path.Dir(dir))
	}
	if ok {
		p, found := k.dir(dir)
		ok = found && Allowed(k.creds, *p, X)
	}
	k.searchable[dir] = ok
	return ok
}

// listableDir reports search permission down to dir and read permission on dir.
func (k *Checker) listableDir(dir string) bool {
	if v, ok := k.listable[dir]; ok {
		return v
	}
	ok := k.Searchable(dir)
	if ok {
		p, found := k.dir(dir)
		ok = found && Allowed(k.creds, *p, R)
	}
	k.listable[dir] = ok
	return ok
}

// Visible reports whether the caller may know that path exists and see its
// metadata: x on every ancestor directory from "/" to the parent and r on the
// parent. "/" itself is always visible.
func (k *Checker) Visible(p string) bool {
	if k.creds.IsRoot() {
		return true
	}
	p = normalize(p)
	if p == "" {
		return false
	}
	if p == "/" {
		return true
	}
	return k.listableDir(path.Dir(p))
}

// Content reports whether the caller may see content-derived data of path:
// Visible(path) and read permission on the object, evaluated on its latest
// state (from the lookup function) and on every extra state given (for
// example the recorded state of the version being shown). All must grant.
func (k *Checker) Content(p string, extra ...Perm) bool {
	if k.creds.IsRoot() {
		return true
	}
	p = normalize(p)
	if p == "" || !k.Visible(p) {
		return false
	}
	var latest *Perm
	if r, ok := k.dirs[p]; ok && r.ok {
		latest = r.perm
	} else {
		perm, err := k.lookup(p)
		if err != nil || perm == nil {
			return false
		}
		latest = perm
	}
	if !Allowed(k.creds, *latest, R) {
		return false
	}
	for _, e := range extra {
		if !Allowed(k.creds, e, R) {
			return false
		}
	}
	return true
}

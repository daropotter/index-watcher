package access

import (
	"errors"
	"testing"

	"github.com/daropotter/index-watcher/internal/model"
)

const (
	dirMode  = 0o040000
	fileMode = 0o100000
)

func acl(entries ...model.ACLEntry) *model.ACL { return &model.ACL{Entries: entries} }

func e(tag string, id, perm uint32) model.ACLEntry {
	return model.ACLEntry{Tag: tag, ID: id, Perm: perm}
}

func TestAllowed(t *testing.T) {
	alice := Creds{UID: 1000, GID: 1000}
	bob := Creds{UID: 1001, GID: 1001, Groups: []uint32{50, 60}}
	carol := Creds{UID: 1002, GID: 1002}

	// File owned by alice:alice with an extended ACL:
	// user::rw- user:bob:rw- group::r-- group:50:rw- mask::r-- other::---
	extACL := Perm{
		Mode: fileMode | 0o640, UID: 1000, GID: 1000,
		ACL: acl(e(TagUserObj, 0, 6), e(TagUser, 1001, 6), e(TagGroupObj, 0, 4),
			e(TagGroup, 50, 6), e(TagMask, 0, 4), e(TagOther, 0, 0)),
	}

	tests := []struct {
		name string
		c    Creds
		p    Perm
		want uint32
		ok   bool
	}{
		{"root always", Root, Perm{Mode: fileMode | 0o000, UID: 5}, R | W | X, true},
		{"zero want", carol, Perm{Mode: fileMode}, 0, true},
		{"owner r", alice, Perm{Mode: fileMode | 0o600, UID: 1000}, R, true},
		{"owner x denied", alice, Perm{Mode: fileMode | 0o600, UID: 1000}, X, false},
		{"owner bits win over other", alice, Perm{Mode: fileMode | 0o007, UID: 1000}, R, false},
		{"group primary", carol, Perm{Mode: fileMode | 0o040, UID: 1, GID: 1002}, R, true},
		{"group supplementary", bob, Perm{Mode: fileMode | 0o040, UID: 1, GID: 60}, R, true},
		{"group bits win over other", bob, Perm{Mode: fileMode | 0o004, UID: 1, GID: 60}, R, false},
		{"other", carol, Perm{Mode: fileMode | 0o004, UID: 1, GID: 1}, R, true},
		{"other denied", carol, Perm{Mode: fileMode | 0o770, UID: 1, GID: 1}, R, false},
		{"rw needs both", carol, Perm{Mode: fileMode | 0o004, UID: 1, GID: 1}, R | W, false},

		{"acl owner", alice, extACL, R | W, true},
		{"acl named user masked", bob, extACL, R, true},
		{"acl named user write masked out", bob, extACL, W, false},
		{"acl named group masked", Creds{UID: 7, GID: 50}, extACL, R, true},
		{"acl named group write masked out", Creds{UID: 7, GID: 50}, extACL, W, false},
		{"acl other", carol, extACL, R, false},
		{"acl owning group", Creds{UID: 7, GID: 1000}, extACL, R, true},
		{"acl named user beats group", Creds{UID: 1001, GID: 1000}, Perm{
			Mode: fileMode | 0o070, UID: 1, GID: 1000,
			ACL: acl(e(TagUserObj, 0, 7), e(TagUser, 1001, 0), e(TagGroupObj, 0, 7), e(TagMask, 0, 7), e(TagOther, 0, 7)),
		}, R, false},
		{"group matched but denied does not fall to other", Creds{UID: 7, GID: 1000}, Perm{
			Mode: fileMode | 0o704, UID: 1, GID: 1000,
			ACL: acl(e(TagUserObj, 0, 7), e(TagGroupObj, 0, 0), e(TagOther, 0, 4)),
		}, R, false},
		{"named group matched but denied does not fall to other", Creds{UID: 7, GID: 9, Groups: []uint32{50}}, Perm{
			Mode: fileMode | 0o774, UID: 1, GID: 1000,
			ACL: acl(e(TagUserObj, 0, 7), e(TagGroupObj, 0, 7), e(TagGroup, 50, 0), e(TagMask, 0, 7), e(TagOther, 0, 4)),
		}, R, false},
		{"any matching group entry suffices", Creds{UID: 7, GID: 1000, Groups: []uint32{50}}, Perm{
			Mode: fileMode | 0o770, UID: 1, GID: 1000,
			ACL: acl(e(TagUserObj, 0, 7), e(TagGroupObj, 0, 0), e(TagGroup, 50, 4), e(TagMask, 0, 7), e(TagOther, 0, 0)),
		}, R, true},
		{"mask limits owning group", Creds{UID: 7, GID: 1000}, Perm{
			Mode: fileMode | 0o700, UID: 1, GID: 1000,
			ACL: acl(e(TagUserObj, 0, 7), e(TagGroupObj, 0, 7), e(TagUser, 9, 7), e(TagMask, 0, 0), e(TagOther, 0, 7)),
		}, R, false},
		{"mode group bits limit mask (stricter)", bob, Perm{
			Mode: fileMode | 0o600, UID: 1, GID: 1,
			ACL: acl(e(TagUserObj, 0, 6), e(TagUser, 1001, 6), e(TagGroupObj, 0, 4), e(TagMask, 0, 6), e(TagOther, 0, 0)),
		}, R, false},
		{"mode other bits limit acl other (stricter)", carol, Perm{
			Mode: fileMode | 0o600, UID: 1, GID: 1,
			ACL: acl(e(TagUserObj, 0, 6), e(TagGroupObj, 0, 0), e(TagOther, 0, 4)),
		}, R, false},
		{"minimal acl owner", alice, Perm{
			Mode: fileMode | 0o644, UID: 1000, GID: 1,
			ACL: acl(e(TagUserObj, 0, 6), e(TagGroupObj, 0, 4), e(TagOther, 0, 4)),
		}, W, true},
		{"empty acl uses mode", carol, Perm{Mode: fileMode | 0o004, UID: 1, GID: 1, ACL: acl()}, R, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Allowed(tt.c, tt.p, tt.want); got != tt.ok {
				t.Fatalf("Allowed = %v, want %v", got, tt.ok)
			}
		})
	}
}

type fakeFS struct {
	perms map[string]Perm
	calls map[string]int
}

func (f *fakeFS) lookup(p string) (*Perm, error) {
	f.calls[p]++
	perm, ok := f.perms[p]
	if !ok {
		return nil, errors.New("not found")
	}
	return &perm, nil
}

func newFS() *fakeFS {
	return &fakeFS{calls: map[string]int{}, perms: map[string]Perm{
		"/":                         {Mode: dirMode | 0o755},
		"/home":                     {Mode: dirMode | 0o755},
		"/srv":                      {Mode: dirMode | 0o755},
		"/home/alice":               {Mode: dirMode | 0o750, UID: 1000, GID: 1000},
		"/home/alice/pub":           {Mode: dirMode | 0o755, UID: 1000, GID: 1000},
		"/home/alice/pub/a.txt":     {Mode: fileMode | 0o644, UID: 1000, GID: 1000},
		"/home/alice/pub/secret":    {Mode: fileMode | 0o600, UID: 1000, GID: 1000},
		"/home/alice/noread":        {Mode: dirMode | 0o711, UID: 1000, GID: 1000},
		"/home/alice/noread/f":      {Mode: fileMode | 0o644, UID: 1000, GID: 1000},
		"/home/alice/link":          {Mode: 0o120000 | 0o777, UID: 1000, GID: 1000},
		"/srv/acl":                  {Mode: dirMode | 0o750, UID: 1000, GID: 1000, ACL: acl(e(TagUserObj, 0, 7), e(TagUser, 1001, 5), e(TagGroupObj, 0, 5), e(TagMask, 0, 5), e(TagOther, 0, 0))},
		"/srv/acl/f":                {Mode: fileMode | 0o644, UID: 1000, GID: 1000},
		"/home/alice/deep":          {Mode: dirMode | 0o755, UID: 1000, GID: 1000},
		"/home/alice/deep/a":        {Mode: dirMode | 0o755, UID: 1000, GID: 1000},
		"/home/alice/deep/a/b":      {Mode: dirMode | 0o755, UID: 1000, GID: 1000},
		"/home/alice/deep/a/b/c":    {Mode: dirMode | 0o755, UID: 1000, GID: 1000},
		"/home/alice/deep/a/b/c/f1": {Mode: fileMode | 0o644, UID: 1000, GID: 1000},
		"/home/alice/deep/a/b/c/f2": {Mode: fileMode | 0o644, UID: 1000, GID: 1000},
	}}
}

func TestCheckerVisibleContent(t *testing.T) {
	alice := Creds{UID: 1000, GID: 1000}
	bob := Creds{UID: 1001, GID: 1001}
	groupie := Creds{UID: 1003, GID: 1003, Groups: []uint32{1000}}

	tests := []struct {
		name             string
		c                Creds
		path             string
		visible, content bool
	}{
		{"root sees all", Root, "/home/alice/pub/secret", true, true},
		{"root sees unknown", Root, "/nowhere/x", true, true},
		{"slash always visible", bob, "/", true, true},
		{"owner", alice, "/home/alice/pub/secret", true, true},
		{"bob blocked by 0750 home", bob, "/home/alice/pub/a.txt", false, false},
		{"bob sees home dir itself", bob, "/home/alice", true, false},
		{"group member sees pub", groupie, "/home/alice/pub/a.txt", true, true},
		{"group member no content of 0600", groupie, "/home/alice/pub/secret", true, false},
		{"x-only dir hides names", groupie, "/home/alice/noread/f", false, false},
		{"acl named user can list", bob, "/srv/acl/f", true, true},
		{"acl other cannot list", Creds{UID: 1009, GID: 1009}, "/srv/acl/f", false, false},
		{"unknown ancestor denies", alice, "/home/alice/missing/f", false, false},
		{"symlink ancestor denies", alice, "/home/alice/link/f", false, false},
		{"relative path denied", alice, "home/alice", false, false},
		{"unclean path normalized", groupie, "/home/alice/./pub//a.txt", true, true},
		{"unknown object: visible but no content", groupie, "/home/alice/pub/gone", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := NewChecker(tt.c, newFS().lookup)
			if got := k.Visible(tt.path); got != tt.visible {
				t.Errorf("Visible = %v, want %v", got, tt.visible)
			}
			if got := k.Content(tt.path); got != tt.content {
				t.Errorf("Content = %v, want %v", got, tt.content)
			}
		})
	}
}

func TestCheckerContentExtraStates(t *testing.T) {
	groupie := Creds{UID: 1003, GID: 1003, Groups: []uint32{1000}}
	k := NewChecker(groupie, newFS().lookup)
	// Latest state is readable, but the version shown was 0600: denied.
	if k.Content("/home/alice/pub/a.txt", Perm{Mode: fileMode | 0o600, UID: 1000, GID: 1000}) {
		t.Fatal("old restrictive version must not be readable")
	}
	// Latest state 0600 but old version readable: denied (stricter of both).
	if k.Content("/home/alice/pub/secret", Perm{Mode: fileMode | 0o644, UID: 1000, GID: 1000}) {
		t.Fatal("latest restrictive state must deny")
	}
	if !k.Content("/home/alice/pub/a.txt", Perm{Mode: fileMode | 0o640, UID: 1000, GID: 1000}) {
		t.Fatal("both readable must allow")
	}
}

func TestCheckerCachesDirectories(t *testing.T) {
	fs := newFS()
	k := NewChecker(Creds{UID: 1003, GID: 1003, Groups: []uint32{1000}}, fs.lookup)
	for range 3 {
		for _, p := range []string{"/home/alice/deep/a/b/c/f1", "/home/alice/deep/a/b/c/f2"} {
			if !k.Content(p) {
				t.Fatalf("content(%s) denied", p)
			}
		}
	}
	for _, d := range []string{"/", "/home", "/home/alice", "/home/alice/deep", "/home/alice/deep/a", "/home/alice/deep/a/b", "/home/alice/deep/a/b/c"} {
		if fs.calls[d] != 1 {
			t.Errorf("lookup(%s) called %d times, want 1", d, fs.calls[d])
		}
	}
	// Files are looked up for every Content call (no caching of objects).
	if fs.calls["/home/alice/deep/a/b/c/f1"] != 3 {
		t.Errorf("file lookups = %d, want 3", fs.calls["/home/alice/deep/a/b/c/f1"])
	}
}

func TestCheckerReentrantLookup(t *testing.T) {
	fs := newFS()
	var k *Checker
	lookup := func(p string) (*Perm, error) {
		if p == "/home" {
			// e.g. a symlinked ancestor whose target's parents are checked.
			if !k.Searchable("/home/alice/pub") {
				return nil, errors.New("target not searchable")
			}
		}
		return fs.lookup(p)
	}
	k = NewChecker(Creds{UID: 1000, GID: 1000}, lookup)
	// The nested Searchable re-enters while /home is being resolved; the
	// recursion guard must deny instead of looping forever.
	if k.Visible("/home/alice/pub/a.txt") {
		t.Fatal("cyclic lookup must deny")
	}
}

func FuzzAllowedRootAndMonotonic(f *testing.F) {
	f.Add(uint32(0o644), uint32(1000), uint32(1000), uint32(1001), uint32(1001), uint32(4))
	f.Fuzz(func(t *testing.T, mode, puid, pgid, cuid, cgid, want uint32) {
		p := Perm{Mode: fileMode | mode&0o7777, UID: puid, GID: pgid}
		if !Allowed(Root, p, want) {
			t.Fatal("root denied")
		}
		c := Creds{UID: cuid, GID: cgid}
		if c.IsRoot() {
			return
		}
		// Asking for more bits can never be allowed when fewer are denied.
		w := want & 7
		for bit := uint32(1); bit <= 4; bit <<= 1 {
			if w&bit != 0 && !Allowed(c, p, bit) && Allowed(c, p, w) {
				t.Fatalf("superset allowed while subset denied: mode %o want %o bit %o", p.Mode, w, bit)
			}
		}
	})
}

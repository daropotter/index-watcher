package fsmeta

import (
	"encoding/binary"
	"errors"
	"reflect"
	"testing"

	"github.com/daropotter/index-watcher/internal/model"
)

// buildACL encodes entries in the posix_acl_xattr v2 format.
func buildACL(version uint32, ents ...[3]uint32) []byte {
	b := make([]byte, 4+8*len(ents))
	binary.LittleEndian.PutUint32(b, version)
	for i, e := range ents {
		o := 4 + 8*i
		binary.LittleEndian.PutUint16(b[o:], uint16(e[0]))
		binary.LittleEndian.PutUint16(b[o+2:], uint16(e[1]))
		binary.LittleEndian.PutUint32(b[o+4:], e[2])
	}
	return b
}

func TestParseACL(t *testing.T) {
	const undef = 0xffffffff
	b := buildACL(2,
		[3]uint32{aclUserObj, 6, undef},
		[3]uint32{aclUser, 4, 1000},
		[3]uint32{aclGroupObj, 4, undef},
		[3]uint32{aclGroup, 5, 2000},
		[3]uint32{aclMask, 7, undef},
		[3]uint32{aclOther, 0xff, undef}, // perm masked to rwx
	)
	got, err := ParseACL(b)
	if err != nil {
		t.Fatal(err)
	}
	want := &model.ACL{Entries: []model.ACLEntry{
		{Tag: "user_obj", Perm: 6},
		{Tag: "user", ID: 1000, Perm: 4},
		{Tag: "group_obj", Perm: 4},
		{Tag: "group", ID: 2000, Perm: 5},
		{Tag: "mask", Perm: 7},
		{Tag: "other", Perm: 7},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestParseACLErrors(t *testing.T) {
	cases := map[string][]byte{
		"empty":       nil,
		"short":       {2, 0, 0},
		"bad version": buildACL(1, [3]uint32{aclUserObj, 6, 0}),
		"truncated":   buildACL(2, [3]uint32{aclUserObj, 6, 0})[:9],
		"unknown tag": buildACL(2, [3]uint32{0x40, 6, 0}),
	}
	for name, b := range cases {
		if _, err := ParseACL(b); !errors.Is(err, ErrBadACL) {
			t.Errorf("%s: err = %v, want ErrBadACL", name, err)
		}
	}
	// Header only is a valid (empty) ACL.
	acl, err := ParseACL(buildACL(2))
	if err != nil || len(acl.Entries) != 0 {
		t.Fatalf("header only: %v %v", acl, err)
	}
}

func TestFlagLetters(t *testing.T) {
	cases := []struct {
		flags uint32
		want  string
	}{
		{0, ""},
		{FlagImmutable | FlagAppend, "ia"},
		{FlagAppend | FlagImmutable | FlagExtents, "iae"},
		{FlagNoAtime | FlagSecureRm | FlagNoCompress, "sAm"},
		{FlagCasefold | FlagVerity | FlagDAX | FlagNoCOW, "CxFV"},
		{0x100 | 0x200, ""}, // bits without a letter
	}
	for _, c := range cases {
		if got := FlagLetters(c.flags); got != c.want {
			t.Errorf("FlagLetters(%#x) = %q, want %q", c.flags, got, c.want)
		}
	}
}

func TestKindFromMode(t *testing.T) {
	cases := map[uint32]string{
		0o100644: model.KindFile, 0o040755: model.KindDir, 0o120777: model.KindSymlink,
		0o010644: model.KindFIFO, 0o140755: model.KindSocket, 0o020666: model.KindCharDev,
		0o060660: model.KindBlockDev, 0o000644: "",
	}
	for mode, want := range cases {
		if got := KindFromMode(mode); got != want {
			t.Errorf("KindFromMode(%o) = %q, want %q", mode, got, want)
		}
	}
}

func TestSplitPath(t *testing.T) {
	cases := []struct{ in, parent, name string }{
		{"/", "", "/"},
		{"/a", "/", "a"},
		{"/a/b", "/a", "b"},
		{"/a/b c/d\ne", "/a/b c", "d\ne"},
	}
	for _, c := range cases {
		p, n := splitPath(c.in)
		if p != c.parent || n != c.name {
			t.Errorf("splitPath(%q) = %q,%q want %q,%q", c.in, p, n, c.parent, c.name)
		}
	}
}

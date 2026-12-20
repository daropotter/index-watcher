package engine

import (
	"encoding/binary"
	"testing"

	"github.com/daropotter/index-watcher/internal/access"
)

// aclBytes encodes system.posix_acl_access entries (tag, perm, id).
func aclBytes(version uint32, entries ...[3]uint32) []byte {
	b := binary.LittleEndian.AppendUint32(nil, version)
	for _, e := range entries {
		b = binary.LittleEndian.AppendUint16(b, uint16(e[0]))
		b = binary.LittleEndian.AppendUint16(b, uint16(e[1]))
		b = binary.LittleEndian.AppendUint32(b, e[2])
	}
	return b
}

func TestParseACLXattr(t *testing.T) {
	const undef = 0xffffffff
	b := aclBytes(2, [3]uint32{0x01, 6, undef}, [3]uint32{0x02, 4, 1002}, [3]uint32{0x04, 0, undef},
		[3]uint32{0x08, 7, 50}, [3]uint32{0x10, 4, undef}, [3]uint32{0x20, 0, undef})
	acl, err := parseACLXattr(b)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		tag  string
		id   uint32
		perm uint32
	}{
		{access.TagUserObj, 0, 6}, {access.TagUser, 1002, 4}, {access.TagGroupObj, 0, 0},
		{access.TagGroup, 50, 7}, {access.TagMask, 0, 4}, {access.TagOther, 0, 0},
	}
	if len(acl.Entries) != len(want) {
		t.Fatalf("entries %+v", acl.Entries)
	}
	for i, w := range want {
		if e := acl.Entries[i]; e.Tag != w.tag || e.ID != w.id || e.Perm != w.perm {
			t.Errorf("entry %d = %+v, want %+v", i, e, w)
		}
	}
	// Named user 1002 reads through the mask; others do not.
	p := access.Perm{Mode: sIFREG | 0o640, UID: 1000, GID: 1000, ACL: acl}
	if !access.Allowed(carol, p, access.R) || access.Allowed(carol, p, access.W) {
		t.Error("parsed ACL evaluated incorrectly")
	}

	for name, bad := range map[string][]byte{
		"short":       {2, 0},
		"ragged":      append(aclBytes(2, [3]uint32{0x01, 6, undef}), 0),
		"version":     aclBytes(1, [3]uint32{0x01, 6, undef}),
		"unknown tag": aclBytes(2, [3]uint32{0x40, 6, undef}),
	} {
		if _, err := parseACLXattr(bad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

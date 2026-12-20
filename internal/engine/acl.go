package engine

import (
	"encoding/binary"
	"fmt"

	"github.com/daropotter/index-watcher/internal/access"
	"github.com/daropotter/index-watcher/internal/model"
)

const aclXattr = "system.posix_acl_access"

// parseACLXattr decodes the binary system.posix_acl_access format (version 2:
// a little-endian u32 header followed by {u16 tag, u16 perm, u32 id} entries).
// It is a small local copy of the fsmeta parser so that the engine only
// needs it for live lookups above the trees.
func parseACLXattr(b []byte) (*model.ACL, error) {
	const (
		version   = 2
		entrySize = 8
	)
	if len(b) < 4 || (len(b)-4)%entrySize != 0 {
		return nil, fmt.Errorf("posix acl: invalid length %d", len(b))
	}
	if v := binary.LittleEndian.Uint32(b); v != version {
		return nil, fmt.Errorf("posix acl: unsupported version %d", v)
	}
	acl := &model.ACL{}
	for off := 4; off < len(b); off += entrySize {
		tag := binary.LittleEndian.Uint16(b[off:])
		perm := uint32(binary.LittleEndian.Uint16(b[off+2:])) & 7
		id := binary.LittleEndian.Uint32(b[off+4:])
		e := model.ACLEntry{Perm: perm}
		switch tag {
		case 0x01:
			e.Tag = access.TagUserObj
		case 0x02:
			e.Tag, e.ID = access.TagUser, id
		case 0x04:
			e.Tag = access.TagGroupObj
		case 0x08:
			e.Tag, e.ID = access.TagGroup, id
		case 0x10:
			e.Tag = access.TagMask
		case 0x20:
			e.Tag = access.TagOther
		default:
			return nil, fmt.Errorf("posix acl: unknown tag %#x", tag)
		}
		acl.Entries = append(acl.Entries, e)
	}
	return acl, nil
}

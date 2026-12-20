package indexer

import (
	"bytes"

	"github.com/daropotter/index-watcher/internal/model"
)

// sameIdentity reports whether a and b describe the same file (dev, inode,
// kind).
func sameIdentity(a, b *model.FileMeta) bool {
	return a.Dev == b.Dev && a.Inode == b.Inode && a.Kind == b.Kind
}

// quickEqual is the cheap rescan comparison (DESIGN §7.5): nothing that a
// change of the file would alter differs. Changes of xattrs, flags, ACLs and
// link counts also change the ctime.
func quickEqual(prev, cur *model.FileMeta) bool {
	return prev.Size == cur.Size && prev.MtimeNs == cur.MtimeNs && prev.CtimeNs == cur.CtimeNs &&
		prev.Mode == cur.Mode && prev.UID == cur.UID && prev.GID == cur.GID &&
		prev.Dev == cur.Dev && prev.Inode == cur.Inode && prev.Kind == cur.Kind
}

// hashesEqual reports whether both hashes are known, of the same algorithm,
// and equal; known reports whether the comparison was possible.
func hashesEqual(a, b *model.FileMeta) (equal, known bool) {
	if a.Hash == "" || b.Hash == "" || a.HashAlgo != b.HashAlgo {
		return false, false
	}
	return a.Hash == b.Hash, true
}

// diffMask compares the version tuple of two states of one entry and
// returns the model.Change* bits. A zero mask means "no new version". The
// access time and the ctime alone never count.
func diffMask(prev, cur *model.FileMeta) uint32 {
	var mask uint32
	if prev.Kind != cur.Kind {
		mask |= model.ChangeKind
	}
	heq, hknown := hashesEqual(prev, cur)
	mtimeChanged := prev.MtimeNs != cur.MtimeNs
	switch {
	case prev.Size != cur.Size, prev.Dev != cur.Dev, prev.Inode != cur.Inode:
		mask |= model.ChangeContent
	case hknown && !heq:
		mask |= model.ChangeContent
	case mtimeChanged:
		// A new mtime with the same size is a content change unless the
		// content is known to be unchanged (touch) or the entry has no
		// content in this sense (directories, special files).
		if cur.Kind == model.KindFile && !(hknown && heq) {
			mask |= model.ChangeContent
		} else {
			mask |= model.ChangeTimes
		}
	}
	if prev.Mode&0o7777 != cur.Mode&0o7777 {
		mask |= model.ChangeMode
	}
	if prev.UID != cur.UID || prev.GID != cur.GID {
		mask |= model.ChangeOwner
	}
	if prev.Nlink != cur.Nlink {
		mask |= model.ChangeNlink
	}
	if prev.SymlinkTarget != cur.SymlinkTarget {
		mask |= model.ChangeLink
	}
	if prev.Flags != cur.Flags {
		mask |= model.ChangeFlags
	}
	if !xattrsEqual(prev.Xattrs, cur.Xattrs) || !aclEqual(prev.ACL, cur.ACL) {
		mask |= model.ChangeXattr
	}
	if prev.Name != cur.Name {
		mask |= model.ChangeName
	}
	if prev.ParentPath != cur.ParentPath {
		mask |= model.ChangePath
	}
	if !btimeEqual(prev.BtimeNs, cur.BtimeNs) {
		mask |= model.ChangeTimes
	}
	// The ctime changes with every metadata change, so alone it says
	// nothing that the version tuple records: setting only the atime
	// (touch -a, backup tools restoring atimes) bumps the ctime, and atime
	// changes never make a version (DESIGN §8). Callers keep ctime and atime
	// of the current version up to date in place.
	return mask
}

func btimeEqual(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func xattrsEqual(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || !bytes.Equal(va, vb) {
			return false
		}
	}
	return true
}

func aclEqual(a, b *model.ACL) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if len(a.Entries) != len(b.Entries) {
		return false
	}
	for i := range a.Entries {
		if a.Entries[i] != b.Entries[i] {
			return false
		}
	}
	return true
}

func thumbEqual(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// derivedEvent is the event type of a change found without a live event
// (rescans) or for an existing entry reported as created.
func derivedEvent(mask uint32) string {
	switch {
	case mask&model.ChangeCreated != 0:
		return model.EventCreate
	case mask&(model.ChangeContent|model.ChangeKind) != 0:
		return model.EventModify
	default:
		return model.EventAttrib
	}
}

// liveEvent is the event type recorded for a live path job on an existing
// entry.
func liveEvent(typ model.JobType, mask uint32) string {
	switch typ {
	case model.JobModify, model.JobCloseWrite:
		return model.EventModify
	case model.JobAttrib:
		return model.EventAttrib
	}
	return derivedEvent(mask)
}

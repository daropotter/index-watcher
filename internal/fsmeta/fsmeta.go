// Package fsmeta collects file metadata (statx, xattrs, flags, ACL) without
// following symlinks and without ever blocking on FIFOs or device nodes.
//
// The Linux implementation uses statx(2) with AT_SYMLINK_NOFOLLOW,
// llistxattr(2)/lgetxattr(2), readlink(2) and the FS_IOC_GETFLAGS ioctl
// (regular files and directories only). Other platforms get a reduced
// portable implementation (see fsmeta_other.go).
package fsmeta

import (
	"encoding/binary"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/daropotter/index-watcher/internal/model"
)

// XattrACLAccess is the extended attribute holding the access ACL.
const XattrACLAccess = "system.posix_acl_access"

// File type bits of st_mode (identical on Linux and the BSDs).
const (
	modeTypeMask = 0o170000
	modeFIFO     = 0o010000
	modeCharDev  = 0o020000
	modeDir      = 0o040000
	modeBlockDev = 0o060000
	modeRegular  = 0o100000
	modeSymlink  = 0o120000
	modeSocket   = 0o140000
)

// KindFromMode maps the type bits of a raw st_mode to a model.Kind* value.
// Unknown types map to "".
func KindFromMode(mode uint32) string {
	switch mode & modeTypeMask {
	case modeRegular:
		return model.KindFile
	case modeDir:
		return model.KindDir
	case modeSymlink:
		return model.KindSymlink
	case modeFIFO:
		return model.KindFIFO
	case modeSocket:
		return model.KindSocket
	case modeCharDev:
		return model.KindCharDev
	case modeBlockDev:
		return model.KindBlockDev
	}
	return ""
}

// splitPath returns the parent directory and the base name of a cleaned
// absolute or relative path. The parent of "/" is "" and its name is "/".
func splitPath(p string) (parent, name string) {
	if p == "/" {
		return "", "/"
	}
	p = strings.TrimSuffix(p, "/")
	dir, base := path.Split(p)
	if dir != "/" {
		dir = strings.TrimSuffix(dir, "/")
	}
	return dir, base
}

// POSIX ACL xattr format (see linux/posix_acl_xattr.h).
const (
	aclXattrVersion = 2
	aclUserObj      = 0x01
	aclUser         = 0x02
	aclGroupObj     = 0x04
	aclGroup        = 0x08
	aclMask         = 0x10
	aclOther        = 0x20
	aclHeaderSize   = 4
	aclEntrySize    = 8
)

// ErrBadACL is returned by ParseACL for malformed input.
var ErrBadACL = errors.New("fsmeta: malformed posix acl xattr")

// ParseACL parses the binary system.posix_acl_access xattr (version 2,
// little endian: u32 version, then entries of {u16 tag, u16 perm, u32 id}).
func ParseACL(b []byte) (*model.ACL, error) {
	if len(b) < aclHeaderSize || (len(b)-aclHeaderSize)%aclEntrySize != 0 {
		return nil, fmt.Errorf("%w: length %d", ErrBadACL, len(b))
	}
	if v := binary.LittleEndian.Uint32(b); v != aclXattrVersion {
		return nil, fmt.Errorf("%w: version %d", ErrBadACL, v)
	}
	n := (len(b) - aclHeaderSize) / aclEntrySize
	acl := &model.ACL{Entries: make([]model.ACLEntry, 0, n)}
	for i := 0; i < n; i++ {
		e := b[aclHeaderSize+i*aclEntrySize:]
		tag := binary.LittleEndian.Uint16(e[0:])
		perm := uint32(binary.LittleEndian.Uint16(e[2:])) & 7
		id := binary.LittleEndian.Uint32(e[4:])
		var ent model.ACLEntry
		switch tag {
		case aclUserObj:
			ent = model.ACLEntry{Tag: "user_obj", Perm: perm}
		case aclUser:
			ent = model.ACLEntry{Tag: "user", ID: id, Perm: perm}
		case aclGroupObj:
			ent = model.ACLEntry{Tag: "group_obj", Perm: perm}
		case aclGroup:
			ent = model.ACLEntry{Tag: "group", ID: id, Perm: perm}
		case aclMask:
			ent = model.ACLEntry{Tag: "mask", Perm: perm}
		case aclOther:
			ent = model.ACLEntry{Tag: "other", Perm: perm}
		default:
			return nil, fmt.Errorf("%w: unknown tag 0x%x", ErrBadACL, tag)
		}
		acl.Entries = append(acl.Entries, ent)
	}
	return acl, nil
}

// Inode flag bits as returned by FS_IOC_GETFLAGS (linux/fs.h).
const (
	FlagSecureRm    = 0x00000001 // s
	FlagUndelete    = 0x00000002 // u
	FlagCompress    = 0x00000004 // c
	FlagSync        = 0x00000008 // S
	FlagImmutable   = 0x00000010 // i
	FlagAppend      = 0x00000020 // a
	FlagNoDump      = 0x00000040 // d
	FlagNoAtime     = 0x00000080 // A
	FlagNoCompress  = 0x00000400 // m
	FlagEncrypt     = 0x00000800 // E
	FlagIndex       = 0x00001000 // I
	FlagJournalData = 0x00004000 // j
	FlagNoTail      = 0x00008000 // t
	FlagDirSync     = 0x00010000 // D
	FlagTopDir      = 0x00020000 // T
	FlagExtents     = 0x00080000 // e
	FlagVerity      = 0x00100000 // V
	FlagNoCOW       = 0x00800000 // C
	FlagDAX         = 0x02000000 // x
	FlagInlineData  = 0x10000000 // N
	FlagProjInherit = 0x20000000 // P
	FlagCasefold    = 0x40000000 // F
)

// flagOrder is the letter order used by lsattr(1) (e2fsprogs lib/e2p/pf.c).
var flagOrder = []struct {
	bit    uint32
	letter byte
}{
	{FlagSecureRm, 's'}, {FlagUndelete, 'u'}, {FlagSync, 'S'}, {FlagDirSync, 'D'},
	{FlagImmutable, 'i'}, {FlagAppend, 'a'}, {FlagNoDump, 'd'}, {FlagNoAtime, 'A'},
	{FlagCompress, 'c'}, {FlagEncrypt, 'E'}, {FlagJournalData, 'j'}, {FlagIndex, 'I'},
	{FlagNoTail, 't'}, {FlagTopDir, 'T'}, {FlagExtents, 'e'}, {FlagNoCOW, 'C'},
	{FlagDAX, 'x'}, {FlagCasefold, 'F'}, {FlagInlineData, 'N'}, {FlagProjInherit, 'P'},
	{FlagVerity, 'V'}, {FlagNoCompress, 'm'},
}

// FlagLetters renders FS_IOC_GETFLAGS bits like lsattr, listing only the
// set flags in lsattr order (e.g. "ia" for immutable+append). Bits without
// a letter are ignored.
func FlagLetters(flags uint32) string {
	var b strings.Builder
	for _, f := range flagOrder {
		if flags&f.bit != 0 {
			b.WriteByte(f.letter)
		}
	}
	return b.String()
}

// relBeneath returns path relative to root ("." for root itself); ok is
// false when path is not root or below it.
func relBeneath(root, path string) (string, bool) {
	switch {
	case path == root:
		return ".", true
	case root == "/" && strings.HasPrefix(path, "/") && len(path) > 1:
		return path[1:], true
	case strings.HasPrefix(path, root+"/"):
		return path[len(root)+1:], true
	}
	return "", false
}

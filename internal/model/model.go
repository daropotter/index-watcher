// Package model holds the types shared between the watcher, the indexer, the
// store and the query engine. It must not import any other internal package.
package model

import "time"

// JobType is the kind of a job written by the watcher and consumed by the indexer.
type JobType string

const (
	JobCreate      JobType = "create"
	JobModify      JobType = "modify"
	JobCloseWrite  JobType = "close_write"
	JobAttrib      JobType = "attrib"
	JobDelete      JobType = "delete"
	JobMove        JobType = "move"
	JobRescan      JobType = "rescan"
	JobTreeOffline JobType = "tree_offline"
	JobTreeOnline  JobType = "tree_online"
)

// ReasonDestinationUnknown is the Reason of a move job whose new path is
// empty because the watcher never saw where the file went: a "moved from"
// whose "moved to" did not arrive in time. That is how inotify reports a
// move out of the observed trees, but also a move into a directory not
// watched yet, whose rescan may find the file (DESIGN §7.2 step 3).
const ReasonDestinationUnknown = "destination not seen"

// JobVersion is the current job file format version.
const JobVersion = 1

// Job is the on-disk job file (see docs/DESIGN.md §5.2).
type Job struct {
	V        int            `json:"v"`
	ID       string         `json:"id"` // 20-digit zero-padded snowflake
	Time     time.Time      `json:"time"`
	Type     JobType        `json:"type"`
	Tree     string         `json:"tree,omitempty"`
	Path     string         `json:"path,omitempty"`
	OldPath  string         `json:"old_path,omitempty"`
	IsDir    *bool          `json:"is_dir,omitempty"`
	Source   string         `json:"source,omitempty"` // fanotify | inotify | scan | mount | cli | startup
	Reason   string         `json:"reason,omitempty"`
	Identity *MountIdentity `json:"identity,omitempty"` // tree_online: mount the tree lives on
}

// EventType is the user-visible event type stored in the events table.
// It is the job type, except that close_write is stored as "modify" with
// detail "close_write", and rescans store the derived type.
type EventType = string

const (
	EventCreate      = "create"
	EventModify      = "modify"
	EventAttrib      = "attrib"
	EventDelete      = "delete"
	EventMove        = "move"
	EventTreeOffline = "tree_offline"
	EventTreeOnline  = "tree_online"
)

// UserEventTypes are the values accepted in config "events" and --event.
var UserEventTypes = []string{EventCreate, EventModify, EventAttrib, EventDelete, EventMove}

// Kinds of entries.
const (
	KindFile     = "file"
	KindDir      = "dir"
	KindSymlink  = "symlink"
	KindFIFO     = "fifo"
	KindSocket   = "socket"
	KindCharDev  = "chardev"
	KindBlockDev = "blockdev"
)

// MountIdentity is what a tree remembers about the mount it lives on.
//
// Root and FSID were added later: an identity recorded without them (old
// trees.json files and database rows) leaves them empty, and an empty
// recorded field is not compared (see Matches) until it is filled in by
// Merge on the next successful check.
type MountIdentity struct {
	MountPoint string `json:"mount_point"`
	FSType     string `json:"fs_type"`
	Source     string `json:"source"`
	// Root is the directory of the filesystem mounted at MountPoint (the
	// mountinfo "root" field: "/" for a whole filesystem, the source
	// directory for a bind mount).
	Root string `json:"root,omitempty"`
	// FSID identifies the filesystem itself (statfs f_fsid, hex) for
	// filesystems on block devices; empty for filesystems with anonymous
	// device numbers (tmpfs, overlay, NFS, CIFS, FUSE, ...), whose f_fsid is
	// not stable across mounts.
	FSID string `json:"fsid,omitempty"`
}

// Matches reports whether found (the identity of the mount found now) is
// the mount recorded as id. MountPoint, FSType and Source must be equal;
// Root and FSID are compared only when id has them (they are missing in
// identities recorded by older versions).
func (id MountIdentity) Matches(found MountIdentity) bool {
	return id.MountPoint == found.MountPoint && id.FSType == found.FSType && id.Source == found.Source &&
		(id.Root == "" || id.Root == found.Root) && (id.FSID == "" || id.FSID == found.FSID)
}

// Merge returns id completed with the fields that id lacks and found has,
// and whether anything was added. It is meant for a found identity that
// Matches id.
func (id MountIdentity) Merge(found MountIdentity) (MountIdentity, bool) {
	out, changed := id, false
	if out.Root == "" && found.Root != "" {
		out.Root, changed = found.Root, true
	}
	if out.FSID == "" && found.FSID != "" {
		out.FSID, changed = found.FSID, true
	}
	return out, changed
}

// ACLEntry is one POSIX ACL entry.
type ACLEntry struct {
	Tag  string `json:"t"`            // user_obj | user | group_obj | group | mask | other
	ID   uint32 `json:"id,omitempty"` // for user/group
	Perm uint32 `json:"p"`            // rwx bits (4,2,1)
}

// ACL is a parsed system.posix_acl_access.
type ACL struct {
	Entries []ACLEntry `json:"e"`
}

// FileMeta is everything collected about a filesystem entry at one moment.
type FileMeta struct {
	Path          string
	Name          string
	ParentPath    string
	Kind          string
	Size          int64
	Mode          uint32 // full st_mode (type bits + permission bits)
	UID, GID      uint32
	Nlink         uint64
	Dev           uint64
	Inode         uint64
	MtimeNs       int64
	CtimeNs       int64
	AtimeNs       int64
	BtimeNs       *int64 // nil when the filesystem does not report birth time
	SymlinkTarget string
	Flags         uint32            // FS_IOC_GETFLAGS
	Xattrs        map[string][]byte // all readable xattrs
	ACL           *ACL              // parsed system.posix_acl_access
	HashAlgo      string            // filled by the indexer
	Hash          string            // lowercase hex; "" = none/unknown
	ThumbID       *int64            // filled by the indexer
}

// Change mask bits stored in versions.change_mask.
const (
	ChangeCreated uint32 = 1 << iota
	ChangeContent
	ChangeMode
	ChangeOwner
	ChangeTimes
	ChangeXattr
	ChangeFlags
	ChangeName
	ChangePath
	ChangeLink
	ChangeNlink
	ChangeKind
)

// ChangeNames maps change bits to names, in bit order.
var ChangeNames = []struct {
	Bit  uint32
	Name string
}{
	{ChangeCreated, "created"}, {ChangeContent, "content"}, {ChangeMode, "mode"},
	{ChangeOwner, "owner"}, {ChangeTimes, "times"}, {ChangeXattr, "xattr"},
	{ChangeFlags, "flags"}, {ChangeName, "name"}, {ChangePath, "path"},
	{ChangeLink, "link"}, {ChangeNlink, "nlink"}, {ChangeKind, "kind"},
}

// TreeState is a row of the trees table.
type TreeState struct {
	ID             int64
	Path           string
	State          string // online | offline | unknown
	StateReason    string
	StateChangedNs int64
	Identity       *MountIdentity
	LastScanNs     int64
}

// Tree states.
const (
	TreeOnline  = "online"
	TreeOffline = "offline"
	TreeUnknown = "unknown"
)

// EntryState is a live (or last) entry together with its current version.
type EntryState struct {
	EntryID     int64
	TreeID      int64
	FirstSeenNs int64
	CreatedNs   *int64
	DeletedNs   *int64
	VersionID   int64
	VersionSeq  int64
	Meta        FileMeta // state of the current version
}

// EventRecord describes the event being applied; the store inserts it into
// the events table and links versions to it.
type EventRecord struct {
	JobID   string
	TimeNs  int64
	Type    string // EventType
	TreeID  int64
	Path    string
	OldPath string
	Source  string
	Detail  string
}

// Thumbnail is a generated preview image.
type Thumbnail struct {
	ID     int64
	SHA256 string // of Data, for dedup
	MIME   string
	Width  int
	Height int
	Data   []byte
}

# index-watcher — design

This document is the implementation contract. Package APIs listed here are
binding; if an implementation needs to deviate, update this file in the same
change.

## 1. Goals

* A Linux system daemon that continuously observes one or more directory trees
  and records every change (create, modify, attribute change, delete,
  rename/move) of every file and directory in them.
* One database per system (SQLite, WAL), owned by exactly one process (the
  indexer). Watched trees may be shared (SMB/NFS); nothing is ever written into
  them.
* Full history: every distinct state of a file is a separate *version*; every
  observed change is an *event*.
* A CLI for querying (filters, expression language, duplicates, history,
  hash lookup, time ranges, output formats) and for configuration.
* Queries are permission-aware: a non-root caller only sees entries it could
  see on the filesystem, and only sees content-derived data (hash, thumbnail)
  of files it could read.
* Never confuse "the tree was deleted" with "the mount is gone / the network
  is down".

Non-goals for v1: other OSes (code keeps Linux specifics behind build tags so a
port stays possible), crossing mount boundaries inside a tree (add nested
mounts as separate trees), content search.

## 2. Processes

One binary, `index-watcher`, with subcommands. Two long-running roles:

```
            kernel (fanotify / inotify / mountinfo)
                         │
                 ┌───────▼────────┐   jobs/<snowflake>.json   ┌────────────────┐
                 │    watcher     │ ─────────────────────────▶│    indexer     │──▶ index.db (SQLite)
                 │ (no DB access) │   atomic rename into dir  │ (sole DB owner)│◀── index-watcher.sock ◀── CLI
                 └────────────────┘                           └────────────────┘
```

* **watcher** (`index-watcher watch`): subscribes to kernel events for all
  configured trees, monitors mounts, and for every relevant event immediately
  writes one job file. It also emits `rescan` jobs (startup, interval scans of
  network filesystems, after queue overflow, after a tree comes back online).
  It never touches the database.
* **indexer** (`index-watcher index`): the only process that opens the
  database read-write. It watches the jobs directory (inotify on that one
  directory), processes jobs strictly in ascending snowflake order, writes the
  results and deletes each job file after its transaction commits. It also
  serves the query socket.
* `index-watcher daemon` runs both roles in one process (handy for tests and
  small setups). The packaged systemd setup uses two units so that indexer
  restarts never lose events (jobs stay on disk).
* Both roles watch the config file's directory with inotify and reload on
  change (and on SIGHUP). `config set` therefore only has to write the file.

Exactly-one-instance: each role takes an exclusive `flock` on
`<data_dir>/watcher.lock` / `<data_dir>/indexer.lock`. A second instance exits
with an error.

## 3. Filesystem layout (defaults)

| Path | Mode | Purpose |
|---|---|---|
| `/etc/index-watcher/config.toml` | 0600 root | configuration |
| `/var/lib/index-watcher/` | 0700 root | data dir |
| `/var/lib/index-watcher/index.db` (+ `-wal`, `-shm`) | 0600 | database |
| `/var/lib/index-watcher/jobs/` | 0700 | job queue |
| `/var/lib/index-watcher/jobs/.tmp/` | 0700 | job staging (same FS, for atomic rename) |
| `/run/index-watcher/index-watcher.sock` | 0666 | query/control socket |

The data dir is always excluded from observation (feedback loop guard), even
if a tree contains it.

## 4. Configuration (`internal/config`)

TOML. Durations use Go syntax plus `d`/`w` suffixes (`15m`, `2h`, `7d`).
Sizes accept `B`, `K`/`KiB`, `M`/`MiB`, `G`/`GiB`, `T`/`TiB` (powers of 1024)
and `KB`, `MB`, `GB`, `TB` (powers of 1000).

```toml
data_dir = "/var/lib/index-watcher"
socket   = "/run/index-watcher/index-watcher.sock"
node_id  = 0                         # snowflake node id, 0..1023

# events recorded (live events and changes found by rescans)
events = ["create", "modify", "attrib", "delete", "move"]

ignore = []                          # global glob patterns (see §4.1)

[hash]
algorithm = "xxh3-128"               # none | xxh3-64 | xxh3-128 | blake3 | sha256
max_size  = "0"                      # skip hashing bigger files; "0" = unlimited

[thumbnails]
enabled         = false
size            = 256                # longest edge, px
format          = "jpeg"             # jpeg | png
quality         = 80                 # jpeg quality
max_source_size = "100MiB"           # do not decode bigger sources

[scan]
on_startup       = true              # rescan every tree when the watcher starts
network_interval = "15m"             # interval rescan for network filesystems
local_interval   = "0"               # "0" = events only

[[tree]]
path          = "/home/user/Downloads"
backend       = "auto"               # auto | fanotify | inotify | scan
scan_interval = ""                   # "" = inherit from [scan] by fs type
ignore        = []                   # extra patterns for this tree
```

Default config: no trees, everything else as above.

### 4.1 Ignore patterns (`internal/ignore`, implemented)

Gitignore-like globs matched against the path relative to the tree root
(`/`-separated): `*` matches within a segment, `**` across segments, `?` one
char, `[...]` classes. A pattern without `/` matches the base name at any
depth (`*.swp`). A pattern with a leading `/` is anchored to the tree root.
A pattern ending with `/` matches directories only. Ignored directories are
not descended into.

`Validate` (and therefore `Load`, `Set`, `AddTree`) compiles the global and
every tree's patterns with `ignore.New`, exactly as the daemons do: `config
set ignore` / `tree add --ignore` never save a pattern the daemons would
reject, and a hand-edited invalid pattern fails at load time with an error
naming the tree and the pattern (a reload keeps the running configuration).
It also rejects tree paths, `data_dir`, `socket` and ignore patterns that
are not valid UTF-8: TOML cannot hold them, so saving one would leave a file
that no longer loads.

### 4.2 API

```go
package config
type Config struct { DataDir, Socket string; NodeID int; Events []string; Ignore []string;
    Hash HashConfig; Thumbnails ThumbConfig; Scan ScanConfig; Trees []Tree }
type HashConfig  struct { Algorithm string; MaxSize Size }
type ThumbConfig struct { Enabled bool; Size int; Format string; Quality int; MaxSourceSize Size }
type ScanConfig  struct { OnStartup bool; NetworkInterval, LocalInterval Duration }
type Tree struct { Path, Backend string; ScanInterval *Duration; Ignore []string }
type Size int64          // TOML string or integer
type Duration time.Duration // TOML string

const DefaultPath = "/etc/index-watcher/config.toml"
func Default() *Config
func Load(path string) (*Config, error)         // missing file => Default()
func (c *Config) Validate() error               // absolute+clean tree paths, no nesting/duplicates, known values, ignore patterns compile, strings valid UTF-8 (TOML)
func (c *Config) Save(path string) error        // atomic write (tmp + rename), mode 0600
func (c *Config) Get(key string) (string, error)        // dotted keys: "hash.algorithm"
func (c *Config) Set(key, value string) error   // lists: SplitList
func SplitList(value string) []string           // comma-separated; commas inside [...] or escaped (\,) do not split
func (c *Config) AddTree(t Tree) error
func (c *Config) RemoveTree(path string) error
func (c *Config) JobsDir() string; func (c *Config) DBPath() string
func (c *Config) EventEnabled(t string) bool
func Watch(ctx context.Context, path string, onChange func()) error // inotify on the dir; debounced
```

Trees must not be nested in each other (validation error).

## 5. Jobs (`internal/model`, `internal/jobs`, `internal/snowflake`)

### 5.1 Snowflake

64-bit: 1 sign bit (0) | 41 bits milliseconds since 2026-01-01T00:00:00Z |
10 bits node id | 12 bits sequence. Monotonic within a process even if the
wall clock goes backwards (keep last timestamp; wait/borrow). File name is the
id in decimal, zero-padded to 20 digits, plus `.json`, so lexical order equals
numeric order.

### 5.2 Job file

```json
{
  "v": 1,
  "id": "00000123456789012345",
  "time": "2026-12-03T10:15:30.123456789Z",
  "type": "move",
  "tree": "/home/user/Downloads",
  "path": "/home/user/Downloads/new.txt",
  "old_path": "/home/user/Downloads/old.txt",
  "is_dir": false,
  "source": "fanotify",
  "reason": ""
}
```

Types (`model.JobType`):

| type | meaning | fields |
|---|---|---|
| `create` | entry created | path |
| `modify` | content written (no close yet) | path |
| `close_write` | file closed after writing | path |
| `attrib` | metadata changed (mode, owner, times, xattrs, links) | path |
| `delete` | entry removed | path |
| `move` | rename/move | path (new), old_path; one side may be outside all trees |
| `rescan` | reconcile a subtree against the filesystem | path (tree root or subdir), reason |
| `tree_offline` | tree became unavailable | path = tree root, reason |
| `tree_online` | tree became available again | path = tree root |

`is_dir` is a hint (may be absent). `time` is when the watcher saw the event.

Paths are byte strings on Linux and need not be valid UTF-8 (Latin-1 names
from old systems, SMB/NFS shares, archives), which a JSON string cannot carry
(`encoding/json` would replace the invalid bytes with U+FFFD). A `tree`,
`path` or `old_path` that is not valid UTF-8 is therefore written as base64
of its raw bytes in `tree_b64` / `path_b64` / `old_path_b64` instead of the
plain field; the same applies to `mount_point` / `source` of `identity`
(`mount_point_b64`, `source_b64`). Valid UTF-8 always uses the plain field,
so ordinary job files are unchanged and files without `_b64` fields read as
before. `model.Job` and `model.MountIdentity` implement this in their JSON
methods; an invalid `_b64` value makes the file corrupt.
Writes are atomic: create `jobs/.tmp/<name>`, write, rename into `jobs/`.
Job files are deliberately not fsynced: during event storms (`rm -rf`, `tar x`)
an fsync per job would throttle the watcher, and jobs lost in a crash or power
failure are reconciled by the startup rescan. The indexer ignores dotfiles.

Snowflake nodes: the watcher uses `node_id`, jobs written by the indexer
process (`rescan` requests, self-heal rescans) use `jobs.IndexerNode(node_id)`
= `(node_id+512)%1024`, jobs written by the CLI in `--direct` mode use
`jobs.CLINode(node_id)` = `(node_id+256)%1024`, so ids never collide.

### 5.3 API

```go
package snowflake
type Generator struct{ ... }
func New(node int) (*Generator, error)
func (g *Generator) Next() int64
func Format(id int64) string          // 20-digit zero-padded
func Parse(s string) (int64, error)
func Time(id int64) time.Time

package jobs
type Writer struct{ ... }
func NewWriter(dir string, gen *snowflake.Generator) (*Writer, error) // creates dir and .tmp
func (w *Writer) Write(j *model.Job) error   // assigns j.ID if empty, j.Time if zero
type Queue struct{ ... }                      // reader side, used by the indexer
func OpenQueue(dir string) (*Queue, error)
// Next blocks until a job is available or ctx is done; returns jobs in ascending id order.
// Implementation: initial readdir + inotify (IN_MOVED_TO|IN_CLOSE_WRITE) on dir; on IN_Q_OVERFLOW re-readdir,
// retried with backoff (50 ms … 5 s) until it succeeds
// (elsewhere: periodic readdir, development only).
// Jobs of one Writer are never returned out of id order (see below).
// If the next job file cannot be read (EMFILE, ENFILE, ENOMEM, EIO, …), Next
// keeps it pending and retries with exponential backoff (50 ms … 5 s); later
// jobs are never returned before it.
func (q *Queue) Next(ctx context.Context) (*model.Job, error)
// TryNext returns the next job without blocking (nil if none is known), or
// the read error of the next job file (it stays pending).
func (q *Queue) TryNext() (*model.Job, error)
// Peek pending ids (already known, not yet returned) — used for coalescing look-ahead.
func (q *Queue) PendingFor(path string) bool
// Pending delete and move jobs (look-ahead window, queue order) whose path
// or old_path is p or a directory above p: what may take a file away from p
// (missed-move check, §7.2). Best-effort like PendingFor.
func (q *Queue) PendingDepartures(p string) []*model.Job
func (q *Queue) Done(j *model.Job) error      // removes the file
func (q *Queue) Len() int
func (q *Queue) Close() error
```

Several writers share `jobs/`, so a job may appear with an id lower than one
already returned; it is returned next, never skipped. The jobs of one
`Writer`, however, are returned in id order: the writer publishes them in id
order, and a job is never returned while an older job of the same writer may
still be unseen. inotify reports renames in order, but a readdir is not a
snapshot: while files are renamed in, it can return a newer file and miss an
older one (ext4 and APFS list in hash order). Ids found by a readdir are
therefore provisional, and `Next` does not return a provisional job (nor
any later one) until it is confirmed: by its inotify event, or by a later
readdir that started after the one that found it had ended (a file present
during a whole readdir is always listed, so that readdir sees every older
job of the writer). The queue lists twice right away when a readdir found
new jobs; the periodic fallback lists again after 20 ms while jobs await
confirmation (after a failed listing it waits the regular 500 ms). A
provisional next job whose file is already gone when it is first read is
skipped at once; one that cannot be read is reported like any unreadable
next job. A job already parsed for look-ahead is not checked again.

Corrupt job files (undecodable JSON, unknown version or type, id not
matching the file name, a directory with a job file name) are moved to
`jobs/.bad/` and logged. A file that merely cannot be read right now is not
corrupt: read errors never quarantine a job (that would lose the change it
describes); vanished files are skipped.

## 6. Watcher (`internal/watch`)

### 6.1 Backends

```go
type Backend interface {
    Name() string
    // Add starts observing the tree rooted at root. Events for paths inside
    // root are delivered to the sink passed to the constructor.
    Add(root string) error
    Remove(root string) error
    Close() error
}
type RawEvent struct { Type model.JobType; Path, OldPath string; IsDir *bool; Overflow bool; Root string;
    Err error; Reason, Source string }  // Err: ErrWatchLimit, ErrRootChanged, … for the tree Root
```

* **fanotify** (default, Linux ≥ 5.17, needs CAP_SYS_ADMIN + CAP_DAC_READ_SEARCH):
  one group with `FAN_CLASS_NOTIF | FAN_UNLIMITED_QUEUE | FAN_REPORT_DFID_NAME`
  (no child FID: a file handle cannot be turned into a unique path; root
  self-events are recognised by the directory handle), one
  `FAN_MARK_FILESYSTEM` per distinct filesystem (fsid) that hosts a tree, mask
  `FAN_CREATE|FAN_DELETE|FAN_RENAME|FAN_MODIFY|FAN_CLOSE_WRITE|FAN_ATTRIB|FAN_DELETE_SELF|FAN_MOVE_SELF|FAN_ONDIR`
  (`FAN_MOVED_FROM|FAN_MOVED_TO` instead of `FAN_RENAME` on kernels without it —
  requesting both would report every rename twice). No descriptors stay open on
  watched filesystems, so they can still be unmounted. Events caused by the
  watcher's own pid are dropped. A move whose other side is outside the trees,
  ignored or in the data dir gets an empty `path`/`old_path`, so paths outside
  the configured trees never reach the index.
  Paths are resolved with `open_by_handle_at(mount_fd, dir_handle)` +
  `readlink /proc/self/fd/N` + name. Events whose path is outside every tree
  are dropped. `FAN_RENAME` yields both old and new names in one event.
  If `FAN_RENAME` is not supported, pair `FAN_MOVED_FROM`/`FAN_MOVED_TO`
  (same as inotify). `FAN_Q_OVERFLOW` → `rescan` of affected trees.
  Unresolvable handles (ESTALE: directory already gone) are dropped — the
  parent's `FAN_DELETE` covers them.
  Handles are resolved when events are read, not when they happen, so an
  event queued before the rename of one of its ancestor directories would
  resolve to the post-rename path and reach the indexer ahead of the move
  (`touch d/x; mv d e` → `create e/x; move d→e`). The reader therefore drains
  the whole backlog (up to 16384 events) before resolving any of it, and then
  walks the batch backwards, mapping the paths of every event through the
  inverse of each later directory rename of the batch (paths strictly below
  the new name go back below the old one; the new name itself, resolved by
  name, is left alone). This is exact for renames within a batch; for a
  rename not read yet (a larger backlog, or one racing with the last read)
  the indexer's reconciliation of directory move destinations (§7.4) keeps
  the index correct.
* **inotify** (fallback): recursive watch per directory; on a new directory
  add a watch and emit `rescan` for it (closes the race of files created
  before the watch exists). Rename pairing by cookie: `IN_MOVED_FROM` waits up
  to 50 ms for `IN_MOVED_TO`; unpaired from → `move` with empty new path
  and reason `destination not seen` (moved out of the trees, or into a
  directory not watched yet, whose rescan the indexer lets find it,
  §7.2); unpaired to → `move` with empty old path (= moved in).
  `IN_Q_OVERFLOW` → re-walk the watches and `rescan`. `ENOSPC` on the watch
  limit → `rescan` and switch the tree to scan-only mode (interval rescans,
  15m when the configured interval is 0) with a warning.
* **scan**: no kernel events; only interval rescans.

`auto` selects fanotify → inotify → scan, per tree, depending on what succeeds.
On network filesystems `auto` tries inotify first: the single fanotify reader
resolves handles on every marked filesystem, so one hung network mount would
stall events for all trees, while inotify watches are per tree.

### 6.2 Network filesystems

Kernel notifications only report changes made through this machine. For trees
on network filesystems (`cifs`, `smb3`, `nfs`, `nfs4`, `9p`, `ceph`,
`glusterfs`, `fuse.sshfs`, `fuse.rclone`, `afs`, `davfs`, `fuse.s3fs` …) the
watcher still uses an event backend for local changes, and additionally emits
a `rescan` job every `scan.network_interval` (overridable per tree).

### 6.3 Coalescing in the watcher

To avoid one job per `write()`: for each path, at most one `modify` job per
second until a `close_write` arrives; `close_write`, `create`, `delete`,
`move`, `attrib` are always emitted immediately. Event-type filtering from
config happens here (`modify` covers `close_write`), except for `move`: a
rename is always passed on, because the indexer needs it to keep the index
consistent and records a move of a disabled type as deletion + creation
(§7.4, §7.7).

On reload, ignore patterns and event filters apply to the event path at
once. Changes that may have hidden changes from the index make the affected
trees rescan (once they are online): a change of a tree's effective ignore
patterns (global or its own) — inotify trees are re-attached first, since
ignored directories get no watch — and enabling an event type, whose changes
were not recorded while it was disabled.

With separate watcher and indexer units the watcher's rescan may be
processed before the indexer has reloaded, i.e. with the old patterns or
event filter. The indexer's `Reload` therefore applies the same test (trees
configured before and after whose effective ignore patterns changed, or any
newly enabled event type) and writes its own `rescan` job (reason
`configuration changed`, source `indexer`) after swapping the configuration.
In `daemon` mode the indexer is reloaded first and the in-process watcher
writes the rescan, so the indexer's is disabled (`Options.NoReloadRescans`).
Entries that a newly added pattern ignores are left as they are (a rescan
neither walks nor deletes ignored paths).

### 6.4 Mount monitor and tree availability (`internal/mounts`)

```go
package mounts
type Mount struct { ID, ParentID, Major, Minor int; Root, MountPoint, FSType, Source, Options, SuperOptions string }
func (m *Mount) Identity() Identity            // FSID is filled by CheckTree (statfs), not by Read
func (m *Mount) AnonymousDev() bool            // Major == 0: tmpfs, overlay, NFS, CIFS, FUSE, btrfs, ...
func Read() ([]Mount, error)                   // parse /proc/self/mountinfo (octal escapes!)
func Find(ms []Mount, path string) *Mount      // longest mount point prefix (path-aware)
func IsNetworkFS(fstype string) bool
// Monitor wakes on mount table changes: poll(2) on /proc/self/mountinfo with POLLPRI|POLLERR (event-driven).
func Monitor(ctx context.Context, onChange func()) error
// Probe stats the path with a timeout (network FS can hang) and classifies the error.
func Probe(path string, timeout time.Duration) ProbeResult
type ProbeResult struct { OK bool; NotExist bool; Unavailable bool; Err error }
// Unavailable: ENOTCONN, EHOSTDOWN, EHOSTUNREACH, ENETUNREACH, ENETDOWN, ESTALE, EIO, ETIMEDOUT, ECONNREFUSED, ECONNRESET, ENOMEDIUM, timeout.
func Unavailable(err error) bool
// Identity is what a tree remembers about the mount it lives on (= model.MountIdentity).
// Root: the mountinfo root field ("/" or the bind-mounted directory).
// FSID: statfs f_fsid (hex), only for filesystems on block devices (major != 0).
type Identity struct { MountPoint, FSType, Source, Root, FSID string }
func (id Identity) Matches(found Identity) bool          // empty recorded Root/FSID are not compared
func (id Identity) Merge(found Identity) (Identity, bool) // fills empty recorded fields
// CheckTree resolves symlinks in root (ResolvePath) before Find, compares identities, probes.
func CheckTree(root string, expected *Identity, timeout time.Duration) TreeStatus
```

A tree is **online** iff:
1. the mount found for its root (`Find`) has the same `Identity` as the one
   recorded when the tree was first seen online (stored in the DB `trees`
   table; the watcher learns it from the `tree_online` job's identity field
   and keeps its own copy in `<data_dir>/trees.json`), and
2. `Probe(root)` is OK.

If the root's mount changed (e.g. the share got unmounted and `Find` now
returns `/`), or the probe returns an `Unavailable` error → **offline**
(`tree_offline` job with a reason). If the mount identity matches and the root
is `NotExist` → the tree root was really deleted (`delete` job for the root).
Transitions are evaluated on every mount-table change, on backend errors
(`ENOTCONN`, …) and before every interval rescan. Offline → online emits
`tree_online` followed by `rescan`.

`Find` works on the root with its symlinks resolved (a tree root reached
through a symlinked directory lives on the mount of the target).

Identity details:

* `Root` tells a bind mount of another directory (or another subvolume) at
  the same mount point apart from the original.
* `FSID` tells another filesystem on the same device node apart (e.g. a
  re-formatted or swapped USB disk mounted from `/dev/sdb1`). It is not
  recorded for anonymous-dev filesystems, whose `f_fsid` is derived from the
  device number.
* Identities recorded by older versions (without `Root`/`FSID`) still
  match: missing fields are not compared, and are completed (DB and
  `trees.json`) the next time the tree is verified online.
* Anonymous-dev filesystems get a new `st_dev` on every mount (and old
  numbers are recycled for other mounts). The identity
  (mount point, type, source, root) is what decides whether it is the same
  filesystem; when a tree with a recorded identity is verified online and
  its root's `st_dev` differs from the one stored for the root entry, the
  indexer remaps the stored `dev` of the tree's live entries (and their
  current versions) to the new number — no deletions, no new entries, no
  versions. Limitation: two filesystems with identical identities (e.g. two
  `tmpfs` mounted with the same source at the same place one after the
  other, or a block filesystem whose `f_fsid` is unavailable) cannot be
  told apart; the second one is treated as the same filesystem and the
  following rescan records the differences.

`index-watcher tree reset-mount <path>` (root) forgets the recorded identity
(e.g. the share was intentionally moved to another server).

## 7. Indexer (`internal/indexer`)

### 7.1 Loop

```
for job := queue.Next() (ascending id):
    if jobs_done has id: queue.Done(job); continue
    work := prepare(job)            // stat, hash, thumbnail — no DB tx
    tx: apply(work); insert jobs_done(id); commit
    queue.Done(job)
```

Jobs are batched: up to 256 jobs or 200 ms per transaction (still applied in
order). Job ids are recorded in `jobs_done` in the same transaction so a crash
between commit and file removal is idempotent.

### 7.2 Applying a path event (`create`, `modify`, `close_write`, `attrib`)

1. Find the tree (longest configured root that is a path prefix). No tree or
   ignored → drop. Jobs of trees marked offline are still processed
   (non-destructive observations are recorded); deletions are guarded as
   described in §7.3. If the indexer itself marked a tree offline (reason
   prefixed `indexer: `) and a later job stats successfully, it marks the tree
   online again and writes a `rescan` job for its root (self-heal). If the DB
   has no mount identity yet when the indexer first verifies a tree online, it
   records the identity it found; a recorded identity without `Root`/`FSID`
   is completed (§6.4). Once per transaction and tree, the root's `st_dev`
   is compared with the stored one and remapped if the tree is verified
   online with its recorded identity (§6.4).
2. `fsmeta.LstatAt(root, path)`: the parent directory is opened below the
   tree root without following symlinks (the same `openat2` resolution as
   `OpenBeneath`, step 4) and the entry is examined through that descriptor.
   A user who swaps a directory they own for a symlink therefore cannot make
   the indexer record the metadata (name, size, owner, mode) of files outside
   the tree under their path; such a path fails with `ENOTDIR`/`ELOOP` and is
   treated like ENOENT. Symlinks in the configured root path itself are
   followed.
   * ENOENT (or `ENOTDIR`/`ELOOP` from a symlinked component) → the entry vanished. Record nothing (a `delete` follows/preceded).
     Paths of jobs are not always where the file was when the job was
     written: fanotify resolves directory handles when the event is read
     (after a later rename of the directory the path is the new one), inotify
     names the old one; the `move` job reconciles both (§7.4).
   * Unavailable error → mark tree offline (`tree_offline` event), stop.
3. Look up the live entry by path.
   * none: look for a missed move (below); otherwise create a new entry.
   * exists but `(dev, inode)` or kind differs → the old one was replaced.
     For live jobs, if the queue still holds a pending job naming this path
     (as path or old path, e.g. the `move` of log rotation
     "append a; mv a b; create a"), the decision is deferred to that job (the
     move then carries the old entry and its history to `b`, and the new `a`
     becomes a new entry). Otherwise: mark it deleted at event time, create
     a new entry.

   A live entry `c` with the same `(dev, inode, kind)` at another path is a
   **missed move** only if all of these hold (device numbers of
   anonymous-dev filesystems are recycled across mounts, inode numbers are
   reused, and a file with hard links has one entry per name):
   * `c` is not a tree root and lies in this tree, or in another tree that
     has a recorded identity and is verified online with it;
   * for files (not directories), no pending job reports what became of
     `c`'s path: the move was missed, not reported. The pending `delete`
     and `move` jobs of the look-ahead window (§5.3) are followed in queue
     order: a `delete` of the path (`ln a b; rm a` is a link and an
     unlink, also when both jobs are applied after both operations), a
     `move` of another file onto it (`ln a b; mv x a`), or a `move` of it
     or of a directory above it out of the trees rule the match out; a
     `move` of the path or of a directory above it to another path is
     followed to that path (later jobs about it count). If the name is
     followed to this path, or to the old path of the `move` job being
     applied, this is the same move reported late (fanotify resolved this
     job's path after a directory rename, §6.1) and the match stands; if
     it ends anywhere else, also back at `c`'s path (`RENAME_EXCHANGE`),
     it does not (`ln a b; mv a c`, `ln d/a b; mv d e`). When the job
     being applied is a `move` and pending moves lead the path to its old
     path, that is decided first: the file left through it, and pending
     deletes of the path concern a later file there. A fanotify `delete`
     of a directory above the path rules the match out too (fanotify
     cannot report the children of a directory that is gone when its
     events are read, so `ln d/f out/n; rm -rf d` may be reported as
     "create out/n, delete d" only), unless the file was seen to arrive by
     a rename: the job being applied is a `move` to this path, or a
     pending `move` with an empty old path moved this path or a directory
     above it in (`mv p/d q/d; rmdir p` read late). inotify reports every
     child it removes, so its directory deletes do not count. A `move`
     with an empty new path whose destination the watcher did not see (an
     unpaired "moved from", reason `destination not seen`, §6) is no
     evidence only for the rescan of the directory it may have gone into
     (the rescan job's path is this path or above it) and only if the file
     gained no link (`nlink` not above the candidate's); on inotify it is
     otherwise how a move out of the trees is reported (`ln a b; mv a
     /outside`). Other jobs (`create`, `modify`, `attrib`, `close_write`
     of the path) do not count;
   * birth times are equal when both are known; without birth times,
     rescans and live jobs for files with `nlink > 1` additionally require
     equal size and mtime, unless pending moves lead `c`'s path here (as
     above);
   * `c`'s path verifiably no longer holds it on `c`'s device: another file
     of the same device is there, or the path is missing and its nearest
     existing ancestor is a directory on that device (not the empty mount
     point of an unmounted filesystem), or the same file answers but the
     name is not in the directory listing (old spelling on a
     case-insensitive filesystem). For a file with `nlink > 1` another name
     answering is another link: only a name in the same directory that
     equals the new name but for case is checked against the listing;
   * `c` is the only such entry, or the only one in the new path's
     directory (a rename within the directory). Several names of one file
     that vanished at once elsewhere are not paired by guesswork: the new
     path becomes a new entry, and the old ones are deleted by their jobs
     or the next rescan.

   Files with several hard links need no other rule: a new link of a file
   whose other names still exist is a new entry (they still hold it), and a
   link renamed while its event was missed continues its own history. A
   live file match that no pending move confirms is accepted only once its
   job is `MissedMoveSettle` (250 ms) old, after looking at the pending
   jobs again (a job time ahead of the clock, after the clock stepped
   back, is not waited for): the watcher writes the jobs of the
   operations right after it (the unlink after a link) within its
   rename-pairing window. When the
   queue still does not show what became of the old name (the job is
   beyond the look-ahead window, the watcher was slower, or the events
   were lost and a rescan finds the change), `ln a b; rm a` cannot be told
   from `mv a b` and is recorded as a move.
4. Content: for regular files compute the hash only if content may have
   changed (no previous version, or size/mtime/ctime/inode differ) **and**
   the queue has no later pending job for the same path (look-ahead
   coalescing). The file is opened safely below the tree root
   (`fsmeta.OpenBeneath`: `openat2(RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS|
   RESOLVE_NO_MAGICLINKS)`, falling back to a per-component
   `O_NOFOLLOW` walk), so a parent directory swapped for a symlink cannot
   make the indexer read a file outside the tree. The open fd is `fstat`ed
   before and after reading and must match the `lstat` result
   (`dev, inode, kind, size, mtime, ctime`); otherwise hash = NULL and no
   thumbnail (a later job will fill them). Otherwise carry the previous hash.
   Same rule for thumbnails (if enabled and the file is a supported image;
   generated from the same fd).
5. If anything in the version tuple changed (see §8 `versions`) → close the
   previous version (`valid_to_ns = event time`) and insert a new one with a
   `change_mask`. Always insert an `events` row (with `version_id` or NULL).
   A change of ctime/atime alone (e.g. `touch -a`, or an atime update with
   `strictatime`) creates no version and no event; the current version's
   `ctime_ns`/`atime_ns` are updated in place.

### 7.3 `delete`

Lstat the path. If it exists again → handle as `create`. If ENOENT: verify
the tree is online (mount identity + probe of the root) and the parent
directory is either accessible or itself ENOENT on an online tree. Then mark
the entry and, for directories, all live descendants (`path LIKE prefix/%`)
deleted at event time. If unavailable → mark tree offline, no deletion.

### 7.4 `move`

* old and new inside trees → update the entry (new version with new
  path/name, `change_mask` NAME|PATH). For directories, all live descendants
  get new versions with the rewritten path (`change_mask` PATH, done in bulk
  with `INSERT … SELECT`). If the destination path already had a live entry
  for another file, it is marked deleted first (overwritten by rename;
  non-recursively — live entries below it belong to the moved directory, see
  below).
  - The job is applied against the filesystem as it is now. If the entry at
    the old path was already moved by an earlier job (a missed move found by
    identity), the move is accounted for and both paths are only refreshed.
    If the destination holds the identity recorded at the old path and the
    old path the identity recorded at the destination,
    `renameat2(RENAME_EXCHANGE)` happened (reported as two renames): both
    entries swap paths (`Tx.ExchangePaths`), keeping their histories.
  - For directories, entries already recorded below the destination (child
    events whose paths fanotify resolved after the rename) are real and are
    kept; only pairs of entries that would take the same path
    (`Tx.MoveCollisions`) are resolved: the one whose identity is on disk at
    that path stays, the other is marked deleted with a `delete` event.
  - A moved directory's subtree is then rescanned (the same as for a moved-in
    directory), so children created, modified or deleted just before the
    rename (whose jobs name paths that no longer exist) are reconciled.
* only old inside → moved out of the observed area: entry (+ descendants)
  deleted; event type `move` with `path` = destination (may be empty).
* only new inside → moved in: handled like `create`; directories get a
  subtree scan.

### 7.5 `rescan`

Walk the subtree (`lstat`, never follow symlinks, stay on the root's device,
skip ignored paths and the data dir). For each entry compare with the live DB
entry by path (`size, mtime_ns, ctime_ns, mode, uid, gid, dev, inode, kind`).
Changed/new → index (hash rules as above, without look-ahead). Event type is
derived: `create` for new, `modify` for size/mtime change, `attrib` for
metadata-only. After the walk:

* live DB entries under the subtree that were not seen are matched by
  `(dev, inode, kind)` against newly created paths → `move`, under the
  missed-move rules of §7.2 step 3: jobs queued after the rescan count (a
  rescan applied after `ln a b; rm a` whose jobs follow it records a
  creation and a deletion); equal birth times, or equal size and mtime
  without them; old path verifiably gone; the only candidate, or the only
  one in the new path's directory. Files with several links are matched like
  any other: with the events lost, `rm h1` followed by `ln h2 h4` is a move
  of `h1` to `h4` (indistinguishable on disk), and two links that left
  different directories at once are not paired;
* a live entry whose path still `lstat`s but whose name is not in its
  directory's listing is an alias on a case-insensitive filesystem (vfat,
  exfat, CIFS, ext4/f2fs casefold): it is not "seen" (`mv A a`);
* the rest → deleted, **only if** the tree is still online at the end of the
  walk and no `Unavailable` error happened during it. Children of
  directories that could not be read (EACCES etc.) are never deleted.

Rescans commit in batches (e.g. every 1000 entries) and are resumable only by
re-running (idempotent).

### 7.6 `tree_offline` / `tree_online`

Update `trees.state`, `state_reason`, `state_changed_ns`, record an event
(`tree_offline`/`tree_online`, entry NULL). Identity is recorded on the first
`tree_online`.

### 7.7 Event filtering

Changes of a disabled event type (config `events`) are not recorded, neither
from live jobs nor from rescans (e.g. with `delete` disabled, entries are never
marked deleted).

## 8. Database (`internal/store`)

SQLite via `modernc.org/sqlite` (pure Go). `PRAGMA journal_mode=WAL`,
`synchronous=NORMAL`, `foreign_keys=ON`, `busy_timeout=5000`. Migrations are
embedded SQL files applied in a transaction; `PRAGMA user_version` holds the
schema version. Times are stored as Unix nanoseconds (INTEGER, UTC).

The authoritative schema is `internal/store/migrations/0001_init.sql` plus
the later migrations in that directory (`0002_tree_identity.sql` adds
`trees.mount_root` and `trees.fs_id`, NULL for identities recorded before).
Summary:

* `trees(id, path UNIQUE, state, state_reason, state_changed_ns, mount_point, fs_type, mount_source, mount_root, fs_id, last_scan_ns)`
* `entries(id, tree_id, path, parent_path, name, kind, dev, inode, first_seen_ns, created_ns, deleted_ns, current_version_id)`
  — one row per file identity (lifetime). Unique live path.
* `versions(id, entry_id, seq, valid_from_ns, valid_to_ns, path, parent_path, name, kind, size, mode, uid, gid, nlink, dev, inode, mtime_ns, ctime_ns, atime_ns, btime_ns, symlink_target, flags, xattrs, acl, hash_algo, hash, thumb_id, change_mask, event_id)`
  — one row per distinct state. `atime_ns` is stored but changes of atime
  (or of ctime) alone never create a version: they are written into the
  current version in place (`Tx.UpdateVersionTimes`).
* `events(id, job_id, time_ns, type, tree_id, entry_id, version_id, path, old_path, source, detail)`
* `thumbnails(id, sha256 UNIQUE, mime, width, height, data BLOB)` — deduplicated.
* `jobs_done(job_id PRIMARY KEY, done_ns)` — pruned after 7 days.
* `meta(key PRIMARY KEY, value)`.

`change_mask` bits (`model.Change*`): CREATED=1, CONTENT=2 (size/mtime/hash),
MODE=4, OWNER=8, TIMES=16 (mtime/ctime without content change), XATTR=32,
FLAGS=64, NAME=128, PATH=256 (ancestor moved), LINK=512 (symlink target),
NLINK=1024, KIND=2048.

### 8.1 Store API

```go
package store
type Store struct{ DB *sql.DB; ... }
func Open(path string) (*Store, error)               // read-write, runs migrations, takes no lock (caller holds the flock)
func OpenReadOnly(path string) (*Store, error)       // mode=ro, for root --direct queries
func (s *Store) Close() error
// Write side (indexer only)
func (s *Store) Begin(ctx context.Context) (*Tx, error)
type Tx struct{ ... }
func (t *Tx) Commit() error; func (t *Tx) Rollback() error
func (t *Tx) EnsureTree(path string) (*model.TreeState, error)
func (t *Tx) SetTreeState(treeID int64, state, reason string, at int64, id *model.MountIdentity) error
func (t *Tx) LiveEntryByPath(path string) (*model.EntryState, error)        // nil,nil if none
func (t *Tx) LiveEntriesByInode(dev, inode uint64, kind string) ([]*model.EntryState, error)
func (t *Tx) LiveEntriesUnder(prefix string, fn func(*model.EntryState) error) error // descendants, excluding prefix itself
func (t *Tx) CreateEntry(treeID int64, m *model.FileMeta, ev *model.EventRecord) (*model.EntryState, error)
func (t *Tx) AddVersion(e *model.EntryState, m *model.FileMeta, mask uint32, ev *model.EventRecord) (int64, error)
func (t *Tx) MarkDeleted(entryID int64, at int64, ev *model.EventRecord, recursive bool) (int, error)
func (t *Tx) MovePath(entryID int64, newPath string, at int64, ev *model.EventRecord) error // entry + descendants;
    // fails if newPath, or a descendant's new path, is held by another live entry (resolve MoveCollisions first)
func (t *Tx) MoveCollisions(src, dst string) ([]Collision, error) // pairs (moving descendant, live occupant) for a dir move
func (t *Tx) ExchangePaths(aID, bID int64, at int64, evA, evB *model.EventRecord) error // RENAME_EXCHANGE, subtrees included
func (t *Tx) RemapDev(treeID int64, oldDev, newDev uint64) (int, error) // live entries + current versions of the tree
func (t *Tx) UpdateVersionTimes(versionID, ctimeNs, atimeNs int64) error  // in place, no new version
func (t *Tx) InsertEvent(ev *model.EventRecord) (int64, error)
func (t *Tx) PutThumbnail(th *model.Thumbnail) (int64, error)
func (t *Tx) JobDone(jobID string) (bool, error); func (t *Tx) MarkJobDone(jobID string, at int64) error
// Read side
func (s *Store) Trees(ctx context.Context) ([]model.TreeState, error)
func (s *Store) Thumbnail(ctx context.Context, id int64) (*model.Thumbnail, error)
func (s *Store) Prune(ctx context.Context, before int64) (int64, error) // drops closed versions/events older than before; deleted entries whose deletion is older
```

## 9. File metadata, hashing, thumbnails

```go
package fsmeta   // Linux: statx(AT_SYMLINK_NOFOLLOW, STATX_ALL|STATX_BTIME), llistxattr/lgetxattr, FS_IOC_GETFLAGS (regular files and dirs only, O_RDONLY|O_NOFOLLOW|O_NONBLOCK), readlink
func Lstat(path string) (*model.FileMeta, error)
func LstatAt(root, path string) (*model.FileMeta, error)      // Lstat with the parent resolved below root without symlinks (§7.2); LstatBasicAt likewise
func OpenBeneath(root, path string) (*os.File, error) // for reading content: no symlinks, never outside root (§7.2)
func Fstat(f *os.File) (*model.FileMeta, error)       // basic metadata of an open fd (statx AT_EMPTY_PATH)
func ParseACL(xattr []byte) (*model.ACL, error)  // system.posix_acl_access binary format v2

package hashing
type Hasher interface { Algo() string; HashFile(ctx context.Context, path string) (string, error); Hash(ctx context.Context, r io.Reader) (string, error) } // lowercase hex
func New(algo string) (Hasher, error) // "none" → nil, nil
func HashReader(algo string, r io.Reader) (string, error)

package thumbs
type Generator struct{ ... }
func New(cfg config.ThumbConfig) *Generator
func (g *Generator) Supports(path string, size int64) bool          // by extension + size limit
func (g *Generator) Make(ctx context.Context, path string) (*model.Thumbnail, error) // JPEG/PNG/GIF/WebP/BMP/TIFF in, cfg.Format out, EXIF orientation for JPEG
```

`btime`: from `statx` when the filesystem provides it (`STATX_BTIME` in
`stx_mask`), else NULL. `entries.first_seen_ns` is always set.

xattrs are stored as JSON `{"name": "base64"}` (all namespaces readable by
root: user, trusted, security, system). `system.posix_acl_access` is also
parsed and stored in `acl` as compact JSON for the permission evaluator.

## 10. Permission-aware queries (`internal/access`)

Caller identity comes from `SO_PEERCRED` on the socket (uid, gid, pid);
supplementary groups are read from `/proc/<pid>/status` (`Groups:`) at accept
time. uid 0 sees everything.

For a non-root caller and a result row describing path `P`:

* **visible(P)** — the caller may know that `P` exists and see its metadata:
  * search (x) permission on every ancestor directory from `/` down to
    `parent(P)`, and
  * read (r) permission on `parent(P)` (names are discoverable by listing).
  * For the tree root itself the parent is outside the tree: same rule.
* **content(P)** — `visible(P)` and read (r) permission on `P` itself
  (regular files; for directories: r on the directory). Hash, hash_algo and
  thumbnail are content.

Where the permission data comes from:

* ancestors inside a tree: the latest known state of that path in the DB
  (the live entry, else the most recently deleted one);
* ancestors above the tree root (`/`, `/home`, …): live `lstat` (cached per
  request); if that fails → deny;
* the file itself: both the latest known state **and** the state of the
  version being shown must grant access (stricter of the two).

Rows that describe the past — a deleted entry, a closed (older) version, an
event — must be visible **now and at that time**: in addition to the rule
above (ancestors in their latest state), the ancestors inside the tree are
evaluated in the state recorded at the row's time `t` (the end of the
version's validity, `valid_to`; for an event, its time). The state of a
directory path at `t` is every version recorded at that path (by any entry)
whose closed interval `[valid_from, valid_to]` contains `t` — at a change
both the old and the new state must grant; if none does, the nearest
versions before and after `t` (a rescan may record a directory later than
the live events below it; a deleted directory is judged by its last version).
Ancestors above the tree have no history and use the live state. So a
directory that was deleted and later recreated under the same name (by
another owner) does not expose the old directory's deleted files, and a
directory made private does not expose its past either. Rows of live,
current versions use the latest state only.

Entry-level fields describe an entry's whole life (`first_seen`, `deleted`,
`status`, `versions`). For a visible row they are restricted to what the
caller may see of the entry (each version judged like a version row):
`versions` counts the visible versions; `status` and `deleted` are null
unless the entry's latest version is visible; `first_seen` is null unless
its first version is visible. If the filter or a sort key depends on such a
restricted value, the row is dropped; `find`/`hash --versions` with deleted
mode `exclude`/`only` (a filter on the entry's status) drop rows whose
entry's latest version is hidden.

Permission check follows the kernel algorithm (owner → named users ACL →
group/named groups ACL with mask → other), including POSIX ACLs from the
stored `acl` column. Capabilities other than uid 0 are ignored (conservative).

Enforcement in the query engine:

* rows not visible are removed;
* if the query *references* a content field anywhere (filter expression,
  sort, duplicate criteria, `hash` command, or the selected output fields),
  rows without content permission are removed entirely (prevents hash
  probing);
* otherwise content fields of rows without content permission are returned
  as null;
* content fields that are only part of an op's *default* output fields
  (history, dupes, hash) do not count as a reference — they are nulled per
  row, otherwise a non-root `history` would hide every unreadable file. A
  `Fields` list that contains all of the op's default fields (in any order,
  possibly plus others, as the CLI's `-f +FIELD` sends) does not reference
  the content fields among the defaults: clients may send the columns they
  display. Content fields outside the defaults, or named in a list that
  lacks some default, are references (nulled values reveal nothing, so
  this allows no probing);
* in `history`/`changes`, values the caller may not see (a hidden `path` or
  `old_path`, the data of a version at a hidden path) are nulled; if the
  filter expression or a sort key depends on such a value the row is dropped
  (no probing of hidden paths through filters);
* the request path is a filter too and must not confirm hidden names: a
  `changes` row is returned only if a side of the event (`path` or
  `old_path`) that lies within the request path is visible; `history` of a
  path the caller cannot see returns nothing (exactly like a path that never
  existed), and otherwise covers only entries with a version or event at that
  path that is visible (now and at that time). `find`/`ls`/`dupes`/`hash`
  check every row at its own path, which lies within the request path;
* LIMIT, counts and duplicate groups are computed after filtering (a dupes
  group needs ≥ 2 visible members; for `dupes` LIMIT counts groups). Groups
  are ordered by their largest *visible* member, so neither membership nor
  order depends on hidden files;
* in `trees` and `status`, free-text reasons (which may name files below the
  tree root) are replaced by `(hidden)` when they contain a `/`; `trees`
  also hides entry counts and the mount source.
* paths inside a tree that the DB does not know are denied (except the tree
  root, which falls back to live `lstat`); symlinked ancestors above a tree
  are followed one link at a time like the kernel does, each only if the
  caller can search every directory leading to that link's target.

`history` leaves out, unless the request sets `all_events` (CLI
`--all-events`), the `create`/`modify`/`attrib` events of the entry that
changed nothing recorded (`events.version_id IS NULL`: the `close_write`
after a write, an atime/ctime-only change, a live create/attrib job for a
file already recorded as it is; rescans record no such events); deletions,
moves and, when PATH is a tree root, the entry-less
`tree_offline`/`tree_online` events at it are always listed. `changes`
lists every event.

`history` and `changes` show each event with the version of its entry valid
at the event time; an event that predates the entry's first version (a
rescan records the time it discovered a file, which can be later than queued
live events) is shown with the first version.

```go
package access
type Creds struct { UID, GID uint32; Groups []uint32; PID int32 }
func (c Creds) IsRoot() bool
type Perm struct { Mode uint32; UID, GID uint32; ACL *model.ACL }  // Mode includes type bits
func Allowed(c Creds, p Perm, want uint32 /* 4=r,2=w,1=x */) bool
type Checker struct{ ... }   // per request; caches directory decisions
func NewChecker(c Creds, lookup func(path string) (*Perm, error)) *Checker // lookup = DB latest state or live lstat fallback
func (k *Checker) Visible(path string) bool
func (k *Checker) Content(path string, self ...Perm) bool
```

## 11. Query engine (`internal/query`, `internal/engine`)

### 11.1 Expression language

```
expr    := or
or      := and ("or" and)*
and     := not ("and" not)*            -- juxtaposition is NOT implicit
not     := "not" not | cmp | "(" expr ")"
cmp     := field op value | field "in" "(" value ("," value)* ")" | field "not" "in" "(" … ")"
         | field "is" ["not"] "null" | field "between" value "and" value
op      := "=" | "!=" | "<" | "<=" | ">" | ">=" | "~" (glob) | "!~" | "~~" (case-insensitive glob) | "=~" (regex) | "!=~"
value   := number[size-suffix] | duration | date | quoted-string | bare-word
```

`~~` folds both sides with the SQL function `iw_lower` (`unicode.ToLower`
per rune; bytes that are not valid UTF-8 are kept), so it is
case-insensitive for every Unicode letter, not only ASCII.

Keywords are case-insensitive. Values are interpreted by the field's type:

* size fields: `10MB`, `1.5GiB`, `4096`;
* time fields: `2026-01-01`, `2026-01-01T12:00`, `2026-01-01 12:00:00`,
  RFC 3339, `now`, `today`, `yesterday`, relative `-7d`/`7d` (= 7 days ago),
  `@1735689600` (unix seconds); `between` works with time ranges;
* mode: octal `0644` or symbolic `-rw-r--r--`; also `perm & 0002` is not
  supported in v1 — use `mode ~ '*w'`-style globs on `perms` instead;
* strings: quoted with `'` or `"` (backslash escapes), or bare words
  `[A-Za-z0-9_./*?\-+:@%]+`.

### 11.2 Fields

| field | type | notes |
|---|---|---|
| `path`, `name`, `dir` (parent), `ext` (lowercase, no dot), `tree` | string | |
| `kind` | enum file/dir/symlink/fifo/socket/chardev/blockdev | alias `type` |
| `size` | size | |
| `mode` | int (octal display) | `perms` = symbolic string |
| `uid`, `gid` | int | `user`, `group` = names resolved by the daemon (/etc/passwd, /etc/group) |
| `nlink`, `inode`, `dev` | int | |
| `created`, `modified`, `changed`, `accessed` | time | btime, mtime, ctime, atime |
| `first_seen`, `deleted` | time | entry lifetime |
| `version`, `versions` | int | version seq; number of versions |
| `valid_from`, `valid_to` | time | version validity |
| `status` | enum live/deleted | |
| `hash`, `hash_algo` | string | **content** |
| `thumb` | bool | has thumbnail; **content** |
| `target` | string | symlink target |
| `flags` | string | chattr letters |
| `xattr` | string | names, comma-separated |
| `change` | string | change_mask as names (`content,mode`) |
| `entry` | int | entry id |
| `event`, `time`, `old_path`, `source` | event fields | only in `changes` / `history` |

### 11.3 Request (CLI → daemon, also used in-process for `--direct`)

```go
package engine
type Request struct {
    Op       string   // "find" | "ls" | "history" | "changes" | "dupes" | "hash" | "thumb" | "status" | "trees" | "rescan" | "prune" | "reset-mount"
    Expr     string   // expression; CLI ANDs shortcut flags into it
    Path     string   // scope: subtree (find/ls/dupes/changes) or exact path (history/thumb/rescan)
    Recursive bool    // ls
    Deleted  string   // "exclude" (default) | "include" | "only"
    Versions bool     // find over all versions instead of current state
    AllEvents bool    // history: also events that changed nothing recorded (§10)
    Fields   []string // requested output fields (for content-reference detection); empty = op default
    Sort     []string // "size", "-modified"
    Limit    int
    DupesBy  []string // default ["hash","size"]
    Hash     string
    Before   int64    // prune
}
type Row map[string]any // values: string, int64, float64, bool, nil, time as int64 ns in fields of type time
type Engine struct{ ... }
func New(s *store.Store, cfg *config.Config) *Engine
func (e *Engine) Execute(ctx context.Context, req *Request, c access.Creds, emit func(Row) error) (Summary, error)
type Summary struct { Count int; Groups int; Message string }
```

`Op` is matched exactly (lowercase, no surrounding space); anything else is a
usage error. The daemon validates it the same way before its own dispatch
(`status`, `reload`), so every component routes a name to the same handler.

Admin ops (`rescan`, `prune`, `reset-mount`) require uid 0. `rescan` writes a
`rescan` job directly into the queue (snowflake node `jobs.IndexerNode(node_id)`
= `(node_id+512)%1024`, so ids never collide with the watcher's).
`reset-mount` resets the identity in the DB (through the store's write
connection, `Store.Begin`, serialized with the indexer's batches; `Store.DB`
is the query-only read pool) and drops a request file into
`<data_dir>/control/` (`watch.RequestResetMount`); the watcher consumes it
(inotify on that directory), forgets its recorded identity in
`<data_dir>/trees.json`, re-evaluates the tree and emits `tree_online` (with
the new identity) + `rescan`.

Default fields per op:

* `ls`, `find`: `perms, size, modified, path`
* `history`: `version, time, event, change, size, hash, path` (`time` is the
  event time, so a deletion or a change that created no version is shown
  when it happened, not at the start of the previous version)
* `changes`: `time, event, path, old_path`
* `dupes`: `group, size, hash, path`
* `hash`: `hash, size, modified, path`

### 11.4 Wire protocol

Unix stream socket. Request: one JSON object line
`{"request": <engine.Request>}`. Response: JSON lines, each one of
`{"row": {...}}`, `{"summary": {...}}` (last), `{"error": "...", "kind":
"usage"}` (last). `kind` is present only when the error is an
`engine.UsageError` (the request itself is wrong: unknown field, invalid
expression value, a root-only op from a non-root caller, a path outside the
trees, …); the CLI then exits with 2, as it does with `--direct`. Other
errors exit with 1. Daemons that predate `kind` omit it; the CLI still
recognizes their expression errors by the `expression: ` message prefix.
`status`/`trees` return rows too. Thumbnails are returned as a row with
`data` (base64) and `mime`.

The daemon answers `status` itself (per-caller redaction; the indexer row
carries `hash_algo`, needed by non-root `hash --file`) and handles the
root-only op `reload` (the CLI sends it after editing the config). It gives
the engine no status provider.

Resource limits keep one unprivileged user from starving others. A query
keeps its read transaction (one connection of the store's read pool, 8
connections) while it streams rows, so a client that stops reading holds a
connection:

* socket: at most 32 concurrent connections, 8 per non-root uid, and 4
  (`MaxConns/8`) are reserved for root; requests over a limit get an error
  line. Each write has a 30 s deadline;
* engine: non-root callers hold at most `pool − max(1, pool/4)` read
  transactions in total (6) and 2 per uid; further requests wait (holding no
  database resources) until a slot frees or the client goes away. Root is
  never limited, so the remaining pool connections are always available to
  it.

## 12. Output (`internal/output`)

```go
package output
type Options struct {
    Format     string   // default | table | json | ndjson | csv | tsv | tree | template
    Fields     []string
    Template   string
    DateFormat string   // iso (default, local "2006-01-02 15:04:05") | rfc3339 | rfc3339nano | unix | unixms | unixns | relative | date | custom Go layout | strftime (contains '%')
    SizeFormat string   // human (default, IEC "1.2 MiB") | iec | si | bytes
    ModeFormat string   // symbolic (default) | octal
    TZ         *time.Location
    NoHeader   bool
    Color      string   // auto | always | never (default output only)
    GroupBy    string   // default/table: blank line where this field's value changes (dupes: "group"); need not be in Fields
}
type Writer interface { Write(engine.Row) error; Close(engine.Summary) error }
func New(w io.Writer, o Options) (Writer, error)
```

* `default`: aligned columns, no header, no borders (streaming in blocks of
  ~200 rows for alignment).
* `table`: header + aligned columns with separators.
* `json`: one array; raw machine values (times as RFC 3339 strings unless
  `--date-format` given, sizes as integers unless `--size-format` given).
* `ndjson`, `csv` (RFC 4180, header unless `--no-header`), `tsv`.
* `tree`: rows grouped into a directory tree by `path` (├── └──), with the
  remaining fields after the name. Rows whose path is null (a move out of
  the trees, a path hidden from the caller) are listed last under
  `(no path)`.
* `template`: Go `text/template` per row, fields as `.name` (formatted
  strings) plus `raw` map (raw values; every configured field is present,
  nil when the row lacks it); functions `size`, `date`, `json` (`size` and
  `date` render nil as empty; `{{.x}}` is empty for nil, while printing a
  nil `{{.raw.x}}` directly gives text/template's `<no value>`). The CLI
  requests every field the template references (`.x`, `.raw.x`, `$.x`,
  `index .raw "x"`).

## 13. CLI (`cmd/index-watcher`, `internal/cli`)

```
index-watcher daemon | watch | index        run roles (daemon = both)
index-watcher install [--no-enable] [--no-start] [--bin PATH]
index-watcher uninstall [--purge]
index-watcher status
index-watcher config show | get KEY | set KEY VALUE | path
index-watcher tree add PATH [--backend B] [--scan-interval D] [--ignore P]... | remove PATH | list | reset-mount PATH
index-watcher ls [PATH] [-R]
index-watcher find [PATH] [filters]
index-watcher history PATH [--all-events]
index-watcher changes [PATH] [--since T] [--until T] [--event E,...]
index-watcher dupes [PATH] [--by hash,size|size|name|name,size|...] [--min-size S]
index-watcher hash HASH | --file FILE
index-watcher thumb PATH [-o FILE]
index-watcher rescan [PATH]
index-watcher prune --before T
index-watcher version
```

Common filter flags (ANDed into `--where`): `--where EXPR` (repeatable, each
parenthesized), `--name GLOB`,
`--iname GLOB`, `--ext E[,E]`, `--type file|dir|symlink`, `--size A..B`,
`--min-size`, `--max-size`, `--modified A..B`, `--created A..B`,
`--since T`/`--until T` (changes: event time; find: modified), `--event E,...`,
`--hash H`, `--user U`, `--group G`, `--deleted` (include) / `--only-deleted`,
`--versions`.

A single `--modified`/`--created` value that covers a period (a date, a
minute, a second) matches that period; an exact instant (`now`, relative
`7d`/`2h`, fractional seconds) means "at or after" (like `--since`). The CLI validates each part
locally against the op's fields (syntax, field names, time and size
literals) and reports mistakes as usage errors (exit 2) pointing into the
text the user typed; a lone `--where` is sent unchanged so that columns in
daemon errors match too. Expression errors the daemon reports (message
prefix `query.ErrorPrefix`, e.g. unknown enum values) are usage errors as
well.

PATH arguments are made absolute and resolved like the index stores paths:
symlinks in the existing ancestors are resolved (also a cwd entered through
a symlink); a directory scope (`ls`, `find`, `changes`, `dupes`, `rescan`,
`tree add/remove/reset-mount`) follows the last component too, `history`
and `thumb` keep it (a symlink's own history); components that do not exist
(deleted entries, unmounted shares) are kept as typed. Resolution is
bounded by a 2 s timeout (hung network mounts), after which the lexical path
is used. When a query with a PATH returns no rows, the CLI asks the engine
whether any visible entry (any version, deleted included) exists at or
below PATH; if not it prints "PATH: no such path in the index" and exits 1.
Without `-f`/`--template` the CLI sends no `Fields` (the engine applies the
op's defaults, which do not count as content references, §10); `dupes`
adds `group` to explicitly selected fields so the default/table output can
separate groups.

`config set` / `tree add|remove` validate, save, verify that the file loads
back, and send `reload` to the daemon on the socket it was found on before
the edit. `data_dir`, `socket` and `node_id` are bound at daemon startup:
`config set` warns that they take effect after a restart (and that the
systemd units must be regenerated with `install` for a new data_dir or
socket directory). The CLI resolves the socket as: `--socket`; else the
configured socket, then the socket recorded in `<data_dir>/cli-active-socket`
(written by `config set` when the running daemon stays on its old socket),
then the default — a later candidate is tried only when nothing listens on
the earlier one.

Common output flags: `-o/--output`, `-f/--fields`, `--template`,
`--date-format`, `--size-format`, `--mode-format`, `--tz`, `--sort`,
`--limit`, `--no-header`, `--color`.

Global flags: `--config PATH`, `--socket PATH`, `--direct` (root: open the DB
read-only in-process instead of the socket), `--log-level`.

## 14. Install (`internal/install`)

`install` (root): copies the binary to `/usr/local/bin/index-watcher` (unless
already there), writes default config if missing, creates data dir, writes
systemd units and runs `systemctl daemon-reload`, `enable --now` both units.

`index-watcher-indexer.service`:
```
[Unit]
Description=index-watcher indexer
After=local-fs.target
[Service]
Type=notify
ExecStart=/usr/local/bin/index-watcher index
ExecReload=/bin/kill -HUP $MAINPID
RuntimeDirectory=index-watcher
RuntimeDirectoryMode=0755
RuntimeDirectoryPreserve=yes
Restart=on-failure
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=read-only
ReadWritePaths=/var/lib/index-watcher /etc/index-watcher
CapabilityBoundingSet=CAP_DAC_READ_SEARCH CAP_DAC_OVERRIDE CAP_FOWNER
[Install]
WantedBy=multi-user.target
```
`index-watcher-watcher.service`: same, `ExecStart=… watch`,
`CapabilityBoundingSet=CAP_SYS_ADMIN CAP_DAC_READ_SEARCH CAP_DAC_OVERRIDE`.

`sd_notify` is implemented directly (datagram to `$NOTIFY_SOCKET`).

## 15. Testing

* Unit tests per package (portable ones run on any OS).
* Linux-specific tests run in Docker: `make test-linux` →
  `docker run --rm --privileged -v $PWD:/src -w /src golang:1.26-bookworm go test ./...`.
* End-to-end: `make e2e` → `test/e2e/run.sh` in a privileged container:
  builds the binary, starts `index-watcher daemon` with a temp config, performs
  file operations (create, write, chmod, chown, xattr, rename, move dir,
  delete, rm -rf), tmpfs mount/unmount (offline detection, no false
  deletions), checks query results, output formats, and permission filtering
  with two unprivileged users.

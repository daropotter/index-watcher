package indexer

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"strings"
	"syscall"
	"time"

	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/store"
)

// indexerReason prefixes state_reason when the indexer itself marked a tree
// offline; only such trees are brought back online by the indexer.
const indexerReason = "indexer: "

// errStop aborts an iteration early.
var errStop = errors.New("stop")

// jobCtx is the state of one job being applied.
type jobCtx struct {
	ix   *Indexer
	b    *batch
	ctx  context.Context // cancelled with Run: for expensive filesystem work
	snap *snapshot
	job  *model.Job
	at   int64 // event time of the job (ns)
	live bool  // live event (look-ahead coalescing, always one event row)

	scanDetail string // detail of events found by a scan (live == false)

	scanned []string // subtrees rescanned by this job (rescanMoved)
}

// apply dispatches a job.
func (ix *Indexer) apply(ctx context.Context, b *batch, j *model.Job) error {
	x := &jobCtx{ix: ix, b: b, ctx: ctx, snap: ix.snap.Load(), job: j, live: true}
	if j.Time.IsZero() {
		x.at = ix.opt.Now().UnixNano()
	} else {
		x.at = j.Time.UnixNano()
	}
	switch j.Type {
	case model.JobCreate, model.JobModify, model.JobCloseWrite, model.JobAttrib:
		return x.applyPath(j.Path, j.Type)
	case model.JobDelete:
		return x.applyDelete(j.Path)
	case model.JobMove:
		return x.applyMove(j.OldPath, j.Path)
	case model.JobRescan:
		return x.applyRescan(j.Path)
	case model.JobTreeOffline:
		return x.applyTreeState(false)
	case model.JobTreeOnline:
		return x.applyTreeState(true)
	}
	ix.log.Warn("unknown job type, skipping", "job", j.ID, "type", j.Type)
	return nil
}

// ---- helpers ----

func (x *jobCtx) tx() *store.Tx { return x.b.tx }

func (x *jobCtx) enabled(ev string) bool { return x.snap.cfg.EventEnabled(ev) }

// notExist reports whether err means "nothing at this path". ENOTDIR and
// ELOOP come from paths whose directory component is no longer a directory
// (or was replaced by a symlink, which the beneath-root lookups refuse to
// follow).
func (x *jobCtx) notExist(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP)
}

func (x *jobCtx) unavailable(err error) bool { return x.ix.opt.Unavailable(err) }

// eventTime is the time recorded for a change: the job time for live
// events, the time of discovery for rescans.
func (x *jobCtx) eventTime() int64 {
	if x.live {
		return x.at
	}
	return x.ix.opt.Now().UnixNano()
}

// event builds an event record for this job.
func (x *jobCtx) event(typ, p, oldPath string, treeID int64, detail string) *model.EventRecord {
	if detail == "" && x.job.Type == model.JobCloseWrite && typ == model.EventModify {
		detail = string(model.JobCloseWrite)
	}
	if !x.live && detail == "" {
		detail = x.scanDetail
	}
	return &model.EventRecord{
		JobID:   x.job.ID,
		TimeNs:  x.eventTime(),
		Type:    typ,
		TreeID:  treeID,
		Path:    p,
		OldPath: oldPath,
		Source:  x.job.Source,
		Detail:  detail,
	}
}

func (x *jobCtx) isDirHint() bool { return x.job.IsDir != nil && *x.job.IsDir }

// hasLiveUnder reports whether p has live descendants in the database.
func (x *jobCtx) hasLiveUnder(p string) (bool, error) {
	found := false
	err := x.tx().LiveEntriesUnder(p, func(*model.EntryState) error {
		found = true
		return errStop
	})
	if errors.Is(err, errStop) {
		err = nil
	}
	return found, err
}

// ---- tree availability ----

// setTreeState updates the tree row and the batch cache.
func (x *jobCtx) setTreeState(ts *model.TreeState, state, reason string, at int64, id *model.MountIdentity) error {
	if err := x.tx().SetTreeState(ts.ID, state, reason, at, id); err != nil {
		return err
	}
	x.b.wrote()
	nts := *ts
	nts.State, nts.StateReason, nts.StateChangedNs = state, reason, at
	if id != nil {
		idc := *id
		nts.Identity = &idc
	}
	*ts = nts
	x.b.trees[ts.Path] = ts
	return nil
}

// markOffline records that the tree is unreachable (unless it is already
// offline) with a tree_offline event.
func (x *jobCtx) markOffline(ts *model.TreeState, reason string) error {
	delete(x.b.checks, ts.Path)
	if ts.State == model.TreeOffline {
		return nil
	}
	x.ix.log.Warn("tree unavailable, marking it offline", "tree", ts.Path, "reason", reason)
	at := x.ix.opt.Now().UnixNano()
	if err := x.setTreeState(ts, model.TreeOffline, indexerReason+reason, at, nil); err != nil {
		return err
	}
	_, err := x.tx().InsertEvent(&model.EventRecord{JobID: x.job.ID, TimeNs: at, Type: model.EventTreeOffline,
		TreeID: ts.ID, Path: ts.Path, Source: x.job.Source, Detail: reason})
	return err
}

// markOnline records that the tree is reachable again (tree_online event).
func (x *jobCtx) markOnline(ts *model.TreeState, id *model.MountIdentity, detail string) error {
	at := x.ix.opt.Now().UnixNano()
	if err := x.setTreeState(ts, model.TreeOnline, "", at, id); err != nil {
		return err
	}
	_, err := x.tx().InsertEvent(&model.EventRecord{JobID: x.job.ID, TimeNs: at, Type: model.EventTreeOnline,
		TreeID: ts.ID, Path: ts.Path, Source: x.job.Source, Detail: detail})
	return err
}

// check verifies the availability of the tree against the identity
// recorded in the database. A positive verdict is cached for the rest of
// the transaction (at most BatchTime or one rescan chunk) unless fresh is
// set. The first time a tree without a recorded identity is seen online,
// the identity found is recorded; a recorded identity that lacks fields
// added in later versions (mount root, filesystem id) is completed. An
// unavailable tree is marked offline.
func (x *jobCtx) check(ts *model.TreeState, fresh bool) (bool, error) {
	if !fresh && x.b.checks[ts.Path] {
		return true, nil
	}
	st := x.ix.opt.CheckTree(ts.Path, ts.Identity, x.ix.opt.ProbeTimeout)
	switch {
	case st.Online:
		switch {
		case st.Identity == nil:
		case ts.Identity == nil:
			x.ix.log.Info("recording the mount identity of tree", "tree", ts.Path,
				"mount_point", st.Identity.MountPoint, "fs_type", st.Identity.FSType, "source", st.Identity.Source)
			if ts.State == model.TreeOnline {
				if err := x.setTreeState(ts, model.TreeOnline, ts.StateReason, ts.StateChangedNs, st.Identity); err != nil {
					return false, err
				}
			} else if err := x.markOnline(ts, st.Identity, "mount identity recorded by the indexer"); err != nil {
				return false, err
			}
		default:
			if merged, changed := ts.Identity.Merge(*st.Identity); changed {
				x.ix.log.Info("completing the recorded mount identity of tree", "tree", ts.Path,
					"mount_root", merged.Root, "fsid", merged.FSID)
				if err := x.setTreeState(ts, ts.State, ts.StateReason, ts.StateChangedNs, &merged); err != nil {
					return false, err
				}
			}
		}
		x.b.checks[ts.Path] = true
		return true, nil
	case st.Deleted && ts.Identity != nil:
		// The mount is the expected one and the root itself is gone: the
		// tree really was deleted.
		x.b.checks[ts.Path] = true
		return true, nil
	}
	reason := st.Reason
	if reason == "" {
		reason = "tree unavailable"
	}
	return false, x.markOffline(ts, reason)
}

// identityFor returns the identity to record for a tree whose recorded
// identity is rec when found is reported (by the watcher): found completed
// with the fields only rec has when both describe the same mount (found may
// come from an older watcher that does not report every field), else found
// (e.g. after reset-mount).
func identityFor(rec, found *model.MountIdentity) *model.MountIdentity {
	switch {
	case found == nil:
		return rec
	case rec == nil:
		return found
	}
	r, f := *rec, *found
	if r.MountPoint != f.MountPoint || r.FSType != f.FSType || r.Source != f.Source ||
		(r.Root != "" && f.Root != "" && r.Root != f.Root) || (r.FSID != "" && f.FSID != "" && r.FSID != f.FSID) {
		return found
	}
	merged, _ := f.Merge(r)
	return &merged
}

// syncDev keeps the stored device numbers of tree ts in step with its
// filesystem. Filesystems with anonymous device numbers (tmpfs, overlay,
// NFS, CIFS, FUSE, btrfs) get a new st_dev every time they are mounted, and
// device-mapper or loop devices may be numbered differently after a
// reboot. When the tree root's device differs from the one recorded for the
// root entry and the tree is verified online with its recorded mount
// identity (so it is the same filesystem, DESIGN §6.4), the device of all
// live entries of the tree is rewritten (no versions, no events); otherwise
// every entry would look replaced and the whole tree would be deleted and
// recreated. It runs once per tree and transaction, before any comparison
// of identities.
func (x *jobCtx) syncDev(ts *model.TreeState) error {
	if x.b.devChecked[ts.Path] {
		return nil
	}
	x.b.devChecked[ts.Path] = true
	re, err := x.tx().LiveEntryByPath(ts.Path)
	if err != nil || re == nil {
		return err
	}
	rm, err := x.ix.opt.LstatBasic(ts.Path)
	if err != nil || rm.Dev == re.Meta.Dev || rm.Kind != model.KindDir || ts.Identity == nil {
		// Stat failures are handled (and classified) by the job itself;
		// without a recorded identity the filesystem cannot be verified.
		return nil
	}
	ok, err := x.check(ts, false)
	if err != nil || !ok {
		return err
	}
	n, err := x.tx().RemapDev(ts.ID, re.Meta.Dev, rm.Dev)
	if err != nil {
		return err
	}
	x.ix.log.Info("the filesystem of the tree has a new device number, entries remapped", "tree", ts.Path,
		"old_dev", re.Meta.Dev, "new_dev", rm.Dev, "entries", n)
	if n > 0 {
		x.b.wrote()
	}
	return nil
}

// deletionAllowed is the guard in front of every deletion decision.
func (x *jobCtx) deletionAllowed(ts *model.TreeState) (bool, error) {
	ok, err := x.check(ts, false)
	if err == nil && !ok {
		x.ix.log.Info("tree not available, not recording deletions", "tree", ts.Path, "job", x.job.ID)
	}
	return ok, err
}

// noteReachable is called after a path in the tree was stat'ed
// successfully. If the indexer itself had marked the tree offline, it is
// verified and brought back online, and a rescan of the tree is emitted.
func (x *jobCtx) noteReachable(ts *model.TreeState) error {
	if ts.State != model.TreeOffline || !strings.HasPrefix(ts.StateReason, indexerReason) {
		return nil
	}
	st := x.ix.opt.CheckTree(ts.Path, ts.Identity, x.ix.opt.ProbeTimeout)
	if !st.Online {
		return nil
	}
	id := ts.Identity
	if id == nil {
		id = st.Identity
	}
	x.ix.log.Info("tree reachable again", "tree", ts.Path)
	if err := x.markOnline(ts, id, "tree reachable again"); err != nil {
		return err
	}
	x.b.checks[ts.Path] = true
	x.b.emit(&model.Job{Type: model.JobRescan, Tree: ts.Path, Path: ts.Path, Source: "indexer", Reason: "tree reachable again"})
	return nil
}

// statResult classifies the outcome of lstatIn.
type statResult int

const (
	statFound       statResult = iota
	statMissing                // does not exist
	statUnreachable            // filesystem unavailable: the tree was marked offline
	statFailed                 // could not be examined (logged)
)

// lstatIn stats p inside tree ts and classifies failures. An unavailable
// filesystem marks the tree offline.
func (x *jobCtx) lstatIn(ts *model.TreeState, p string) (*model.FileMeta, statResult, error) {
	m, err := x.ix.opt.Lstat(p)
	if err == nil {
		return m, statFound, nil
	}
	switch {
	case x.notExist(err):
		return nil, statMissing, nil
	case x.unavailable(err):
		return nil, statUnreachable, x.markOffline(ts, err.Error())
	case isTransient(err):
		return nil, statFailed, err
	}
	x.ix.log.Warn("cannot examine path", "path", p, "err", err)
	return nil, statFailed, nil
}

// lstatBasicIn is lstatIn with the cheap stat (no xattrs, flags, target).
func (x *jobCtx) lstatBasicIn(ts *model.TreeState, p string) (*model.FileMeta, statResult, error) {
	m, err := x.ix.opt.LstatBasic(p)
	if err == nil {
		return m, statFound, nil
	}
	switch {
	case x.notExist(err):
		return nil, statMissing, nil
	case x.unavailable(err):
		return nil, statUnreachable, x.markOffline(ts, err.Error())
	case isTransient(err):
		return nil, statFailed, err
	}
	x.ix.log.Warn("cannot examine path", "path", p, "err", err)
	return nil, statFailed, nil
}

// ---- tree state jobs ----

func (x *jobCtx) applyTreeState(online bool) error {
	t := x.snap.treeFor(x.job.Path)
	if t == nil {
		x.ix.log.Debug("tree state job for an unknown tree", "path", x.job.Path)
		return nil
	}
	ts, err := x.b.tree(t.root)
	if err != nil {
		return err
	}
	if online {
		id := identityFor(ts.Identity, x.job.Identity)
		if ts.State == model.TreeOnline {
			if id != nil && (ts.Identity == nil || *ts.Identity != *id) {
				return x.setTreeState(ts, model.TreeOnline, "", ts.StateChangedNs, id)
			}
			return nil
		}
		at := x.at
		if err := x.setTreeState(ts, model.TreeOnline, "", at, id); err != nil {
			return err
		}
		_, err := x.tx().InsertEvent(&model.EventRecord{JobID: x.job.ID, TimeNs: at, Type: model.EventTreeOnline,
			TreeID: ts.ID, Path: ts.Path, Source: x.job.Source, Detail: x.job.Reason})
		return err
	}
	reason := x.job.Reason
	if reason == "" {
		reason = "offline"
	}
	delete(x.b.checks, ts.Path)
	if ts.State == model.TreeOffline {
		if ts.StateReason != reason {
			// The watcher's verdict replaces the indexer's own.
			return x.setTreeState(ts, model.TreeOffline, reason, ts.StateChangedNs, nil)
		}
		return nil
	}
	if err := x.setTreeState(ts, model.TreeOffline, reason, x.at, nil); err != nil {
		return err
	}
	_, err = x.tx().InsertEvent(&model.EventRecord{JobID: x.job.ID, TimeNs: x.at, Type: model.EventTreeOffline,
		TreeID: ts.ID, Path: ts.Path, Source: x.job.Source, Detail: reason})
	return err
}

// ---- path jobs ----

// applyPath handles create, modify, close_write and attrib (DESIGN §7.2).
func (x *jobCtx) applyPath(p string, typ model.JobType) error {
	t := x.snap.treeFor(p)
	if t == nil {
		x.ix.log.Debug("path outside the observed trees", "path", p, "job", x.job.ID)
		return nil
	}
	ts, err := x.b.tree(t.root)
	if err != nil {
		return err
	}
	if err := x.syncDev(ts); err != nil {
		return err
	}
	m, res, err := x.lstatIn(ts, p)
	if err != nil || res != statFound {
		// Vanished: deleted (a delete job follows or preceded), or an
		// ancestor was renamed (the move job of the ancestor rescans the
		// destination, DESIGN §7.4).
		return err
	}
	if t.ignored(p, m.Kind == model.KindDir) {
		return nil
	}
	if err := x.noteReachable(ts); err != nil {
		return err
	}
	return x.observe(t, ts, m, typ, "")
}

// observe records the fresh state m of a path in tree ts: a new version of
// the live entry, a replacement, a missed move or a new entry.
func (x *jobCtx) observe(t *treeConf, ts *model.TreeState, m *model.FileMeta, typ model.JobType, oldPath string) error {
	e, err := x.tx().LiveEntryByPath(m.Path)
	if err != nil {
		return err
	}
	var replaced *model.EntryState
	if e != nil && !sameIdentity(&e.Meta, m) {
		if x.live && x.ix.q.PendingFor(m.Path) {
			// Jobs are applied against the filesystem as it is now, which
			// can be ahead of the job: in "append a; mv a b; create a" the
			// modify job of a already sees the new a. A later job for this
			// path (here the move, which accounts for the old file) decides;
			// replacing the entry now would cut the moved file's history.
			x.ix.log.Debug("path holds another file, deferring to a pending job", "path", m.Path, "job", x.job.ID)
			return nil
		}
		ok, err := x.deletionAllowed(ts)
		if err != nil || !ok {
			return err
		}
		if x.enabled(model.EventDelete) {
			replaced, e = e, nil
		}
		// With deletions disabled the replacement becomes a new version of
		// the existing entry.
	}
	var moved *model.EntryState
	if e == nil {
		if moved, err = x.missedMove(t, m); err != nil {
			return err
		}
	}
	var prev *model.FileMeta
	switch {
	case e != nil:
		prev = &e.Meta
	case moved != nil:
		prev = &moved.Meta
	}
	// content may commit and reopen the transaction: use x.tx() afterwards.
	if err := x.content(m, prev); err != nil {
		return err
	}

	if replaced != nil {
		ev := x.event(model.EventDelete, replaced.Meta.Path, "", ts.ID, "replaced")
		if _, err := x.tx().MarkDeleted(replaced.EntryID, ev.TimeNs, ev, replaced.Meta.Kind == model.KindDir); err != nil {
			return err
		}
		x.b.wrote()
	}
	switch {
	case e != nil:
		return x.update(ts, e, m, typ)
	case moved != nil:
		return x.moveInto(t, ts, moved, m)
	default:
		return x.create(ts, m, oldPath)
	}
}

// update records m as the new state of the live entry e.
func (x *jobCtx) update(ts *model.TreeState, e *model.EntryState, m *model.FileMeta, typ model.JobType) error {
	tx := x.tx()
	mask := diffMask(&e.Meta, m)
	var evType string
	if x.live {
		evType = liveEvent(typ, mask)
	} else {
		evType = derivedEvent(mask)
	}
	if mask == 0 {
		// Content found for an unchanged state (e.g. hashed now, skipped
		// earlier because more writes were pending): fill it in place.
		if m.Hash != "" && (m.Hash != e.Meta.Hash || m.HashAlgo != e.Meta.HashAlgo) ||
			m.ThumbID != nil && !thumbEqual(m.ThumbID, e.Meta.ThumbID) {
			hashAlgo, hash, thumb := e.Meta.HashAlgo, e.Meta.Hash, e.Meta.ThumbID
			if m.Hash != "" {
				hashAlgo, hash = m.HashAlgo, m.Hash
			}
			if m.ThumbID != nil {
				thumb = m.ThumbID
			}
			if err := tx.UpdateVersionContent(e.VersionID, hashAlgo, hash, thumb); err != nil {
				return err
			}
			x.b.wrote()
		}
		// The ctime and atime alone never make a version (DESIGN §8; e.g.
		// utimensat setting only the atime also bumps the ctime). They
		// are kept current in place, so that rescans see the file as
		// unchanged.
		if m.CtimeNs != e.Meta.CtimeNs || m.AtimeNs != e.Meta.AtimeNs {
			if err := tx.UpdateVersionTimes(e.VersionID, m.CtimeNs, m.AtimeNs); err != nil {
				return err
			}
			x.b.wrote()
		}
		if x.live && x.enabled(evType) {
			if _, err := tx.InsertEventFor(e.EntryID, x.event(evType, m.Path, "", ts.ID, "")); err != nil {
				return err
			}
			x.b.wrote()
		}
		return nil
	}
	if !x.enabled(evType) {
		return nil
	}
	if _, err := tx.AddVersion(e, m, mask, x.event(evType, m.Path, "", ts.ID, "")); err != nil {
		return err
	}
	x.b.wrote()
	return nil
}

// create inserts a new entry for m.
func (x *jobCtx) create(ts *model.TreeState, m *model.FileMeta, oldPath string) error {
	if !x.enabled(model.EventCreate) {
		return nil
	}
	if _, err := x.tx().CreateEntry(ts.ID, m, x.event(model.EventCreate, m.Path, oldPath, ts.ID, "")); err != nil {
		return err
	}
	x.b.wrote()
	return nil
}

// missedMove looks for a live entry with the identity of m (found in tree
// t) whose path no longer holds it: the move event was missed (DESIGN §7.2
// step 3, §7.5). (dev, inode, kind) alone does not prove it is the same
// file: device numbers of anonymous-dev filesystems are recycled across
// mounts, inode numbers are reused, and a file with hard links has one
// entry per name. A candidate is therefore accepted only if
//
//   - it is not a tree root, and lies in t or in another tree verified
//     online with its recorded mount identity (an unmounted tree's paths
//     are missing because it is unmounted);
//   - for files (not directories), no pending job reports another fate of
//     its path (see departure): the move was missed, not reported;
//   - its birth time equals m's when both are known; without birth times,
//     rescans and live jobs for files with several links require equal
//     size and mtime unless a pending move leads the path here (an
//     unrelated file that got a freed inode is a deletion plus a
//     creation);
//   - its path verifiably no longer holds it on the same filesystem (see
//     oldPathGone);
//   - it is the only such candidate, or the only one in m's directory (see
//     pickMoved).
func (x *jobCtx) missedMove(t *treeConf, m *model.FileMeta) (*model.EntryState, error) {
	cands, err := x.tx().LiveEntriesByInode(m.Dev, m.Inode, m.Kind)
	if err != nil {
		return nil, err
	}
	var moved []*model.EntryState
	confirmed := map[int64]bool{} // entry id -> a pending move leads it here
	for _, c := range cands {
		cp := c.Meta.Path
		if cp == m.Path || store.IsUnder(m.Path, cp) || store.IsUnder(cp, m.Path) {
			continue
		}
		ct := x.snap.treeFor(cp)
		if ct == nil || cp == ct.root || ct.ignored(cp, c.Meta.Kind == model.KindDir) {
			continue
		}
		var here bool
		if m.Kind != model.KindDir {
			var elsewhere bool
			if elsewhere, here = x.departure(cp, m.Path, m.Nlink > c.Meta.Nlink); elsewhere {
				continue
			}
		}
		if !plausibleMove(&c.Meta, m, x.live, here) {
			continue
		}
		if ct != t {
			cts, err := x.b.tree(ct.root)
			if err != nil {
				return nil, err
			}
			if cts.Identity == nil {
				continue
			}
			if ok, err := x.check(cts, false); err != nil {
				return nil, err
			} else if !ok {
				continue
			}
		}
		gone, err := x.oldPathGone(ct, c, m)
		if err != nil {
			return nil, err
		}
		if gone {
			moved = append(moved, c)
			confirmed[c.EntryID] = here
		}
	}
	c := pickMoved(moved, m.Path)
	if c != nil && m.Kind != model.KindDir && !confirmed[c.EntryID] {
		if ok, err := x.settled(c.Meta.Path, m.Path, m.Nlink > c.Meta.Nlink); err != nil || !ok {
			return nil, err
		}
	}
	return c, nil
}

// settled lets a live job age to Options.MissedMoveSettle before a missed
// move of the file at cp to dst that no pending job confirms is accepted,
// and then looks at the pending jobs again: the jobs of operations right
// after this one ("ln a b; rm a" processed between the two) may not have
// been written yet. It reports whether the move still stands.
func (x *jobCtx) settled(cp, dst string, linked bool) (bool, error) {
	settle := x.ix.opt.MissedMoveSettle
	if !x.live || settle <= 0 || x.job.Time.IsZero() {
		return true, nil
	}
	// A job time in the future means the clock stepped back after the job
	// was written: its age is unknown. Waiting settle for each such job
	// would stall a whole backlog (one write transaction per missed move),
	// so it is not waited for.
	age := x.ix.opt.Now().Sub(x.job.Time)
	wait := settle - age
	if age < 0 || wait <= 0 {
		return true, nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-t.C:
	case <-x.ctx.Done():
		return false, x.ctx.Err()
	}
	elsewhere, _ := x.departure(cp, dst, linked)
	return !elsewhere, nil
}

// departure follows the pending jobs (queue order) that take a file away
// from the name cp: reports of what became of the name, whose departure
// was then not missed.
//
//   - a delete of the name (unlinked: "ln a b; rm a" is a link and an
//     unlink, not a rename), a move of another file onto it ("ln a b; mv x
//     a"), or a move of it or of a directory above it out of the trees:
//     elsewhere;
//   - a move of the name or of a directory above it to another path: the
//     name is followed there (later jobs about that path count). Reaching
//     dst, or the old path of the move job being applied (which took it
//     on to dst), is this very move, reported after a job that fanotify
//     resolved past it (§6.1): here. Ending anywhere else, back at cp
//     included (renameat2 RENAME_EXCHANGE is reported as two renames):
//     elsewhere ("ln a b; mv a c", "ln d/a b; mv d e").
//
// A fanotify delete of a directory above the name is elsewhere too
// (fanotify cannot report the children of a directory that is gone when
// its events are read; inotify reports every child, so its directory
// deletes do not count), unless the file was seen to arrive by a rename:
// the job being applied is a move to dst, or a pending move with an empty
// old path moved dst or a directory above it in. A move of the name with
// an empty new path whose destination the watcher did not see
// (model.ReasonDestinationUnknown) is no evidence only for a rescan job
// whose path is dst or above it, and only if the file gained no link
// (linked false): the rescan of a new directory it may have gone into.
// Otherwise it is a move out of the trees: elsewhere.
//
// When the job being applied is a move whose old path pending
// moves lead the name to, that decides first (followMoves): the file left
// through it, and later deletes of the name concern a later file.
//
// Other jobs (create, modify, attrib, close_write of the name) say nothing
// about where the file went. Neither is reported when no such job is
// pending: the move was missed.
func (x *jobCtx) departure(cp, dst string, linked bool) (elsewhere, here bool) {
	movedIn := x.live && x.job.Type == model.JobMove && x.job.Path == dst
	via := ""
	if movedIn {
		via = x.job.OldPath
	}
	if !movedIn {
		// dst arrived with a directory moved in from a vanished one
		// ("mv p/d q/d; rmdir p" read late by fanotify).
		for _, j := range x.ix.q.PendingDepartures(dst) {
			if j.Type == model.JobMove && j.OldPath == "" && j.Path != "" && store.IsUnder(dst, j.Path) {
				movedIn = true
				break
			}
		}
	}
	// An unpaired "moved from" may have gone into a new directory not
	// watched yet: only its rescan can find the file there, and a rename
	// adds no link ("ln a n/b; mv a /outside" does).
	unknownOK := x.job.Type == model.JobRescan && x.job.Path != "" && store.IsUnder(dst, x.job.Path) && !linked
	// The move job being applied precedes every pending job. If pending
	// moves lead cp to its old path (or to dst), the file left cp through
	// it, and pending deletes or overwrites of cp concern a later file at
	// that name: follow the moves alone first.
	if via != "" && x.followMoves(cp, dst, via) {
		return false, true
	}
	p, after, hops := cp, "", 0 // the name, the id of the move that took it there
	for {
		moved := false
		for _, j := range x.ix.q.PendingDepartures(p) {
			if j.ID <= after {
				continue
			}
			if j.Type == model.JobDelete {
				if j.Path == p {
					return true, false
				}
				// A directory above the name is removed: the file left it
				// before (fanotify cannot report the children of a
				// directory already gone when its events are read, so this
				// may be all that is reported of "rm -rf"). Unless this job
				// itself reports a rename into dst, the file was not seen
				// to arrive here by a rename.
				if j.Source == sourceFanotify && !movedIn {
					return true, false
				}
				continue
			}
			if j.Type != model.JobMove || j.OldPath == j.Path {
				continue
			}
			if j.OldPath != "" && store.IsUnder(p, j.OldPath) {
				if j.Path == "" {
					if j.Reason == model.ReasonDestinationUnknown && unknownOK {
						continue // renamed to where the watcher did not see: no evidence
					}
					return true, false
				}
				p, after, moved = j.Path+p[len(j.OldPath):], j.ID, true
				break
			}
			if j.Path == p {
				return true, false
			}
		}
		if !moved {
			return hops > 0, false
		}
		if p == dst || p == via {
			return false, true
		}
		if hops++; hops > maxDepartureHops {
			return true, false // too long a chain to follow: no guess
		}
	}
}

// followMoves reports whether the pending moves of the name cp or of
// directories above it, followed in queue order, lead it to dst or via.
func (x *jobCtx) followMoves(cp, dst, via string) bool {
	p, after := cp, ""
	for hops := 0; hops <= maxDepartureHops; hops++ {
		moved := false
		for _, j := range x.ix.q.PendingDepartures(p) {
			if j.ID <= after || j.Type != model.JobMove || j.OldPath == "" || j.Path == "" || j.OldPath == j.Path {
				continue
			}
			if store.IsUnder(p, j.OldPath) {
				p, after, moved = j.Path+p[len(j.OldPath):], j.ID, true
				break
			}
		}
		if !moved {
			return false
		}
		if p == dst || p == via {
			return true
		}
	}
	return false
}

// sourceFanotify is the Source of jobs written from fanotify events
// (watch.BackendFanotify): its deletes of a removed directory's children
// cannot be resolved and are not reported (DESIGN §6.1).
const sourceFanotify = "fanotify"

// maxDepartureHops bounds the pending moves followed for one name.
const maxDepartureHops = 64

// pickMoved returns the entry to continue at dst among the candidates whose
// paths lost the file: the only one, else the only one in dst's directory
// (a rename within the directory). Several names that vanished at once
// cannot be told apart and are not paired by guesswork.
func pickMoved(cands []*model.EntryState, dst string) *model.EntryState {
	if len(cands) == 1 {
		return cands[0]
	}
	var pick *model.EntryState
	for _, c := range cands {
		if path.Dir(c.Meta.Path) == path.Dir(dst) {
			if pick != nil {
				return nil
			}
			pick = c
		}
	}
	return pick
}

// plausibleMove reports whether the live entry state c and the fresh state
// m (same dev, inode and kind) can be the same file: equal birth times when
// both are known; otherwise any candidate for live jobs of directories and
// of files with one link, or when a pending move leads it here (here);
// equal size and mtime else (rescans, files with several links).
func plausibleMove(c, m *model.FileMeta, live, here bool) bool {
	if c.BtimeNs != nil && m.BtimeNs != nil {
		return *c.BtimeNs == *m.BtimeNs
	}
	if here || live && (m.Kind == model.KindDir || m.Nlink == 1) {
		return true
	}
	return c.Size == m.Size && c.MtimeNs == m.MtimeNs
}

// oldPathGone reports whether the path of candidate c (in tree ct) provably
// no longer holds c's file, on the filesystem c lives on:
//
//   - the path holds another file of the same filesystem; or
//   - the path does not exist and its nearest existing ancestor (within the
//     tree) is a directory on c's filesystem (not, e.g., the empty mount
//     point of an unmounted filesystem); or
//   - the same file answers at the path but the name is not in the
//     directory listing: on case-insensitive filesystems (vfat, exfat, CIFS,
//     casefold) a lookup of the old spelling finds the renamed file. For a
//     file with several links, another name answering is another link;
//     only a name in m's directory that equals m's name but for case is
//     looked up in the listing.
//
// Anything else (another filesystem there, errors) is not a proof.
func (x *jobCtx) oldPathGone(ct *treeConf, c *model.EntryState, m *model.FileMeta) (bool, error) {
	cp := c.Meta.Path
	bm, err := x.ix.opt.LstatBasic(cp)
	switch {
	case err == nil:
		if bm.Dev != c.Meta.Dev {
			return false, nil
		}
		if !sameIdentity(&c.Meta, bm) {
			return true, nil
		}
		if m.Kind != model.KindDir && m.Nlink != 1 &&
			(path.Dir(cp) != path.Dir(m.Path) || !strings.EqualFold(path.Base(cp), path.Base(m.Path))) {
			return false, nil // another link of the file: a real name
		}
		listed, err := x.listed(cp)
		return !listed, err
	case x.notExist(err):
		return x.vanishedOnDev(ct.root, cp, c.Meta.Dev)
	case isTransient(err):
		return false, err
	}
	return false, nil
}

// vanishedOnDev reports whether the nearest existing ancestor of the
// missing path p (up to the tree root) is a directory on device dev.
func (x *jobCtx) vanishedOnDev(root, p string, dev uint64) (bool, error) {
	for d := path.Dir(p); ; d = path.Dir(d) {
		bm, err := x.ix.opt.LstatBasic(d)
		switch {
		case err == nil:
			return bm.Kind == model.KindDir && bm.Dev == dev, nil
		case isTransient(err):
			return false, err
		case !x.notExist(err):
			return false, nil
		}
		if d == root || d == "/" || d == "." {
			return false, nil
		}
	}
}

// listed reports whether the base name of p is in its parent's directory
// listing, byte for byte. When the listing cannot be read the name counts as
// listed (nothing is proven).
func (x *jobCtx) listed(p string) (bool, error) {
	ents, err := x.ix.readDir(path.Dir(p))
	if err != nil {
		if isTransient(err) {
			return true, err
		}
		return true, nil
	}
	name := path.Base(p)
	for _, de := range ents {
		if de.Name() == name {
			return true, nil
		}
	}
	return false, nil
}

// moveInto moves the live entry c (found by identity) to m.Path and records
// m as its state.
func (x *jobCtx) moveInto(t *treeConf, ts *model.TreeState, c *model.EntryState, m *model.FileMeta) error {
	tx := x.tx()
	oldPath := c.Meta.Path
	if !x.enabled(model.EventMove) {
		// Moves are not recorded: the old entry is deleted (its path was
		// verified not to hold it any more) and a new entry created here.
		if x.enabled(model.EventDelete) {
			if ct := x.snap.treeFor(oldPath); ct != nil {
				cts, err := x.b.tree(ct.root)
				if err != nil {
					return err
				}
				ok, err := x.deletionAllowed(cts)
				if err != nil {
					return err
				}
				if ok {
					ev := x.event(model.EventDelete, oldPath, "", cts.ID, "moved to "+m.Path)
					if _, err := x.tx().MarkDeleted(c.EntryID, ev.TimeNs, ev, c.Meta.Kind == model.KindDir); err != nil {
						return err
					}
					x.b.wrote()
				}
			}
		}
		if err := x.create(ts, m, ""); err != nil {
			return err
		}
		if x.live && m.Kind == model.KindDir {
			return x.rescanMoved(t, ts, m.Path, "moved in")
		}
		return nil
	}
	detail := "missed move"
	if !x.live {
		detail = "rescan"
	}
	// Live entries below the destination (e.g. recorded from events whose
	// paths were resolved after the rename) are kept; only those that a
	// moved descendant would replace must be resolved first.
	cols, err := tx.MoveCollisions(oldPath, m.Path)
	if err != nil {
		return err
	}
	if len(cols) > 0 {
		ok, err := x.deletionAllowed(ts)
		if err != nil {
			return err
		}
		if !ok || !x.enabled(model.EventDelete) {
			return x.create(ts, m, "")
		}
		if done, err := x.resolveCollisions(ts, cols); err != nil || !done {
			return err
		}
	}
	ev := x.event(model.EventMove, m.Path, oldPath, ts.ID, detail)
	if err := x.tx().MovePath(c.EntryID, m.Path, ev.TimeNs, ev); err != nil {
		return err
	}
	x.b.wrote()
	if err := x.reviseMoved(c.EntryID, &c.Meta, m); err != nil {
		return err
	}
	if x.live && m.Kind == model.KindDir {
		// Reconcile the moved subtree (a rescan walks into it anyway).
		return x.rescanMoved(t, ts, m.Path, detail)
	}
	return nil
}

// resolveCollisions settles the pairs of live entries that would take the
// same path when a directory is moved (store.MoveCollisions): the one whose
// identity is on disk at that path stays, the other is marked deleted with
// a delete event. When the disk holds neither, the occupant goes and the
// moved entry is reconciled by the rescan of the moved directory. done is
// false when the disk could not be examined (the move must not be applied).
// The caller checked deletionAllowed.
func (x *jobCtx) resolveCollisions(ts *model.TreeState, cols []store.Collision) (done bool, err error) {
	for _, c := range cols {
		// An earlier (recursive) resolution may have removed either.
		mv, err := x.tx().LiveEntryByID(c.Moving.EntryID)
		if err != nil {
			return false, err
		}
		occ, err := x.tx().LiveEntryByID(c.Occupant.EntryID)
		if err != nil {
			return false, err
		}
		if mv == nil || occ == nil {
			continue
		}
		bm, res, err := x.lstatBasicIn(ts, occ.Meta.Path)
		if err != nil || res == statUnreachable || res == statFailed {
			return false, err
		}
		loser, detail := occ, "superseded by "+mv.Meta.Path
		if res == statFound && sameIdentity(&occ.Meta, bm) && !sameIdentity(&mv.Meta, bm) {
			loser, detail = mv, "replaced by "+occ.Meta.Path
		}
		ev := x.event(model.EventDelete, loser.Meta.Path, "", ts.ID, detail)
		if _, err := x.tx().MarkDeleted(loser.EntryID, ev.TimeNs, ev, loser.Meta.Kind == model.KindDir); err != nil {
			return false, err
		}
		x.b.wrote()
	}
	return true, nil
}

// reviseMoved folds the fresh state m of a just-moved entry into the move
// version (one event, one version).
func (x *jobCtx) reviseMoved(entryID int64, before, m *model.FileMeta) error {
	e, err := x.tx().LiveEntryByID(entryID)
	if err != nil || e == nil {
		return err
	}
	mask := diffMask(before, m) &^ (model.ChangeName | model.ChangePath)
	return x.tx().ReviseCurrentVersion(e, m, mask)
}

// ---- delete ----

// applyDelete handles a delete job (DESIGN §7.3).
func (x *jobCtx) applyDelete(p string) error {
	t := x.snap.treeFor(p)
	if t == nil {
		return nil
	}
	ts, err := x.b.tree(t.root)
	if err != nil {
		return err
	}
	if err := x.syncDev(ts); err != nil {
		return err
	}
	m, err := x.ix.opt.Lstat(p)
	switch {
	case err == nil:
		// It exists again: handle as a creation.
		if t.ignored(p, m.Kind == model.KindDir) {
			return nil
		}
		if err := x.noteReachable(ts); err != nil {
			return err
		}
		return x.observe(t, ts, m, model.JobCreate, "")
	case x.unavailable(err):
		return x.markOffline(ts, err.Error())
	case isTransient(err):
		return err
	case !x.notExist(err):
		x.ix.log.Warn("cannot examine deleted path", "path", p, "err", err)
		return nil
	}
	tx := x.tx()
	e, err := tx.LiveEntryByPath(p)
	if err != nil {
		return err
	}
	isDir := x.isDirHint()
	if e != nil {
		isDir = e.Meta.Kind == model.KindDir
	}
	if t.ignored(p, isDir) || !x.enabled(model.EventDelete) {
		return nil
	}
	stale := false
	if e == nil {
		if stale, err = x.hasLiveUnder(p); err != nil || !stale {
			return err
		}
	}
	// The parent must be reachable (or gone itself) on an online tree.
	if p != t.root {
		if _, perr := x.ix.opt.LstatBasic(path.Dir(p)); perr != nil && !x.notExist(perr) {
			if x.unavailable(perr) {
				return x.markOffline(ts, perr.Error())
			}
			x.ix.log.Warn("parent of deleted path not accessible, not recording the deletion", "path", p, "err", perr)
			return nil
		}
	}
	ok, err := x.deletionAllowed(ts)
	if err != nil || !ok {
		return err
	}
	ev := x.event(model.EventDelete, p, "", ts.ID, "")
	if e != nil {
		_, err = tx.MarkDeleted(e.EntryID, ev.TimeNs, ev, isDir)
	} else {
		_, err = tx.MarkDeletedUnder(p, ev.TimeNs, ev)
	}
	if err == nil {
		x.b.wrote()
	}
	return err
}

// ---- move ----

// moveSide resolves one side of a move to its tree (nil when the path is
// empty, outside every tree, in the data dir or ignored).
func (x *jobCtx) moveSide(p string, isDir bool) *treeConf {
	t := x.snap.treeFor(p)
	if t == nil || t.ignored(p, isDir) {
		return nil
	}
	return t
}

// applyMove handles a move job (DESIGN §7.4).
func (x *jobCtx) applyMove(oldP, newP string) error {
	// Old side: the live entry at the old path.
	var e *model.EntryState
	ot := x.snap.treeFor(oldP)
	var ots *model.TreeState
	if ot != nil {
		var err error
		if ots, err = x.b.tree(ot.root); err != nil {
			return err
		}
		if err := x.syncDev(ots); err != nil {
			return err
		}
		if e, err = x.tx().LiveEntryByPath(oldP); err != nil {
			return err
		}
		isDir := x.isDirHint()
		if e != nil {
			isDir = e.Meta.Kind == model.KindDir
		}
		if ot.ignored(oldP, isDir) {
			ot, ots, e = nil, nil, nil
		}
	}
	// New side: what is there now.
	var m *model.FileMeta
	nt := x.snap.treeFor(newP)
	var nts *model.TreeState
	if nt != nil {
		var err error
		if nts, err = x.b.tree(nt.root); err != nil {
			return err
		}
		if err := x.syncDev(nts); err != nil {
			return err
		}
		var res statResult
		m, res, err = x.lstatIn(nts, newP)
		if err != nil || res == statUnreachable {
			return err
		}
		isDir := x.isDirHint()
		switch {
		case m != nil:
			isDir = m.Kind == model.KindDir
		case e != nil:
			isDir = e.Meta.Kind == model.KindDir
		}
		if nt.ignored(newP, isDir) {
			nt, nts, m = nil, nil, nil
		}
	}
	if m != nil {
		if err := x.noteReachable(nts); err != nil {
			return err
		}
	}

	switch {
	case ot == nil && nt == nil:
		return nil
	case nt == nil:
		return x.moveOut(ots, e, oldP, newP)
	case ot == nil || e == nil:
		if ot != nil && e == nil {
			// Unknown at the old path; stale descendants there are gone.
			if err := x.dropStaleUnder(ots, oldP, newP); err != nil {
				return err
			}
		}
		return x.moveIn(nt, nts, m, oldP)
	}
	if oldP == newP {
		if m == nil {
			return nil
		}
		return x.observe(nt, nts, m, model.JobAttrib, "")
	}
	return x.moveWithin(ots, nt, nts, e, m, oldP, newP)
}

// moveWithin moves the live entry e from oldP to newP (both observed).
//
// The job is applied against the filesystem as it is now, which may be
// ahead of the job: the entry's file may have moved on, the old path may
// hold a new file (log rotation), the destination's previous file may have
// been swapped to the old path (renameat2 RENAME_EXCHANGE), and events
// resolved after the rename may already have put entries below the
// destination. The identities on disk decide; a directory that was really
// moved to newP is reconciled by a rescan of newP afterwards, which also
// picks up children created or modified just before the rename (their
// jobs, naming the old path, found nothing).
func (x *jobCtx) moveWithin(ots *model.TreeState, nt *treeConf, nts *model.TreeState, e *model.EntryState, m *model.FileMeta, oldP, newP string) error {
	if !x.enabled(model.EventMove) {
		// Recorded as deletion + creation.
		if x.enabled(model.EventDelete) {
			ok, err := x.deletionAllowed(ots)
			if err != nil {
				return err
			}
			if ok {
				ev := x.event(model.EventDelete, oldP, "", ots.ID, "moved to "+newP)
				if _, err := x.tx().MarkDeleted(e.EntryID, ev.TimeNs, ev, e.Meta.Kind == model.KindDir); err != nil {
					return err
				}
				x.b.wrote()
			}
		}
		if m == nil {
			return nil
		}
		if err := x.observe(nt, nts, m, model.JobCreate, oldP); err != nil {
			return err
		}
		if m.Kind == model.KindDir {
			return x.rescanMoved(nt, nts, m.Path, "moved in")
		}
		return nil
	}
	tx := x.tx()
	dst, err := tx.LiveEntryByPath(newP)
	if err != nil {
		return err
	}
	same := m != nil && sameIdentity(&e.Meta, m)
	if !same && m != nil {
		// The destination holds another file. If the entry's own file is
		// still at the old path, this move is already accounted for (second
		// half of an exchange) or the entry describes a newer file at the
		// old path (the moved file's entry was replaced before this job);
		// likewise if the destination's entry describes what is there.
		// Record what the destination holds now instead.
		bm, res, err := x.lstatBasicIn(ots, oldP)
		if err != nil || res == statUnreachable {
			return err
		}
		atOld := res == statFound && sameIdentity(&e.Meta, bm)
		if atOld || (dst != nil && sameIdentity(&dst.Meta, m)) {
			if err := x.refresh(nt, nts, m); err != nil {
				return err
			}
			if !atOld {
				return nil
			}
			// The entry stays; its state may be incomplete (e.g. the
			// content skipped by the first half of an exchange because
			// this job was pending).
			mo, res, err := x.lstatIn(ots, oldP)
			if err != nil || res != statFound {
				return err
			}
			if ot := x.snap.treeFor(oldP); ot != nil {
				return x.refresh(ot, ots, mo)
			}
			return nil
		}
		tx = x.tx()
	}
	if same && dst != nil {
		// renameat2(RENAME_EXCHANGE): the destination's file is now at the
		// old path.
		bm, res, err := x.lstatBasicIn(ots, oldP)
		if err != nil || res == statUnreachable {
			return err
		}
		if res == statFound && sameIdentity(&dst.Meta, bm) && dst.Meta.Kind == e.Meta.Kind {
			return x.exchange(ots, nt, nts, e, dst, m, oldP, newP)
		}
	}
	if same {
		if err := x.content(m, &e.Meta); err != nil {
			return err
		}
		// content may have committed and reopened the transaction.
		tx = x.tx()
	}
	cols, err := tx.MoveCollisions(oldP, newP)
	if err != nil {
		return err
	}
	if dst != nil || len(cols) > 0 {
		if !x.enabled(model.EventDelete) {
			// The destination entries cannot be removed: record the new
			// state as a new version of it; the source entry stays.
			if m == nil {
				return nil
			}
			return x.observe(nt, nts, m, model.JobCreate, oldP)
		}
		ok, err := x.deletionAllowed(nts)
		if err != nil || !ok {
			return err
		}
		if dst != nil {
			// Overwritten by the rename. Not recursively: a directory can
			// only be overwritten when it is empty, so live entries below
			// it are leftovers or, more likely, files of the moved
			// directory recorded at their new paths already; the
			// collisions and the rescan below sort them out.
			ev := x.event(model.EventDelete, newP, "", nts.ID, "overwritten by "+oldP)
			if _, err := tx.MarkDeleted(dst.EntryID, ev.TimeNs, ev, false); err != nil {
				return err
			}
			x.b.wrote()
		}
		if done, err := x.resolveCollisions(nts, cols); err != nil || !done {
			return err
		}
	}
	ev := x.event(model.EventMove, newP, oldP, nts.ID, "")
	if err := x.tx().MovePath(e.EntryID, newP, ev.TimeNs, ev); err != nil {
		return err
	}
	x.b.wrote()
	if !same {
		// The file moved on (or was deleted) after the rename: later jobs
		// account for it.
		x.ix.log.Debug("move destination does not hold the moved file now", "path", newP)
		return nil
	}
	if err := x.reviseMoved(e.EntryID, &e.Meta, m); err != nil {
		return err
	}
	if m.Kind == model.KindDir {
		return x.rescanMoved(nt, nts, newP, "moved")
	}
	return nil
}

// exchange applies renameat2(RENAME_EXCHANGE) of oldP and newP: e (at oldP)
// is now at newP (m) and dst (at newP) at oldP. Both entries keep their
// history; the kernel reports the exchange as two renames, and the second
// one finds both entries in place already.
func (x *jobCtx) exchange(ots *model.TreeState, nt *treeConf, nts *model.TreeState, e, dst *model.EntryState, m *model.FileMeta, oldP, newP string) error {
	mo, res, err := x.lstatIn(ots, oldP)
	if err != nil || res != statFound {
		return err
	}
	if !sameIdentity(&dst.Meta, mo) {
		return nil // changed again meanwhile: later jobs account for it
	}
	if err := x.content(m, &e.Meta); err != nil {
		return err
	}
	if err := x.content(mo, &dst.Meta); err != nil {
		return err
	}
	evE := x.event(model.EventMove, newP, oldP, nts.ID, "exchange")
	evD := x.event(model.EventMove, oldP, newP, ots.ID, "exchange")
	if err := x.tx().ExchangePaths(e.EntryID, dst.EntryID, evE.TimeNs, evE, evD); err != nil {
		return err
	}
	x.b.wrote()
	if err := x.reviseMoved(e.EntryID, &e.Meta, m); err != nil {
		return err
	}
	if err := x.reviseMoved(dst.EntryID, &dst.Meta, mo); err != nil {
		return err
	}
	if m.Kind != model.KindDir {
		return nil
	}
	if err := x.rescanMoved(nt, nts, newP, "exchanged"); err != nil {
		return err
	}
	if ot := x.snap.treeFor(oldP); ot != nil {
		return x.rescanMoved(ot, ots, oldP, "exchanged")
	}
	return nil
}

// refresh records the current state m of a path unless its live entry
// already describes it.
func (x *jobCtx) refresh(t *treeConf, ts *model.TreeState, m *model.FileMeta) error {
	e, err := x.tx().LiveEntryByPath(m.Path)
	if err != nil {
		return err
	}
	if e != nil && quickEqual(&e.Meta, m) && !x.contentMissing(&e.Meta) {
		return nil
	}
	return x.observe(t, ts, m, "", "")
}

// moveOut handles an entry moved out of the observed area: it is deleted
// (with event type move, path = destination).
func (x *jobCtx) moveOut(ots *model.TreeState, e *model.EntryState, oldP, newP string) error {
	if !x.enabled(model.EventDelete) {
		return nil
	}
	if e == nil {
		return x.dropStaleUnder(ots, oldP, newP)
	}
	bm, err := x.ix.opt.LstatBasic(oldP)
	switch {
	case err == nil:
		if sameIdentity(&e.Meta, bm) {
			return nil // it is still (or again) there
		}
	case x.unavailable(err):
		return x.markOffline(ots, err.Error())
	case isTransient(err):
		return err
	case !x.notExist(err):
		x.ix.log.Warn("cannot examine moved path", "path", oldP, "err", err)
		return nil
	}
	ok, err := x.deletionAllowed(ots)
	if err != nil || !ok {
		return err
	}
	ev := x.moveOutEvent(ots, oldP, newP)
	if _, err := x.tx().MarkDeleted(e.EntryID, ev.TimeNs, ev, e.Meta.Kind == model.KindDir); err != nil {
		return err
	}
	x.b.wrote()
	return nil
}

func (x *jobCtx) moveOutEvent(ots *model.TreeState, oldP, newP string) *model.EventRecord {
	if x.enabled(model.EventMove) {
		return x.event(model.EventMove, newP, oldP, ots.ID, "moved out")
	}
	return x.event(model.EventDelete, oldP, "", ots.ID, "moved out")
}

// dropStaleUnder deletes live entries below oldP that have no entry of
// their own at oldP, after a move away from oldP.
func (x *jobCtx) dropStaleUnder(ots *model.TreeState, oldP, newP string) error {
	if !x.enabled(model.EventDelete) {
		return nil
	}
	stale, err := x.hasLiveUnder(oldP)
	if err != nil || !stale {
		return err
	}
	if _, err := x.ix.opt.LstatBasic(oldP); err == nil || !x.notExist(err) {
		return nil
	}
	ok, err := x.deletionAllowed(ots)
	if err != nil || !ok {
		return err
	}
	if _, err := x.tx().MarkDeletedUnder(oldP, x.eventTime(), x.moveOutEvent(ots, oldP, newP)); err != nil {
		return err
	}
	x.b.wrote()
	return nil
}

// moveIn handles an entry moved into the observed area: like a creation,
// and directories get a subtree scan.
func (x *jobCtx) moveIn(nt *treeConf, nts *model.TreeState, m *model.FileMeta, oldP string) error {
	if m == nil {
		return nil // already gone again
	}
	if err := x.observe(nt, nts, m, model.JobCreate, oldP); err != nil {
		return err
	}
	if m.Kind == model.KindDir {
		return x.rescanMoved(nt, nts, m.Path, "moved in")
	}
	return nil
}

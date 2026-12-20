package indexer

import (
	"strings"

	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/store"
)

// unseenEntry is a live entry whose path was found missing during a scan.
// It is deleted at the end of the scan if it is still live at that path,
// the path is still missing, and the tree is verifiably online.
type unseenEntry struct {
	id   int64
	path string
}

// scanner reconciles a subtree with the database (DESIGN §7.5).
type scanner struct {
	x       *jobCtx // live == false
	t       *treeConf
	ts      *model.TreeState
	start   string
	rootDev uint64

	aborted    string   // why deletions are disabled for this scan ("" = allowed)
	protected  []string // paths whose subtrees must not lose entries
	unseen     []unseenEntry
	staleUnder bool // start path missing without an entry: drop its descendants

	dirs map[uint64]bool // inodes of directories walked (bind mount loop guard)

	visited, changed, deleted int
}

// applyRescan handles a rescan job.
func (x *jobCtx) applyRescan(p string) error {
	t := x.snap.treeFor(p)
	if t == nil {
		x.ix.log.Debug("rescan outside the observed trees", "path", p)
		return nil
	}
	if t.ignored(p, true) {
		return nil
	}
	ts, err := x.b.tree(t.root)
	if err != nil {
		return err
	}
	detail := "rescan"
	if x.job.Reason != "" {
		detail += ": " + x.job.Reason
	}
	return x.rescan(t, ts, p, detail)
}

// rescan walks the subtree at p (inside tree t) and records every
// difference with the database. detail is stored in the events.
func (x *jobCtx) rescan(t *treeConf, ts *model.TreeState, p, detail string) error {
	x.scanned = append(x.scanned, p)
	sx := *x
	sx.live = false
	sx.scanDetail = detail
	s := &scanner{x: &sx, t: t, ts: ts, start: p, dirs: map[uint64]bool{}}
	x.ix.setScanning(p)
	defer x.ix.setScanning("")
	return s.run()
}

// rescanMoved rescans the subtree p after a move (moved in, moved within
// the trees, found by a missed move), unless this job rescanned it (or an
// ancestor) already.
func (x *jobCtx) rescanMoved(t *treeConf, ts *model.TreeState, p, detail string) error {
	for _, q := range x.scanned {
		if store.IsUnder(p, q) {
			return nil
		}
	}
	return x.rescan(t, ts, p, detail)
}

func (s *scanner) run() error {
	x, ix := s.x, s.x.ix
	ok, err := x.check(s.ts, true)
	if err != nil || !ok {
		if err == nil {
			ix.log.Info("tree not available, rescan skipped", "tree", s.t.root, "path", s.start)
		}
		return err
	}
	if s.ts.State == model.TreeOffline && strings.HasPrefix(s.ts.StateReason, indexerReason) {
		if s.start == s.t.root {
			if err := x.markOnline(s.ts, s.ts.Identity, "tree reachable again"); err != nil {
				return err
			}
		} else if err := x.noteReachable(s.ts); err != nil {
			return err
		}
	}
	rootGone := false
	rm, err := ix.opt.LstatBasic(s.t.root)
	switch {
	case err == nil:
		s.rootDev = rm.Dev
		if err := x.syncDev(s.ts); err != nil {
			return err
		}
	case x.notExist(err):
		rootGone = true // check() said: deleted on the expected mount
	case x.unavailable(err):
		return x.markOffline(s.ts, err.Error())
	case isTransient(err):
		return err
	default:
		ix.log.Warn("cannot examine tree root, rescan skipped", "tree", s.t.root, "err", err)
		return nil
	}

	tx := x.tx()
	prev, err := tx.LiveEntryByPath(s.start)
	if err != nil {
		return err
	}
	var stack []string
	if rootGone {
		if prev != nil {
			s.unseen = append(s.unseen, unseenEntry{prev.EntryID, s.start})
		} else {
			s.staleUnder = true
		}
	} else {
		descend, present, err := s.entry(s.start, prev)
		if err != nil {
			return err
		}
		switch {
		case descend:
			stack = append(stack, s.start)
		case !present && prev != nil:
			s.unseen = append(s.unseen, unseenEntry{prev.EntryID, s.start})
		case !present:
			s.staleUnder = true
		}
	}
	for len(stack) > 0 {
		if err := x.ctx.Err(); err != nil {
			return err
		}
		d := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		sub, err := s.dir(d)
		if err != nil {
			return err
		}
		// Push in reverse so that directories are visited in name order.
		for i := len(sub) - 1; i >= 0; i-- {
			stack = append(stack, sub[i])
		}
	}
	if err := s.sweepOrphans(); err != nil {
		return err
	}
	if err := s.deleteUnseen(); err != nil {
		return err
	}
	if s.start == s.t.root && s.aborted == "" {
		if err := x.tx().SetTreeScanned(s.ts.ID, ix.opt.Now().UnixNano()); err != nil {
			return err
		}
	}
	ix.log.Info("rescan finished", "path", s.start, "visited", s.visited, "changed", s.changed,
		"deleted", s.deleted, "deletions_skipped", s.aborted)
	return nil
}

// abort disables deletions for the rest of the scan.
func (s *scanner) abort(reason string) {
	if s.aborted == "" {
		s.aborted = reason
		s.x.ix.log.Warn("rescan: errors while walking, deletions disabled", "path", s.start, "reason", reason)
	}
}

func (s *scanner) protect(p string) { s.protected = append(s.protected, p) }

func (s *scanner) isProtected(p string) bool {
	for _, q := range s.protected {
		if store.IsUnder(p, q) {
			return true
		}
	}
	return false
}

func childPath(dir, name string) string {
	if dir == "/" {
		return "/" + name
	}
	return dir + "/" + name
}

// maybeFlush commits periodically during a scan.
func (s *scanner) maybeFlush() error {
	b := s.x.b
	if b.writes >= s.x.ix.opt.ScanBatch || b.age() >= scanFlushInterval {
		return b.flush()
	}
	return nil
}

// dir compares the listing of directory d with its live children in the
// database and returns the subdirectories to descend into.
func (s *scanner) dir(d string) ([]string, error) {
	x := s.x
	ents, err := x.ix.readDir(d)
	if err != nil {
		switch {
		case x.notExist(err):
			// Vanished during the walk: verified again at the end.
			if e, lerr := x.tx().LiveEntryByPath(d); lerr != nil {
				return nil, lerr
			} else if e != nil {
				s.unseen = append(s.unseen, unseenEntry{e.EntryID, d})
			}
		case x.unavailable(err):
			s.abort(err.Error())
			s.protect(d)
		case isTransient(err):
			return nil, err
		default:
			// Unreadable (EACCES, ...): its children are never deleted.
			x.ix.log.Warn("rescan: cannot read directory", "path", d, "err", err)
			s.protect(d)
		}
		return nil, nil
	}
	kids, err := x.tx().LiveEntriesIn(d)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]*model.EntryState, len(kids))
	for _, k := range kids {
		byName[k.Meta.Name] = k
	}
	present := make(map[string]bool, len(ents))
	var sub []string
	for _, de := range ents {
		if err := x.ctx.Err(); err != nil {
			return nil, err
		}
		name := de.Name()
		child := childPath(d, name)
		descend, here, err := s.entry(child, byName[name])
		if err != nil {
			return nil, err
		}
		present[name] = here
		if descend {
			sub = append(sub, child)
		}
		if err := s.maybeFlush(); err != nil {
			return nil, err
		}
	}
	for _, k := range kids {
		if !present[k.Meta.Name] {
			s.unseen = append(s.unseen, unseenEntry{k.EntryID, k.Meta.Path})
		}
	}
	return sub, nil
}

// entry examines one path; prev is its live entry (if any). It reports
// whether to descend into it and whether it is present (anything that is
// not proven missing counts as present).
func (s *scanner) entry(p string, prev *model.EntryState) (descend, present bool, err error) {
	x := s.x
	if x.snap.inDataDir(p) {
		s.protect(p)
		return false, true, nil
	}
	bm, err := x.ix.opt.LstatBasic(p)
	if err != nil {
		return s.statFailed(p, err)
	}
	isDir := bm.Kind == model.KindDir
	if s.t.ignored(p, isDir) {
		return false, true, nil // out of scope: its entries stay as they are
	}
	if bm.Dev != s.rootDev {
		// Another filesystem mounted inside the tree: not crossed.
		x.ix.log.Debug("rescan: not crossing into another filesystem", "path", p)
		s.protect(p)
		return false, true, nil
	}
	if isDir {
		// A directory seen twice on the same device is a bind mount of
		// part of the tree into itself (or was moved during the walk):
		// do not walk it again.
		if s.dirs[bm.Inode] {
			x.ix.log.Debug("rescan: directory already visited (bind mount?)", "path", p)
			s.protect(p)
			return false, true, nil
		}
		s.dirs[bm.Inode] = true
	}
	s.visited++
	if prev != nil && quickEqual(&prev.Meta, bm) && !s.contentMissing(&prev.Meta) {
		return isDir, true, nil
	}
	m, err := x.ix.opt.Lstat(p)
	if err != nil {
		return s.statFailed(p, err)
	}
	if m.Dev != s.rootDev || m.Kind == model.KindDir && s.t.ignored(p, true) {
		s.protect(p)
		return false, true, nil
	}
	s.changed++
	if err := x.observe(s.t, s.ts, m, "", ""); err != nil {
		return false, true, err
	}
	if s.ts.State == model.TreeOffline {
		s.abort("tree went offline during the scan")
	}
	return m.Kind == model.KindDir, true, nil
}

// contentMissing reports whether an unchanged regular file still lacks
// its hash (e.g. it was being written when it was last examined, or the
// algorithm changed), so that the scan fills it in.
func (s *scanner) contentMissing(prev *model.FileMeta) bool { return s.x.contentMissing(prev) }

// contentMissing reports whether the recorded state prev of a regular file
// lacks a hash that the configuration asks for.
func (x *jobCtx) contentMissing(prev *model.FileMeta) bool {
	snap := x.snap
	if prev.Kind != model.KindFile || snap.hasher == nil || (snap.hashMax > 0 && prev.Size > snap.hashMax) {
		return false
	}
	return prev.Hash == "" || prev.HashAlgo != snap.hasher.Algo()
}

func (s *scanner) statFailed(p string, err error) (descend, present bool, _ error) {
	x := s.x
	switch {
	case x.notExist(err):
		return false, false, nil
	case x.unavailable(err):
		s.abort(err.Error())
	case isTransient(err):
		return false, true, err
	default:
		x.ix.log.Warn("rescan: cannot examine path", "path", p, "err", err)
	}
	s.protect(p)
	return false, true, nil
}

// sweepOrphans finds live entries below the start whose parent directory
// has no live entry (unreachable by the listing comparison) and that no
// longer exist.
func (s *scanner) sweepOrphans() error {
	x := s.x
	return x.tx().LiveOrphansUnder(s.start, func(e *model.EntryState) error {
		p := e.Meta.Path
		if s.isProtected(p) || x.snap.inDataDir(p) || s.t.ignored(p, e.Meta.Kind == model.KindDir) {
			return nil
		}
		_, err := x.ix.opt.LstatBasic(p)
		switch {
		case err == nil:
		case x.notExist(err):
			s.unseen = append(s.unseen, unseenEntry{e.EntryID, p})
		case x.unavailable(err):
			s.abort(err.Error())
		case isTransient(err):
			return err
		}
		return nil
	})
}

// deleteUnseen marks the entries not found by the walk deleted, provided
// nothing went wrong during the walk and the tree is verifiably online now.
func (s *scanner) deleteUnseen() error {
	x, ix := s.x, s.x.ix
	if len(s.unseen) == 0 && !s.staleUnder {
		return nil
	}
	if s.aborted != "" {
		ix.log.Warn("rescan: not recording deletions", "path", s.start, "candidates", len(s.unseen), "reason", s.aborted)
		return nil
	}
	if !x.enabled(model.EventDelete) {
		return nil
	}
	verify := func() (bool, error) {
		ok, err := x.check(s.ts, true)
		if err == nil && !ok {
			s.abort("tree not available at the end of the scan")
			ix.log.Warn("rescan: tree not available, not recording deletions", "path", s.start)
		}
		return ok, err
	}
	if ok, err := verify(); err != nil || !ok {
		return err
	}
	for _, u := range s.unseen {
		if err := x.ctx.Err(); err != nil {
			return err
		}
		e, err := x.tx().LiveEntryByID(u.id)
		if err != nil {
			return err
		}
		if e == nil || e.Meta.Path != u.path {
			continue // deleted with an ancestor, or moved meanwhile
		}
		_, err = ix.opt.LstatBasic(u.path)
		switch {
		case err == nil:
			// Exists (again) - unless only a case-insensitive lookup finds
			// it under another spelling (vfat, exfat, CIFS, casefold): the
			// directory listing is authoritative.
			if listed, err := x.listed(u.path); err != nil {
				return err
			} else if listed {
				continue
			}
		case x.unavailable(err):
			s.abort(err.Error())
			return x.markOffline(s.ts, err.Error())
		case isTransient(err):
			return err
		case !x.notExist(err):
			continue
		}
		ev := x.event(model.EventDelete, u.path, "", s.ts.ID, "")
		n, err := x.tx().MarkDeleted(u.id, ev.TimeNs, ev, e.Meta.Kind == model.KindDir)
		if err != nil {
			return err
		}
		s.deleted += n
		x.b.wrote()
		if x.b.writes >= ix.opt.ScanBatch {
			if err := x.b.flush(); err != nil {
				return err
			}
			if ok, err := verify(); err != nil || !ok {
				return err
			}
		}
	}
	if s.staleUnder {
		stale, err := x.hasLiveUnder(s.start)
		if err != nil {
			return err
		}
		if _, serr := ix.opt.LstatBasic(s.start); stale && x.notExist(serr) {
			ev := x.event(model.EventDelete, s.start, "", s.ts.ID, "")
			n, err := x.tx().MarkDeletedUnder(s.start, ev.TimeNs, ev)
			if err != nil {
				return err
			}
			s.deleted += n
			x.b.wrote()
		}
	}
	return nil
}

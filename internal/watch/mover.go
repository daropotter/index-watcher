package watch

import (
	"strings"
	"time"

	"github.com/daropotter/index-watcher/internal/model"
)

// mover keeps raw events in order while "moved from" events wait for their
// "moved to" partner (DESIGN §6.1). An unpaired "moved from" holds back all
// later events until it is paired or times out, so that the indexer never
// sees, e.g., the creation of a new file named like a moved-out one before
// the move itself (which would delete the new entry).
//
// It is not safe for concurrent use; each backend uses it from its reader
// goroutine.
type mover struct {
	window time.Duration
	queue  []*moveSlot
}

type moveSlot struct {
	ev       RawEvent
	oldRoot  string // moves: the tree of ev.OldPath (ev.Root is that of ev.Path)
	cookie   string
	pending  bool
	deadline time.Time
}

func newMover(window time.Duration) *mover { return &mover{window: window} }

// add appends a regular event.
func (m *mover) add(ev RawEvent) { m.queue = append(m.queue, &moveSlot{ev: ev}) }

// addMove appends a complete move; oldRoot is the tree of ev.OldPath.
func (m *mover) addMove(ev RawEvent, oldRoot string) {
	m.queue = append(m.queue, &moveSlot{ev: ev, oldRoot: oldRoot})
}

// from appends a "moved from" for old (in root) that waits for a partner.
func (m *mover) from(cookie, old, root string, isDir *bool, source string, now time.Time) {
	m.queue = append(m.queue, &moveSlot{
		ev:       RawEvent{Type: model.JobMove, OldPath: old, Root: root, IsDir: isDir, Source: source},
		oldRoot:  root,
		cookie:   cookie,
		pending:  true,
		deadline: now.Add(m.window),
	})
}

// to handles a "moved to" for newPath. If a pending "moved from" with the
// same cookie exists, it is completed in place (keeping its position) and
// its old path is returned with ok = true. Otherwise a move-in event (empty
// old path) is appended.
func (m *mover) to(cookie, newPath, root string, isDir *bool, source string) (old string, ok bool) {
	for _, s := range m.queue {
		if s.pending && s.cookie == cookie {
			s.pending = false
			s.ev.Path = newPath
			if s.ev.Root == "" || root != "" {
				s.ev.Root = root
			}
			if s.ev.IsDir == nil {
				s.ev.IsDir = isDir
			}
			return s.ev.OldPath, true
		}
	}
	m.add(RawEvent{Type: model.JobMove, Path: newPath, Root: root, IsDir: isDir, Source: source})
	return "", false
}

// len is the number of queued events (a position for unapplyDirRenames).
func (m *mover) len() int { return len(m.queue) }

// dirRename is a directory rename within the observed area.
type dirRename struct{ oldPath, newPath, oldRoot string }

// unapply maps p, a path observed after the rename, to where the same
// object was before it: paths strictly below the new name move back below
// the old one. The new name itself is left alone: an event resolved to it
// by name (parent directory + name) concerns whatever had that name, not
// the renamed directory.
func (r dirRename) unapply(p, root string) (string, string, bool) {
	rest, ok := strings.CutPrefix(p, r.newPath)
	if !ok || rest == "" || rest[0] != '/' {
		return p, root, false
	}
	return r.oldPath + rest, r.oldRoot, true
}

// unapplyDirRenames corrects the paths of the events queued at positions
// from and later for directory renames among them.
//
// It is meant for backends that resolve paths when they read events rather
// than when the events happen (fanotify resolves directory file handles):
// every path of such a batch reflects the directory tree as it was when the
// batch was read, i.e. after all renames in it. An event that preceded the
// rename of one of its ancestor directories would otherwise carry the
// post-rename path and reach the indexer before the move itself (a file
// created in d before "mv d e" would be reported as e/new.txt, and a
// deletion as one of e/old.txt, which the indexer cannot match). Walking the
// batch backwards, each event's paths are mapped through the inverse of
// every later directory rename, latest first, which restores the path the
// event had when it happened. Rename events are corrected the same way
// before their own inverse is applied to earlier events.
//
// The correction is exact for renames inside the batch, provided all of its
// paths were resolved after the batch was read. A rename the backend has
// not read yet cannot be accounted for; the indexer reconciles the
// destination of directory moves for that case.
func (m *mover) unapplyDirRenames(from int) {
	var later []dirRename // latest first
	for i := len(m.queue) - 1; i >= from && i >= 0; i-- {
		s := m.queue[i]
		ev := &s.ev
		if ev.Err != nil || ev.Overflow || ev.Type == "" {
			continue
		}
		for _, r := range later {
			if ev.Path != "" {
				ev.Path, ev.Root, _ = r.unapply(ev.Path, ev.Root)
			}
			if ev.OldPath != "" {
				var ok bool
				if ev.OldPath, s.oldRoot, ok = r.unapply(ev.OldPath, s.oldRoot); ok && ev.Path == "" {
					ev.Root = s.oldRoot // a move out: Root is the old side's tree
				}
			}
		}
		if ev.Type == model.JobMove && !s.pending && ev.IsDir != nil && *ev.IsDir &&
			ev.Path != "" && ev.OldPath != "" && ev.Path != ev.OldPath {
			later = append(later, dirRename{oldPath: ev.OldPath, newPath: ev.Path, oldRoot: s.oldRoot})
		}
	}
}

// expiredMove is a "moved from" that found no partner in time.
type expiredMove struct {
	cookie string
	ev     RawEvent
}

// expire resolves pending "moved from" events whose window passed as moves
// out of the observed area (empty new path) and returns them.
func (m *mover) expire(now time.Time) []expiredMove {
	var out []expiredMove
	for _, s := range m.queue {
		if s.pending && !now.Before(s.deadline) {
			s.pending = false
			// Where the file went is unknown (it may be inside the trees,
			// in a directory not watched yet), not outside them.
			s.ev.Reason = model.ReasonDestinationUnknown
			out = append(out, expiredMove{s.cookie, s.ev})
		}
	}
	return out
}

// drain removes and returns the resolved events at the front of the queue.
func (m *mover) drain() []RawEvent {
	i := 0
	for i < len(m.queue) && !m.queue[i].pending {
		i++
	}
	if i == 0 {
		return nil
	}
	out := make([]RawEvent, i)
	for k := 0; k < i; k++ {
		out[k] = m.queue[k].ev
	}
	n := copy(m.queue, m.queue[i:])
	clear(m.queue[n:])
	m.queue = m.queue[:n]
	return out
}

// nextDeadline returns the earliest deadline of a pending "moved from".
func (m *mover) nextDeadline() (time.Time, bool) {
	var d time.Time
	found := false
	for _, s := range m.queue {
		if s.pending && (!found || s.deadline.Before(d)) {
			d, found = s.deadline, true
		}
	}
	return d, found
}

// pollTimeout converts the next deadline into a poll(2) timeout in ms
// (-1 = infinite).
func (m *mover) pollTimeout(now time.Time) int {
	d, ok := m.nextDeadline()
	if !ok {
		return -1
	}
	ms := d.Sub(now).Milliseconds() + 1
	if ms < 0 {
		return 0
	}
	return int(ms)
}

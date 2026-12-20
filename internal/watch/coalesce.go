package watch

import (
	"sync"
	"time"

	"github.com/daropotter/index-watcher/internal/model"
)

// coalescer limits modify jobs (DESIGN §6.3): for each path at most one
// modify job per interval until a close_write arrives. A modify suppressed
// inside the interval is not lost: it is emitted when the interval ends,
// unless a close_write (which supersedes it) or a delete came first. All
// other event types pass through immediately.
//
// Events are emitted while holding the coalescer's lock, so emissions for
// one path are never reordered between the live path and the timer.
type coalescer struct {
	interval time.Duration
	now      func() time.Time
	emit     func(RawEvent)

	mu     sync.Mutex
	paths  map[string]*coalesceState
	timer  *time.Timer
	armed  bool
	closed bool
	manual bool // tests drive flush() themselves
}

type coalesceState struct {
	last    time.Time // when the last modify job for the path was emitted
	pending *RawEvent // suppressed modify waiting for the interval to end
}

func newCoalescer(interval time.Duration, emit func(RawEvent)) *coalescer {
	return &coalescer{interval: interval, now: time.Now, emit: emit, paths: map[string]*coalesceState{}}
}

// handle processes one event.
func (c *coalescer) handle(ev RawEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	switch ev.Type {
	case model.JobModify:
		now := c.now()
		st := c.paths[ev.Path]
		if st == nil || now.Sub(st.last) >= c.interval {
			c.emit(ev)
			c.paths[ev.Path] = &coalesceState{last: now}
			c.armLocked()
			return
		}
		e := ev
		st.pending = &e
		c.armLocked()
	case model.JobCloseWrite:
		delete(c.paths, ev.Path)
		c.emit(ev)
	case model.JobDelete:
		delete(c.paths, ev.Path)
		c.emit(ev)
	case model.JobMove:
		var carry *RawEvent
		if ev.OldPath != "" {
			if st := c.paths[ev.OldPath]; st != nil {
				carry = st.pending
				delete(c.paths, ev.OldPath)
			}
		}
		c.emit(ev)
		if carry != nil && ev.Path != "" {
			// The file was written and then renamed before its modify job
			// went out: report the write under the new name.
			m := *carry
			m.Path = ev.Path
			c.emit(m)
			c.paths[ev.Path] = &coalesceState{last: c.now()}
		}
	default:
		c.emit(ev)
	}
}

func (c *coalescer) armLocked() {
	if c.armed || c.manual || c.closed {
		return
	}
	c.armed = true
	if c.timer == nil {
		c.timer = time.AfterFunc(c.interval, c.onTimer)
	} else {
		c.timer.Reset(c.interval)
	}
}

func (c *coalescer) onTimer() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.armed = false
	c.flushLocked(false)
	if len(c.paths) > 0 {
		c.armLocked()
	}
}

// flush emits suppressed modifies whose interval has ended (all of them if
// force) and forgets idle paths.
func (c *coalescer) flush(force bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.flushLocked(force)
}

func (c *coalescer) flushLocked(force bool) {
	now := c.now()
	for p, st := range c.paths {
		if now.Sub(st.last) < c.interval && !force {
			continue
		}
		if st.pending != nil {
			c.emit(*st.pending)
			st.pending = nil
			st.last = now
			continue
		}
		delete(c.paths, p)
	}
}

// close emits all suppressed modifies and stops the timer.
func (c *coalescer) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.flushLocked(true)
	c.closed = true
	if c.timer != nil {
		c.timer.Stop()
	}
}

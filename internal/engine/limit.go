package engine

import (
	"context"
	"sync"
)

// readLimiter bounds how many read transactions unprivileged callers hold at
// the same time (docs/DESIGN.md §11.4).
//
// A query keeps its read transaction, and with it a connection of the
// store's read pool, while it streams rows to the client. A client that
// stops reading therefore keeps a pool connection busy. Without a bound a
// single local user could occupy the whole pool with a few such requests and
// stall every other query, root's included. The limiter caps the number of
// concurrent non-root read transactions per uid and in total, below the pool
// size, so that some connections always remain for root and other users.
// Root is never limited. Requests over the limit wait for a slot (or for
// their context to end); they hold no database resources while waiting.
type readLimiter struct {
	total  int // max concurrent non-root transactions; <= 0 = unlimited
	perUID int // max concurrent transactions per non-root uid; <= 0 = unlimited

	mu      sync.Mutex
	active  int
	byUID   map[uint32]int
	changed chan struct{} // closed (and replaced) whenever a slot is released
}

// Default read limits.
const (
	// defaultReadsPerUID is the number of concurrent queries one non-root
	// user may run; further requests of that user wait.
	defaultReadsPerUID = 2
	// rootReserveDivisor: a quarter of the read pool (at least one
	// connection) is kept free of non-root queries.
	rootReserveDivisor = 4
)

// newReadLimiter derives limits from the size of the read pool (0 =
// unlimited pool).
func newReadLimiter(poolSize int) *readLimiter {
	l := &readLimiter{perUID: defaultReadsPerUID, byUID: map[uint32]int{}, changed: make(chan struct{})}
	if poolSize > 0 {
		l.total = max(1, poolSize-max(1, poolSize/rootReserveDivisor))
		l.perUID = min(l.perUID, l.total)
	}
	return l
}

// setLimits replaces the limits (<= 0 = unlimited). Waiting requests
// re-evaluate them.
func (l *readLimiter) setLimits(total, perUID int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.total, l.perUID = total, perUID
	l.broadcastLocked()
}

func (l *readLimiter) broadcastLocked() {
	close(l.changed)
	l.changed = make(chan struct{})
}

// acquire waits for a slot for uid. It returns ctx's error if ctx ends first.
func (l *readLimiter) acquire(ctx context.Context, uid uint32) error {
	for {
		l.mu.Lock()
		if (l.total <= 0 || l.active < l.total) && (l.perUID <= 0 || l.byUID[uid] < l.perUID) {
			l.active++
			l.byUID[uid]++
			l.mu.Unlock()
			return nil
		}
		ch := l.changed
		l.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// release frees a slot taken by acquire.
func (l *readLimiter) release(uid uint32) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active--
	if l.byUID[uid]--; l.byUID[uid] <= 0 {
		delete(l.byUID, uid)
	}
	l.broadcastLocked()
}

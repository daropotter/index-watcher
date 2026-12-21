//go:build !linux

package jobs

import (
	"sync"
	"time"
)

// pollInterval is how often the portable fallback lists the directory.
// While jobs found by a listing await confirmation by the next one (see
// Queue), it lists again after confirmInterval instead, unless the listing
// failed.
const (
	pollInterval    = 500 * time.Millisecond
	confirmInterval = 20 * time.Millisecond
)

// pollNotifier is the portable fallback: it lists the directory
// periodically. Production deployments are Linux-only (inotify); this keeps
// the package usable on other systems for development.
type pollNotifier struct {
	stop chan struct{}
	wg   sync.WaitGroup
	once sync.Once
}

func startNotifier(q *Queue) (*pollNotifier, error) {
	n := &pollNotifier{stop: make(chan struct{})}
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		t := time.NewTimer(pollInterval)
		defer t.Stop()
		for {
			select {
			case <-n.stop:
				return
			case <-t.C:
				next := pollInterval
				if err := q.resync(); err != nil {
					q.log.Error("jobs: listing queue directory", "err", err)
				} else if q.hasProvisional() {
					next = confirmInterval
				}
				t.Reset(next)
			}
		}
	}()
	return n, nil
}

func (n *pollNotifier) close() error {
	n.once.Do(func() {
		close(n.stop)
		n.wg.Wait()
	})
	return nil
}

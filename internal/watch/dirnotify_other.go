//go:build !linux

package watch

import (
	"log/slog"
	"sync"
	"time"
)

// dirNotifierInterval is how often the portable fallback calls notify.
const dirNotifierInterval = 2 * time.Second

// dirNotifier is the portable fallback: it calls notify periodically (the
// caller lists the directory).
type dirNotifier struct {
	stop chan struct{}
	wg   sync.WaitGroup
	once sync.Once
}

func newDirNotifier(_ string, _ *slog.Logger, notify func()) (*dirNotifier, error) {
	n := &dirNotifier{stop: make(chan struct{})}
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		t := time.NewTicker(dirNotifierInterval)
		defer t.Stop()
		for {
			select {
			case <-n.stop:
				return
			case <-t.C:
				notify()
			}
		}
	}()
	return n, nil
}

// Close stops the notifier.
func (n *dirNotifier) Close() {
	n.once.Do(func() {
		close(n.stop)
		n.wg.Wait()
	})
}

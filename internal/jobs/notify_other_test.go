//go:build !linux

package jobs

import (
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/snowflake"
)

// hookPolls makes every directory listing after the returned flag is set
// call before with its number (1, 2, ...); if before returns an error, the
// listing fails with it. Call it before openQueue.
func hookPolls(t *testing.T, before func(n int32) error) (on *atomic.Bool, calls *atomic.Int32) {
	t.Helper()
	on, calls = new(atomic.Bool), new(atomic.Int32)
	orig := readDir
	readDir = func(name string) ([]os.DirEntry, error) {
		if on.Load() {
			if err := before(calls.Add(1)); err != nil {
				return nil, &os.PathError{Op: "readdirent", Path: name, Err: err}
			}
		}
		return orig(name)
	}
	t.Cleanup(func() { readDir = orig })
	return on, calls
}

// writeAsync is writeID for use outside the test goroutine.
func writeAsync(t *testing.T, w *Writer, id int64, path string) {
	if err := w.Write(&model.Job{ID: snowflake.Format(id), Type: model.JobCreate, Path: path}); err != nil {
		t.Error(err)
	}
}

// TestPollerConfirmsSoon: a job found only by the second listing of a poll
// is confirmed after confirmInterval, not at the next regular poll.
func TestPollerConfirmsSoon(t *testing.T) {
	dir := t.TempDir()
	w := newWriter(t, dir, 0)
	var found atomic.Int64
	on, _ := hookPolls(t, func(n int32) error {
		switch n {
		case 1:
			writeAsync(t, w, 20, "/b") // makes the poll list a second time
		case 2:
			writeAsync(t, w, 10, "/a")
			found.Store(time.Now().UnixNano())
		}
		return nil
	})
	q := openQueue(t, dir)
	on.Store(true)
	if j := next(t, q); j.Path != "/a" {
		t.Fatalf("got %+v, want /a", j)
	}
	if d := time.Since(time.Unix(0, found.Load())); d >= pollInterval {
		t.Errorf("job confirmed after %v, want about %v", d, confirmInterval)
	}
}

// TestPollerBacksOffAfterError: while listings fail, the poller keeps to
// pollInterval even if jobs await confirmation (each failure is logged).
func TestPollerBacksOffAfterError(t *testing.T) {
	dir := t.TempDir()
	w := newWriter(t, dir, 0)
	failed := make(chan struct{}, 1)
	on, calls := hookPolls(t, func(n int32) error {
		if n == 1 {
			writeAsync(t, w, 10, "/a")
			return nil
		}
		select {
		case failed <- struct{}{}:
		default:
		}
		return syscall.EIO
	})
	q := openQueue(t, dir)
	on.Store(true)
	<-failed // the confirming listing: 10 stays provisional
	time.Sleep(pollInterval / 2)
	// At confirmInterval there would be about 10 more by now.
	if n := calls.Load(); n > 4 {
		t.Errorf("%d listings within %v of a failed one", n-2, pollInterval/2)
	}
	if !q.hasProvisional() {
		t.Error("job confirmed without a successful listing")
	}
}

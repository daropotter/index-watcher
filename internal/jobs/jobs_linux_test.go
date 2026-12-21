package jobs

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/snowflake"
)

// TestOverflowRelists checks the IN_Q_OVERFLOW path: a job file that
// produced no usable notification is found by relisting the directory.
func TestOverflowRelists(t *testing.T) {
	dir := t.TempDir()
	q := openQueue(t, dir)
	// Stage a job outside the queue directory and hard-link it in: link(2)
	// produces IN_CREATE only, which the queue does not listen to.
	staging := t.TempDir()
	w := newWriter(t, staging, 0)
	j := &model.Job{ID: snowflake.Format(77), Type: model.JobCreate, Path: "/x"}
	if err := w.Write(j); err != nil {
		t.Fatal(err)
	}
	name := j.ID + ".json"
	if err := os.Link(filepath.Join(staging, name), filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
	if got, _ := q.TryNext(); got != nil {
		t.Fatalf("job noticed without notification: %+v", got)
	}
	ev := make([]byte, unix.SizeofInotifyEvent)
	binary.NativeEndian.PutUint32(ev[0:], ^uint32(0)) // wd -1
	binary.NativeEndian.PutUint32(ev[4:], unix.IN_Q_OVERFLOW)
	q.notifier.(*inotifyNotifier).handle(q, ev)
	got, err := q.TryNext()
	if err != nil || got == nil || got.ID != j.ID {
		t.Fatalf("after overflow: %+v %v", got, err)
	}
}

// TestInPlaceWrite checks that a job written directly into the directory
// (IN_CLOSE_WRITE, no rename) is noticed.
func TestInPlaceWrite(t *testing.T) {
	dir := t.TempDir()
	q := openQueue(t, dir)
	data := `{"v":1,"id":"00000000000000000042","type":"rescan","path":"/t"}`
	if err := os.WriteFile(filepath.Join(dir, snowflake.Format(42)+".json"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if j := next(t, q); j.Type != model.JobRescan {
		t.Fatalf("got %+v", j)
	}
}

// TestOpenQueueFailsDuringOverflow: OpenQueue returns its listing error even
// if the notifier is relisting after an overflow at that moment, which it
// keeps retrying while listings fail.
func TestOpenQueueFailsDuringOverflow(t *testing.T) {
	var q *Queue
	var overflow sync.Once
	orig := readDir
	readDir = func(name string) ([]os.DirEntry, error) {
		overflow.Do(func() { // in the listing of OpenQueue
			ev := make([]byte, unix.SizeofInotifyEvent)
			binary.NativeEndian.PutUint32(ev[0:], ^uint32(0)) // wd -1
			binary.NativeEndian.PutUint32(ev[4:], unix.IN_Q_OVERFLOW)
			n := q.notifier.(*inotifyNotifier)
			n.wg.Add(1) // like the notifier's own loop
			go func() {
				defer n.wg.Done()
				n.handle(q, ev)
			}()
		})
		return nil, &os.PathError{Op: "readdirent", Path: name, Err: unix.EIO}
	}
	t.Cleanup(func() { readDir = orig })

	dir := t.TempDir()
	opened := make(chan error, 1)
	go func() {
		_, err := OpenQueue(dir, WithLogger(quiet), func(opening *Queue) { q = opening })
		opened <- err
	}()
	select {
	case err := <-opened:
		if !errors.Is(err, unix.EIO) {
			t.Fatalf("OpenQueue = %v, want the listing error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("OpenQueue hangs")
	}
}

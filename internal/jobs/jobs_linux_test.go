package jobs

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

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

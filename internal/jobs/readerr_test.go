package jobs

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/snowflake"
)

// failReads makes reading the job file of id fail with err while the
// returned flag is set.
func failReads(t *testing.T, id int64, err error) *atomic.Bool {
	t.Helper()
	var on atomic.Bool
	on.Store(true)
	name := snowflake.Format(id) + fileSuffix
	orig := readFile
	readFile = func(p string) ([]byte, error) {
		if on.Load() && filepath.Base(p) == name {
			return nil, &os.PathError{Op: "read", Path: p, Err: err}
		}
		return orig(p)
	}
	t.Cleanup(func() { readFile = orig })
	return &on
}

func assertNoBad(t *testing.T, dir string) {
	t.Helper()
	if bad, _ := os.ReadDir(filepath.Join(dir, badDirName)); len(bad) > 0 {
		t.Errorf("readable job moved to %s: %s", badDirName, bad[0].Name())
	}
}

// TestReadErrorKeepsJobPending: a job file that cannot be read for a
// transient reason (EIO, EMFILE, ...) is neither quarantined nor skipped:
// later jobs are not returned before it, and it is returned once reading
// works again.
func TestReadErrorKeepsJobPending(t *testing.T) {
	dir := t.TempDir()
	w := newWriter(t, dir, 0)
	writeID(t, w, 10, "/a")
	writeID(t, w, 20, "/b")
	failing := failReads(t, 10, syscall.EIO)
	q := openQueue(t, dir)

	if q.PendingFor("/a") {
		t.Error("PendingFor reports an unreadable job")
	}
	if !q.PendingFor("/b") {
		t.Error("PendingFor misses the readable job behind the unreadable one")
	}
	if j, err := q.TryNext(); j != nil || err == nil {
		t.Fatalf("TryNext = %+v, %v; want nil and the read error", j, err)
	}
	if q.Len() != 2 {
		t.Errorf("Len = %d, want 2", q.Len())
	}

	got := make(chan *model.Job, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		j, err := q.Next(ctx)
		if err != nil {
			t.Errorf("Next: %v", err)
		}
		got <- j
	}()
	select {
	case j := <-got:
		t.Fatalf("Next returned %+v while the next job was unreadable", j)
	case <-time.After(3 * readRetryMin):
	}
	failing.Store(false)
	if j := <-got; j == nil || j.Path != "/a" {
		t.Fatalf("Next = %+v, want the job of /a", j)
	}
	if j := next(t, q); j.Path != "/b" {
		t.Fatalf("got %+v, want /b", j)
	}
	assertNoBad(t, dir)
}

// TestNextRetryStopsOnClose: Close ends a Next that is backing off.
func TestNextRetryStopsOnClose(t *testing.T) {
	dir := t.TempDir()
	w := newWriter(t, dir, 0)
	writeID(t, w, 10, "/a")
	failReads(t, 10, syscall.EMFILE)
	q := openQueue(t, dir)
	errc := make(chan error, 1)
	go func() {
		_, err := q.Next(context.Background())
		errc <- err
	}()
	time.Sleep(2 * readRetryMin)
	q.Close()
	select {
	case err := <-errc:
		if err != ErrClosed {
			t.Errorf("Next after Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Next did not return after Close")
	}
	assertNoBad(t, dir)
}

// TestDirectoryNamedLikeJobIsQuarantined: a directory with a job file name
// can never be read as a job; it must not block the queue.
func TestDirectoryNamedLikeJobIsQuarantined(t *testing.T) {
	dir := t.TempDir()
	w := newWriter(t, dir, 0)
	q := openQueue(t, dir)
	if err := os.Mkdir(filepath.Join(dir, snowflake.Format(10)+fileSuffix), 0o700); err != nil {
		t.Fatal(err)
	}
	q.add([]int64{10})
	writeID(t, w, 20, "/b")
	if j := next(t, q); j.Path != "/b" {
		t.Fatalf("got %+v, want /b", j)
	}
	if _, err := os.Stat(filepath.Join(dir, badDirName, snowflake.Format(10)+fileSuffix)); err != nil {
		t.Errorf("directory not moved to %s: %v", badDirName, err)
	}
}

// TestNonUTF8PathsSurviveQueue: Linux paths are bytes; job files must carry
// names that are not valid UTF-8 unchanged (DESIGN §5.2).
func TestNonUTF8PathsSurviveQueue(t *testing.T) {
	dir := t.TempDir()
	w := newWriter(t, dir, 0)
	q := openQueue(t, dir)
	in := &model.Job{Type: model.JobMove, Tree: "/t", Path: "/t/caf\xe9/new\xff", OldPath: "/t/caf\xe9/old"}
	if err := w.Write(in); err != nil {
		t.Fatal(err)
	}
	if err := w.Write(&model.Job{Type: model.JobModify, Tree: "/t", Path: in.Path}); err != nil {
		t.Fatal(err)
	}
	j := next(t, q)
	if j.Path != in.Path || j.OldPath != in.OldPath || j.Tree != in.Tree {
		t.Fatalf("paths changed in transit: %q %q -> %q %q", in.OldPath, in.Path, j.OldPath, j.Path)
	}
	waitLen(t, q, 1)
	if !q.PendingFor(in.Path) {
		t.Errorf("PendingFor(%q) misses the pending modify", in.Path)
	}
}

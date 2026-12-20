//go:build linux

package watch

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/daropotter/index-watcher/internal/model"
)

// fanotify reports directory file handles, which the backend resolves to
// paths when it reads the events, not when they happen. If a directory was
// renamed in between, its children's events came out under the post-rename
// path and ahead of the rename: "touch d/new.txt; mv d e" was reported as
// "create e/new.txt; move d -> e", which made the indexer index e/new.txt
// and then treat it as a stale entry below the move destination, and
// "rm d/old.txt; mv d e" as "delete e/old.txt; move d -> e", which left a
// ghost entry for e/old.txt.

// TestFanotifyChildEventBeforeDirRename stalls the reader (busy sink), then
// creates a file in d and renames d to e: the create must be reported at
// d/new.txt, before the move.
func TestFanotifyChildEventBeforeDirRename(t *testing.T) {
	requireRoot(t)
	root := mountTmpfs(t, "iwfr")
	must(t, os.Mkdir(filepath.Join(root, "d"), 0o755))
	must(t, os.WriteFile(filepath.Join(root, "d", "old.txt"), []byte("x"), 0o644))

	var mu sync.Mutex
	var got []RawEvent
	gate := make(chan struct{})
	blocked := make(chan struct{}, 1)
	var armed bool
	sink := func(ev RawEvent) {
		mu.Lock()
		a := armed
		armed = false
		got = append(got, ev)
		mu.Unlock()
		if a {
			blocked <- struct{}{}
			<-gate // the reader goroutine stalls here (e.g. slow job writes)
		}
	}
	b, err := newFanotify(BackendOptions{Sink: sink, Log: testLogger(t)})
	if err != nil {
		t.Skipf("fanotify: %v", err)
	}
	defer b.Close()
	if err := b.Add(root); err != nil {
		t.Skipf("fanotify add: %v", err)
	}
	mu.Lock()
	armed = true
	mu.Unlock()
	must(t, os.WriteFile(filepath.Join(root, "trigger"), nil, 0o644))
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
	// While the reader is busy: change d's contents, then rename d.
	must(t, os.WriteFile(filepath.Join(root, "d", "new.txt"), []byte("x"), 0o644))
	must(t, os.Remove(filepath.Join(root, "d", "old.txt")))
	must(t, os.Rename(filepath.Join(root, "d"), filepath.Join(root, "e")))
	close(gate)

	d, e := filepath.Join(root, "d"), filepath.Join(root, "e")
	ws := []want{
		{typ: model.JobCreate, path: filepath.Join(d, "new.txt")},
		{typ: model.JobDelete, path: filepath.Join(d, "old.txt")},
		{typ: model.JobMove, path: e, oldPath: d},
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		evs := append([]RawEvent(nil), got...)
		mu.Unlock()
		if isSubsequence(rawJobs(evs), ws) {
			for _, ev := range evs {
				if ev.Path == filepath.Join(e, "new.txt") || ev.Path == filepath.Join(e, "old.txt") {
					t.Errorf("event reported under the post-rename path: %s %q", ev.Type, ev.Path)
				}
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("want %v in order; got:%s", ws, fmtJobs(rawJobs(evs)))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func rawJobs(evs []RawEvent) []model.Job {
	js := make([]model.Job, 0, len(evs))
	for _, ev := range evs {
		if ev.Err == nil && !ev.Overflow {
			js = append(js, model.Job{Type: ev.Type, Path: ev.Path, OldPath: ev.OldPath})
		}
	}
	return js
}

// TestFanotifyBatchUnappliesDirRenames checks the path correction of a read
// batch with paths resolved after all of its renames (fakePaths returns the
// read-time path for each record name).
func TestFanotifyBatchUnappliesDirRenames(t *testing.T) {
	dirRen := func(oldName, newName string) fanEvent {
		return *evt(unix.FAN_RENAME|unix.FAN_ONDIR, rec(fanInfoOldDFIDNam, oldName), rec(fanInfoNewDFIDNam, newName))
	}
	fileRen := func(oldName, newName string) fanEvent {
		return *evt(unix.FAN_RENAME, rec(fanInfoOldDFIDNam, oldName), rec(fanInfoNewDFIDNam, newName))
	}
	ev := func(mask uint64, name string) fanEvent { return *evt(mask, rec(fanInfoDFIDName, name)) }
	cases := []struct {
		name  string
		names map[string]string // record name -> path at read time
		evs   []fanEvent
		want  []want
	}{
		{"create-then-rename",
			map[string]string{"x": "/t/e/new", "d": "/t/d", "e": "/t/e"},
			[]fanEvent{ev(unix.FAN_CREATE|unix.FAN_CLOSE_WRITE, "x"), dirRen("d", "e")},
			[]want{{typ: model.JobCreate, path: "/t/d/new"}, {typ: model.JobCloseWrite, path: "/t/d/new"},
				{typ: model.JobMove, path: "/t/e", oldPath: "/t/d"}}},
		{"delete-then-rename",
			map[string]string{"x": "/t/e/old", "d": "/t/d", "e": "/t/e"},
			[]fanEvent{ev(unix.FAN_DELETE, "x"), dirRen("d", "e")},
			[]want{{typ: model.JobDelete, path: "/t/d/old"}, {typ: model.JobMove, path: "/t/e", oldPath: "/t/d"}}},
		{"events-after-rename-untouched",
			map[string]string{"x": "/t/e/new", "d": "/t/d", "e": "/t/e"},
			[]fanEvent{dirRen("d", "e"), ev(unix.FAN_CREATE, "x")},
			[]want{{typ: model.JobMove, path: "/t/e", oldPath: "/t/d"}, {typ: model.JobCreate, path: "/t/e/new"}}},
		{"new-name-itself-untouched", // "rmdir e; mv d e": the delete concerns the old e
			map[string]string{"e": "/t/e", "d": "/t/d"},
			[]fanEvent{ev(unix.FAN_DELETE|unix.FAN_ONDIR, "e"), dirRen("d", "e")},
			[]want{{typ: model.JobDelete, path: "/t/e"}, {typ: model.JobMove, path: "/t/e", oldPath: "/t/d"}}},
		{"sibling-prefix-untouched",
			map[string]string{"x": "/t/ee/new", "d": "/t/d", "e": "/t/e"},
			[]fanEvent{ev(unix.FAN_CREATE, "x"), dirRen("d", "e")},
			[]want{{typ: model.JobCreate, path: "/t/ee/new"}, {typ: model.JobMove, path: "/t/e", oldPath: "/t/d"}}},
		{"file-rename-no-effect",
			map[string]string{"x": "/t/b/new", "a": "/t/a", "b": "/t/b"},
			[]fanEvent{ev(unix.FAN_CREATE, "x"), fileRen("a", "b")},
			[]want{{typ: model.JobCreate, path: "/t/b/new"}, {typ: model.JobMove, path: "/t/b", oldPath: "/t/a"}}},
		{"chained-renames", // touch d/x; mv d e; mv e f
			map[string]string{"x": "/t/f/x", "d": "/t/d", "e": "/t/e", "f": "/t/f"},
			[]fanEvent{ev(unix.FAN_CREATE, "x"), dirRen("d", "e"), dirRen("e", "f")},
			[]want{{typ: model.JobCreate, path: "/t/d/x"}, {typ: model.JobMove, path: "/t/e", oldPath: "/t/d"},
				{typ: model.JobMove, path: "/t/f", oldPath: "/t/e"}}},
		{"nested-renames", // touch a/b/x; mv a/b a/c; mv a z
			map[string]string{"x": "/t/z/c/x", "b": "/t/z/b", "c": "/t/z/c", "a": "/t/a", "z": "/t/z"},
			[]fanEvent{ev(unix.FAN_CREATE, "x"), dirRen("b", "c"), dirRen("a", "z")},
			[]want{{typ: model.JobCreate, path: "/t/a/b/x"}, {typ: model.JobMove, path: "/t/a/c", oldPath: "/t/a/b"},
				{typ: model.JobMove, path: "/t/z", oldPath: "/t/a"}}},
		{"child-move-before-dir-rename", // mv d/a d/b; mv d e
			map[string]string{"a": "/t/e/a", "b": "/t/e/b", "d": "/t/d", "e": "/t/e"},
			[]fanEvent{fileRen("a", "b"), dirRen("d", "e")},
			[]want{{typ: model.JobMove, path: "/t/d/b", oldPath: "/t/d/a"}, {typ: model.JobMove, path: "/t/e", oldPath: "/t/d"}}},
		{"renamed-out-of-tree", // the destination is outside: nothing to map back
			map[string]string{"x": "/elsewhere/e/new", "d": "/t/d", "e": "/elsewhere/e"},
			[]fanEvent{ev(unix.FAN_CREATE, "x"), dirRen("d", "e")},
			[]want{{typ: model.JobMove, path: "", oldPath: "/t/d"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestFanotify()
			b.handleBatch(tc.evs, &fakePaths{names: tc.names}, time.Now())
			got := b.mv.drain()
			if s := summary(got); !eqWants(s, tc.want) {
				t.Fatalf("got %v, want %v", s, tc.want)
			}
			for _, ev := range got {
				if ev.Path != "" && ev.Root != "/t" {
					t.Errorf("%s %q: root %q", ev.Type, ev.Path, ev.Root)
				}
			}
		})
	}
}

// TestFanotifyBatchLeavesEarlierBatchesAlone: only the events of the batch
// being handled are corrected; events of an earlier batch (still queued
// behind a pending move) were resolved before the rename happened.
func TestFanotifyBatchLeavesEarlierBatchesAlone(t *testing.T) {
	b := newTestFanotify()
	now := time.Now()
	b.handleBatch([]fanEvent{*evt(unix.FAN_MOVED_FROM, rec(fanInfoDFIDName, "m")), *evt(unix.FAN_CREATE, rec(fanInfoDFIDName, "x"))},
		&fakePaths{names: map[string]string{"m": "/t/m", "x": "/t/e/x"}}, now)
	b.handleBatch([]fanEvent{*evt(unix.FAN_RENAME|unix.FAN_ONDIR, rec(fanInfoOldDFIDNam, "d"), rec(fanInfoNewDFIDNam, "e"))},
		&fakePaths{names: map[string]string{"d": "/t/d", "e": "/t/e"}}, now)
	b.mv.expire(now.Add(time.Second))
	got := summary(b.mv.drain())
	want := []want{{typ: model.JobMove, oldPath: "/t/m"}, {typ: model.JobCreate, path: "/t/e/x"}, {typ: model.JobMove, path: "/t/e", oldPath: "/t/d"}}
	if !eqWants(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

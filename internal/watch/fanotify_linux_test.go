//go:build linux

package watch

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/model"
)

// fakePaths resolves records by name: names maps a record name to its
// path; paths outside "/t" are outside the (single) tree "/t".
type fakePaths struct {
	names       map[string]string
	invalidated int
}

func (f *fakePaths) path(rec *fanRecord) (string, string, bool) {
	if rec == nil {
		return "", "", false
	}
	p, ok := f.names[rec.name]
	if !ok || !(p == "/t" || len(p) > 3 && p[:3] == "/t/") {
		return "", "", false
	}
	return p, "/t", true
}

func (f *fakePaths) selfRoot(rec *fanRecord) string {
	if rec.name == "." && string(rec.handle) == "root" {
		return "/t"
	}
	return ""
}

func (f *fakePaths) invalidate() { f.invalidated++ }

func newTestFanotify() *fanotifyBackend {
	opts := BackendOptions{}
	opts.defaults()
	return &fanotifyBackend{opts: opts, mv: newMover(50 * time.Millisecond)}
}

func rec(typ uint8, name string) fanRecord {
	return fanRecord{typ: typ, name: name, handle: []byte("h")}
}

func evt(mask uint64, recs ...fanRecord) *fanEvent {
	return &fanEvent{mask: mask, fd: -1, pid: 1, records: recs}
}

func summary(evs []RawEvent) []want {
	var out []want
	for _, e := range evs {
		switch {
		case e.Overflow:
			out = append(out, want{typ: "overflow"})
		case e.Err != nil:
			out = append(out, want{typ: "err", path: e.Root})
		default:
			out = append(out, want{typ: e.Type, path: e.Path, oldPath: e.OldPath})
		}
	}
	return out
}

func eqWants(a, b []want) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].typ != b[i].typ || a[i].path != b[i].path || a[i].oldPath != b[i].oldPath {
			return false
		}
	}
	return true
}

func TestFanotifyHandleEvent(t *testing.T) {
	names := map[string]string{
		"a": "/t/a", "b": "/t/b", "out": "/elsewhere/x", "rootname": "/t", "d": "/t/d",
	}
	now := time.Now()
	cases := []struct {
		name string
		evs  []*fanEvent
		want []want
	}{
		{"merged-order", []*fanEvent{evt(unix.FAN_DELETE|unix.FAN_CLOSE_WRITE|unix.FAN_CREATE|unix.FAN_MODIFY|unix.FAN_ATTRIB, rec(fanInfoDFIDName, "a"))},
			[]want{{typ: model.JobCreate, path: "/t/a"}, {typ: model.JobModify, path: "/t/a"}, {typ: model.JobCloseWrite, path: "/t/a"},
				{typ: model.JobAttrib, path: "/t/a"}, {typ: model.JobDelete, path: "/t/a"}}},
		{"rename-inside", []*fanEvent{evt(unix.FAN_RENAME, rec(fanInfoOldDFIDNam, "a"), rec(fanInfoNewDFIDNam, "b"))},
			[]want{{typ: model.JobMove, path: "/t/b", oldPath: "/t/a"}}},
		{"rename-out", []*fanEvent{evt(unix.FAN_RENAME, rec(fanInfoOldDFIDNam, "a"), rec(fanInfoNewDFIDNam, "out"))},
			[]want{{typ: model.JobMove, path: "", oldPath: "/t/a"}}},
		{"rename-in", []*fanEvent{evt(unix.FAN_RENAME, rec(fanInfoOldDFIDNam, "out"), rec(fanInfoNewDFIDNam, "a"))},
			[]want{{typ: model.JobMove, path: "/t/a", oldPath: ""}}},
		{"rename-outside", []*fanEvent{evt(unix.FAN_RENAME, rec(fanInfoOldDFIDNam, "out"), rec(fanInfoNewDFIDNam, "out"))}, nil},
		{"rename-root", []*fanEvent{evt(unix.FAN_RENAME|unix.FAN_ONDIR, rec(fanInfoOldDFIDNam, "rootname"), rec(fanInfoNewDFIDNam, "out"))},
			[]want{{typ: "err", path: "/t"}}},
		{"delete-root-in-parent", []*fanEvent{evt(unix.FAN_DELETE|unix.FAN_ONDIR, rec(fanInfoDFIDName, "rootname"))},
			[]want{{typ: "err", path: "/t"}}},
		{"attrib-root", []*fanEvent{evt(unix.FAN_ATTRIB|unix.FAN_ONDIR, rec(fanInfoDFIDName, "rootname"))},
			[]want{{typ: model.JobAttrib, path: "/t"}}},
		{"delete-self-root", []*fanEvent{evt(unix.FAN_DELETE_SELF|unix.FAN_ONDIR, fanRecord{typ: fanInfoDFIDName, name: ".", handle: []byte("root")})},
			[]want{{typ: "err", path: "/t"}}},
		{"delete-self-other", []*fanEvent{evt(unix.FAN_DELETE_SELF|unix.FAN_ONDIR, rec(fanInfoDFIDName, "."))}, nil},
		{"overflow", []*fanEvent{{mask: unix.FAN_Q_OVERFLOW, fd: -1}}, []want{{typ: "overflow"}}},
		{"outside", []*fanEvent{evt(unix.FAN_CREATE, rec(fanInfoDFIDName, "out"))}, nil},
		{"no-record", []*fanEvent{evt(unix.FAN_CREATE)}, nil},
		{"moved-pair", []*fanEvent{
			evt(unix.FAN_MOVED_FROM, rec(fanInfoDFIDName, "a")),
			evt(unix.FAN_MOVED_TO, rec(fanInfoDFIDName, "b")),
		}, []want{{typ: model.JobMove, path: "/t/b", oldPath: "/t/a"}}},
		{"moved-to-outside", []*fanEvent{
			evt(unix.FAN_MOVED_FROM, rec(fanInfoDFIDName, "a")),
			evt(unix.FAN_MOVED_TO, rec(fanInfoDFIDName, "out")),
		}, []want{{typ: model.JobMove, path: "", oldPath: "/t/a"}}},
		{"moved-from-outside", []*fanEvent{
			evt(unix.FAN_MOVED_FROM, rec(fanInfoDFIDName, "out")),
			evt(unix.FAN_MOVED_TO, rec(fanInfoDFIDName, "b")),
		}, []want{{typ: model.JobMove, path: "/t/b", oldPath: ""}}},
		{"moved-to-root", []*fanEvent{
			evt(unix.FAN_MOVED_FROM|unix.FAN_ONDIR, rec(fanInfoDFIDName, "d")),
			evt(unix.FAN_MOVED_TO|unix.FAN_ONDIR, rec(fanInfoDFIDName, "rootname")),
		}, []want{{typ: model.JobMove, path: "", oldPath: "/t/d"}, {typ: "err", path: "/t"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestFanotify()
			fp := &fakePaths{names: names}
			for _, e := range tc.evs {
				b.handleEvent(e, fp, now)
			}
			got := summary(b.mv.drain())
			if !eqWants(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			if b.lastFrom != "" {
				t.Errorf("unpaired move left: %q", b.lastFrom)
			}
		})
	}
}

func TestFanotifyUnpairedMoveHoldsQueue(t *testing.T) {
	b := newTestFanotify()
	fp := &fakePaths{names: map[string]string{"a": "/t/a", "c": "/t/c"}}
	now := time.Now()
	b.handleEvent(evt(unix.FAN_MOVED_FROM, rec(fanInfoDFIDName, "a")), fp, now)
	// A later creation of a file with the old name must not overtake the
	// move (the indexer would otherwise delete the new file's entry).
	b.handleEvent(evt(unix.FAN_CREATE, rec(fanInfoDFIDName, "a")), fp, now)
	if got := b.mv.drain(); len(got) != 0 {
		t.Fatalf("events overtook a pending move: %v", summary(got))
	}
	if to := b.mv.pollTimeout(now); to < 0 || to > 51 {
		t.Fatalf("poll timeout %d", to)
	}
	b.mv.expire(now.Add(60 * time.Millisecond))
	got := summary(b.mv.drain())
	want := []want{{typ: model.JobMove, path: "", oldPath: "/t/a"}, {typ: model.JobCreate, path: "/t/a"}}
	if !eqWants(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestFanotifyIgnorePIDAndInvalidate(t *testing.T) {
	b := newTestFanotify()
	b.opts.IgnorePID = 42
	fp := &fakePaths{names: map[string]string{"a": "/t/a", "d": "/t/d"}}
	e := evt(unix.FAN_CREATE, rec(fanInfoDFIDName, "a"))
	e.pid = 42
	b.handleEvent(e, fp, time.Now())
	if got := b.mv.drain(); len(got) != 0 {
		t.Fatalf("own events not dropped: %v", summary(got))
	}
	b.handleEvent(evt(unix.FAN_DELETE|unix.FAN_ONDIR, rec(fanInfoDFIDName, "d")), fp, time.Now())
	b.handleEvent(evt(unix.FAN_CREATE, rec(fanInfoDFIDName, "a")), fp, time.Now())
	if fp.invalidated != 1 {
		t.Fatalf("cache invalidations: %d", fp.invalidated)
	}
}

func TestRelUnder(t *testing.T) {
	for _, c := range []struct {
		p, root, rel string
		ok           bool
	}{
		{"/a/b", "/a", "b", true}, {"/a", "/a", "", true}, {"/ab", "/a", "", false},
		{"/x/y", "/", "x/y", true}, {"/", "/", "", true}, {"rel", "/", "", false},
	} {
		rel, ok := relUnder(c.p, c.root)
		if rel != c.rel || ok != c.ok {
			t.Errorf("relUnder(%q, %q) = %q, %v", c.p, c.root, rel, ok)
		}
	}
}

// fanMarks counts the filesystem marks of a fanotify group (fdinfo lines
// "fanotify sdev:...").
func fanMarks(t *testing.T, fd int) int {
	t.Helper()
	b, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", fd))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "fanotify sdev:")
}

func TestFanotifyMarksPerFilesystem(t *testing.T) {
	requireRoot(t)
	b, err := newFanotify(BackendOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	fb := b.(*fanotifyBackend)
	fs1, fs2 := mountTmpfs(t, "iw1"), mountTmpfs(t, "iw2")
	a, c := filepath.Join(fs1, "a"), filepath.Join(fs1, "c")
	must(t, os.Mkdir(a, 0o755))
	must(t, os.Mkdir(c, 0o755))
	must(t, b.Add(a))
	must(t, b.Add(a)) // idempotent
	must(t, b.Add(c))
	must(t, b.Add(fs2))
	if n := fanMarks(t, fb.fd); n != 2 {
		b, _ := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", fb.fd))
		t.Fatalf("%d marks for two filesystems:\n%s", n, b)
	}
	if err := b.Add(filepath.Join(fs1, "missing")); err == nil {
		t.Fatal("missing root accepted")
	}
	if err := b.Remove("/nope"); !errors.Is(err, ErrNotAdded) {
		t.Fatalf("Remove unknown: %v", err)
	}
	must(t, b.Remove(a))
	time.Sleep(50 * time.Millisecond)
	if n := fanMarks(t, fb.fd); n != 2 {
		t.Fatalf("mark removed while another tree uses the filesystem (%d)", n)
	}
	must(t, b.Remove(c))
	must(t, b.Remove(fs2))
	deadline := time.Now().Add(5 * time.Second)
	for fanMarks(t, fb.fd) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("marks left: %d", fanMarks(t, fb.fd))
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Adding again after removal works.
	must(t, b.Add(fs2))
	if n := fanMarks(t, fb.fd); n != 1 {
		t.Fatalf("%d marks after re-adding", n)
	}
	must(t, b.Close())
	if err := b.Add(fs2); !errors.Is(err, ErrBackendClosed) {
		t.Fatalf("Add after Close: %v", err)
	}
}

// TestFanotifySymlinkedRoot: a root reached through a symlinked ancestor is
// reported by the kernel under its real path; events must still map to the
// configured root.
func TestFanotifySymlinkedRoot(t *testing.T) {
	requireRoot(t)
	fs1 := mountTmpfs(t, "iw1")
	real := filepath.Join(fs1, "real")
	must(t, os.MkdirAll(filepath.Join(real, "tree"), 0o755))
	link := filepath.Join(t.TempDir(), "link")
	must(t, os.Symlink(real, link))
	root := filepath.Join(link, "tree")
	cfg := newConfig(t, config.Tree{Path: root, Backend: BackendFanotify})
	h := startHarness(t, cfg, nil)
	h.expect(0, want{typ: model.JobRescan, path: root})
	h.waitTreeState(root, model.TreeOnline)
	m := h.mark()
	writeFile(t, filepath.Join(root, "f"), "x")
	h.expect(m, want{typ: model.JobCreate, path: filepath.Join(root, "f")})
}

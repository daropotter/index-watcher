//go:build linux

package watch

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/model"
)

func requireRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root (run in the privileged Docker container)")
	}
}

// mountTmpfs mounts a tmpfs at a new temporary directory.
func mountTmpfs(t *testing.T, source string) string {
	t.Helper()
	dir := t.TempDir()
	if err := unix.Mount(source, dir, "tmpfs", 0, "size=16m"); err != nil {
		t.Fatalf("mount tmpfs: %v", err)
	}
	t.Cleanup(func() { _ = unix.Unmount(dir, unix.MNT_DETACH) })
	return dir
}

// harness runs a real watcher and reads the job files it writes.
type harness struct {
	t *testing.T
	*hstate
}

type hstate struct {
	cfg  *config.Config
	w    *Watcher
	dir  string // jobs dir
	stop func()

	mu   sync.Mutex
	seen map[string]bool
	all  []model.Job
}

// with returns the harness reporting failures to t (for subtests).
func (h *harness) with(t *testing.T) *harness { return &harness{t: t, hstate: h.hstate} }

func testLogger(t *testing.T) *slog.Logger {
	return slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Helper()
	w.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

func newConfig(t *testing.T, trees ...config.Tree) *config.Config {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Trees = trees
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func startHarness(t *testing.T, cfg *config.Config, tweak func(*deps)) *harness {
	t.Helper()
	w, err := New(cfg, testLogger(t))
	if err != nil {
		t.Fatal(err)
	}
	w.d.ignorePID = 0 // the test process itself changes the trees
	w.d.retryMin = 100 * time.Millisecond
	w.d.retryMax = 500 * time.Millisecond
	w.d.probeTimeout = 2 * time.Second
	if tweak != nil {
		tweak(&w.d)
	}
	w.coal = newCoalescer(w.d.coalesce, w.writeEvent)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- w.Run(ctx) }()
	h := &harness{t: t, hstate: &hstate{cfg: cfg, w: w, dir: cfg.JobsDir(), seen: map[string]bool{}}}
	h.stop = func() {
		cancel()
		select {
		case err := <-errc:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Run did not return")
		}
	}
	t.Cleanup(func() {
		if h.stop != nil {
			h.stop()
		}
	})
	return h
}

// poll reads job files not seen yet.
func (h *harness) poll() {
	h.t.Helper()
	ents, err := os.ReadDir(h.dir)
	if err != nil {
		h.t.Fatal(err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, e := range ents {
		n := e.Name()
		if strings.HasPrefix(n, ".") || h.seen[n] {
			continue
		}
		b, err := os.ReadFile(filepath.Join(h.dir, n))
		if err != nil {
			h.t.Fatal(err)
		}
		var j model.Job
		if err := json.Unmarshal(b, &j); err != nil {
			h.t.Fatalf("%s: %v", n, err)
		}
		h.seen[n] = true
		h.all = append(h.all, j)
	}
	slices.SortFunc(h.all, func(a, b model.Job) int { return strings.Compare(a.ID, b.ID) })
}

// mark returns the number of jobs read so far; jobs after it are "new".
func (h *harness) mark() int {
	h.poll()
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.all)
}

func (h *harness) since(m int) []model.Job {
	h.poll()
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.all[m:])
}

// expect waits until the jobs since m contain ws as a subsequence.
func (h *harness) expect(m int, ws ...want) []model.Job {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		js := h.since(m)
		if isSubsequence(js, ws) {
			return js
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("expected jobs %v\ngot:%s", ws, fmtJobs(js))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// settle waits until no new job appeared for d and returns the jobs since m.
func (h *harness) settle(m int, d time.Duration) []model.Job {
	h.t.Helper()
	n := -1
	quiet := time.Now()
	for {
		js := h.since(m)
		if len(js) != n {
			n = len(js)
			quiet = time.Now()
		}
		if time.Since(quiet) >= d {
			return js
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (h *harness) waitTreeState(root, state string) TreeStatus {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		for _, ts := range h.w.Status().Trees {
			if ts.Path == root && ts.State == state {
				return ts
			}
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("tree %s never reached state %s: %+v", root, state, h.w.Status().Trees)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, p, data string) {
	t.Helper()
	must(t, os.WriteFile(p, []byte(data), 0o644))
}

// TestBackends runs the same file operations against both event backends
// and checks the resulting job files.
func TestBackends(t *testing.T) {
	requireRoot(t)
	for _, backend := range []string{BackendFanotify, BackendInotify} {
		t.Run(backend, func(t *testing.T) { testBackend(t, backend) })
	}
}

func testBackend(t *testing.T, backend string) {
	base := mountTmpfs(t, "iwtest")
	root := filepath.Join(base, "tree")
	out := filepath.Join(base, "outside")
	must(t, os.Mkdir(root, 0o755))
	must(t, os.Mkdir(out, 0o755))
	cfg := newConfig(t, config.Tree{Path: root, Backend: backend})
	h := startHarness(t, cfg, nil)
	h.expect(0, want{typ: model.JobTreeOnline, path: root}, want{typ: model.JobRescan, path: root})
	if ts := h.waitTreeState(root, model.TreeOnline); ts.Backend != backend || ts.FSType != "tmpfs" {
		t.Fatalf("status: %+v", ts)
	}
	// The online job carries the identity.
	if j := h.since(0)[0]; j.Identity == nil || j.Identity.FSType != "tmpfs" || j.Identity.MountPoint != base || j.Identity.Source != "iwtest" {
		t.Fatalf("tree_online identity: %+v", j.Identity)
	}
	p := func(rel string) string { return filepath.Join(root, rel) }

	t.Run("create-write-close", func(t *testing.T) {
		h := h.with(t)
		m := h.mark()
		f, err := os.Create(p("a.txt"))
		must(t, err)
		_, err = f.WriteString("hello")
		must(t, err)
		must(t, f.Close())
		h.expect(m, want{typ: model.JobCreate, path: p("a.txt")}, want{typ: model.JobModify, path: p("a.txt")},
			want{typ: model.JobCloseWrite, path: p("a.txt")})
	})
	t.Run("chmod", func(t *testing.T) {
		h := h.with(t)
		m := h.mark()
		must(t, os.Chmod(p("a.txt"), 0o600))
		h.expect(m, want{typ: model.JobAttrib, path: p("a.txt")})
	})
	t.Run("xattr", func(t *testing.T) {
		h := h.with(t)
		m := h.mark()
		must(t, unix.Setxattr(p("a.txt"), "user.test", []byte("v"), 0))
		h.expect(m, want{typ: model.JobAttrib, path: p("a.txt")})
	})
	t.Run("rename", func(t *testing.T) {
		h := h.with(t)
		m := h.mark()
		must(t, os.Rename(p("a.txt"), p("b.txt")))
		js := h.expect(m, want{typ: model.JobMove, path: p("b.txt"), oldPath: p("a.txt")})
		for _, j := range js {
			if j.Type == model.JobMove && (j.IsDir == nil || *j.IsDir) {
				t.Errorf("move of a file: is_dir = %v", j.IsDir)
			}
		}
	})
	t.Run("mkdir-and-file", func(t *testing.T) {
		h := h.with(t)
		m := h.mark()
		must(t, os.Mkdir(p("d"), 0o755))
		ws := []want{{typ: model.JobCreate, path: p("d")}}
		if backend == BackendInotify {
			ws = append(ws, want{typ: model.JobRescan, path: p("d"), reason: "new directory"})
		}
		js := h.expect(m, ws...)
		if !*js[slices.IndexFunc(js, ws[0].match)].IsDir {
			t.Error("mkdir: is_dir not set")
		}
		m = h.mark()
		writeFile(t, p("d/x"), "x")
		must(t, os.Mkdir(p("d/sub"), 0o755))
		h.expect(m, want{typ: model.JobCreate, path: p("d/sub")})
		writeFile(t, p("d/sub/y"), "y")
		h.expect(m, want{typ: model.JobCreate, path: p("d/x")}, want{typ: model.JobCloseWrite, path: p("d/x")},
			want{typ: model.JobCreate, path: p("d/sub/y")})
	})
	t.Run("rmdir", func(t *testing.T) {
		h := h.with(t)
		m := h.mark()
		must(t, os.Mkdir(p("e"), 0o755))
		h.expect(m, want{typ: model.JobCreate, path: p("e")})
		m = h.mark()
		must(t, os.Remove(p("e")))
		h.expect(m, want{typ: model.JobDelete, path: p("e")})
	})
	t.Run("dir-move-inside", func(t *testing.T) {
		h := h.with(t)
		m := h.mark()
		must(t, os.Rename(p("d"), p("n")))
		h.expect(m, want{typ: model.JobMove, path: p("n"), oldPath: p("d")})
		m = h.mark()
		writeFile(t, p("n/sub/z"), "z")
		writeFile(t, p("n/x"), "x2")
		h.expect(m, want{typ: model.JobCreate, path: p("n/sub/z")}, want{typ: model.JobModify, path: p("n/x")})
	})
	t.Run("rm-rf", func(t *testing.T) {
		h := h.with(t)
		m := h.mark()
		must(t, os.RemoveAll(p("n")))
		js := h.expect(m, want{typ: model.JobDelete, path: p("n")})
		if backend == BackendInotify {
			for _, f := range []string{"n/x", "n/sub/y", "n/sub/z", "n/sub"} {
				if !slices.ContainsFunc(js, want{typ: model.JobDelete, path: p(f)}.match) {
					t.Errorf("no delete job for %s:%s", f, fmtJobs(js))
				}
			}
		}
		// fanotify: deletions inside directories that are already gone when
		// the events are read cannot be resolved (ESTALE) and are dropped;
		// the recursive delete of n covers them (DESIGN §6.1).
		for _, j := range js {
			if j.Type != model.JobDelete || !config.IsUnder(j.Path, p("n")) {
				t.Errorf("unexpected job: %+v", j)
			}
		}
	})
	t.Run("move-out", func(t *testing.T) {
		h := h.with(t)
		writeFile(t, p("h"), "h")
		m := h.mark()
		must(t, os.Rename(p("h"), filepath.Join(out, "h")))
		h.expect(m, want{typ: model.JobMove, path: "", oldPath: p("h")})
	})
	t.Run("move-in", func(t *testing.T) {
		h := h.with(t)
		writeFile(t, filepath.Join(out, "i"), "i")
		m := h.mark()
		must(t, os.Rename(filepath.Join(out, "i"), p("i")))
		h.expect(m, want{typ: model.JobMove, path: p("i"), oldPath: ""})
	})
	t.Run("dir-move-out-and-in", func(t *testing.T) {
		h := h.with(t)
		m := h.mark()
		must(t, os.MkdirAll(p("k/l"), 0o755))
		if backend == BackendInotify {
			// k/l may be created before the watch on k exists: the
			// rescan of the new directory covers it.
			h.expect(m, want{typ: model.JobCreate, path: p("k")}, want{typ: model.JobRescan, path: p("k")})
		} else {
			h.expect(m, want{typ: model.JobCreate, path: p("k")}, want{typ: model.JobCreate, path: p("k/l")})
		}
		m = h.mark()
		must(t, os.Rename(p("k"), filepath.Join(out, "k")))
		h.expect(m, want{typ: model.JobMove, path: "", oldPath: p("k")})
		// Changes in the moved-out directory are not reported.
		m = h.mark()
		writeFile(t, filepath.Join(out, "k/l/q"), "q")
		must(t, os.Rename(filepath.Join(out, "k"), p("k2")))
		h.expect(m, want{typ: model.JobMove, path: p("k2"), oldPath: ""})
		writeFile(t, p("k2/l/r"), "r")
		js := h.expect(m, want{typ: model.JobCreate, path: p("k2/l/r")})
		for _, j := range js {
			// fanotify resolves handles when reading the events, so the write
			// of q may be reported under its current path inside the tree;
			// never under the outside path.
			if strings.HasPrefix(j.Path, out) || strings.HasPrefix(j.OldPath, out) ||
				(backend == BackendInotify && strings.Contains(j.Path, "/q")) {
				t.Errorf("job for a path outside the tree: %+v", j)
			}
		}
	})
	t.Run("no-outside-jobs", func(t *testing.T) {
		h := h.with(t)
		m := h.mark()
		writeFile(t, filepath.Join(out, "noise"), "n")
		must(t, os.Remove(filepath.Join(out, "noise")))
		writeFile(t, p("marker"), "m")
		js := h.expect(m, want{typ: model.JobCloseWrite, path: p("marker")})
		for _, j := range js {
			if j.Path != "" && !config.IsUnder(j.Path, root) {
				t.Errorf("job outside tree: %+v", j)
			}
		}
	})
	for _, j := range h.since(0) {
		if j.Tree != root || j.Source == "" || j.V != model.JobVersion || j.Time.IsZero() {
			t.Errorf("bad job fields: %+v", j)
		}
	}
}

func TestCoalescing(t *testing.T) {
	requireRoot(t)
	base := mountTmpfs(t, "iwtest")
	cfg := newConfig(t, config.Tree{Path: base, Backend: BackendInotify})
	h := startHarness(t, cfg, nil)
	h.expect(0, want{typ: model.JobRescan, path: base})
	m := h.mark()
	f, err := os.Create(filepath.Join(base, "big"))
	must(t, err)
	start := time.Now()
	writes := 0
	for time.Since(start) < 2500*time.Millisecond {
		_, err := f.WriteString("0123456789")
		must(t, err)
		writes++
		time.Sleep(10 * time.Millisecond)
	}
	must(t, f.Close())
	js := h.expect(m, want{typ: model.JobCloseWrite, path: filepath.Join(base, "big")})
	js = h.settle(m, 1500*time.Millisecond)
	mods := 0
	for _, j := range js {
		if j.Type == model.JobModify {
			mods++
		}
	}
	// 2.5 s of writes: one modify per second, plus the leading one.
	if mods < 2 || mods > 4 {
		t.Fatalf("%d writes produced %d modify jobs:%s", writes, mods, fmtJobs(js))
	}
	// After close_write, a new write is reported immediately.
	m = h.mark()
	writeFile(t, filepath.Join(base, "big"), "again")
	h.expect(m, want{typ: model.JobModify, path: filepath.Join(base, "big")})
}

func TestIgnoreAndEventFilter(t *testing.T) {
	requireRoot(t)
	for _, backend := range []string{BackendFanotify, BackendInotify} {
		t.Run(backend, func(t *testing.T) {
			base := mountTmpfs(t, "iwtest")
			cfg := newConfig(t, config.Tree{Path: base, Backend: backend, Ignore: []string{"skip/"}})
			cfg.Ignore = []string{"*.tmp"}
			cfg.Events = []string{model.EventCreate, model.EventDelete, model.EventMove}
			h := startHarness(t, cfg, nil)
			h.expect(0, want{typ: model.JobRescan, path: base})
			m := h.mark()
			writeFile(t, filepath.Join(base, "a.tmp"), "x")
			must(t, os.Mkdir(filepath.Join(base, "skip"), 0o755))
			writeFile(t, filepath.Join(base, "skip", "inner"), "x")
			must(t, os.Rename(filepath.Join(base, "a.tmp"), filepath.Join(base, "a.txt")))
			writeFile(t, filepath.Join(base, "ok"), "x")
			must(t, os.Chmod(filepath.Join(base, "ok"), 0o600))
			must(t, os.Remove(filepath.Join(base, "ok")))
			js := h.expect(m,
				want{typ: model.JobMove, path: filepath.Join(base, "a.txt"), oldPath: ""}, // moved in from an ignored name
				want{typ: model.JobCreate, path: filepath.Join(base, "ok")},
				want{typ: model.JobDelete, path: filepath.Join(base, "ok")})
			for _, j := range js {
				if strings.HasSuffix(j.Path, ".tmp") || strings.Contains(j.Path, "/skip") || strings.Contains(j.OldPath, ".tmp") {
					t.Errorf("job for an ignored path: %+v", j)
				}
				if j.Type == model.JobModify || j.Type == model.JobCloseWrite || j.Type == model.JobAttrib {
					t.Errorf("job of a disabled type: %+v", j)
				}
			}
		})
	}
}

// TestDataDirExcluded puts the data dir inside a tree: the job files must
// not cause jobs (feedback loop).
func TestDataDirExcluded(t *testing.T) {
	requireRoot(t)
	for _, backend := range []string{BackendFanotify, BackendInotify} {
		t.Run(backend, func(t *testing.T) {
			base := mountTmpfs(t, "iwtest")
			cfg := config.Default()
			cfg.DataDir = filepath.Join(base, "data")
			// config.Validate rejects a data dir inside a tree; the watcher
			// must cope with it anyway (DESIGN §3).
			cfg.Trees = []config.Tree{{Path: base, Backend: backend}}
			h := startHarness(t, cfg, nil)
			h.expect(0, want{typ: model.JobRescan, path: base})
			writeFile(t, filepath.Join(base, "f"), "x")
			js := h.settle(0, time.Second)
			for _, j := range js {
				if config.IsUnder(j.Path, cfg.DataDir) {
					t.Fatalf("job for the data dir: %+v", j)
				}
			}
			if !slices.ContainsFunc(js, want{typ: model.JobCreate, path: filepath.Join(base, "f")}.match) {
				t.Fatalf("missing create:%s", fmtJobs(js))
			}
		})
	}
}

// TestUnmountIsOfflineNotDelete: the tree root is a tmpfs mount point.
// Unmounting it must produce tree_offline and no delete jobs; mounting it
// again tree_online + rescan.
func TestUnmountIsOfflineNotDelete(t *testing.T) {
	requireRoot(t)
	for _, backend := range []string{BackendFanotify, BackendInotify} {
		t.Run(backend, func(t *testing.T) {
			root := t.TempDir()
			must(t, unix.Mount("iwshare", root, "tmpfs", 0, "size=4m"))
			t.Cleanup(func() { _ = unix.Unmount(root, unix.MNT_DETACH) })
			must(t, os.MkdirAll(filepath.Join(root, "dir/sub"), 0o755))
			writeFile(t, filepath.Join(root, "dir/file"), "x")

			cfg := newConfig(t, config.Tree{Path: root, Backend: backend})
			h := startHarness(t, cfg, nil)
			h.expect(0, want{typ: model.JobTreeOnline, path: root}, want{typ: model.JobRescan, path: root})
			m := h.mark()
			writeFile(t, filepath.Join(root, "dir/new"), "x")
			h.expect(m, want{typ: model.JobCloseWrite, path: filepath.Join(root, "dir/new")})

			m = h.mark()
			must(t, unix.Unmount(root, 0))
			h.expect(m, want{typ: model.JobTreeOffline, path: root})
			ts := h.waitTreeState(root, model.TreeOffline)
			if !strings.Contains(ts.Reason, "mount changed") {
				t.Errorf("offline reason: %q", ts.Reason)
			}
			// Changes in the now visible mount point directory are not
			// reported either.
			writeFile(t, filepath.Join(root, "under"), "x")
			js := h.settle(m, time.Second)
			for _, j := range js {
				if j.Type == model.JobDelete || j.Type == model.JobMove || j.Type == model.JobCreate {
					t.Fatalf("job after unmount:%s", fmtJobs(js))
				}
			}
			must(t, os.Remove(filepath.Join(root, "under")))

			m = h.mark()
			must(t, unix.Mount("iwshare", root, "tmpfs", 0, "size=4m"))
			h.expect(m, want{typ: model.JobTreeOnline, path: root}, want{typ: model.JobRescan, path: root, reason: "tree online"})
			h.waitTreeState(root, model.TreeOnline)
			m = h.mark()
			writeFile(t, filepath.Join(root, "again"), "x")
			h.expect(m, want{typ: model.JobCreate, path: filepath.Join(root, "again")})
			for _, j := range h.since(0) {
				if j.Type == model.JobDelete {
					t.Fatalf("delete job recorded:%s", fmtJobs(h.since(0)))
				}
			}
		})
	}
}

// TestMountChangedAtStart: a tree whose recorded identity differs from the
// mount found at startup is offline, not deleted.
func TestMountChangedAtStart(t *testing.T) {
	requireRoot(t)
	root := t.TempDir()
	cfg := newConfig(t, config.Tree{Path: root, Backend: BackendInotify})
	must(t, saveIdentities(filepath.Join(cfg.DataDir, TreesFileName), map[string]model.MountIdentity{
		root: {MountPoint: root, FSType: "cifs", Source: "//server/share"},
	}))
	h := startHarness(t, cfg, nil)
	h.expect(0, want{typ: model.JobTreeOffline, path: root})
	js := h.settle(0, 500*time.Millisecond)
	if len(js) != 1 {
		t.Fatalf("jobs:%s", fmtJobs(js))
	}
	// reset-mount accepts the current mount.
	m := h.mark()
	must(t, RequestResetMount(cfg, root))
	js = h.expect(m, want{typ: model.JobTreeOnline, path: root}, want{typ: model.JobRescan, path: root, reason: "reset"})
	if js[0].Identity == nil || js[0].Identity.FSType == "cifs" {
		t.Fatalf("identity after reset: %+v", js[0].Identity)
	}
	ids, err := loadIdentities(filepath.Join(cfg.DataDir, TreesFileName))
	must(t, err)
	if ids[root] != *js[0].Identity {
		t.Fatalf("trees.json: %+v", ids)
	}
	if ents, _ := os.ReadDir(ControlDir(cfg)); len(ents) != 0 {
		t.Fatalf("control request not consumed: %v", ents)
	}
}

func TestRootDeletedAndRecreated(t *testing.T) {
	requireRoot(t)
	for _, backend := range []string{BackendFanotify, BackendInotify} {
		t.Run(backend, func(t *testing.T) {
			base := mountTmpfs(t, "iwtest")
			root := filepath.Join(base, "tree")
			must(t, os.MkdirAll(filepath.Join(root, "sub"), 0o755))
			cfg := newConfig(t, config.Tree{Path: root, Backend: backend})
			h := startHarness(t, cfg, nil)
			h.expect(0, want{typ: model.JobRescan, path: root})
			h.waitTreeState(root, model.TreeOnline)
			m := h.mark()
			must(t, os.RemoveAll(root))
			h.expect(m, want{typ: model.JobDelete, path: root})
			h.waitTreeState(root, TreeDeleted)
			js := h.settle(m, 700*time.Millisecond) // several retries happen meanwhile
			n := 0
			for _, j := range js {
				if j.Type == model.JobDelete && j.Path == root {
					n++
				}
				if j.Type == model.JobTreeOffline {
					t.Errorf("deleted root reported offline: %+v", j)
				}
			}
			if n != 1 {
				t.Fatalf("%d delete jobs for the root:%s", n, fmtJobs(js))
			}
			m = h.mark()
			must(t, os.Mkdir(root, 0o755))
			h.expect(m, want{typ: model.JobTreeOnline, path: root}, want{typ: model.JobRescan, path: root})
			h.waitTreeState(root, model.TreeOnline)
			m = h.mark()
			writeFile(t, filepath.Join(root, "f"), "x")
			h.expect(m, want{typ: model.JobCreate, path: filepath.Join(root, "f")})
		})
	}
}

func TestReloadAddRemove(t *testing.T) {
	requireRoot(t)
	base := mountTmpfs(t, "iwtest")
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	must(t, os.Mkdir(a, 0o755))
	must(t, os.Mkdir(b, 0o755))
	cfg := newConfig(t, config.Tree{Path: a})
	h := startHarness(t, cfg, nil)
	h.expect(0, want{typ: model.JobRescan, path: a})
	if ts := h.waitTreeState(a, model.TreeOnline); ts.Backend != BackendFanotify {
		t.Errorf("auto backend on tmpfs as root: %q", ts.Backend)
	}

	m := h.mark()
	cfg2 := newConfig(t, config.Tree{Path: a}, config.Tree{Path: b, Backend: BackendInotify})
	cfg2.DataDir = cfg.DataDir
	must(t, h.w.Reload(cfg2))
	h.expect(m, want{typ: model.JobTreeOnline, path: b}, want{typ: model.JobRescan, path: b, reason: "added"})
	h.waitTreeState(b, model.TreeOnline)
	m = h.mark()
	writeFile(t, filepath.Join(b, "x"), "x")
	writeFile(t, filepath.Join(a, "y"), "y")
	h.expect(m, want{typ: model.JobCreate, path: filepath.Join(b, "x")})
	h.expect(m, want{typ: model.JobCreate, path: filepath.Join(a, "y")})

	cfg3 := newConfig(t, config.Tree{Path: b, Backend: BackendInotify})
	cfg3.DataDir = cfg.DataDir
	must(t, h.w.Reload(cfg3))
	m = h.mark()
	writeFile(t, filepath.Join(a, "gone"), "x")
	writeFile(t, filepath.Join(b, "still"), "x")
	js := h.expect(m, want{typ: model.JobCreate, path: filepath.Join(b, "still")})
	js = h.settle(m, 300*time.Millisecond)
	for _, j := range js {
		if config.IsUnder(j.Path, a) {
			t.Errorf("job for a removed tree: %+v", j)
		}
	}
	st := h.w.Status()
	if len(st.Trees) != 1 || st.Trees[0].Path != b {
		t.Fatalf("status trees: %+v", st.Trees)
	}
	// The status file reflects it too.
	h.stop()
	h.stop = nil
	fs, err := ReadStatus(cfg)
	must(t, err)
	if len(fs.Trees) != 1 || fs.Trees[0].Path != b || fs.JobsOut == 0 {
		t.Fatalf("status file: %+v", fs)
	}
}

// TestAutoFallsBackOnOverlay: the container's root filesystem (overlayfs)
// usually cannot decode file handles, so "auto" must pick a working backend.
func TestAutoBackendWorksAnywhere(t *testing.T) {
	requireRoot(t)
	root := t.TempDir()
	cfg := newConfig(t, config.Tree{Path: root})
	h := startHarness(t, cfg, nil)
	h.expect(0, want{typ: model.JobRescan, path: root})
	ts := h.waitTreeState(root, model.TreeOnline)
	t.Logf("auto backend on %s: %s (%s)", ts.FSType, ts.Backend, ts.BackendError)
	m := h.mark()
	writeFile(t, filepath.Join(root, "f"), "x")
	h.expect(m, want{typ: model.JobCreate, path: filepath.Join(root, "f")})
}

// TestInotifyWatchLimit simulates ENOSPC from inotify_add_watch (the limit
// itself is system-wide and must not be lowered in tests): the tree falls
// back to interval scans, both when adding the tree and when a new
// directory cannot be watched.
func TestInotifyWatchLimit(t *testing.T) {
	requireRoot(t)
	var mu sync.Mutex
	limit := 1 << 30
	used := 0
	orig := inotifyAddWatch
	inotifyAddWatch = func(fd int, path string, mask uint32) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		if used >= limit {
			return -1, unix.ENOSPC
		}
		wd, err := orig(fd, path, mask)
		if err == nil {
			used++
		}
		return wd, err
	}
	t.Cleanup(func() { inotifyAddWatch = orig })
	setLimit := func(n int) { mu.Lock(); limit = n; mu.Unlock() }

	t.Run("add", func(t *testing.T) {
		base := mountTmpfs(t, "iwtest")
		for i := 0; i < 5; i++ {
			must(t, os.MkdirAll(filepath.Join(base, fmt.Sprintf("d%d/e", i)), 0o755))
		}
		mu.Lock()
		used, limit = 0, 4
		mu.Unlock()
		cfg := newConfig(t, config.Tree{Path: base, Backend: BackendInotify})
		h := startHarness(t, cfg, nil)
		h.expect(0, want{typ: model.JobTreeOnline, path: base}, want{typ: model.JobRescan, path: base})
		ts := h.waitTreeState(base, model.TreeOnline)
		if ts.Backend != BackendScan || ts.ScanInterval != "15m" || ts.BackendError == "" {
			t.Fatalf("status after watch limit: %+v", ts)
		}
	})
	t.Run("new-directory", func(t *testing.T) {
		setLimit(1 << 30)
		base := mountTmpfs(t, "iwtest")
		cfg := newConfig(t, config.Tree{Path: base, Backend: BackendInotify})
		h := startHarness(t, cfg, nil)
		h.expect(0, want{typ: model.JobRescan, path: base})
		h.waitTreeState(base, model.TreeOnline)
		setLimit(0)
		m := h.mark()
		must(t, os.Mkdir(filepath.Join(base, "new"), 0o755))
		h.expect(m, want{typ: model.JobCreate, path: filepath.Join(base, "new")},
			want{typ: model.JobRescan, path: base, reason: "watch limit"})
		deadline := time.Now().Add(5 * time.Second)
		for {
			ts := h.waitTreeState(base, model.TreeOnline)
			if ts.Backend == BackendScan {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("status: %+v", ts)
			}
			time.Sleep(20 * time.Millisecond)
		}
		// No more live events.
		m = h.mark()
		writeFile(t, filepath.Join(base, "f"), "x")
		if js := h.settle(m, 300*time.Millisecond); len(js) != 0 {
			t.Fatalf("live events in scan-only mode:%s", fmtJobs(js))
		}
	})
}

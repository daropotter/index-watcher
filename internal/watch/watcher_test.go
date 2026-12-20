package watch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/mounts"
)

// memWriter collects jobs in memory.
type memWriter struct {
	mu   sync.Mutex
	jobs []model.Job
	fail func(*model.Job) bool
	seq  int
}

func (m *memWriter) Write(j *model.Job) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil && m.fail(j) {
		return errors.New("disk full")
	}
	m.seq++
	j.ID = fmt.Sprintf("%020d", m.seq)
	j.V = model.JobVersion
	j.Time = time.Now()
	m.jobs = append(m.jobs, *j)
	return nil
}

func (m *memWriter) setFail(f func(*model.Job) bool) { m.mu.Lock(); m.fail = f; m.mu.Unlock() }

func (m *memWriter) all() []model.Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]model.Job(nil), m.jobs...)
}

// fakeBackend records Add/Remove and lets tests inject events.
type fakeBackend struct {
	name string
	mu   sync.Mutex
	sink Sink
	skip func(string, bool) bool
	adds map[string]int
	in   map[string]bool
	err  error // returned by Add
}

func (f *fakeBackend) Name() string { return f.name }
func (f *fakeBackend) Add(root string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.adds[root]++
	f.in[root] = true
	return nil
}
func (f *fakeBackend) Remove(root string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.in[root] {
		return ErrNotAdded
	}
	delete(f.in, root)
	return nil
}
func (f *fakeBackend) Close() error { return nil }
func (f *fakeBackend) has(root string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.in[root]
}
func (f *fakeBackend) addCount(root string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.adds[root]
}
func (f *fakeBackend) setErr(err error) { f.mu.Lock(); f.err = err; f.mu.Unlock() }
func (f *fakeBackend) emit(ev RawEvent) {
	f.mu.Lock()
	s := f.sink
	f.mu.Unlock()
	s(ev)
}

// fakeEnv is the fake world of a unit-tested watcher.
type fakeEnv struct {
	t        *testing.T
	cfg      *config.Config
	w        *Watcher
	jw       *memWriter
	backends map[string]*fakeBackend
	unavail  map[string]error // backend creation errors

	mu      sync.Mutex
	status  map[string]mounts.TreeStatus
	checks  map[string]int
	expects map[string]*model.MountIdentity
	monitor func()
	cancel  func()
	done    chan error
}

func onlineAt(fstype string) mounts.TreeStatus {
	return mounts.TreeStatus{Online: true, Identity: &model.MountIdentity{MountPoint: "/", FSType: fstype, Source: "/dev/x"}}
}

func newFakeEnv(t *testing.T, cfg *config.Config) *fakeEnv {
	e := &fakeEnv{
		t: t, cfg: cfg, jw: &memWriter{},
		backends: map[string]*fakeBackend{},
		unavail:  map[string]error{},
		status:   map[string]mounts.TreeStatus{},
		checks:   map[string]int{},
		expects:  map[string]*model.MountIdentity{},
	}
	for _, n := range []string{BackendFanotify, BackendInotify} {
		e.backends[n] = &fakeBackend{name: n, adds: map[string]int{}, in: map[string]bool{}}
	}
	d := defaultDeps()
	d.checkTree = func(root string, expected *model.MountIdentity, _ time.Duration) mounts.TreeStatus {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.checks[root]++
		e.expects[root] = expected
		st, ok := e.status[root]
		if !ok {
			st = onlineAt("ext4")
		}
		// Emulate CheckTree's identity rule.
		if st.Online && expected != nil && st.Identity != nil && !expected.Matches(*st.Identity) {
			return mounts.TreeStatus{Reason: "mount changed", Identity: st.Identity}
		}
		return st
	}
	d.monitor = func(ctx context.Context, onChange func()) error {
		e.mu.Lock()
		e.monitor = onChange
		e.mu.Unlock()
		<-ctx.Done()
		return nil
	}
	d.newBackend = func(name string, opts BackendOptions) (Backend, error) {
		if err := e.unavail[name]; err != nil {
			return nil, err
		}
		b := e.backends[name]
		b.mu.Lock()
		b.sink, b.skip = opts.Sink, opts.Skip
		b.mu.Unlock()
		return b, nil
	}
	d.retryMin = 20 * time.Millisecond
	d.retryMax = 80 * time.Millisecond
	d.statusEvery = 20 * time.Millisecond
	d.lostRetry = 20 * time.Millisecond
	d.ignorePID = 0
	ms, err := buildMatchers(cfg)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(testLogSink{t}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e.w = newWatcher(cfg, log, e.jw, ms, d)
	return e
}

type testLogSink struct{ t *testing.T }

func (s testLogSink) Write(p []byte) (int, error) {
	s.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

func (e *fakeEnv) start() {
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	e.done = make(chan error, 1)
	go func() { e.done <- e.w.Run(ctx) }()
	e.t.Cleanup(e.stop)
}

func (e *fakeEnv) stop() {
	if e.cancel == nil {
		return
	}
	e.cancel()
	e.cancel = nil
	select {
	case err := <-e.done:
		if err != nil {
			e.t.Errorf("Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		e.t.Error("Run did not return")
	}
}

func (e *fakeEnv) setStatus(root string, st mounts.TreeStatus) {
	e.mu.Lock()
	e.status[root] = st
	e.mu.Unlock()
}

func (e *fakeEnv) mountChanged() {
	e.mu.Lock()
	f := e.monitor
	e.mu.Unlock()
	if f != nil {
		f()
	}
}

func (e *fakeEnv) checkCount(root string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.checks[root]
}

func (e *fakeEnv) expect(m int, ws ...want) []model.Job {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		js := e.jw.all()[m:]
		if isSubsequence(js, ws) {
			return js
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("expected %v\ngot:%s", ws, fmtJobs(js))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (e *fakeEnv) settle(m int, d time.Duration) []model.Job {
	e.t.Helper()
	time.Sleep(d)
	return e.jw.all()[m:]
}

func (e *fakeEnv) waitState(root string, ok func(TreeStatus) bool) TreeStatus {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, ts := range e.w.Status().Trees {
			if ts.Path == root && ok(ts) {
				return ts
			}
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("tree %s: condition not reached: %+v", root, e.w.Status().Trees)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func stateIs(s string) func(TreeStatus) bool {
	return func(ts TreeStatus) bool { return ts.State == s }
}

func unitConfig(t *testing.T, trees ...config.Tree) *config.Config {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Trees = trees
	return cfg
}

func countType(js []model.Job, typ model.JobType, path string) int {
	n := 0
	for _, j := range js {
		if j.Type == typ && j.Path == path {
			n++
		}
	}
	return n
}

func TestUnitStartupNewTree(t *testing.T) {
	cfg := unitConfig(t, config.Tree{Path: "/t"})
	e := newFakeEnv(t, cfg)
	e.start()
	js := e.expect(0, want{typ: model.JobTreeOnline, path: "/t"}, want{typ: model.JobRescan, path: "/t", reason: "new tree"})
	if js[0].Identity == nil || js[0].Identity.FSType != "ext4" || js[0].Tree != "/t" || js[1].Source != sourceStartup {
		t.Fatalf("jobs: %+v", js)
	}
	ts := e.waitState("/t", stateIs(model.TreeOnline))
	if ts.Backend != BackendFanotify || ts.FSType != "ext4" || ts.Network {
		t.Fatalf("status: %+v", ts)
	}
	ids, err := loadIdentities(filepath.Join(cfg.DataDir, TreesFileName))
	if err != nil || ids["/t"].FSType != "ext4" {
		t.Fatalf("identities: %v %v", ids, err)
	}
	if !e.backends[BackendFanotify].has("/t") || e.backends[BackendInotify].has("/t") {
		t.Fatal("backend not attached")
	}
	// The status file is written.
	e.stop()
	s, err := ReadStatus(cfg)
	if err != nil || len(s.Trees) != 1 || s.Trees[0].State != model.TreeOnline || s.JobsOut != 2 || s.PID != os.Getpid() {
		t.Fatalf("status file: %+v %v", s, err)
	}
}

func TestUnitStartupKnownTree(t *testing.T) {
	cfg := unitConfig(t, config.Tree{Path: "/t"})
	cfg.Scan.OnStartup = false
	id := *onlineAt("ext4").Identity
	if err := saveIdentities(filepath.Join(cfg.DataDir, TreesFileName), map[string]model.MountIdentity{"/t": id}); err != nil {
		t.Fatal(err)
	}
	e := newFakeEnv(t, cfg)
	e.start()
	e.expect(0, want{typ: model.JobTreeOnline, path: "/t"})
	e.waitState("/t", stateIs(model.TreeOnline))
	if js := e.settle(0, 50*time.Millisecond); len(js) != 1 {
		t.Fatalf("on_startup=false must not rescan a known tree:%s", fmtJobs(js))
	}
	e.mu.Lock()
	exp := e.expects["/t"]
	e.mu.Unlock()
	if exp == nil || *exp != id {
		t.Fatalf("recorded identity not used: %+v", exp)
	}
}

func TestUnitOfflineOnlineDeleted(t *testing.T) {
	cfg := unitConfig(t, config.Tree{Path: "/t", Backend: BackendInotify})
	e := newFakeEnv(t, cfg)
	e.setStatus("/t", mounts.TreeStatus{Reason: "unavailable: host is down", Identity: onlineAt("cifs").Identity})
	e.start()
	e.expect(0, want{typ: model.JobTreeOffline, path: "/t"})
	ts := e.waitState("/t", stateIs(model.TreeOffline))
	if ts.Reason != "unavailable: host is down" || ts.Backend != "" {
		t.Fatalf("offline status: %+v", ts)
	}
	// Retries happen with backoff, without mount events, and do not repeat
	// the offline job.
	n := e.checkCount("/t")
	time.Sleep(150 * time.Millisecond)
	if e.checkCount("/t") <= n {
		t.Fatal("offline tree not re-checked")
	}
	if c := countType(e.jw.all(), model.JobTreeOffline, "/t"); c != 1 {
		t.Fatalf("%d offline jobs", c)
	}

	m := len(e.jw.all())
	e.setStatus("/t", onlineAt("cifs"))
	js := e.expect(m, want{typ: model.JobTreeOnline, path: "/t"}, want{typ: model.JobRescan, path: "/t", reason: "tree online"})
	if js[0].Identity == nil || js[0].Identity.FSType != "cifs" {
		t.Fatalf("identity: %+v", js[0])
	}
	ts = e.waitState("/t", stateIs(model.TreeOnline))
	if !ts.Network || ts.ScanInterval != "15m" || !e.backends[BackendInotify].has("/t") {
		t.Fatalf("online status: %+v", ts)
	}

	// Unmounted: mount identity no longer matches -> offline, backend detached.
	m = len(e.jw.all())
	e.setStatus("/t", onlineAt("ext4"))
	e.mountChanged()
	e.expect(m, want{typ: model.JobTreeOffline, path: "/t", reason: ""})
	e.waitState("/t", stateIs(model.TreeOffline))
	if e.backends[BackendInotify].has("/t") {
		t.Fatal("backend still attached to an offline tree")
	}
	// Back: online + rescan "tree online".
	m = len(e.jw.all())
	e.setStatus("/t", onlineAt("cifs"))
	e.mountChanged()
	e.expect(m, want{typ: model.JobTreeOnline, path: "/t"}, want{typ: model.JobRescan, path: "/t", reason: "tree online"})

	// Root deleted: exactly one delete job, no offline job.
	m = len(e.jw.all())
	e.setStatus("/t", mounts.TreeStatus{Deleted: true, Reason: "tree root does not exist", Identity: onlineAt("cifs").Identity})
	e.mountChanged()
	e.expect(m, want{typ: model.JobDelete, path: "/t"})
	e.waitState("/t", stateIs(TreeDeleted))
	time.Sleep(150 * time.Millisecond)
	js = e.jw.all()[m:]
	if countType(js, model.JobDelete, "/t") != 1 || countType(js, model.JobTreeOffline, "/t") != 0 {
		t.Fatalf("after deletion:%s", fmtJobs(js))
	}
	// Recreated.
	m = len(e.jw.all())
	e.setStatus("/t", onlineAt("cifs"))
	e.expect(m, want{typ: model.JobTreeOnline, path: "/t"}, want{typ: model.JobRescan, path: "/t", reason: "tree online"})
}

func TestUnitDeleteDisabled(t *testing.T) {
	cfg := unitConfig(t, config.Tree{Path: "/t"})
	cfg.Events = []string{model.EventCreate}
	e := newFakeEnv(t, cfg)
	e.setStatus("/t", mounts.TreeStatus{Deleted: true, Reason: "gone"})
	e.start()
	e.waitState("/t", stateIs(TreeDeleted))
	if js := e.settle(0, 50*time.Millisecond); countType(js, model.JobDelete, "/t") != 0 {
		t.Fatalf("delete job although delete events are disabled:%s", fmtJobs(js))
	}
}

func TestUnitBackendSelection(t *testing.T) {
	cfg := unitConfig(t,
		config.Tree{Path: "/auto"},
		config.Tree{Path: "/fan", Backend: BackendFanotify},
		config.Tree{Path: "/scan", Backend: BackendScan},
	)
	e := newFakeEnv(t, cfg)
	e.unavail[BackendFanotify] = errors.New("fanotify_init: operation not permitted")
	e.start()
	if ts := e.waitState("/auto", stateIs(model.TreeOnline)); ts.Backend != BackendInotify {
		t.Errorf("auto: %+v", ts)
	}
	ts := e.waitState("/fan", stateIs(model.TreeOnline))
	if ts.Backend != "" || ts.BackendError == "" || !strings.Contains(ts.Reason, "no live events") {
		t.Errorf("explicit fanotify: %+v", ts)
	}
	if ts := e.waitState("/scan", stateIs(model.TreeOnline)); ts.Backend != BackendScan || ts.ScanInterval != "15m" {
		t.Errorf("scan: %+v", ts)
	}
	if e.backends[BackendInotify].has("/fan") || e.backends[BackendInotify].has("/scan") {
		t.Error("explicit choice not honoured")
	}
	// Reload makes fanotify available again: the explicit tree gets it.
	delete(e.unavail, BackendFanotify)
	cfg2 := *cfg
	if err := e.w.Reload(&cfg2); err != nil {
		t.Fatal(err)
	}
	e.waitState("/fan", func(ts TreeStatus) bool { return ts.Backend == BackendFanotify && ts.BackendError == "" })
}

func TestUnitAutoFallsBackToScan(t *testing.T) {
	cfg := unitConfig(t, config.Tree{Path: "/t"})
	e := newFakeEnv(t, cfg)
	e.backends[BackendFanotify].setErr(errors.New("EXDEV"))
	e.backends[BackendInotify].setErr(errors.New("EACCES"))
	e.start()
	ts := e.waitState("/t", stateIs(model.TreeOnline))
	if ts.Backend != BackendScan || ts.ScanInterval != "15m" || !strings.Contains(ts.BackendError, "EXDEV") {
		t.Fatalf("status: %+v", ts)
	}
}

func TestUnitAutoPrefersInotifyOnNetworkFS(t *testing.T) {
	cfg := unitConfig(t, config.Tree{Path: "/share"}, config.Tree{Path: "/local"},
		config.Tree{Path: "/forced", Backend: BackendFanotify})
	e := newFakeEnv(t, cfg)
	e.status["/share"] = onlineAt("cifs")
	e.status["/forced"] = onlineAt("nfs4")
	e.start()
	if ts := e.waitState("/share", stateIs(model.TreeOnline)); ts.Backend != BackendInotify {
		t.Fatalf("network tree in auto mode: %+v", ts)
	}
	if ts := e.waitState("/local", stateIs(model.TreeOnline)); ts.Backend != BackendFanotify {
		t.Fatalf("local tree in auto mode: %+v", ts)
	}
	if ts := e.waitState("/forced", stateIs(model.TreeOnline)); ts.Backend != BackendFanotify {
		t.Fatalf("explicit backend not honoured: %+v", ts)
	}
}

func TestUnitBackendEvents(t *testing.T) {
	cfg := unitConfig(t, config.Tree{Path: "/a"}, config.Tree{Path: "/b", Backend: BackendInotify})
	e := newFakeEnv(t, cfg)
	e.start()
	e.waitState("/a", stateIs(model.TreeOnline))
	e.waitState("/b", stateIs(model.TreeOnline))
	fan, ino := e.backends[BackendFanotify], e.backends[BackendInotify]

	// Overflow of fanotify rescans only its trees.
	m := len(e.jw.all())
	fan.emit(RawEvent{Overflow: true, Source: BackendFanotify, Reason: "fanotify queue overflow"})
	e.expect(m, want{typ: model.JobRescan, path: "/a", reason: "overflow"})
	if js := e.settle(m, 30*time.Millisecond); countType(js, model.JobRescan, "/b") != 0 {
		t.Fatalf("overflow of fanotify rescanned an inotify tree:%s", fmtJobs(js))
	}

	// Root changed: re-evaluated, backend re-attached, rescan.
	m = len(e.jw.all())
	n := ino.addCount("/b")
	ino.emit(RawEvent{Root: "/b", Err: ErrRootChanged, Source: BackendInotify})
	e.expect(m, want{typ: model.JobRescan, path: "/b", reason: "re-attached"})
	if ino.addCount("/b") != n+1 || !ino.has("/b") {
		t.Fatal("backend not re-attached")
	}

	// Watch limit: scan-only.
	m = len(e.jw.all())
	ino.emit(RawEvent{Root: "/b", Err: ErrWatchLimit, Source: BackendInotify})
	e.expect(m, want{typ: model.JobRescan, path: "/b", reason: "watch limit"})
	ts := e.waitState("/b", func(ts TreeStatus) bool { return ts.Backend == BackendScan })
	if ts.ScanInterval != "15m" || ino.has("/b") {
		t.Fatalf("scan-only: %+v", ts)
	}
	// It stays scan-only on re-evaluation.
	e.mountChanged()
	time.Sleep(30 * time.Millisecond)
	if ino.has("/b") {
		t.Fatal("scan-only tree re-attached")
	}

	// Events flow through filtering and coalescing into jobs.
	m = len(e.jw.all())
	fan.emit(RawEvent{Type: model.JobCreate, Path: "/a/x", Source: BackendFanotify, IsDir: boolPtr(false)})
	fan.emit(RawEvent{Type: model.JobCreate, Path: "/elsewhere/x", Source: BackendFanotify})
	fan.emit(RawEvent{Type: model.JobMove, Path: "/a/y", OldPath: "/a/x", Source: BackendFanotify})
	js := e.expect(m, want{typ: model.JobCreate, path: "/a/x"}, want{typ: model.JobMove, path: "/a/y", oldPath: "/a/x"})
	if len(js) != 2 || js[0].Tree != "/a" || js[0].Source != BackendFanotify || js[0].IsDir == nil {
		t.Fatalf("jobs:%s", fmtJobs(js))
	}
}

func TestUnitIntervalRescan(t *testing.T) {
	iv := config.Duration(40 * time.Millisecond)
	cfg := unitConfig(t, config.Tree{Path: "/t", ScanInterval: &iv})
	e := newFakeEnv(t, cfg)
	e.start()
	e.expect(0, want{typ: model.JobRescan, path: "/t", reason: "new tree"})
	js := e.expect(0, want{typ: model.JobRescan, path: "/t", reason: "interval"}, want{typ: model.JobRescan, path: "/t", reason: "interval"})
	for _, j := range js {
		if j.Reason == "interval" && j.Source != sourceScan {
			t.Errorf("source: %+v", j)
		}
	}
	// Before every interval rescan the tree is re-evaluated: offline now.
	m := len(e.jw.all())
	e.setStatus("/t", mounts.TreeStatus{Reason: "unavailable", Identity: onlineAt("ext4").Identity})
	e.expect(m, want{typ: model.JobTreeOffline, path: "/t"})
	m = len(e.jw.all())
	if js := e.settle(m, 100*time.Millisecond); countType(js, model.JobRescan, "/t") != 0 {
		t.Fatalf("interval rescan of an offline tree:%s", fmtJobs(js))
	}
}

func TestUnitNetworkInterval(t *testing.T) {
	cfg := unitConfig(t, config.Tree{Path: "/n"}, config.Tree{Path: "/l"})
	cfg.Scan.NetworkInterval = config.Duration(40 * time.Millisecond)
	cfg.Scan.LocalInterval = 0
	e := newFakeEnv(t, cfg)
	e.setStatus("/n", onlineAt("nfs4"))
	e.start()
	e.expect(0, want{typ: model.JobRescan, path: "/n", reason: "interval"})
	if ts := e.waitState("/l", stateIs(model.TreeOnline)); ts.ScanInterval != "" {
		t.Fatalf("local tree interval: %+v", ts)
	}
	if countType(e.jw.all(), model.JobRescan, "/l") != 1 {
		t.Fatal("local tree rescanned periodically")
	}
}

func TestUnitResetMount(t *testing.T) {
	cfg := unitConfig(t, config.Tree{Path: "/t"})
	old := model.MountIdentity{MountPoint: "/t", FSType: "cifs", Source: "//old/share"}
	if err := saveIdentities(filepath.Join(cfg.DataDir, TreesFileName), map[string]model.MountIdentity{"/t": old}); err != nil {
		t.Fatal(err)
	}
	e := newFakeEnv(t, cfg)
	e.setStatus("/t", mounts.TreeStatus{Online: true, Identity: &model.MountIdentity{MountPoint: "/t", FSType: "cifs", Source: "//new/share"}})
	e.start()
	e.expect(0, want{typ: model.JobTreeOffline, path: "/t"})
	m := len(e.jw.all())
	if err := RequestResetMount(cfg, "/t"); err != nil {
		t.Fatal(err)
	}
	if err := RequestResetMount(cfg, "/not-a-tree"); err != nil {
		t.Fatal(err)
	}
	// The portable notifier polls every 2s; Linux uses inotify.
	deadline := time.Now().Add(5 * time.Second)
	for {
		js := e.jw.all()[m:]
		if isSubsequence(js, []want{{typ: model.JobTreeOnline, path: "/t"}, {typ: model.JobRescan, path: "/t", reason: "reset"}}) {
			if js[0].Identity == nil || js[0].Identity.Source != "//new/share" || js[1].Source != sourceCLI {
				t.Fatalf("jobs:%s", fmtJobs(js))
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no reaction to reset-mount:%s", fmtJobs(js))
		}
		time.Sleep(10 * time.Millisecond)
	}
	ids, _ := loadIdentities(filepath.Join(cfg.DataDir, TreesFileName))
	if ids["/t"].Source != "//new/share" {
		t.Fatalf("identity not replaced: %+v", ids)
	}
	for {
		ents, _ := os.ReadDir(ControlDir(cfg))
		if len(ents) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("requests not consumed: %v", ents)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestUnitResetMountAtStartup(t *testing.T) {
	cfg := unitConfig(t, config.Tree{Path: "/t"})
	if err := saveIdentities(filepath.Join(cfg.DataDir, TreesFileName), map[string]model.MountIdentity{
		"/t": {MountPoint: "/x", FSType: "nfs", Source: "old:/"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := RequestResetMount(cfg, "/t"); err != nil {
		t.Fatal(err)
	}
	e := newFakeEnv(t, cfg)
	e.start()
	js := e.expect(0, want{typ: model.JobTreeOnline, path: "/t"}, want{typ: model.JobRescan, path: "/t"})
	if countType(js, model.JobTreeOffline, "/t") != 0 && js[len(js)-1].Type != model.JobRescan {
		t.Fatalf("jobs:%s", fmtJobs(js))
	}
	e.waitState("/t", stateIs(model.TreeOnline))
}

func TestUnitReload(t *testing.T) {
	cfg := unitConfig(t, config.Tree{Path: "/a"}, config.Tree{Path: "/b"})
	e := newFakeEnv(t, cfg)
	e.start()
	e.waitState("/a", stateIs(model.TreeOnline))
	e.waitState("/b", stateIs(model.TreeOnline))
	fan, ino := e.backends[BackendFanotify], e.backends[BackendInotify]

	m := len(e.jw.all())
	cfg2 := *cfg
	cfg2.Trees = []config.Tree{{Path: "/b", Backend: BackendInotify, Ignore: []string{"*.log"}}, {Path: "/c"}}
	if err := e.w.Reload(&cfg2); err != nil {
		t.Fatal(err)
	}
	e.expect(m, want{typ: model.JobTreeOnline, path: "/c"}, want{typ: model.JobRescan, path: "/c", reason: "added"})
	// /b changed backend and ignore patterns: re-attached, one rescan.
	if js := e.expect(m, want{typ: model.JobRescan, path: "/b", reason: "configuration changed"}); countType(js, model.JobRescan, "/b") != 1 {
		t.Errorf("rescans of /b:%s", fmtJobs(js))
	}
	if fan.has("/a") {
		t.Error("removed tree still attached")
	}
	if fan.has("/b") || !ino.has("/b") {
		t.Error("backend change not applied")
	}
	st := e.w.Status()
	if len(st.Trees) != 2 || st.Trees[0].Path != "/b" || st.Trees[1].Path != "/c" {
		t.Fatalf("status: %+v", st.Trees)
	}
	// Ignore patterns and removed trees apply to the event path at once.
	m = len(e.jw.all())
	ino.emit(RawEvent{Type: model.JobCreate, Path: "/b/x.log", Source: BackendInotify})
	ino.emit(RawEvent{Type: model.JobCreate, Path: "/a/old", Source: BackendInotify})
	ino.emit(RawEvent{Type: model.JobCreate, Path: "/b/ok", Source: BackendInotify})
	js := e.expect(m, want{typ: model.JobCreate, path: "/b/ok"})
	if len(js) != 1 {
		t.Fatalf("jobs:%s", fmtJobs(js))
	}
	// Invalid patterns are rejected and change nothing.
	cfg3 := cfg2
	cfg3.Trees = []config.Tree{{Path: "/b", Ignore: []string{"[bad"}}}
	if err := e.w.Reload(&cfg3); err == nil {
		t.Fatal("invalid ignore pattern accepted")
	}
	if e.w.config() != &cfg2 {
		t.Fatal("config replaced by an invalid one")
	}
}

func TestUnitWriteFailureSchedulesRescan(t *testing.T) {
	cfg := unitConfig(t, config.Tree{Path: "/t"})
	e := newFakeEnv(t, cfg)
	e.start()
	e.waitState("/t", stateIs(model.TreeOnline))
	m := len(e.jw.all())
	e.jw.setFail(func(j *model.Job) bool { return j.Type == model.JobCreate })
	e.backends[BackendFanotify].emit(RawEvent{Type: model.JobCreate, Path: "/t/x", Source: BackendFanotify})
	e.expect(m, want{typ: model.JobRescan, path: "/t", reason: "job write failed"})
	if s := e.w.Status(); s.WriteErrors != 1 {
		t.Fatalf("write errors: %d", s.WriteErrors)
	}
}

func TestUnitTransitionWriteFailureRetried(t *testing.T) {
	cfg := unitConfig(t, config.Tree{Path: "/t"})
	e := newFakeEnv(t, cfg)
	var mu sync.Mutex
	failing := true
	e.jw.setFail(func(j *model.Job) bool { mu.Lock(); defer mu.Unlock(); return failing })
	e.start()
	time.Sleep(60 * time.Millisecond)
	if len(e.jw.all()) != 0 {
		t.Fatal("jobs written")
	}
	mu.Lock()
	failing = false
	mu.Unlock()
	e.expect(0, want{typ: model.JobTreeOnline, path: "/t"}, want{typ: model.JobRescan, path: "/t"})
}

// TestUnitReloadConfigChangeRescans: a Reload that changes a tree's ignore
// patterns (global or its own) or enables event types rescans the affected
// trees; inotify trees whose patterns changed are re-attached first so that
// the watched directories follow the new patterns. Other trees and
// unrelated changes do not rescan.
func TestUnitReloadConfigChangeRescans(t *testing.T) {
	cfg := unitConfig(t,
		config.Tree{Path: "/fan", Backend: BackendFanotify},
		config.Tree{Path: "/ino", Backend: BackendInotify, Ignore: []string{"skip/"}},
	)
	cfg.Scan.OnStartup = false
	cfg.Events = []string{model.EventCreate, model.EventModify, model.EventMove}
	e := newFakeEnv(t, cfg)
	e.start()
	e.waitState("/fan", stateIs(model.TreeOnline))
	e.waitState("/ino", stateIs(model.TreeOnline))
	e.settle(0, 50*time.Millisecond)
	inoAdds := e.backends[BackendInotify].addCount("/ino")
	fanAdds := e.backends[BackendFanotify].addCount("/fan")

	reload := func(c *config.Config) []model.Job {
		t.Helper()
		m := len(e.jw.all())
		if err := e.w.Reload(c); err != nil {
			t.Fatal(err)
		}
		return e.settle(m, 100*time.Millisecond)
	}
	rescans := func(js []model.Job, root string) int { return countType(js, model.JobRescan, root) }

	// Unrelated change (an event type removed): nothing to reconcile.
	c1 := *cfg
	c1.Events = []string{model.EventCreate, model.EventModify}
	if js := reload(&c1); rescans(js, "/fan")+rescans(js, "/ino") != 0 {
		t.Fatalf("rescan without a reason:%s", fmtJobs(js))
	}

	// The inotify tree's own pattern removed: re-attach + rescan of /ino only.
	c2 := c1
	c2.Trees = []config.Tree{cfg.Trees[0], {Path: "/ino", Backend: BackendInotify}}
	js := reload(&c2)
	if rescans(js, "/ino") != 1 || rescans(js, "/fan") != 0 {
		t.Fatalf("pattern of /ino removed:%s", fmtJobs(js))
	}
	if n := e.backends[BackendInotify].addCount("/ino"); n != inoAdds+1 {
		t.Errorf("inotify watches of /ino not rebuilt: %d adds, want %d", n, inoAdds+1)
	}

	// A global pattern added: both trees rescan; fanotify filters in the
	// watcher and needs no re-attach.
	c3 := c2
	c3.Ignore = []string{"*.tmp"}
	js = reload(&c3)
	if rescans(js, "/ino") != 1 || rescans(js, "/fan") != 1 {
		t.Fatalf("global pattern added:%s", fmtJobs(js))
	}
	if n := e.backends[BackendFanotify].addCount("/fan"); n != fanAdds {
		t.Errorf("fanotify tree re-attached needlessly: %d adds, want %d", n, fanAdds)
	}

	// An event type enabled again: changes of that type were not recorded.
	c4 := c3
	c4.Events = []string{model.EventCreate, model.EventModify, model.EventDelete}
	js = reload(&c4)
	if rescans(js, "/ino") != 1 || rescans(js, "/fan") != 1 {
		t.Fatalf("event type enabled:%s", fmtJobs(js))
	}
	for _, j := range js {
		if j.Type == model.JobRescan && j.Reason != "configuration changed" {
			t.Errorf("rescan reason %q", j.Reason)
		}
	}
}

// TestUnitFilterPassesMovesOfDisabledType: the event-type filter applies to
// every type except moves, which the indexer needs to keep the index
// consistent (see TestMoveDisabledStillReportsRenames).
func TestUnitFilterPassesMovesOfDisabledType(t *testing.T) {
	cfg := unitConfig(t, config.Tree{Path: "/t"})
	cfg.Events = []string{model.EventCreate}
	e := newFakeEnv(t, cfg)
	w := e.w
	w.setActive("/t", true)
	if _, ok := w.filter(RawEvent{Type: model.JobDelete, Path: "/t/a"}); ok {
		t.Error("delete of a disabled type accepted")
	}
	got, ok := w.filter(RawEvent{Type: model.JobMove, Path: "/t/b", OldPath: "/t/a"})
	if !ok || got.Path != "/t/b" || got.OldPath != "/t/a" || got.Root != "/t" {
		t.Errorf("move with \"move\" disabled: got %+v, %v; want it passed unchanged", got, ok)
	}
}

func TestUnitFilter(t *testing.T) {
	cfg := unitConfig(t, config.Tree{Path: "/t", Ignore: []string{"build/"}}, config.Tree{Path: "/u"})
	cfg.Ignore = []string{"*.swp"}
	cfg.Events = []string{model.EventCreate, model.EventMove, model.EventModify}
	inner := config.Default()
	inner.DataDir = "/t/data"
	e := newFakeEnv(t, cfg)
	w := e.w
	w.dataDir = "/t/data" // the data dir may live inside a tree
	w.setActive("/t", true)
	w.setActive("/u", true)
	f := func(ev RawEvent) (RawEvent, bool) { return w.filter(ev) }
	dir := boolPtr(true)
	for _, c := range []struct {
		ev   RawEvent
		ok   bool
		want RawEvent
	}{
		{RawEvent{Type: model.JobCreate, Path: "/t/a"}, true, RawEvent{Type: model.JobCreate, Path: "/t/a", Root: "/t"}},
		{RawEvent{Type: model.JobCreate, Path: "/t/a.swp"}, false, RawEvent{}},
		{RawEvent{Type: model.JobCreate, Path: "/t/x/build", IsDir: dir}, false, RawEvent{}},
		{RawEvent{Type: model.JobCreate, Path: "/t/x/build/deep/file"}, false, RawEvent{}},
		{RawEvent{Type: model.JobCreate, Path: "/t/x/build"}, true, RawEvent{Type: model.JobCreate, Path: "/t/x/build", Root: "/t"}}, // a file named build
		{RawEvent{Type: model.JobCreate, Path: "/t/data/jobs/1.json"}, false, RawEvent{}},
		{RawEvent{Type: model.JobCreate, Path: "/other/a"}, false, RawEvent{}},
		{RawEvent{Type: model.JobCreate, Path: "/tt/a"}, false, RawEvent{}},
		{RawEvent{Type: model.JobAttrib, Path: "/t/a"}, false, RawEvent{}}, // disabled type
		{RawEvent{Type: model.JobCloseWrite, Path: "/t/a"}, true, RawEvent{Type: model.JobCloseWrite, Path: "/t/a", Root: "/t"}},
		{RawEvent{Type: model.JobRescan, Path: "/t/d"}, true, RawEvent{Type: model.JobRescan, Path: "/t/d", Root: "/t"}},
		{RawEvent{Type: model.JobMove, Path: "/t/b", OldPath: "/t/a"}, true, RawEvent{Type: model.JobMove, Path: "/t/b", OldPath: "/t/a", Root: "/t"}},
		{RawEvent{Type: model.JobMove, Path: "/other/b", OldPath: "/t/a"}, true, RawEvent{Type: model.JobMove, OldPath: "/t/a", Root: "/t"}},
		{RawEvent{Type: model.JobMove, Path: "/t/b", OldPath: "/t/b.swp"}, true, RawEvent{Type: model.JobMove, Path: "/t/b", Root: "/t"}},
		{RawEvent{Type: model.JobMove, Path: "/u/b", OldPath: "/t/a"}, true, RawEvent{Type: model.JobMove, Path: "/u/b", OldPath: "/t/a", Root: "/u"}},
		{RawEvent{Type: model.JobMove, Path: "/x", OldPath: "/y"}, false, RawEvent{}},
	} {
		got, ok := f(c.ev)
		if ok != c.ok || (ok && (got.Path != c.want.Path || got.OldPath != c.want.OldPath || got.Root != c.want.Root)) {
			t.Errorf("filter(%+v) = %+v, %v; want %+v, %v", c.ev, got, ok, c.want, c.ok)
		}
	}
	// Inactive (offline) trees drop events.
	w.setActive("/u", false)
	if _, ok := f(RawEvent{Type: model.JobCreate, Path: "/u/a"}); ok {
		t.Error("event of an inactive tree accepted")
	}
	// skip: data dir and ignored directories are not descended into.
	if !w.skip("/t/data", true) || !w.skip("/t/x/build", true) || w.skip("/t/x", true) || w.skip("/elsewhere", true) {
		t.Error("skip")
	}
}

func TestUnitRunTwiceAndNilConfig(t *testing.T) {
	if _, err := New(nil, nil); err == nil {
		t.Fatal("nil config accepted")
	}
	cfg := unitConfig(t)
	cfg.Trees = []config.Tree{{Path: "/t", Ignore: []string{"[x"}}}
	if _, err := New(cfg, nil); err == nil {
		t.Fatal("invalid pattern accepted")
	}
	cfg = unitConfig(t)
	w, err := New(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(cfg.JobsDir(), ".tmp")); err != nil || !fi.IsDir() {
		t.Fatalf("jobs dir not created: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	time.Sleep(20 * time.Millisecond)
	if err := w.Run(ctx); err == nil {
		t.Fatal("second Run accepted")
	}
	if err := w.Reload(cfg); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Reload after Run returned does not block.
	if err := w.Reload(cfg); err != nil {
		t.Fatal(err)
	}
}

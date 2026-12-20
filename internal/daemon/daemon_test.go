package daemon

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/daropotter/index-watcher/internal/access"
	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/engine"
	"github.com/daropotter/index-watcher/internal/indexer"
	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/watch"
)

func testLogger(t *testing.T) *slog.Logger {
	t.Helper()
	return slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(b []byte) (int, error) {
	w.t.Helper()
	w.t.Log(strings.TrimRight(string(b), "\n"))
	return len(b), nil
}

// fakeComponent records reloads and runs until ctx is done (or fails).
type fakeComponent struct {
	mu        sync.Mutex
	reloads   []*config.Config
	failAt    chan error // when a value arrives, Run returns it
	started   chan struct{}
	stopped   atomic.Bool
	reloadErr error
}

func newFake() *fakeComponent {
	return &fakeComponent{failAt: make(chan error, 1), started: make(chan struct{})}
}

func (f *fakeComponent) Run(ctx context.Context) error {
	close(f.started)
	defer f.stopped.Store(true)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-f.failAt:
		return err
	}
}

func (f *fakeComponent) Reload(cfg *config.Config) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reloads = append(f.reloads, cfg)
	return f.reloadErr
}

func (f *fakeComponent) reloadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reloads)
}

func (f *fakeComponent) lastReload() *config.Config {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reloads) == 0 {
		return nil
	}
	return f.reloads[len(f.reloads)-1]
}

// newTestDaemon writes a config file and returns a daemon wired to fakes.
func newTestDaemon(t *testing.T, fakes ...*fakeComponent) (*daemon, string) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "etc", "config.toml")
	cfg := config.Default()
	cfg.DataDir = filepath.Join(dir, "data")
	cfg.Socket = filepath.Join(dir, "run", "s.sock")
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	d := &daemon{
		opts:      Options{Role: RoleBoth, ConfigPath: cfgPath, ShutdownTimeout: 5 * time.Second},
		log:       testLogger(t),
		cfg:       loaded,
		notifier:  &Notifier{},
		reloadReq: make(chan reloadRequest, 1),
		signals:   make(chan os.Signal, 4),
	}
	for i, f := range fakes {
		d.components = append(d.components, component{name: "fake" + string(rune('A'+i)), run: f.Run, reload: f.Reload})
	}
	return d, cfgPath
}

// loopResult caches the result of a background loop run.
type loopResult struct {
	ch   chan error
	once sync.Once
	err  error
	got  bool
}

func (r *loopResult) wait(timeout time.Duration) (error, bool) {
	r.once.Do(func() {
		select {
		case r.err = <-r.ch:
			r.got = true
		case <-time.After(timeout):
		}
	})
	return r.err, r.got
}

func startLoop(t *testing.T, d *daemon) (context.CancelFunc, *loopResult) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	res := &loopResult{ch: make(chan error, 1)}
	go func() { res.ch <- d.loop(ctx) }()
	t.Cleanup(func() {
		cancel()
		if _, ok := res.wait(10 * time.Second); !ok {
			t.Error("loop did not stop")
		}
	})
	return cancel, res
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLoopStopsOnSignal(t *testing.T) {
	a, b := newFake(), newFake()
	d, _ := newTestDaemon(t, a, b)
	_, done := startLoop(t, d)
	<-a.started
	<-b.started
	d.signals <- syscall.SIGTERM
	err, ok := done.wait(5 * time.Second)
	if !ok || err != nil {
		t.Fatalf("loop = %v, stopped %v", err, ok)
	}
	if !a.stopped.Load() || !b.stopped.Load() {
		t.Error("components not stopped")
	}
}

func TestLoopStopsOnContext(t *testing.T) {
	a := newFake()
	d, _ := newTestDaemon(t, a)
	cancel, done := startLoop(t, d)
	<-a.started
	cancel()
	if err, ok := done.wait(5 * time.Second); !ok || err != nil {
		t.Fatalf("loop = %v, stopped %v", err, ok)
	}
}

func TestLoopComponentFailureStopsAll(t *testing.T) {
	a, b := newFake(), newFake()
	d, _ := newTestDaemon(t, a, b)
	_, done := startLoop(t, d)
	<-a.started
	<-b.started
	a.failAt <- errors.New("disk on fire")
	err, ok := done.wait(5 * time.Second)
	if !ok || err == nil || !strings.Contains(err.Error(), "disk on fire") || !strings.Contains(err.Error(), "fakeA") {
		t.Fatalf("loop = %v, stopped %v", err, ok)
	}
	if !b.stopped.Load() {
		t.Error("other component not stopped")
	}
}

func TestLoopComponentReturningNilIsAnError(t *testing.T) {
	a := newFake()
	d, _ := newTestDaemon(t, a)
	_, done := startLoop(t, d)
	<-a.started
	a.failAt <- nil
	if err, ok := done.wait(5 * time.Second); !ok || err == nil || !strings.Contains(err.Error(), "unexpectedly") {
		t.Fatalf("loop = %v, stopped %v", err, ok)
	}
}

func TestReloadOnSIGHUPAndFileChange(t *testing.T) {
	a := newFake()
	d, cfgPath := newTestDaemon(t, a)
	startLoop(t, d)
	<-a.started

	// Unchanged file: SIGHUP does not reload components.
	d.signals <- syscall.SIGHUP
	time.Sleep(300 * time.Millisecond)
	if n := a.reloadCount(); n != 0 {
		t.Fatalf("reloads after no-op SIGHUP = %d", n)
	}

	// A changed file is picked up by the file watcher.
	cfg, _ := config.Load(cfgPath)
	cfg.Hash.Algorithm = "blake3"
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "reload after file change", func() bool { return a.reloadCount() == 1 })
	if got := a.lastReload().Hash.Algorithm; got != "blake3" {
		t.Errorf("reloaded algorithm = %q", got)
	}
	if d.config().Hash.Algorithm != "blake3" {
		t.Error("daemon config not updated")
	}
}

func TestReloadKeepsConfigOnError(t *testing.T) {
	a := newFake()
	d, cfgPath := newTestDaemon(t, a)
	before := d.config()

	if err := os.WriteFile(cfgPath, []byte("hash = 5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.reload("test"); err == nil || !strings.Contains(err.Error(), "keeping") {
		t.Fatalf("reload(invalid) = %v", err)
	}
	if d.config() != before || a.reloadCount() != 0 {
		t.Error("invalid config was applied")
	}

	if err := os.Remove(cfgPath); err != nil {
		t.Fatal(err)
	}
	if err := d.reload("test"); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("reload(missing) = %v", err)
	}
	if d.config() != before || a.reloadCount() != 0 {
		t.Error("default config applied after the file disappeared")
	}
}

func TestReloadKeepsImmutableSettings(t *testing.T) {
	a := newFake()
	d, cfgPath := newTestDaemon(t, a)
	old := d.config()
	cfg, _ := config.Load(cfgPath)
	cfg.DataDir = "/elsewhere"
	cfg.Socket = "/elsewhere/s.sock"
	cfg.NodeID = 9
	cfg.Thumbnails.Enabled = true
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatal(err)
	}
	if err := d.reload("test"); err != nil {
		t.Fatal(err)
	}
	got := a.lastReload()
	if got == nil {
		t.Fatal("not reloaded")
	}
	if got.DataDir != old.DataDir || got.Socket != old.Socket || got.NodeID != old.NodeID || !got.Thumbnails.Enabled {
		t.Errorf("reloaded config = %+v", got)
	}
}

func TestReloadReportsComponentErrors(t *testing.T) {
	a := newFake()
	a.reloadErr = errors.New("cannot watch /x")
	d, cfgPath := newTestDaemon(t, a)
	cfg, _ := config.Load(cfgPath)
	cfg.Events = []string{"create"}
	cfg.Save(cfgPath)
	err := d.reload("test")
	if err == nil || !strings.Contains(err.Error(), "cannot watch /x") {
		t.Fatalf("reload = %v", err)
	}
	// The new configuration is still in effect (other parts applied it).
	if len(d.config().Events) != 1 {
		t.Error("config not updated")
	}
}

func TestHandleReload(t *testing.T) {
	a := newFake()
	d, cfgPath := newTestDaemon(t, a)
	startLoop(t, d)
	<-a.started
	emit := func(engine.Row) error { return nil }

	if _, err := d.handle(context.Background(), &engine.Request{Op: OpReload}, access.Creds{UID: 1000}, emit); err == nil || !strings.Contains(err.Error(), "root") {
		t.Fatalf("non-root reload = %v", err)
	}
	cfg, _ := config.Load(cfgPath)
	cfg.Ignore = []string{"*.tmp"}
	cfg.Save(cfgPath)
	sum, err := d.handle(context.Background(), &engine.Request{Op: OpReload}, access.Root, emit)
	if err != nil || sum.Message == "" {
		t.Fatalf("root reload = %+v, %v", sum, err)
	}
	if len(d.config().Ignore) != 1 {
		t.Error("reload did not apply")
	}
	// Invalid configuration: the error is reported to the caller.
	os.WriteFile(cfgPath, []byte("bogus = true\n"), 0o600)
	if _, err := d.handle(context.Background(), &engine.Request{Op: OpReload}, access.Root, emit); err == nil || !strings.Contains(err.Error(), "unknown keys") {
		t.Fatalf("invalid reload = %v", err)
	}
}

func TestEmitStatusFiltersForNonRoot(t *testing.T) {
	rows := []engine.Row{
		{"role": RoleRowIndexer, "state": "running", "scanning": "/home/alice/secret", "last_error": "hash /home/alice/x: EIO"},
		{"role": RoleRowWatcher, "state": "running"},
		{"role": RoleRowTree, "path": "/home/alice/private", "state": "online"},
		{"role": RoleRowTree, "path": "/srv/public", "state": "offline", "reason": "mount changed"},
	}
	visible := func(p string) bool { return p == "/srv/public" }
	var got []engine.Row
	emit := func(r engine.Row) error { got = append(got, r); return nil }

	sum, err := emitStatus(rows, access.Creds{UID: 1000}, visible, emit)
	if err != nil || sum.Count != 3 || len(got) != 3 {
		t.Fatalf("non-root: %+v %v %v", sum, err, got)
	}
	if got[0]["scanning"] != "yes" || got[0]["last_error"] != "(hidden)" {
		t.Errorf("indexer row not redacted: %v", got[0])
	}
	if got[2]["path"] != "/srv/public" || got[2]["reason"] != "mount changed" {
		t.Errorf("tree row: %v", got[2])
	}

	got = nil
	sum, _ = emitStatus(rows, access.Root, func(string) bool { return false }, emit)
	if sum.Count != 4 || got[0]["scanning"] != "/home/alice/secret" {
		t.Errorf("root: %+v %v", sum, got)
	}
}

func TestBuildStatusRows(t *testing.T) {
	cfg := config.Default()
	cfg.Trees = []config.Tree{{Path: "/data/a", Backend: "inotify"}, {Path: "/data/b"}}
	rows := BuildStatusRows(StatusInput{
		Cfg:          cfg,
		Version:      "1.2.3",
		IndexerState: StateRunning,
		IndexerPID:   10,
		Indexer:      &indexer.Status{QueueLen: 3, JobsProcessed: 99, Scanning: "/data/a"},
		WatcherState: StateRunning,
		Watcher: &watch.Status{PID: 11, JobsOut: 7, Trees: []watch.TreeStatus{
			{Path: "/data/a", Backend: "fanotify", State: "online", FSType: "ext4"},
			{Path: "/data/b", Backend: "inotify", State: "offline", Reason: "unmounted"},
		}},
		Trees: []model.TreeState{
			{Path: "/data/a", State: "online", LastScanNs: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).UnixNano()},
			{Path: "/data/old", State: "offline"},
		},
	})
	if len(rows) != 5 {
		t.Fatalf("rows = %v", rows)
	}
	ix := rows[0]
	if ix["role"] != "indexer" || ix["queue_len"] != int64(3) || ix["jobs_processed"] != int64(99) || ix["pid"] != int64(10) ||
		ix["hash_algo"] != "xxh3-128" || ix["version"] != "1.2.3" {
		t.Errorf("indexer row = %v", ix)
	}
	w := rows[1]
	if w["role"] != "watcher" || w["pid"] != int64(11) || w["jobs_written"] != int64(7) {
		t.Errorf("watcher row = %v", w)
	}
	a, b, old := rows[2], rows[3], rows[4]
	if a["path"] != "/data/a" || a["state"] != "online" || a["backend"] != "fanotify" || a["fs_type"] != "ext4" || a["last_scan"] != "2026-01-02T03:04:05Z" {
		t.Errorf("tree a = %v", a)
	}
	if b["path"] != "/data/b" || b["state"] != "offline" || b["reason"] != "unmounted" {
		t.Errorf("tree b = %v", b)
	}
	if old["path"] != "/data/old" || old["state"] != "removed" {
		t.Errorf("removed tree = %v", old)
	}
	for _, r := range rows {
		for k := range r {
			found := false
			for _, f := range StatusFields {
				if f == k {
					found = true
				}
			}
			if !found {
				t.Errorf("field %q missing from StatusFields", k)
			}
		}
	}
}

func TestBuildStatusRowsStoppedRoles(t *testing.T) {
	rows := BuildStatusRows(StatusInput{Cfg: config.Default(), IndexerState: StateRunning, WatcherState: StateStopped,
		Watcher: &watch.Status{PID: 55, Trees: []watch.TreeStatus{{Path: "/stale", State: "online"}}}})
	if rows[1]["state"] != StateStopped || rows[1]["pid"] != nil {
		t.Errorf("watcher row = %v", rows[1])
	}
	if len(rows) != 2 {
		t.Errorf("stale watcher trees must be ignored: %v", rows)
	}
}

func TestNotifier(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "iwn")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "notify")
	pc, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	t.Setenv("NOTIFY_SOCKET", sock)
	n := NewNotifier()
	defer n.Close()
	if !n.Enabled() {
		t.Fatal("notifier disabled")
	}
	if err := n.Notify("READY=1", "STATUS=ok"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 256)
	pc.SetReadDeadline(time.Now().Add(5 * time.Second))
	k, _, err := pc.ReadFromUnix(buf)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf[:k]) != "READY=1\nSTATUS=ok" {
		t.Errorf("got %q", buf[:k])
	}
	msg := reloadingMessage()
	if msg[0] != "RELOADING=1" || !strings.HasPrefix(msg[1], "MONOTONIC_USEC=") || msg[1] == "MONOTONIC_USEC=0" {
		t.Errorf("reloading message = %v", msg)
	}
}

func TestNotifierDisabled(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "")
	n := NewNotifier()
	if n.Enabled() || n.Notify("READY=1") != nil {
		t.Error("notifier without NOTIFY_SOCKET must be a no-op")
	}
	var nilN *Notifier
	if nilN.Notify("READY=1") != nil || nilN.Close() != nil {
		t.Error("nil notifier must be a no-op")
	}
	bad := &Notifier{addr: "relative"}
	if bad.Notify("READY=1") == nil {
		t.Error("relative NOTIFY_SOCKET accepted")
	}
}

func TestLocks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "indexer.lock")
	held, _, err := ProbeLock(path)
	if err != nil || held {
		t.Fatalf("probe of missing lock = %v, %v", held, err)
	}
	l, err := AcquireLock(path)
	if err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("lock mode = %v", fi.Mode())
	}
	held, pid, err := ProbeLock(path)
	if err != nil || !held || pid != os.Getpid() {
		t.Errorf("probe = %v, %d, %v", held, pid, err)
	}
	_, err = AcquireLock(path)
	if !errors.Is(err, ErrLocked) || !strings.Contains(err.Error(), "another instance is running") {
		t.Errorf("second acquire = %v", err)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	held, _, _ = ProbeLock(path)
	if held {
		t.Error("lock still held after release")
	}
	l2, err := AcquireLock(path)
	if err != nil {
		t.Fatalf("re-acquire: %v", err)
	}
	l2.Release()
}

func TestLogger(t *testing.T) {
	t.Setenv("JOURNAL_STREAM", "")
	var buf bytes.Buffer
	l, err := NewLogger(&buf, "warn")
	if err != nil {
		t.Fatal(err)
	}
	l.Info("hidden")
	l.Warn("shown", "k", "v")
	out := buf.String()
	if strings.Contains(out, "hidden") || !strings.Contains(out, "level=WARN msg=shown k=v") || !strings.Contains(out, "time=") {
		t.Errorf("output = %q", out)
	}
	if _, err := NewLogger(&buf, "loud"); err == nil {
		t.Error("bad level accepted")
	}
}

func TestLoggerJournal(t *testing.T) {
	t.Setenv("JOURNAL_STREAM", "8:1234")
	var buf bytes.Buffer
	l, err := NewLogger(&buf, "debug")
	if err != nil {
		t.Fatal(err)
	}
	l.Debug("d")
	l.Info("i")
	l.Warn("w")
	l.Error("e")
	want := "<7>level=DEBUG msg=d\n<6>level=INFO msg=i\n<4>level=WARN msg=w\n<3>level=ERROR msg=e\n"
	if buf.String() != want {
		t.Errorf("output = %q, want %q", buf.String(), want)
	}
}

func TestParseLevel(t *testing.T) {
	for in, want := range map[string]slog.Level{"": slog.LevelInfo, "DEBUG": slog.LevelDebug, "warning": slog.LevelWarn, "error": slog.LevelError} {
		if got, err := ParseLevel(in); err != nil || got != want {
			t.Errorf("ParseLevel(%q) = %v, %v", in, got, err)
		}
	}
}

func TestCountJobs(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"00000000000000000001.json", "00000000000000000002.json", ".tmp", ".x.json", "notes.txt"} {
		os.WriteFile(filepath.Join(dir, n), nil, 0o600)
	}
	os.Mkdir(filepath.Join(dir, "sub.json"), 0o700)
	if n, err := countJobs(dir); err != nil || n != 2 {
		t.Errorf("countJobs = %d, %v", n, err)
	}
}

func TestEnsureDataDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "b")
	if err := ensureDataDir(dir); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(dir)
	if fi.Mode().Perm() != 0o700 {
		t.Errorf("mode = %v", fi.Mode().Perm())
	}
	f := filepath.Join(t.TempDir(), "file")
	os.WriteFile(f, nil, 0o600)
	if err := ensureDataDir(f); err == nil {
		t.Error("file accepted as data dir")
	}
}

func TestRunRejectsBadRole(t *testing.T) {
	if err := Run(context.Background(), Options{Role: "nope"}); err == nil {
		t.Error("bad role accepted")
	}
}

func TestRunConfigError(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.toml")
	os.WriteFile(p, []byte("nope = 1\n"), 0o600)
	err := Run(context.Background(), Options{Role: RoleBoth, ConfigPath: p, Logger: testLogger(t)})
	if err == nil || !strings.Contains(err.Error(), "load configuration") {
		t.Errorf("Run = %v", err)
	}
}

// A second instance of a role fails fast with a clear error, before any
// component is created.
func TestRunSecondInstance(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = filepath.Join(dir, "data")
	cfg.Socket = filepath.Join(dir, "s.sock")
	p := filepath.Join(dir, "c.toml")
	if err := cfg.Save(p); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(cfg.DataDir, 0o700)
	l, err := AcquireLock(filepath.Join(cfg.DataDir, WatcherLockName))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	err = Run(context.Background(), Options{Role: RoleWatcher, ConfigPath: p, Logger: testLogger(t)})
	if !errors.Is(err, ErrLocked) || !strings.Contains(err.Error(), "another instance is running") {
		t.Errorf("Run = %v", err)
	}
}

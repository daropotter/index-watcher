// Package daemon runs the long-lived roles of index-watcher: the watcher, the
// indexer (with the query socket) or both in one process (docs/DESIGN.md §2).
package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/daropotter/index-watcher/internal/access"
	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/engine"
	"github.com/daropotter/index-watcher/internal/indexer"
	"github.com/daropotter/index-watcher/internal/ipc"
	"github.com/daropotter/index-watcher/internal/store"
	"github.com/daropotter/index-watcher/internal/watch"
)

// Role selects what a daemon process runs.
type Role string

// Roles.
const (
	RoleWatcher Role = "watcher"
	RoleIndexer Role = "indexer"
	RoleBoth    Role = "both"
)

func (r Role) watcher() bool { return r == RoleWatcher || r == RoleBoth }
func (r Role) indexer() bool { return r == RoleIndexer || r == RoleBoth }

// Lock file names inside the data directory.
const (
	WatcherLockName = "watcher.lock"
	IndexerLockName = "indexer.lock"
)

// OpReload is a daemon-level socket operation (root only): reload the
// configuration file now and report the outcome. The CLI sends it after
// editing the configuration.
const OpReload = "reload"

// OpStatus is answered by the daemon itself (not the engine) so that rows
// can be filtered per caller.
const OpStatus = "status"

// Options configure Run.
type Options struct {
	Role       Role
	ConfigPath string
	// Logger receives all logs. When nil, a text logger on Stderr with
	// LogLevel is created.
	Logger   *slog.Logger
	LogLevel string
	Stderr   io.Writer // default os.Stderr
	Version  string    // reported by the status operation
	// ShutdownTimeout bounds how long Run waits for components after a
	// stop request (default 30s).
	ShutdownTimeout time.Duration
}

// Run runs the selected role(s) until ctx is done or SIGTERM/SIGINT
// arrives. SIGHUP and changes of the configuration file reload the
// configuration. Run returns nil on a clean shutdown.
func Run(ctx context.Context, opts Options) error {
	if !opts.Role.watcher() && !opts.Role.indexer() {
		return fmt.Errorf("unknown daemon role %q", opts.Role)
	}
	if opts.ConfigPath == "" {
		opts.ConfigPath = config.DefaultPath
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	if opts.ShutdownTimeout <= 0 {
		opts.ShutdownTimeout = 30 * time.Second
	}
	log := opts.Logger
	if log == nil {
		l, err := NewLogger(opts.Stderr, opts.LogLevel)
		if err != nil {
			return err
		}
		log = l
	}
	log = log.With("role", string(opts.Role))

	cfg, err := config.Load(opts.ConfigPath)
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}
	d := &daemon{
		opts:      opts,
		log:       log,
		cfg:       cfg,
		notifier:  NewNotifier(),
		reloadReq: make(chan reloadRequest, 1),
	}
	defer d.notifier.Close()
	return d.run(ctx)
}

// component is a long-running part of the daemon.
type component struct {
	name   string
	run    func(ctx context.Context) error
	reload func(cfg *config.Config) error // may be nil
}

type reloadRequest struct {
	reason string
	result chan error // may be nil (fire and forget)
}

type daemon struct {
	opts     Options
	log      *slog.Logger
	notifier *Notifier

	mu  sync.Mutex
	cfg *config.Config

	locks      []*Lock
	store      *store.Store
	engine     *engine.Engine
	indexer    *indexer.Indexer
	watcher    *watch.Watcher
	server     *ipc.Server
	components []component

	reloadReq chan reloadRequest

	// signals delivers SIGHUP/SIGTERM/SIGINT; replaced in tests.
	signals chan os.Signal
}

func (d *daemon) config() *config.Config {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cfg
}

func (d *daemon) run(ctx context.Context) (err error) {
	cfg := d.config()
	if len(cfg.Trees) == 0 {
		d.log.Warn("no trees configured; add one with 'index-watcher tree add PATH'")
	}
	if err := ensureDataDir(cfg.DataDir); err != nil {
		return err
	}
	if err := d.acquireLocks(cfg); err != nil {
		return err
	}
	defer d.releaseLocks()

	defer d.closeResources()
	if err := d.setup(cfg); err != nil {
		return err
	}
	return d.loop(ctx)
}

// ensureDataDir creates the data directory (mode 0700) if needed. An
// existing directory keeps its mode (install may have set a group).
func ensureDataDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create data directory: %w", err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("data directory: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("data directory %s is not a directory", dir)
	}
	return nil
}

func (d *daemon) acquireLocks(cfg *config.Config) error {
	var names []string
	if d.opts.Role.watcher() {
		names = append(names, WatcherLockName)
	}
	if d.opts.Role.indexer() {
		names = append(names, IndexerLockName)
	}
	for _, n := range names {
		l, err := AcquireLock(filepath.Join(cfg.DataDir, n))
		if err != nil {
			d.releaseLocks()
			return fmt.Errorf("cannot start the %s: %w", strings.TrimSuffix(n, ".lock"), err)
		}
		d.locks = append(d.locks, l)
	}
	return nil
}

func (d *daemon) releaseLocks() {
	for _, l := range d.locks {
		l.Release()
	}
	d.locks = nil
}

// setup builds the components of the configured role(s).
func (d *daemon) setup(cfg *config.Config) error {
	if d.opts.Role.indexer() {
		st, err := store.Open(cfg.DBPath())
		if err != nil {
			return fmt.Errorf("open database %s: %w", cfg.DBPath(), err)
		}
		d.store = st
		// A watcher in this process reloads after the indexer and writes
		// the configuration rescans itself.
		ix, err := indexer.NewWithOptions(cfg, st, d.log.With("component", "indexer"), indexer.Options{NoReloadRescans: d.opts.Role.watcher()})
		if err != nil {
			return fmt.Errorf("start indexer: %w", err)
		}
		d.indexer = ix
		d.engine = engine.New(st, cfg)
		d.engine.SetLogger(d.log.With("component", "engine"))
		// No engine status provider: the daemon answers op status itself
		// (handle), with per-caller redaction.
		if err := os.MkdirAll(filepath.Dir(cfg.Socket), 0o755); err != nil {
			return fmt.Errorf("create socket directory: %w", err)
		}
		srv, err := ipc.Listen(cfg.Socket, d.handle, ipc.Options{Logger: d.log.With("component", "socket")})
		if err != nil {
			return err
		}
		d.server = srv
		d.components = append(d.components,
			component{name: "indexer", run: ix.Run, reload: ix.Reload},
			component{name: "socket server", run: srv.Serve},
		)
	}
	if d.opts.Role.watcher() {
		w, err := watch.New(cfg, d.log.With("component", "watcher"))
		if err != nil {
			return fmt.Errorf("start watcher: %w", err)
		}
		d.watcher = w
		d.components = append(d.components, component{name: "watcher", run: w.Run, reload: w.Reload})
	}
	return nil
}

func (d *daemon) closeResources() {
	if d.server != nil {
		d.server.Close()
	}
	if d.store != nil {
		if err := d.store.Close(); err != nil {
			d.log.Warn("closing database failed", "err", err)
		}
	}
}

// loop starts the components and waits for a stop condition.
func (d *daemon) loop(parent context.Context) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	if d.signals == nil {
		d.signals = make(chan os.Signal, 4)
		signal.Notify(d.signals, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)
		defer signal.Stop(d.signals)
	}

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	fail := func(err error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
		cancel()
	}
	for _, c := range d.components {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := c.run(ctx)
			switch {
			case ctx.Err() != nil:
				if err != nil && !errors.Is(err, context.Canceled) {
					d.log.Warn(c.name+" stopped with an error", "err", err)
				}
			case err != nil:
				d.log.Error(c.name+" failed", "err", err)
				fail(fmt.Errorf("%s: %w", c.name, err))
			default:
				fail(fmt.Errorf("%s stopped unexpectedly", c.name))
			}
		}()
	}

	// Configuration file watcher: a failure only disables automatic
	// reloads (SIGHUP and the reload operation still work).
	wg.Add(1)
	go func() {
		defer wg.Done()
		err := config.Watch(ctx, d.opts.ConfigPath, func() { d.requestReloadAsync("configuration file changed") })
		if err != nil && ctx.Err() == nil {
			d.log.Warn("watching the configuration file failed; use SIGHUP to reload", "err", err)
		}
	}()

	// Reloads are serialized in one goroutine.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case r := <-d.reloadReq:
				err := d.reload(r.reason)
				if r.result != nil {
					r.result <- err
				}
			}
		}
	}()

	d.log.Info("started", "config", d.opts.ConfigPath, "trees", len(d.config().Trees), "pid", os.Getpid(), "version", d.opts.Version)
	d.notify("READY=1", "STATUS="+d.statusLine())

	stopReason := ""
wait:
	for {
		select {
		case <-ctx.Done():
			if parent.Err() != nil {
				stopReason = "context cancelled"
			}
			break wait
		case sig := <-d.signals:
			switch sig {
			case syscall.SIGHUP:
				d.requestReloadAsync("SIGHUP")
			default:
				stopReason = sig.String()
				break wait
			}
		}
	}
	if stopReason != "" {
		d.log.Info("stopping", "reason", stopReason)
	}
	d.notify("STOPPING=1", "STATUS=stopping")
	cancel()

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d.opts.ShutdownTimeout):
		d.log.Error("components did not stop in time", "timeout", d.opts.ShutdownTimeout)
		errMu.Lock()
		if firstErr == nil {
			firstErr = errors.New("shutdown timed out")
		}
		errMu.Unlock()
	}
	errMu.Lock()
	defer errMu.Unlock()
	if firstErr == nil {
		d.log.Info("stopped")
	}
	return firstErr
}

func (d *daemon) notify(lines ...string) {
	if err := d.notifier.Notify(lines...); err != nil {
		d.log.Debug("sd_notify failed", "err", err)
	}
}

func (d *daemon) statusLine() string {
	cfg := d.config()
	parts := []string{fmt.Sprintf("%d tree(s)", len(cfg.Trees))}
	if d.indexer != nil {
		parts = append(parts, fmt.Sprintf("queue %d", d.indexer.Status().QueueLen))
	}
	return "running: " + strings.Join(parts, ", ")
}

// requestReloadAsync queues a reload unless one is already queued.
func (d *daemon) requestReloadAsync(reason string) {
	select {
	case d.reloadReq <- reloadRequest{reason: reason}:
	default:
	}
}

// requestReload performs a reload and waits for its outcome.
func (d *daemon) requestReload(ctx context.Context, reason string) error {
	res := make(chan error, 1)
	select {
	case d.reloadReq <- reloadRequest{reason: reason, result: res}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-res:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// reload re-reads the configuration file and applies it. On any error the
// running configuration stays in effect.
func (d *daemon) reload(reason string) error {
	d.notify(reloadingMessage()...)
	defer d.notify("READY=1", "STATUS="+d.statusLine())
	log := d.log.With("reason", reason)

	if _, err := os.Stat(d.opts.ConfigPath); errors.Is(err, os.ErrNotExist) {
		log.Warn("configuration file is missing; keeping the current configuration", "config", d.opts.ConfigPath)
		return fmt.Errorf("configuration file %s is missing; keeping the current configuration", d.opts.ConfigPath)
	}
	next, err := config.Load(d.opts.ConfigPath)
	if err != nil {
		log.Error("invalid configuration; keeping the current one", "err", err)
		return fmt.Errorf("invalid configuration (keeping the current one): %w", err)
	}
	cur := d.config()
	// These settings are bound to resources opened at startup.
	for _, f := range []struct {
		name     string
		old, new *string
	}{
		{"data_dir", &cur.DataDir, &next.DataDir},
		{"socket", &cur.Socket, &next.Socket},
	} {
		if *f.old != *f.new {
			log.Warn("changing "+f.name+" requires a restart; keeping the old value", "old", *f.old, "new", *f.new)
			*f.new = *f.old
		}
	}
	if cur.NodeID != next.NodeID {
		log.Warn("changing node_id requires a restart; keeping the old value", "old", cur.NodeID, "new", next.NodeID)
		next.NodeID = cur.NodeID
	}
	if reflect.DeepEqual(cur, next) {
		log.Debug("configuration unchanged")
		return nil
	}

	var errs []error
	for _, c := range d.components {
		if c.reload == nil {
			continue
		}
		if err := c.reload(next); err != nil {
			log.Error("reloading "+c.name+" failed", "err", err)
			errs = append(errs, fmt.Errorf("%s: %w", c.name, err))
		}
	}
	if d.engine != nil {
		d.engine.SetConfig(next)
	}
	d.mu.Lock()
	d.cfg = next
	d.mu.Unlock()
	if len(errs) > 0 {
		return fmt.Errorf("configuration reloaded with errors: %w", errors.Join(errs...))
	}
	log.Info("configuration reloaded", "trees", len(next.Trees))
	return nil
}

// handle serves one socket request. The op name is validated here, before
// any dispatch, by exact match: the daemon and the engine must route a name
// to the same handler (a variant spelling must not slip past the daemon's
// own handling of status into another one).
func (d *daemon) handle(ctx context.Context, req *engine.Request, c access.Creds, emit func(engine.Row) error) (engine.Summary, error) {
	if req.Op != OpReload && !engine.IsOp(req.Op) {
		return engine.Summary{}, &engine.UsageError{Err: fmt.Errorf("unknown op %q (known: %s, %s)",
			req.Op, strings.Join(engine.Ops, ", "), OpReload)}
	}
	switch req.Op {
	case OpReload:
		if !c.IsRoot() {
			return engine.Summary{}, &engine.UsageError{Err: fmt.Errorf("%s: %w (requires root)", OpReload, engine.ErrPermission)}
		}
		if err := d.requestReload(ctx, "reload request"); err != nil {
			return engine.Summary{}, err
		}
		return engine.Summary{Message: "configuration reloaded"}, nil
	case OpStatus:
		rows := d.statusRows(ctx)
		return emitStatus(rows, c, newVisibility(c), emit)
	}
	return d.engine.Execute(ctx, req, c, emit)
}

// emitStatus sends status rows, hiding trees the caller cannot see and
// redacting details for non-root callers.
func emitStatus(rows []engine.Row, c access.Creds, visible func(string) bool, emit func(engine.Row) error) (engine.Summary, error) {
	n := 0
	for _, r := range rows {
		if !c.IsRoot() {
			if r["role"] == RoleRowTree {
				p, _ := r["path"].(string)
				if p == "" || !visible(p) {
					continue
				}
			}
			r = RedactStatusRow(r)
		}
		if err := emit(r); err != nil {
			return engine.Summary{}, err
		}
		n++
	}
	return engine.Summary{Count: n}, nil
}

// statusRows collects the current status.
func (d *daemon) statusRows(ctx context.Context) []engine.Row {
	cfg := d.config()
	in := StatusInput{Cfg: cfg, Version: d.opts.Version}
	if d.indexer != nil {
		s := d.indexer.Status()
		in.Indexer = &s
		in.IndexerState = StateRunning
		in.IndexerPID = os.Getpid()
	} else {
		in.IndexerState, in.IndexerPID = probeRole(filepath.Join(cfg.DataDir, IndexerLockName))
	}
	if d.watcher != nil {
		s := d.watcher.Status()
		in.Watcher = &s
		in.WatcherState = StateRunning
		in.WatcherPID = os.Getpid()
	} else {
		in.WatcherState, in.WatcherPID = probeRole(filepath.Join(cfg.DataDir, WatcherLockName))
		if s, err := watch.ReadStatus(cfg); err == nil {
			in.Watcher = s
		}
	}
	if d.store != nil {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if trees, err := d.store.Trees(ctx); err == nil {
			in.Trees = trees
		} else {
			d.log.Warn("reading trees for status failed", "err", err)
		}
	}
	return BuildStatusRows(in)
}

// probeRole reports whether the role owning lockPath runs (and its pid).
func probeRole(lockPath string) (string, int) {
	held, pid, err := ProbeLock(lockPath)
	switch {
	case err != nil:
		return StateUnknown, 0
	case held:
		return StateRunning, pid
	}
	return StateStopped, 0
}

// ReadStatus builds status rows without a running daemon in this process
// (used by the CLI with --direct). st may be nil.
func ReadStatus(ctx context.Context, cfg *config.Config, st *store.Store, version string) []engine.Row {
	d := &daemon{cfg: cfg, store: st, log: slog.New(slog.DiscardHandler), opts: Options{Version: version}}
	rows := d.statusRows(ctx)
	if len(rows) > 0 && rows[0]["role"] == RoleRowIndexer {
		if n, err := countJobs(cfg.JobsDir()); err == nil {
			rows[0]["queue_len"] = int64(n)
		}
	}
	return rows
}

// countJobs counts pending job files (non-dot *.json files).
func countJobs(dir string) (int, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range ents {
		name := e.Name()
		if !strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".json") && e.Type().IsRegular() {
			n++
		}
	}
	return n, nil
}

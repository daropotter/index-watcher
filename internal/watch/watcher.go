// Package watch implements the watcher role (see docs/DESIGN.md §6): it
// observes the configured trees with kernel notifications (fanotify,
// inotify) or interval scans, tracks whether each tree is online, and writes
// one job file per relevant change. It never touches the database.
package watch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/ignore"
	"github.com/daropotter/index-watcher/internal/jobs"
	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/mounts"
	"github.com/daropotter/index-watcher/internal/snowflake"
)

// Job sources written by the watcher itself (backends use their name).
const (
	sourceMount   = "mount"
	sourceStartup = "startup"
	sourceScan    = "scan"
	sourceCLI     = "cli"
)

// jobWriter is the part of jobs.Writer the watcher uses.
type jobWriter interface {
	Write(j *model.Job) error
}

// deps are the watcher's replaceable dependencies and tunables (tests
// replace them before Run).
type deps struct {
	checkTree  func(root string, expected *model.MountIdentity, timeout time.Duration) mounts.TreeStatus
	monitor    func(ctx context.Context, onChange func()) error
	newBackend func(name string, opts BackendOptions) (Backend, error)

	probeTimeout     time.Duration // CheckTree probe timeout
	retryMin         time.Duration // first re-check of an offline tree
	retryMax         time.Duration // longest re-check interval
	statusEvery      time.Duration // status file refresh for counter changes
	coalesce         time.Duration // modify coalescing interval
	moveWindow       time.Duration // rename pairing window
	scanOnlyInterval time.Duration // interval of scan-only trees without one
	lostRetry        time.Duration // retry of rescans after failed job writes
	closeTimeout     time.Duration // how long shutdown waits for backends
	ignorePID        int           // events of this pid are dropped (fanotify)
}

func defaultDeps() deps {
	return deps{
		checkTree: mounts.CheckTree,
		monitor:   mounts.Monitor,
		newBackend: func(name string, opts BackendOptions) (Backend, error) {
			switch name {
			case BackendFanotify:
				return newFanotify(opts)
			case BackendInotify:
				return newInotify(opts)
			}
			return nil, fmt.Errorf("watch: unknown backend %q", name)
		},
		probeTimeout:     10 * time.Second,
		retryMin:         5 * time.Second,
		retryMax:         5 * time.Minute,
		statusEvery:      2 * time.Second,
		coalesce:         time.Second,
		moveWindow:       50 * time.Millisecond,
		scanOnlyInterval: 15 * time.Minute,
		lostRetry:        5 * time.Second,
		closeTimeout:     5 * time.Second,
		ignorePID:        os.Getpid(),
	}
}

// Watcher is the watcher role. Create it with New, run it with Run (once)
// and apply configuration changes with Reload (safe to call concurrently
// with Run).
type Watcher struct {
	log       *slog.Logger
	dataDir   string // fixed at New; a changed data_dir needs a restart
	nodeID    int
	writer    jobWriter
	startedAt time.Time
	d         deps

	// mu guards the fields read by the event path (backend goroutines).
	mu       sync.RWMutex
	cfg      *config.Config
	matchers map[string]*ignore.Matcher // per tree root
	active   map[string]bool            // trees whose events are accepted

	coal      *coalescer
	jobsOut   atomic.Int64
	writeErrs atomic.Int64
	errLogged atomic.Int64 // unix ns of the last logged write error
	stale     atomic.Bool  // counters changed since the last status write

	lostMu sync.Mutex
	lost   map[string]bool // trees whose event jobs could not be written

	inMu    sync.Mutex
	inbox   []inMsg
	inCh    chan struct{}
	started atomic.Bool
	done    chan struct{} // closed when Run returns

	statusMu sync.Mutex
	status   Status

	// Owned by the Run goroutine.
	events      []string // event types of the configuration last applied
	trees       map[string]*treeState
	ids         map[string]model.MountIdentity
	backends    map[string]Backend
	backendFail map[string]error
	evalCh      chan evalResult
	lostAt      time.Time // next retry of lost rescans (zero = none)
	statusAt    time.Time // next status write (zero = none)
	ctlPollAt   time.Time // next control dir listing when no notifier
}

// inMsg is a message to the Run goroutine.
type inMsg struct {
	ev     *RawEvent      // backend error or overflow
	reload *config.Config // new configuration
	ack    chan struct{}  // closed when the reload was applied
}

// New creates a watcher for cfg. It creates the jobs directory and fails on
// invalid ignore patterns.
func New(cfg *config.Config, log *slog.Logger) (*Watcher, error) {
	if cfg == nil {
		return nil, errors.New("watch: nil config")
	}
	if log == nil {
		log = slog.Default()
	}
	ms, err := buildMatchers(cfg)
	if err != nil {
		return nil, err
	}
	gen, err := snowflake.New(cfg.NodeID)
	if err != nil {
		return nil, fmt.Errorf("watch: %w", err)
	}
	jw, err := jobs.NewWriter(cfg.JobsDir(), gen)
	if err != nil {
		return nil, fmt.Errorf("watch: %w", err)
	}
	return newWatcher(cfg, log, jw, ms, defaultDeps()), nil
}

func newWatcher(cfg *config.Config, log *slog.Logger, jw jobWriter, ms map[string]*ignore.Matcher, d deps) *Watcher {
	w := &Watcher{
		log:      log,
		dataDir:  cfg.DataDir,
		nodeID:   cfg.NodeID,
		writer:   jw,
		d:        d,
		cfg:      cfg,
		matchers: ms,
		active:   map[string]bool{},
		lost:     map[string]bool{},
		inCh:     make(chan struct{}, 1),
		done:     make(chan struct{}),
	}
	w.coal = newCoalescer(d.coalesce, w.writeEvent)
	w.status = Status{PID: os.Getpid()}
	return w
}

func buildMatchers(cfg *config.Config) (map[string]*ignore.Matcher, error) {
	ms := make(map[string]*ignore.Matcher, len(cfg.Trees))
	for _, t := range cfg.Trees {
		m, err := ignore.New(cfg.Ignore, t.Ignore)
		if err != nil {
			return nil, fmt.Errorf("watch: tree %s: %w", t.Path, err)
		}
		ms[t.Path] = m
	}
	return ms, nil
}

func (w *Watcher) config() *config.Config {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.cfg
}

// Reload applies a new configuration: trees are added and removed, changed
// backends re-attached, ignore patterns and event filters take effect
// immediately. A changed data_dir or node_id needs a restart. When Run is
// active, Reload returns after the change was applied.
func (w *Watcher) Reload(cfg *config.Config) error {
	if cfg == nil {
		return errors.New("watch: nil config")
	}
	ms, err := buildMatchers(cfg)
	if err != nil {
		return err
	}
	if cfg.DataDir != w.dataDir || cfg.NodeID != w.nodeID {
		w.log.Warn("data_dir and node_id changes take effect after a restart of the watcher",
			"data_dir", w.dataDir, "node_id", w.nodeID)
	}
	w.mu.Lock()
	w.cfg = cfg
	w.matchers = ms
	w.mu.Unlock()
	if !w.started.Load() {
		return nil
	}
	ack := make(chan struct{})
	w.post(inMsg{reload: cfg, ack: ack})
	select {
	case <-ack:
	case <-w.done:
	}
	return nil
}

// Status returns the current status.
func (w *Watcher) Status() Status {
	w.statusMu.Lock()
	s := w.status
	s.Trees = append([]TreeStatus(nil), w.status.Trees...)
	w.statusMu.Unlock()
	s.JobsOut = w.jobsOut.Load()
	s.WriteErrors = w.writeErrs.Load()
	return s
}

func (w *Watcher) post(m inMsg) {
	w.inMu.Lock()
	w.inbox = append(w.inbox, m)
	w.inMu.Unlock()
	w.wake()
}

func (w *Watcher) wake() {
	select {
	case w.inCh <- struct{}{}:
	default:
	}
}

func (w *Watcher) takeInbox() []inMsg {
	w.inMu.Lock()
	defer w.inMu.Unlock()
	m := w.inbox
	w.inbox = nil
	return m
}

// Run observes the trees until ctx is done, then releases all resources
// and returns nil. It may be called only once.
func (w *Watcher) Run(ctx context.Context) error {
	if !w.started.CompareAndSwap(false, true) {
		return errors.New("watch: Run called twice")
	}
	defer close(w.done)
	w.startedAt = time.Now()
	w.trees = map[string]*treeState{}
	w.backends = map[string]Backend{}
	w.backendFail = map[string]error{}
	w.evalCh = make(chan evalResult)

	ids, err := loadIdentities(filepath.Join(w.dataDir, TreesFileName))
	if err != nil {
		// Never guess: without the recorded identities a tree could be
		// confused with the empty mount point below its share.
		return err
	}
	w.ids = ids

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	mountCh := make(chan struct{}, 1)
	var bg sync.WaitGroup
	bg.Add(1)
	go func() {
		defer bg.Done()
		err := w.d.monitor(runCtx, func() {
			select {
			case mountCh <- struct{}{}:
			default:
			}
		})
		if err != nil && runCtx.Err() == nil {
			if errors.Is(err, errors.ErrUnsupported) {
				w.log.Debug("mount table monitoring not supported; relying on periodic checks")
			} else {
				w.log.Warn("mount table monitoring failed; relying on periodic checks", "err", err)
			}
		}
	}()

	ctlDir := filepath.Join(w.dataDir, ControlDirName)
	ctlCh := make(chan struct{}, 1)
	var notifier *dirNotifier
	if err := os.MkdirAll(ctlDir, 0o700); err != nil {
		w.log.Error("cannot create control directory", "dir", ctlDir, "err", err)
	} else if notifier, err = newDirNotifier(ctlDir, w.log, func() {
		select {
		case ctlCh <- struct{}{}:
		default:
		}
	}); err != nil {
		w.log.Warn("cannot watch control directory; polling it", "dir", ctlDir, "err", err)
		w.ctlPollAt = time.Now().Add(w.d.retryMin)
	}

	cfg := w.config()
	w.events = slices.Clone(cfg.Events)
	for _, tc := range cfg.Trees {
		w.addTree(tc, causeStartup)
	}
	w.processControl(ctlDir)
	w.writeStatus()

	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		w.rearm(timer)
		select {
		case <-ctx.Done():
			cancel()
			w.shutdown(notifier)
			bg.Wait()
			return nil
		case <-w.inCh:
			for _, m := range w.takeInbox() {
				switch {
				case m.ev != nil:
					w.handleBackendEvent(*m.ev)
				case m.reload != nil:
					w.applyReload(m.reload)
					close(m.ack)
				}
			}
		case res := <-w.evalCh:
			w.applyEval(res)
		case <-mountCh:
			for _, t := range w.trees {
				w.requestEval(t, causeMount)
			}
		case <-ctlCh:
			w.processControl(ctlDir)
		case <-timer.C:
			w.onTimer(time.Now(), ctlDir)
		}
		if w.stale.Load() && w.statusAt.IsZero() {
			w.statusAt = time.Now().Add(w.d.statusEvery)
		}
		w.lostMu.Lock()
		if len(w.lost) > 0 && w.lostAt.IsZero() {
			w.lostAt = time.Now().Add(w.d.lostRetry)
		}
		w.lostMu.Unlock()
	}
}

// shutdown flushes pending jobs and closes backends.
func (w *Watcher) shutdown(notifier *dirNotifier) {
	if notifier != nil {
		notifier.Close()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for name, b := range w.backends {
			if err := b.Close(); err != nil {
				w.log.Warn("closing backend failed", "backend", name, "err", err)
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(w.d.closeTimeout):
		w.log.Warn("backends did not close in time (hung filesystem?)")
	}
	w.coal.close()
	w.writeStatus()
}

// rearm sets the timer to the earliest pending deadline.
func (w *Watcher) rearm(t *time.Timer) {
	var next time.Time
	consider := func(at time.Time) {
		if !at.IsZero() && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	for _, ts := range w.trees {
		if !ts.busy {
			consider(ts.nextScan)
			consider(ts.nextRetry)
		}
	}
	consider(w.lostAt)
	consider(w.statusAt)
	consider(w.ctlPollAt)
	d := time.Hour
	if !next.IsZero() {
		d = time.Until(next)
		if d < 0 {
			d = 0
		}
	}
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}

func (w *Watcher) onTimer(now time.Time, ctlDir string) {
	for _, t := range w.trees {
		if t.busy || t.removed {
			continue
		}
		if !t.nextScan.IsZero() && !now.Before(t.nextScan) {
			t.nextScan = time.Time{}
			w.requestEval(t, causeInterval)
		}
		if !t.nextRetry.IsZero() && !now.Before(t.nextRetry) {
			t.nextRetry = time.Time{}
			w.requestEval(t, causeRetry)
		}
	}
	if !w.lostAt.IsZero() && !now.Before(w.lostAt) {
		w.lostAt = time.Time{}
		w.retryLost()
	}
	if !w.statusAt.IsZero() && !now.Before(w.statusAt) {
		w.writeStatus()
	}
	if !w.ctlPollAt.IsZero() && !now.Before(w.ctlPollAt) {
		w.ctlPollAt = now.Add(w.d.retryMin)
		w.processControl(ctlDir)
	}
}

// processControl handles request files in the control directory.
func (w *Watcher) processControl(dir string) {
	names, reqs, err := readControlRequests(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			w.log.Warn("reading control directory failed", "dir", dir, "err", err)
		}
		return
	}
	for i, name := range names {
		r := reqs[i]
		switch {
		case r == nil:
			w.log.Warn("ignoring malformed control request", "file", name)
		case r.Op != opResetMount:
			w.log.Warn("ignoring unknown control request", "file", name, "op", r.Op)
		default:
			w.resetMount(r.Tree)
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			w.log.Error("cannot remove control request", "file", name, "err", err)
		}
	}
}

// --- event path (backend goroutines) ---

// sink receives raw events from the backends.
func (w *Watcher) sink(ev RawEvent) {
	if ev.Err != nil || ev.Overflow {
		e := ev
		w.post(inMsg{ev: &e})
		return
	}
	fe, ok := w.filter(ev)
	if !ok {
		return
	}
	w.coal.handle(fe)
}

// filter applies the event-type filter, the data dir exclusion, ignore
// patterns and tree activity. Paths outside the observed area are blanked
// on moves (they are never written into job files, so no path outside the
// configured trees leaks into the index). It sets Root to the tree of the
// event (for moves: of the new path if observed).
//
// Moves pass the event-type filter even when "move" is disabled: a rename
// changes which paths exist, and the indexer needs it to keep the index
// consistent. It records a move of a disabled type as deletion + creation
// (DESIGN §7.4, §7.7); dropping it here would leave the old name live and
// never index the new one.
func (w *Watcher) filter(ev RawEvent) (RawEvent, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if ev.Type != model.JobMove && !w.cfg.EventEnabled(string(ev.Type)) {
		return ev, false
	}
	isDir := ev.IsDir != nil && *ev.IsDir
	if ev.Type == model.JobMove {
		newRoot := w.observedLocked(ev.Path, isDir)
		oldRoot := w.observedLocked(ev.OldPath, isDir)
		if newRoot == "" {
			ev.Path = ""
		}
		if oldRoot == "" {
			ev.OldPath = ""
		}
		switch {
		case newRoot != "":
			ev.Root = newRoot
		case oldRoot != "":
			ev.Root = oldRoot
		default:
			return ev, false
		}
		return ev, true
	}
	root := w.observedLocked(ev.Path, isDir)
	if root == "" {
		return ev, false
	}
	ev.Root = root
	return ev, true
}

// observedLocked returns the root of the active tree observing p, or "".
func (w *Watcher) observedLocked(p string, isDir bool) string {
	if p == "" || config.IsUnder(p, w.dataDir) || config.IsUnder(p, w.cfg.DataDir) {
		return ""
	}
	t := w.cfg.TreeFor(p)
	if t == nil || !w.active[t.Path] {
		return ""
	}
	if rel, ok := ignore.Rel(t.Path, p); ok && w.matchers[t.Path].MatchPath(rel, isDir) {
		return ""
	}
	return t.Path
}

// skip tells backends which directories not to descend into.
func (w *Watcher) skip(p string, isDir bool) bool {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if config.IsUnder(p, w.dataDir) || config.IsUnder(p, w.cfg.DataDir) {
		return true
	}
	t := w.cfg.TreeFor(p)
	if t == nil {
		return false
	}
	rel, _ := ignore.Rel(t.Path, p)
	return w.matchers[t.Path].MatchPath(rel, isDir)
}

func (w *Watcher) setActive(root string, on bool) {
	w.mu.Lock()
	if on {
		w.active[root] = true
	} else {
		delete(w.active, root)
	}
	w.mu.Unlock()
}

// writeEvent writes the job for a filtered (and coalesced) event.
func (w *Watcher) writeEvent(ev RawEvent) {
	j := &model.Job{
		Type: ev.Type, Tree: ev.Root, Path: ev.Path, OldPath: ev.OldPath,
		IsDir: ev.IsDir, Source: ev.Source, Reason: ev.Reason,
	}
	if err := w.write(j); err != nil {
		w.lostMu.Lock()
		w.lost[ev.Root] = true
		w.lostMu.Unlock()
		w.wake()
	}
}

// write writes one job file and counts it.
func (w *Watcher) write(j *model.Job) error {
	if err := w.writer.Write(j); err != nil {
		w.writeErrs.Add(1)
		now := time.Now().UnixNano()
		if last := w.errLogged.Load(); now-last > int64(10*time.Second) && w.errLogged.CompareAndSwap(last, now) {
			w.log.Error("writing job file failed (a rescan is scheduled)", "type", j.Type, "tree", j.Tree, "err", err)
		}
		w.markStale()
		return err
	}
	w.jobsOut.Add(1)
	w.markStale()
	return nil
}

func (w *Watcher) markStale() {
	if w.stale.CompareAndSwap(false, true) {
		w.wake()
	}
}

// retryLost emits a rescan for trees whose event jobs could not be written.
func (w *Watcher) retryLost() {
	w.lostMu.Lock()
	roots := make([]string, 0, len(w.lost))
	for r := range w.lost {
		roots = append(roots, r)
	}
	clear(w.lost)
	w.lostMu.Unlock()
	for _, root := range roots {
		t := w.trees[root]
		if t == nil || t.removed || t.state != model.TreeOnline {
			continue // a tree_online rescan follows when it comes back
		}
		w.emitRescan(t, "job write failed", sourceScan)
	}
}

// writeStatus writes the status file and refreshes the Status snapshot.
func (w *Watcher) writeStatus() {
	w.statusAt = time.Time{}
	w.stale.Store(false)
	now := time.Now().UTC()
	s := Status{
		PID:       os.Getpid(),
		StartedAt: w.startedAt.UTC().Format(time.RFC3339),
		UpdatedAt: now.Format(time.RFC3339),
	}
	for _, t := range w.trees {
		if !t.removed {
			s.Trees = append(s.Trees, w.treeStatus(t))
		}
	}
	sort.Slice(s.Trees, func(i, j int) bool { return s.Trees[i].Path < s.Trees[j].Path })
	w.statusMu.Lock()
	w.status = s
	w.statusMu.Unlock()
	s.JobsOut = w.jobsOut.Load()
	s.WriteErrors = w.writeErrs.Load()
	b, err := jsonMarshal(s)
	if err == nil {
		err = writeFileAtomic(filepath.Join(w.dataDir, StatusFileName), b, false)
	}
	if err != nil {
		w.log.Warn("writing status file failed", "err", err)
	}
}

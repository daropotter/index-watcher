package watch

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/mounts"
)

// cause is a set of reasons to evaluate a tree.
type cause uint16

const (
	causeStartup  cause = 1 << iota // first evaluation after Run started
	causeAdded                      // tree added by Reload
	causeMount                      // mount table changed
	causeBackend                    // backend reported an error for the tree
	causeInterval                   // interval rescan due
	causeRetry                      // offline re-check (backoff)
	causeReset                      // mount identity reset requested
	causeReload                     // configuration of the tree changed
	causeReattach                   // detach and re-attach the event backend
	causeConfig                     // ignore patterns or event types changed: rescan
)

// treeState is the Run goroutine's state of one tree.
//
// State machine: unknown → online | offline | deleted, and between the
// latter freely. Every transition into online writes tree_online (followed
// by a rescan when changes may have been missed), into offline
// tree_offline, into deleted one delete job for the root.
type treeState struct {
	root string
	cfg  config.Tree
	// patterns are the ignore patterns in effect (global, then the
	// tree's own), to detect changes on Reload.
	patterns []string

	state  string // model.TreeUnknown | model.TreeOnline | model.TreeOffline | TreeDeleted
	reason string
	since  time.Time

	identity   *model.MountIdentity // recorded mount identity (nil = none yet)
	mountPoint string
	fsType     string
	network    bool

	mode       string  // attached backend: fanotify | inotify | scan | "" (none)
	attached   Backend // nil for scan / none
	backendErr string  // why no (or a degraded) event backend is used
	scanOnly   bool    // inotify watch limit reached: interval scans only

	isNew          bool // no identity was recorded when the tree was set up
	deletedEmitted bool // delete job for the deleted root written

	gen       uint64 // bumped by reset-mount; older results are stale
	busy      bool   // an evaluation is in flight
	pending   cause  // causes for the next evaluation
	removed   bool   // removed from the configuration (kept while busy)
	backoff   time.Duration
	nextRetry time.Time
	nextScan  time.Time
	interval  time.Duration
	lastScan  time.Time
}

// evalJob is the input of an evaluation goroutine.
type evalJob struct {
	t          *treeState
	root       string
	identity   *model.MountIdentity
	gen        uint64
	causes     cause
	attach     bool
	candidates []candidate
	preErrs    []error // backends that could not be created
	auto       bool    // backend "auto": order may depend on the filesystem
}

type candidate struct {
	name string
	b    Backend
}

// evalResult is the outcome of an evaluation.
type evalResult struct {
	job        evalJob
	st         mounts.TreeStatus
	attached   *candidate
	attachErrs []error
	watchLimit bool
}

func (w *Watcher) addTree(tc config.Tree, c cause) {
	t := &treeState{root: tc.Path, cfg: tc, state: model.TreeUnknown, since: time.Now(),
		patterns: treePatterns(w.config(), tc)}
	if id, ok := w.ids[tc.Path]; ok {
		t.identity = &id
	} else {
		t.isNew = true
	}
	w.trees[tc.Path] = t
	w.setActive(t.root, true)
	w.requestEval(t, c)
}

func (w *Watcher) removeTree(t *treeState) {
	w.setActive(t.root, false)
	t.removed = true
	t.nextRetry, t.nextScan = time.Time{}, time.Time{}
	if t.busy {
		return // detached when the evaluation returns
	}
	w.detach(t)
	delete(w.trees, t.root)
	w.log.Info("tree removed", "tree", t.root)
}

// requestEval schedules an evaluation; causes accumulate while one runs.
func (w *Watcher) requestEval(t *treeState, c cause) {
	if t.removed {
		return
	}
	t.pending |= c
	if !t.busy {
		w.startEval(t)
	}
}

// wantsBackend reports whether the tree should have an event backend.
func (t *treeState) wantsBackend() bool {
	return t.cfg.BackendFor() != BackendScan && !t.scanOnly
}

func (w *Watcher) startEval(t *treeState) {
	c := t.pending
	t.pending = 0
	t.busy = true
	if c&causeReattach != 0 && t.attached != nil {
		w.detach(t)
	}
	if c&causeReattach != 0 && t.mode == BackendScan && t.wantsBackend() {
		t.mode = "" // retry a backend after an "auto" fallback to scans
	}
	job := evalJob{t: t, root: t.root, gen: t.gen, causes: c}
	if t.identity != nil {
		id := *t.identity
		job.identity = &id
	}
	if t.wantsBackend() && t.attached == nil && t.mode != BackendScan {
		job.attach = true
		job.candidates, job.preErrs = w.candidates(t)
		job.auto = t.cfg.BackendFor() == BackendAuto
	}
	go func() {
		res := w.evaluate(job)
		select {
		case w.evalCh <- res:
		case <-w.done:
		}
	}()
}

// preferInotify moves inotify to the front. "auto" uses it for network
// filesystems: the single fanotify reader resolves handles on every watched
// filesystem, so a hung network mount would stall events for all trees,
// while inotify watches are per tree. Kernel events only cover local changes
// there anyway; interval rescans cover the rest.
func preferInotify(cs []candidate) []candidate {
	out := make([]candidate, 0, len(cs))
	for _, c := range cs {
		if c.name == BackendInotify {
			out = append(out, c)
		}
	}
	for _, c := range cs {
		if c.name != BackendInotify {
			out = append(out, c)
		}
	}
	return out
}

// candidates returns the backends to try for the tree, in order.
func (w *Watcher) candidates(t *treeState) ([]candidate, []error) {
	var names []string
	switch t.cfg.BackendFor() {
	case BackendAuto:
		names = []string{BackendFanotify, BackendInotify}
	case BackendFanotify, BackendInotify:
		names = []string{t.cfg.BackendFor()}
	}
	var cs []candidate
	var errs []error
	for _, n := range names {
		b, err := w.backend(n)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		cs = append(cs, candidate{name: n, b: b})
	}
	return cs, errs
}

// backend returns the shared backend instance, creating it on first use.
// Creation failures are remembered until the next Reload.
func (w *Watcher) backend(name string) (Backend, error) {
	if b := w.backends[name]; b != nil {
		return b, nil
	}
	if err := w.backendFail[name]; err != nil {
		return nil, err
	}
	b, err := w.d.newBackend(name, BackendOptions{
		Sink:       w.sink,
		Skip:       w.skip,
		Log:        w.log.With("backend", name),
		IgnorePID:  w.d.ignorePID,
		MoveWindow: w.d.moveWindow,
	})
	if err != nil {
		err = fmt.Errorf("%s: %w", name, err)
		w.backendFail[name] = err
		w.log.Info("event backend not available", "backend", name, "err", err)
		return nil, err
	}
	w.backends[name] = b
	return b, nil
}

// evaluate runs in its own goroutine: probing a tree and walking it for
// inotify can block on a hung network filesystem.
func (w *Watcher) evaluate(job evalJob) evalResult {
	res := evalResult{job: job}
	res.st = w.d.checkTree(job.root, job.identity, w.d.probeTimeout)
	if !res.st.Online || !job.attach {
		return res
	}
	if job.auto && res.st.Identity != nil && mounts.IsNetworkFS(res.st.Identity.FSType) {
		job.candidates = preferInotify(job.candidates)
	}
	for i := range job.candidates {
		c := job.candidates[i]
		err := c.b.Add(job.root)
		if err == nil {
			res.attached = &c
			break
		}
		res.attachErrs = append(res.attachErrs, fmt.Errorf("%s: %w", c.name, err))
		if errors.Is(err, ErrWatchLimit) {
			res.watchLimit = true
			break
		}
	}
	return res
}

func (w *Watcher) applyEval(res evalResult) {
	t := res.job.t
	t.busy = false
	if res.attached != nil {
		t.mode, t.attached, t.backendErr = res.attached.name, res.attached.b, ""
	}
	if t.removed {
		w.detach(t)
		if w.trees[t.root] == t {
			delete(w.trees, t.root)
		}
		w.log.Info("tree removed", "tree", t.root)
		w.writeStatus()
		return
	}
	if res.job.gen != t.gen {
		// Reset meanwhile: the result was computed against the old
		// identity. Re-evaluate (the pending causes include the reset).
		w.startEval(t)
		return
	}
	switch st := res.st; {
	case st.Online:
		w.applyOnline(t, res)
	case st.Deleted:
		w.applyDeleted(t, st.Reason)
	default:
		w.applyOffline(t, st.Reason)
	}
	w.writeStatus()
	if t.pending != 0 && !t.removed {
		w.startEval(t)
	}
}

func (w *Watcher) applyOnline(t *treeState, res evalResult) {
	now := time.Now()
	cfg := w.config()
	newIdentity := false
	if id := res.st.Identity; id != nil {
		if t.identity == nil {
			cp := *id
			t.identity = &cp
			w.ids[t.root] = cp
			if err := saveIdentities(filepath.Join(w.dataDir, TreesFileName), w.ids); err != nil {
				w.log.Error("cannot persist tree mount identity", "tree", t.root, "err", err)
			}
			newIdentity = true
		} else if merged, changed := t.identity.Merge(*id); changed {
			// An identity recorded by an older version lacks the mount
			// root and filesystem id: complete it, so that from now on a
			// different mount at the same place is told apart (DESIGN §6.4).
			t.identity = &merged
			w.ids[t.root] = merged
			if err := saveIdentities(filepath.Join(w.dataDir, TreesFileName), w.ids); err != nil {
				w.log.Error("cannot persist tree mount identity", "tree", t.root, "err", err)
			}
		}
		t.mountPoint, t.fsType = id.MountPoint, id.FSType
		t.network = mounts.IsNetworkFS(id.FSType)
	}
	reattached := res.attached != nil
	if reattached && len(res.attachErrs) > 0 {
		w.log.Info("event backend fallback", "tree", t.root, "backend", res.attached.name,
			"err", errors.Join(res.attachErrs...))
	}
	if res.job.attach && res.attached == nil {
		w.attachFailed(t, res)
	}
	if t.cfg.BackendFor() == BackendScan {
		t.mode = BackendScan
	}

	prev := t.state
	rescanReason, source := "", sourceMount
	if prev != model.TreeOnline {
		j := &model.Job{Type: model.JobTreeOnline, Tree: t.root, Path: t.root, IsDir: boolPtr(true),
			Source: sourceMount, Identity: t.identity}
		if err := w.write(j); err != nil {
			// The indexer must learn the transition: try again soon.
			t.nextRetry = now.Add(w.d.retryMin)
			return
		}
		w.log.Info("tree online", "tree", t.root, "backend", t.mode, "fs_type", t.fsType, "mount_point", t.mountPoint)
		t.state, t.reason, t.since = model.TreeOnline, "", now
		t.deletedEmitted = false
		t.backoff = 0
		switch {
		case prev == model.TreeOffline || prev == TreeDeleted:
			rescanReason = "tree online"
		case res.job.causes&causeReset != 0:
			rescanReason, source = "mount identity reset", sourceCLI
		case res.job.causes&causeAdded != 0:
			rescanReason = "tree added"
		case newIdentity || t.isNew:
			rescanReason, source = "new tree", sourceStartup
		case cfg.Scan.OnStartup:
			rescanReason, source = "startup", sourceStartup
		}
	} else {
		switch {
		case res.job.causes&causeConfig != 0:
			// Paths that were ignored, or changes of event types that
			// were disabled, have not been recorded: reconcile the tree
			// (after re-attaching, so that the new watches exist).
			rescanReason, source = "configuration changed", sourceScan
		case res.job.causes&(causeBackend|causeReattach|causeReload) != 0 && (reattached || res.job.attach):
			// Events may have been missed while the backend was detached.
			rescanReason, source = "event backend re-attached", t.mode
		case res.job.causes&causeInterval != 0:
			rescanReason, source = "interval", sourceScan
		}
	}
	if t.wantsBackend() && t.mode == "" && t.backendErr != "" {
		// The explicitly configured backend failed: retry with backoff.
		w.scheduleRetry(t, now)
	} else {
		t.backoff, t.nextRetry = 0, time.Time{}
	}
	w.setActive(t.root, true)
	if rescanReason != "" {
		w.emitRescan(t, rescanReason, source)
	} else {
		w.scheduleScan(t, false)
	}
}

// attachFailed handles an online tree for which no event backend could be
// attached.
func (w *Watcher) attachFailed(t *treeState, res evalResult) {
	errs := errors.Join(append(slices.Clone(res.job.preErrs), res.attachErrs...)...)
	msg := "no event backend"
	if errs != nil {
		msg = errs.Error()
	}
	switch {
	case res.watchLimit:
		w.log.Warn("inotify watch limit reached; tree switches to interval scans "+
			"(raise fs.inotify.max_user_watches)", "tree", t.root)
		t.scanOnly, t.mode, t.backendErr = true, BackendScan, msg
	case t.cfg.BackendFor() == BackendAuto:
		w.log.Warn("no event backend available; tree uses interval scans only", "tree", t.root, "err", errs)
		t.mode, t.backendErr = BackendScan, msg
	default:
		if t.backendErr != msg {
			w.log.Error("configured event backend not available; no live events for the tree",
				"tree", t.root, "backend", t.cfg.BackendFor(), "err", errs)
		} else {
			w.log.Debug("configured event backend still not available", "tree", t.root, "err", errs)
		}
		t.mode, t.backendErr = "", msg
	}
}

func (w *Watcher) applyOffline(t *treeState, reason string) {
	now := time.Now()
	w.detach(t)
	w.setActive(t.root, false)
	if t.state != model.TreeOffline {
		j := &model.Job{Type: model.JobTreeOffline, Tree: t.root, Path: t.root, Source: sourceMount, Reason: reason}
		if err := w.write(j); err != nil {
			t.nextRetry = now.Add(w.d.retryMin)
			return
		}
		w.log.Warn("tree offline", "tree", t.root, "reason", reason)
		t.state, t.since = model.TreeOffline, now
	}
	t.reason = reason
	t.nextScan = time.Time{}
	w.scheduleRetry(t, now)
}

func (w *Watcher) applyDeleted(t *treeState, reason string) {
	now := time.Now()
	w.detach(t)
	w.setActive(t.root, false)
	if !t.deletedEmitted {
		if w.config().EventEnabled(model.EventDelete) {
			j := &model.Job{Type: model.JobDelete, Tree: t.root, Path: t.root, IsDir: boolPtr(true),
				Source: sourceMount, Reason: reason}
			if err := w.write(j); err != nil {
				t.nextRetry = now.Add(w.d.retryMin)
				return
			}
		}
		w.log.Warn("tree root deleted", "tree", t.root)
		t.deletedEmitted = true
	}
	if t.state != TreeDeleted {
		t.state, t.since = TreeDeleted, now
	}
	t.reason = reason
	t.nextScan = time.Time{}
	w.scheduleRetry(t, now)
}

// scheduleRetry re-checks an unavailable tree with exponential backoff:
// network outages produce no mount table events.
func (w *Watcher) scheduleRetry(t *treeState, now time.Time) {
	switch {
	case t.backoff <= 0:
		t.backoff = w.d.retryMin
	default:
		t.backoff = min(t.backoff*2, w.d.retryMax)
	}
	t.nextRetry = now.Add(t.backoff)
}

// detach stops the tree's event backend.
func (w *Watcher) detach(t *treeState) {
	if t.attached != nil {
		if err := t.attached.Remove(t.root); err != nil && !errors.Is(err, ErrNotAdded) && !errors.Is(err, ErrBackendClosed) {
			w.log.Warn("detaching event backend failed", "tree", t.root, "backend", t.mode, "err", err)
		}
		t.attached = nil
	}
	if t.mode != BackendScan {
		t.mode = ""
	}
}

// scanInterval is the interval rescan period of the tree (0 = none).
func (w *Watcher) scanInterval(t *treeState) time.Duration {
	cfg := w.config()
	iv := cfg.ScanIntervalFor(&t.cfg, t.network)
	if iv == 0 && (t.mode == BackendScan || t.cfg.BackendFor() == BackendScan) {
		iv = w.d.scanOnlyInterval
	}
	return iv
}

// scheduleScan (re)computes the next interval rescan; reset restarts the
// interval now (a rescan was just written).
func (w *Watcher) scheduleScan(t *treeState, reset bool) {
	t.interval = w.scanInterval(t)
	if t.interval <= 0 || t.state != model.TreeOnline {
		t.nextScan = time.Time{}
		return
	}
	base := t.lastScan
	if reset || base.IsZero() {
		base = time.Now()
	}
	t.nextScan = base.Add(t.interval)
}

// emitRescan writes a rescan job for the whole tree.
func (w *Watcher) emitRescan(t *treeState, reason, source string) {
	j := &model.Job{Type: model.JobRescan, Tree: t.root, Path: t.root, IsDir: boolPtr(true), Source: source, Reason: reason}
	if err := w.write(j); err != nil {
		w.lostMu.Lock()
		w.lost[t.root] = true
		w.lostMu.Unlock()
	} else {
		t.lastScan = time.Now()
	}
	w.scheduleScan(t, true)
}

// handleBackendEvent handles errors and overflows reported by backends.
func (w *Watcher) handleBackendEvent(ev RawEvent) {
	switch {
	case ev.Overflow:
		reason := ev.Reason
		if reason == "" {
			reason = "event queue overflow"
		}
		for _, t := range w.trees {
			if t.removed || t.state != model.TreeOnline || (ev.Root != "" && t.root != ev.Root) || t.mode != ev.Source {
				continue
			}
			w.emitRescan(t, reason, ev.Source)
		}
		if ev.Err != nil {
			// The backend stopped: drop it and re-attach its trees.
			if b := w.backends[ev.Source]; b != nil {
				delete(w.backends, ev.Source)
				go b.Close()
			}
			for _, t := range w.trees {
				if t.mode == ev.Source {
					t.attached, t.mode = nil, ""
					w.requestEval(t, causeReattach)
				}
			}
		}
	case errors.Is(ev.Err, ErrWatchLimit):
		t := w.trees[ev.Root]
		if t == nil || t.removed || t.mode != BackendInotify {
			return
		}
		w.log.Warn("inotify watch limit reached; tree switches to interval scans "+
			"(raise fs.inotify.max_user_watches)", "tree", t.root)
		w.detach(t)
		t.scanOnly, t.mode, t.backendErr = true, BackendScan, ErrWatchLimit.Error()
		if t.state == model.TreeOnline {
			w.emitRescan(t, "inotify watch limit reached", BackendInotify)
		}
		w.writeStatus()
	default:
		t := w.trees[ev.Root]
		if t == nil {
			return
		}
		w.log.Info("event backend reported a problem with the tree; re-evaluating", "tree", t.root, "err", ev.Err)
		w.requestEval(t, causeBackend|causeReattach)
	}
}

// resetMount forgets the recorded mount identity of a tree.
func (w *Watcher) resetMount(root string) {
	root = filepath.Clean(root)
	t := w.trees[root]
	if t == nil || t.removed {
		w.log.Warn("reset-mount for a tree that is not configured", "tree", root)
		return
	}
	w.log.Info("forgetting recorded mount identity", "tree", root)
	delete(w.ids, root)
	if err := saveIdentities(filepath.Join(w.dataDir, TreesFileName), w.ids); err != nil {
		w.log.Error("cannot persist tree mount identities", "err", err)
	}
	t.identity = nil
	t.gen++
	t.state = model.TreeUnknown
	t.deletedEmitted = false
	t.backoff, t.nextRetry = 0, time.Time{}
	w.setActive(t.root, true)
	w.requestEval(t, causeReset|causeReattach)
}

// applyReload diffs the trees against the new configuration.
//
// Besides adding, removing and re-attaching trees it handles changes that
// may have hidden changes from the index: when a tree's ignore patterns
// (global or its own) change, paths that were ignored become visible (and
// vice versa), and when event types are enabled, changes of those types
// were not recorded while they were disabled. Both make the tree rescan;
// inotify trees whose patterns changed are re-attached first, because the
// set of watched directories depends on the patterns (ignored directories
// get no watch).
func (w *Watcher) applyReload(cfg *config.Config) {
	clear(w.backendFail)
	enabled := newlyEnabled(w.events, cfg.Events)
	w.events = slices.Clone(cfg.Events)
	if len(enabled) > 0 {
		w.log.Info("event types enabled; rescanning trees", "events", enabled)
	}
	want := map[string]config.Tree{}
	for _, tc := range cfg.Trees {
		want[tc.Path] = tc
	}
	for root, t := range w.trees {
		if _, ok := want[root]; !ok && !t.removed {
			w.removeTree(t)
		}
	}
	for _, tc := range cfg.Trees {
		t := w.trees[tc.Path]
		switch {
		case t == nil:
			w.log.Info("tree added", "tree", tc.Path)
			w.addTree(tc, causeAdded)
		case t.removed:
			// Removed and added again while an evaluation was running.
			t.removed = false
			t.cfg = tc
			t.patterns = treePatterns(cfg, tc)
			t.state = model.TreeUnknown
			t.scanOnly, t.backendErr = false, ""
			w.setActive(t.root, true)
			w.requestEval(t, causeAdded|causeReattach)
		default:
			old := t.cfg
			t.cfg = tc
			var c cause
			if old.BackendFor() != tc.BackendFor() || (t.backendErr != "" && !t.scanOnly) {
				t.scanOnly, t.backendErr = false, ""
				c |= causeReload | causeReattach
			}
			if pats := treePatterns(cfg, tc); !slices.Equal(pats, t.patterns) {
				t.patterns = pats
				w.log.Info("ignore patterns changed; rescanning tree", "tree", t.root)
				c |= causeConfig
				if t.mode == BackendInotify {
					// Rebuild the watches with the new patterns.
					c |= causeReattach
				}
			}
			if len(enabled) > 0 {
				c |= causeConfig
			}
			if c != 0 {
				w.requestEval(t, c)
			}
			w.scheduleScan(t, false)
		}
	}
	w.writeStatus()
}

// treePatterns returns the ignore patterns in effect for tree tc.
func treePatterns(cfg *config.Config, tc config.Tree) []string {
	return slices.Concat(cfg.Ignore, tc.Ignore)
}

// newlyEnabled returns the event types in next that are not in prev.
func newlyEnabled(prev, next []string) []string {
	var out []string
	for _, e := range next {
		if !slices.Contains(prev, e) && !slices.Contains(out, e) {
			out = append(out, e)
		}
	}
	return out
}

// treeStatus renders the status of a tree.
func (w *Watcher) treeStatus(t *treeState) TreeStatus {
	ts := TreeStatus{
		Path: t.root, State: t.state, Reason: t.reason, Backend: t.mode, BackendError: t.backendErr,
		MountPoint: t.mountPoint, FSType: t.fsType, Network: t.network,
	}
	if !t.since.IsZero() {
		ts.Since = t.since.UTC().Format(time.RFC3339)
	}
	if t.interval > 0 {
		ts.ScanInterval = config.Duration(t.interval).String()
	}
	if !t.lastScan.IsZero() {
		ts.LastScan = t.lastScan.UTC().Format(time.RFC3339)
	}
	if !t.nextScan.IsZero() {
		ts.NextScan = t.nextScan.UTC().Format(time.RFC3339)
	}
	if t.state == model.TreeOnline && t.mode == "" && t.backendErr != "" {
		ts.Reason = "no live events: " + t.backendErr
	}
	return ts
}

func jsonMarshal(v any) ([]byte, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

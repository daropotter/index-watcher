// Package indexer consumes jobs and writes the database (docs/DESIGN.md §7).
//
// The indexer is the only writer of the database. It takes jobs from the
// queue in ascending id order, examines the filesystem (lstat, hash,
// thumbnail) and applies the result in batched transactions. Every applied
// job id is recorded in jobs_done in the same transaction, so replaying a
// job after a crash is a no-op.
//
// The overriding rule is that the indexer never records a deletion it cannot
// prove: an unmounted or unreachable tree usually looks like an empty (or
// missing) directory, so every deletion decision re-verifies the tree's
// availability against the mount identity recorded in the database.
package indexer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/fsmeta"
	"github.com/daropotter/index-watcher/internal/jobs"
	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/mounts"
	"github.com/daropotter/index-watcher/internal/snowflake"
	"github.com/daropotter/index-watcher/internal/store"
)

// Defaults for Options.
const (
	DefaultBatchSize    = 256
	DefaultBatchTime    = 200 * time.Millisecond
	DefaultScanBatch    = 1000
	DefaultProbeTimeout = 10 * time.Second

	// inlineContentMax is the largest file hashed while a transaction with
	// pending writes is open; bigger files (and thumbnails) are processed
	// after committing what is pending, so that no transaction stays open
	// during expensive work.
	inlineContentMax = 1 << 20
	// scanFlushInterval bounds how long a rescan keeps a transaction open.
	scanFlushInterval = 2 * time.Second
	// maxBackoff caps the wait between retries after transient failures.
	maxBackoff = 30 * time.Second
)

// JobQueue is the reader side of the job queue. *jobs.Queue satisfies it.
type JobQueue interface {
	// Next blocks until a job is available or ctx is done.
	Next(ctx context.Context) (*model.Job, error)
	// TryNext returns the next job without blocking (nil if none is known).
	TryNext() (*model.Job, error)
	// PendingFor reports whether a not-yet-returned job for path is known.
	PendingFor(path string) bool
	// PendingDepartures returns the known not-yet-returned delete and move
	// jobs, in queue order, whose path or old path is p or a directory
	// above p. The jobs must not be modified.
	PendingDepartures(p string) []*model.Job
	// Done removes a processed job.
	Done(j *model.Job) error
	// Len is the number of known pending jobs.
	Len() int
}

// JobWriter writes jobs into the queue. *jobs.Writer satisfies it.
type JobWriter interface {
	Write(j *model.Job) error
}

// TreeChecker evaluates the availability of a tree root against the
// expected mount identity (nil = not recorded yet). mounts.CheckTree is the
// default.
type TreeChecker func(root string, expected *model.MountIdentity, timeout time.Duration) mounts.TreeStatus

// StatFunc returns the metadata of path without following a final symlink.
type StatFunc func(path string) (*model.FileMeta, error)

// DefaultMissedMoveSettle is the default of Options.MissedMoveSettle.
const DefaultMissedMoveSettle = 250 * time.Millisecond

// Options customizes an Indexer. Zero values select the defaults.
type Options struct {
	// Queue is the job queue. Default: jobs.OpenQueue(cfg.JobsDir()), which
	// the indexer closes when Run returns.
	Queue JobQueue
	// Writer receives the jobs the indexer emits itself (rescans after a
	// tree became reachable again). Default: a jobs.Writer on
	// cfg.JobsDir() with snowflake node jobs.IndexerNode(cfg.NodeID).
	Writer JobWriter
	// CheckTree verifies tree availability. Default: mounts.CheckTree.
	CheckTree TreeChecker
	// Lstat collects full metadata. Default: fsmeta.Lstat.
	Lstat StatFunc
	// LstatBasic collects the stat fields only (cheap change detection).
	// Default: fsmeta.LstatBasic.
	LstatBasic StatFunc
	// Fstat returns the stat fields of a file opened to read its content
	// (verification that it is the file examined, and that it did not
	// change while it was read). Default: fsmeta.Fstat.
	Fstat func(f *os.File) (*model.FileMeta, error)
	// Unavailable classifies errors meaning "filesystem unreachable".
	// Default: mounts.Unavailable.
	Unavailable func(error) bool
	// ProbeTimeout is passed to CheckTree. Default: DefaultProbeTimeout.
	ProbeTimeout time.Duration
	// BatchSize and BatchTime bound a live-job transaction.
	BatchSize int
	BatchTime time.Duration
	// ScanBatch is the number of writes after which a rescan commits.
	ScanBatch int
	// Now returns the current time. Default: time.Now.
	Now func() time.Time
	// MissedMoveSettle is how old a live job must be before a missed move
	// that no pending job confirms is accepted (DESIGN §7.2 step 3): the
	// watcher writes the jobs of operations right after it (an unlink
	// after a link) within its rename-pairing window, and they may rule
	// the move out. Default: DefaultMissedMoveSettle; negative disables.
	MissedMoveSettle time.Duration
	// NoReloadRescans disables the rescan jobs Reload writes for trees
	// whose ignore patterns changed or for newly enabled event types. Set
	// it when a watcher in the same process is reloaded after the indexer
	// and requests those rescans itself (daemon mode); with separate
	// units the watcher's rescan may be processed before the indexer has
	// reloaded, so the indexer writes its own (§6.3).
	NoReloadRescans bool
}

// Status is reported by the status command.
type Status struct {
	QueueLen      int    `json:"queue_len"`
	JobsProcessed int64  `json:"jobs_processed"`
	JobsFailed    int64  `json:"jobs_failed,omitempty"`
	LastJobID     string `json:"last_job_id,omitempty"`
	LastJobAt     string `json:"last_job_at,omitempty"`
	Scanning      string `json:"scanning,omitempty"`
	LastError     string `json:"last_error,omitempty"`
}

// Indexer is the indexer role.
type Indexer struct {
	st  *store.Store
	log *slog.Logger
	opt Options

	q        JobQueue
	ownQueue io.Closer // non-nil when the indexer opened the queue
	w        JobWriter

	snap atomic.Pointer[snapshot]

	// readDir lists directories during scans (replaced in tests).
	readDir func(name string) ([]os.DirEntry, error)

	running atomic.Bool

	mu        sync.Mutex
	processed int64
	failed    int64
	lastJobID string
	lastJobAt time.Time
	scanning  string
	lastErr   string
}

// New creates an indexer over an open store. It opens the job queue in
// cfg.JobsDir().
func New(cfg *config.Config, s *store.Store, log *slog.Logger) (*Indexer, error) {
	return NewWithOptions(cfg, s, log, Options{})
}

// NewWithOptions creates an indexer with injected dependencies.
func NewWithOptions(cfg *config.Config, s *store.Store, log *slog.Logger, opt Options) (*Indexer, error) {
	if cfg == nil || s == nil {
		return nil, errors.New("indexer: config and store are required")
	}
	if log == nil {
		log = slog.Default()
	}
	snap, err := newSnapshot(cfg)
	if err != nil {
		return nil, err
	}
	if opt.CheckTree == nil {
		opt.CheckTree = mounts.CheckTree
	}
	var ix0 *Indexer // set below; the defaults resolve paths beneath their tree root
	if opt.Lstat == nil {
		opt.Lstat = func(p string) (*model.FileMeta, error) { return fsmeta.LstatAt(ix0.rootFor(p), p) }
	}
	if opt.LstatBasic == nil {
		opt.LstatBasic = func(p string) (*model.FileMeta, error) { return fsmeta.LstatBasicAt(ix0.rootFor(p), p) }
	}
	if opt.Fstat == nil {
		opt.Fstat = fsmeta.Fstat
	}
	if opt.Unavailable == nil {
		opt.Unavailable = mounts.Unavailable
	}
	if opt.ProbeTimeout <= 0 {
		opt.ProbeTimeout = DefaultProbeTimeout
	}
	if opt.BatchSize <= 0 {
		opt.BatchSize = DefaultBatchSize
	}
	if opt.BatchTime <= 0 {
		opt.BatchTime = DefaultBatchTime
	}
	if opt.ScanBatch <= 0 {
		opt.ScanBatch = DefaultScanBatch
	}
	if opt.MissedMoveSettle == 0 {
		opt.MissedMoveSettle = DefaultMissedMoveSettle
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	ix := &Indexer{st: s, log: log, opt: opt, q: opt.Queue, w: opt.Writer, readDir: os.ReadDir}
	ix0 = ix
	ix.snap.Store(snap)
	if ix.w == nil {
		gen, err := snowflake.New(jobs.IndexerNode(cfg.NodeID))
		if err != nil {
			return nil, fmt.Errorf("indexer: %w", err)
		}
		w, err := jobs.NewWriter(cfg.JobsDir(), gen)
		if err != nil {
			return nil, fmt.Errorf("indexer: %w", err)
		}
		ix.w = w
	}
	if ix.q == nil {
		q, err := jobs.OpenQueue(cfg.JobsDir(), jobs.WithLogger(log))
		if err != nil {
			return nil, fmt.Errorf("indexer: %w", err)
		}
		ix.q, ix.ownQueue = q, q
	}
	return ix, nil
}

// rootFor returns the root of the configured tree containing p, or "" (the
// stat helpers then resolve p like a plain lstat).
func (ix *Indexer) rootFor(p string) string {
	if t := ix.snap.Load().treeFor(p); t != nil {
		return t.root
	}
	return ""
}

// Reload applies a new configuration: trees, ignore patterns, event filter,
// hashing and thumbnail settings are swapped atomically between jobs. The
// jobs directory and node id cannot change at runtime.
func (ix *Indexer) Reload(cfg *config.Config) error {
	snap, err := newSnapshot(cfg)
	if err != nil {
		return err
	}
	old := ix.snap.Swap(snap)
	if old.cfg.JobsDir() != cfg.JobsDir() {
		ix.log.Warn("data_dir changes take effect after a restart", "data_dir", cfg.DataDir)
	}
	ix.log.Info("configuration reloaded", "trees", len(snap.trees))
	if !ix.opt.NoReloadRescans {
		for _, root := range reloadRescans(old.cfg, cfg) {
			// Written after the swap: the rescan is processed with the
			// new configuration. Rescans are idempotent, so one that
			// duplicates the watcher's only costs a walk.
			isDir := true
			j := &model.Job{Type: model.JobRescan, Tree: root, Path: root, IsDir: &isDir, Source: "indexer", Reason: "configuration changed"}
			if err := ix.w.Write(j); err != nil {
				ix.log.Error("writing a rescan job failed", "tree", root, "err", err)
			} else {
				ix.log.Info("ignore patterns or event types changed; rescanning tree", "tree", root)
			}
		}
	}
	return nil
}

// reloadRescans returns the roots of the trees (configured before and
// after) whose changes may not be in the index after a reload from prev to
// next: their effective ignore patterns changed, or an event type was
// enabled (its changes were not recorded while it was disabled). Removing
// an event type or other changes need no rescan; new trees get theirs from
// the watcher when they are attached.
func reloadRescans(prev, next *config.Config) []string {
	enabled := false
	for _, e := range next.Events {
		if !slices.Contains(prev.Events, e) {
			enabled = true
			break
		}
	}
	var roots []string
	for _, tc := range next.Trees {
		pt := prev.FindTree(tc.Path)
		if pt == nil {
			continue
		}
		if enabled || !slices.Equal(slices.Concat(prev.Ignore, pt.Ignore), slices.Concat(next.Ignore, tc.Ignore)) {
			roots = append(roots, tc.Path)
		}
	}
	return roots
}

// Status returns the current status.
func (ix *Indexer) Status() Status {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	s := Status{
		QueueLen:      ix.q.Len(),
		JobsProcessed: ix.processed,
		JobsFailed:    ix.failed,
		LastJobID:     ix.lastJobID,
		Scanning:      ix.scanning,
		LastError:     ix.lastErr,
	}
	if !ix.lastJobAt.IsZero() {
		s.LastJobAt = ix.lastJobAt.UTC().Format(time.RFC3339Nano)
	}
	return s
}

// Close releases the job queue if the indexer opened it. Run calls it when
// it returns.
func (ix *Indexer) Close() error {
	if ix.ownQueue != nil {
		return ix.ownQueue.Close()
	}
	return nil
}

func (ix *Indexer) setScanning(p string) {
	ix.mu.Lock()
	ix.scanning = p
	ix.mu.Unlock()
}

func (ix *Indexer) setError(err error) {
	ix.mu.Lock()
	ix.lastErr = err.Error()
	ix.mu.Unlock()
}

func (ix *Indexer) jobsCommitted(js []*model.Job, failed int) {
	if len(js) == 0 {
		return
	}
	ix.mu.Lock()
	ix.processed += int64(len(js))
	ix.failed += int64(failed)
	ix.lastJobID = js[len(js)-1].ID
	ix.lastJobAt = ix.opt.Now()
	ix.mu.Unlock()
}

// Run processes jobs until ctx is done. On cancellation the job in progress
// is rolled back (it stays in the queue), the jobs completed before it are
// committed, and Run returns nil.
func (ix *Indexer) Run(ctx context.Context) error {
	if !ix.running.CompareAndSwap(false, true) {
		return errors.New("indexer: already running")
	}
	defer ix.running.Store(false)
	defer ix.Close()

	var carry []*model.Job // jobs to process again after a transient failure
	backoff := time.Second
	for {
		var first *model.Job
		if len(carry) > 0 {
			first, carry = carry[0], carry[1:]
		} else {
			j, err := ix.q.Next(ctx)
			if err != nil {
				if ctx.Err() != nil || errors.Is(err, jobs.ErrClosed) {
					return nil
				}
				ix.log.Error("reading the job queue failed", "err", err)
				ix.setError(err)
				if !sleepCtx(ctx, backoff) {
					return nil
				}
				backoff = min(2*backoff, maxBackoff)
				continue
			}
			first = j
		}
		rest, stop, err := ix.runBatch(ctx, first, carry)
		carry = rest
		if stop {
			return nil
		}
		if err != nil {
			ix.log.Error("batch failed, retrying", "err", err, "retry_in", backoff)
			ix.setError(err)
			if !sleepCtx(ctx, backoff) {
				return nil
			}
			backoff = min(2*backoff, maxBackoff)
			continue
		}
		backoff = time.Second
	}
}

// runBatch processes first (and further jobs from carry or the queue) in
// one transaction. It returns the jobs that must be processed again (after a
// transient failure, plus the unconsumed carry), whether Run must stop, and
// the transient error.
func (ix *Indexer) runBatch(ctx context.Context, first *model.Job, carry []*model.Job) (rest []*model.Job, stop bool, err error) {
	b := ix.newBatch(ctx)
	defer b.rollback()

	j := first
	for j != nil {
		if err := ix.processJob(ctx, b, j); err != nil {
			if ctx.Err() != nil {
				// Cancelled while working on j: keep what was completed.
				if cerr := b.commit(); cerr != nil {
					ix.log.Error("commit on shutdown failed", "err", cerr)
				}
				return nil, true, nil
			}
			pending := append(b.uncommitted(), carry...)
			b.rollback()
			return pending, false, err
		}
		if ctx.Err() != nil {
			if err := b.commit(); err != nil {
				ix.log.Error("commit on shutdown failed", "err", err)
			}
			return nil, true, nil
		}
		if b.jobsInTx() >= ix.opt.BatchSize || b.age() >= ix.opt.BatchTime {
			break
		}
		if len(carry) > 0 {
			j, carry = carry[0], carry[1:]
			continue
		}
		next, qerr := ix.q.TryNext()
		if qerr != nil {
			break
		}
		j = next
	}
	if err := b.commit(); err != nil {
		pending := append(b.uncommitted(), carry...)
		return pending, false, err
	}
	return carry, false, nil
}

// processJob applies one job inside the batch. Errors returned are either
// transient (database or resource failures: the batch is retried) or
// caused by cancellation; any other failure is logged and the job is
// skipped (recorded as done, so it does not block the queue forever).
func (ix *Indexer) processJob(ctx context.Context, b *batch, j *model.Job) error {
	if err := b.startJob(j); err != nil {
		return err
	}
	done, err := b.tx.JobDone(j.ID)
	if err != nil {
		return err
	}
	if done {
		ix.log.Debug("job already applied", "job", j.ID)
		return b.endJob(j, false, false)
	}
	err = ix.apply(ctx, b, j)
	if err == nil {
		return b.endJob(j, true, false)
	}
	if ctx.Err() != nil || isTransient(err) {
		return err
	}
	ix.log.Error("job failed, skipping it", "job", j.ID, "type", j.Type, "path", j.Path, "err", err)
	ix.setError(fmt.Errorf("job %s (%s %s): %w", j.ID, j.Type, j.Path, err))
	if err := b.abortJob(); err != nil {
		return err
	}
	if err := b.startJob(j); err != nil {
		return err
	}
	return b.endJob(j, true, true)
}

// isTransient reports failures worth retrying instead of skipping the job.
func isTransient(err error) bool {
	return store.IsTransient(err) ||
		errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) || errors.Is(err, syscall.ENOMEM)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

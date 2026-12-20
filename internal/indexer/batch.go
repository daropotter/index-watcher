package indexer

import (
	"context"
	"time"

	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/store"
)

// savepointJob scopes the writes of the job in progress, so that a failing
// job can be undone without losing the rest of the batch.
const savepointJob = "job"

// batch is a write transaction spanning several jobs. Jobs are applied in
// order; each job runs inside a savepoint. The queue files of completed jobs
// are removed only after the transaction committed.
type batch struct {
	ix  *Indexer
	ctx context.Context // database context: not cancelled with Run's ctx

	tx      *store.Tx
	started time.Time
	writes  int // writes of the job in progress since the last commit

	taken  []*model.Job // jobs started since the last commit, in order
	done   int          // completed prefix of taken
	failed int          // skipped (failed) jobs among the completed ones
	inJob  bool

	emits      []*model.Job // jobs to publish before the commit
	emitsAtJob int

	trees      map[string]*model.TreeState // tree rows read or written in this tx
	checks     map[string]bool             // positive availability verdicts in this tx
	devChecked map[string]bool             // trees whose device number was verified in this tx
}

func (ix *Indexer) newBatch(ctx context.Context) *batch {
	return &batch{ix: ix, ctx: context.WithoutCancel(ctx)}
}

// ensureTx opens the transaction (and the job savepoint) if needed.
func (b *batch) ensureTx() error {
	if b.tx != nil {
		return nil
	}
	tx, err := b.ix.st.Begin(b.ctx)
	if err != nil {
		return err
	}
	b.tx = tx
	b.started = time.Now()
	b.writes = 0
	b.trees = map[string]*model.TreeState{}
	b.checks = map[string]bool{}
	b.devChecked = map[string]bool{}
	if b.inJob {
		if err := tx.Savepoint(savepointJob); err != nil {
			return err
		}
	}
	return nil
}

// startJob begins job j (opening the transaction if needed).
func (b *batch) startJob(j *model.Job) error {
	if n := len(b.taken); n == 0 || b.taken[n-1] != j {
		b.taken = append(b.taken, j)
	}
	b.emitsAtJob = len(b.emits)
	if b.tx == nil {
		b.inJob = true
		return b.ensureTx()
	}
	if err := b.tx.Savepoint(savepointJob); err != nil {
		return err
	}
	b.inJob = true
	return nil
}

// endJob completes job j; mark records it in jobs_done.
func (b *batch) endJob(j *model.Job, mark, failed bool) error {
	if mark {
		if err := b.tx.MarkJobDone(j.ID, b.ix.opt.Now().UnixNano()); err != nil {
			return err
		}
	}
	if err := b.tx.Release(savepointJob); err != nil {
		return err
	}
	b.inJob = false
	b.done++
	if failed {
		b.failed++
	}
	return nil
}

// abortJob undoes the writes of the job in progress since its savepoint (or
// since the last flush).
func (b *batch) abortJob() error {
	if !b.inJob || b.tx == nil {
		b.inJob = false
		return nil
	}
	b.inJob = false
	b.emits = b.emits[:b.emitsAtJob]
	// Cached tree rows may describe rolled-back writes.
	b.trees = map[string]*model.TreeState{}
	b.checks = map[string]bool{}
	b.devChecked = map[string]bool{}
	return b.tx.RollbackTo(savepointJob)
}

// wrote counts a write of the current job (used to decide when to flush).
func (b *batch) wrote() { b.writes++ }

// hasPending reports whether committing now would persist anything.
func (b *batch) hasPending() bool { return b.tx != nil && (b.done > 0 || b.writes > 0) }

func (b *batch) jobsInTx() int { return b.done }

func (b *batch) age() time.Duration {
	if b.tx == nil {
		return 0
	}
	return time.Since(b.started)
}

// uncommitted returns the jobs started since the last commit (including
// the one in progress), in order.
func (b *batch) uncommitted() []*model.Job {
	return append([]*model.Job(nil), b.taken...)
}

// commitTx publishes pending emitted jobs, commits, and removes the queue
// files of the completed jobs.
func (b *batch) commitTx() error {
	if b.tx == nil {
		return nil
	}
	// Emitted jobs are written before the commit: if the commit fails they
	// are merely redundant (rescans are idempotent), never lost.
	for _, j := range b.emits {
		if err := b.ix.w.Write(j); err != nil {
			b.ix.log.Error("writing a job failed", "type", j.Type, "path", j.Path, "err", err)
		}
	}
	b.emits = nil
	b.emitsAtJob = 0
	tx := b.tx
	b.tx = nil
	if err := tx.Commit(); err != nil {
		_ = tx.Rollback()
		b.inJob = false
		return err
	}
	completed := b.taken[:b.done]
	for _, j := range completed {
		if err := b.ix.q.Done(j); err != nil {
			b.ix.log.Warn("removing a job file failed", "job", j.ID, "err", err)
		}
	}
	b.ix.jobsCommitted(completed, b.failed)
	b.taken = append([]*model.Job(nil), b.taken[b.done:]...)
	b.done, b.failed, b.writes = 0, 0, 0
	return nil
}

// commit ends the batch: the job in progress (if any) is undone, completed
// jobs are committed.
func (b *batch) commit() error {
	if b.inJob {
		if err := b.abortJob(); err != nil {
			b.rollback()
			return err
		}
	}
	return b.commitTx()
}

// flush commits everything so far, including the partial work of the job
// in progress, and reopens the transaction to continue that job. It is used
// before expensive work and periodically by rescans.
func (b *batch) flush() error {
	if b.tx == nil {
		return nil
	}
	inJob := b.inJob
	if err := b.commitTx(); err != nil {
		return err
	}
	b.inJob = inJob
	return b.ensureTx()
}

// rollback abandons the transaction.
func (b *batch) rollback() {
	if b.tx != nil {
		_ = b.tx.Rollback()
		b.tx = nil
	}
	b.inJob = false
	b.emits = nil
	b.writes = 0
}

// emit queues a job to be written with the next commit.
func (b *batch) emit(j *model.Job) { b.emits = append(b.emits, j) }

// tree returns the tree row for root, creating it if needed.
func (b *batch) tree(root string) (*model.TreeState, error) {
	if ts, ok := b.trees[root]; ok {
		return ts, nil
	}
	ts, err := b.tx.EnsureTree(root)
	if err != nil {
		return nil, err
	}
	b.trees[root] = ts
	return ts, nil
}

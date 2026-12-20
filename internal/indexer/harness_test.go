package indexer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/fsmeta"
	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/mounts"
	"github.com/daropotter/index-watcher/internal/store"
)

// ---- fakes ----

// fakeQueue is an in-memory JobQueue.
type fakeQueue struct {
	mu      sync.Mutex
	pending []*model.Job
	done    []string
	wake    chan struct{}
}

func newFakeQueue() *fakeQueue { return &fakeQueue{wake: make(chan struct{})} }

func (q *fakeQueue) push(js ...*model.Job) {
	q.mu.Lock()
	q.pending = append(q.pending, js...)
	close(q.wake)
	q.wake = make(chan struct{})
	q.mu.Unlock()
}

func (q *fakeQueue) Next(ctx context.Context) (*model.Job, error) {
	for {
		q.mu.Lock()
		if len(q.pending) > 0 {
			j := q.pending[0]
			q.pending = q.pending[1:]
			q.mu.Unlock()
			return j, nil
		}
		w := q.wake
		q.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-w:
		}
	}
}

func (q *fakeQueue) TryNext() (*model.Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.pending) == 0 {
		return nil, nil
	}
	j := q.pending[0]
	q.pending = q.pending[1:]
	return j, nil
}

func (q *fakeQueue) PendingFor(p string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, j := range q.pending {
		if j.Path == p || j.OldPath == p {
			return true
		}
	}
	return false
}

func (q *fakeQueue) PendingDepartures(p string) []*model.Job {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []*model.Job
	for _, j := range q.pending {
		if j.Type != model.JobDelete && j.Type != model.JobMove {
			continue
		}
		if j.Path != "" && store.IsUnder(p, j.Path) || j.OldPath != "" && store.IsUnder(p, j.OldPath) {
			out = append(out, j)
		}
	}
	return out
}

func (q *fakeQueue) Done(j *model.Job) error {
	q.mu.Lock()
	q.done = append(q.done, j.ID)
	q.mu.Unlock()
	return nil
}

func (q *fakeQueue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.pending)
}

func (q *fakeQueue) doneIDs() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]string(nil), q.done...)
}

// fakeWriter records emitted jobs.
type fakeWriter struct {
	mu   sync.Mutex
	jobs []*model.Job
}

func (w *fakeWriter) Write(j *model.Job) error {
	w.mu.Lock()
	w.jobs = append(w.jobs, j)
	w.mu.Unlock()
	return nil
}

func (w *fakeWriter) written() []*model.Job {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]*model.Job(nil), w.jobs...)
}

// fakeMounts simulates the mount table for CheckTree.
type fakeMounts struct {
	mu       sync.Mutex
	identity model.MountIdentity // mount currently found for the trees
	broken   bool                // probe fails with an unavailable error
	calls    int
	// script, when set, decides the verdict per call (1-based call number).
	script func(call int) (online bool)
}

var testIdentity = model.MountIdentity{MountPoint: "/", FSType: "ext4", Source: "/dev/test"}

func (f *fakeMounts) check(root string, expected *model.MountIdentity, _ time.Duration) mounts.TreeStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	id := f.identity
	if f.script != nil && !f.script(f.calls) {
		return mounts.TreeStatus{Reason: "scripted offline", Identity: &id}
	}
	if expected != nil && *expected != id {
		return mounts.TreeStatus{Reason: "mount changed", Identity: &id}
	}
	if f.broken {
		return mounts.TreeStatus{Reason: "unavailable: transport endpoint is not connected", Identity: &id}
	}
	if _, err := os.Lstat(root); err != nil {
		return mounts.TreeStatus{Deleted: expected != nil, Reason: "tree root does not exist", Identity: &id}
	}
	return mounts.TreeStatus{Online: true, Identity: &id}
}

func (f *fakeMounts) set(fn func(f *fakeMounts)) {
	f.mu.Lock()
	fn(f)
	f.mu.Unlock()
}

func (f *fakeMounts) numCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// testUnavailable is a local classifier (independent of package mounts).
func testUnavailable(err error) bool {
	for _, e := range []syscall.Errno{syscall.ENOTCONN, syscall.EHOSTDOWN, syscall.ESTALE, syscall.EIO, syscall.ETIMEDOUT} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// ---- environment ----

type env struct {
	t      *testing.T
	root   string // tree root
	cfg    *config.Config
	st     *store.Store
	q      *fakeQueue
	w      *fakeWriter
	mounts *fakeMounts
	ix     *Indexer

	mu         sync.Mutex
	brokenPath string // Lstat under this prefix fails with ENOTCONN
	seq        int64
}

type envOpt func(*config.Config)

func newEnv(t *testing.T, opts ...envOpt) *env {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "tree")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.DataDir = filepath.Join(base, "data")
	cfg.Trees = []config.Tree{{Path: root}}
	cfg.Hash.Algorithm = "sha256"
	for _, o := range opts {
		o(cfg)
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := &env{t: t, root: root, cfg: cfg, st: st, q: newFakeQueue(), w: &fakeWriter{},
		mounts: &fakeMounts{identity: testIdentity}}
	e.ix = e.newIndexer(Options{})
	return e
}

func (e *env) newIndexer(opt Options) *Indexer {
	e.t.Helper()
	opt.Queue = e.q
	opt.Writer = e.w
	opt.CheckTree = e.mounts.check
	opt.Unavailable = testUnavailable
	if opt.MissedMoveSettle == 0 {
		opt.MissedMoveSettle = -1 // jobs are pushed at once; tests that need it set it
	}
	// Same resolution as the production defaults: beneath the tree root,
	// without following symlinks below it.
	if opt.Lstat == nil {
		opt.Lstat = e.wrapStat(func(p string) (*model.FileMeta, error) { return fsmeta.LstatAt(e.rootFor(p), p) })
	}
	if opt.LstatBasic == nil {
		opt.LstatBasic = e.wrapStat(func(p string) (*model.FileMeta, error) { return fsmeta.LstatBasicAt(e.rootFor(p), p) })
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	ix, err := NewWithOptions(e.cfg, e.st, log, opt)
	if err != nil {
		e.t.Fatal(err)
	}
	return ix
}

// rootFor returns the configured tree root containing p ("" outside trees).
func (e *env) rootFor(p string) string {
	if t := e.cfg.TreeFor(p); t != nil {
		return t.Path
	}
	return ""
}

func (e *env) wrapStat(f StatFunc) StatFunc {
	return func(p string) (*model.FileMeta, error) {
		e.mu.Lock()
		broken := e.brokenPath
		e.mu.Unlock()
		if broken != "" && store.IsUnder(p, broken) {
			return nil, &os.PathError{Op: "statx", Path: p, Err: syscall.ENOTCONN}
		}
		return f(p)
	}
}

func (e *env) breakPath(p string) {
	e.mu.Lock()
	e.brokenPath = p
	e.mu.Unlock()
}

// p returns the absolute path of a path relative to the tree root.
func (e *env) p(rel string) string {
	if rel == "" {
		return e.root
	}
	return filepath.Join(e.root, rel)
}

func (e *env) job(typ model.JobType, rel string) *model.Job {
	e.seq++
	j := &model.Job{V: 1, ID: fmt.Sprintf("%020d", e.seq), Time: time.Now(), Type: typ, Tree: e.root, Source: "test"}
	if rel != "-" {
		j.Path = e.p(rel)
	}
	return j
}

func (e *env) jobAbs(typ model.JobType, abs string) *model.Job {
	e.seq++
	return &model.Job{V: 1, ID: fmt.Sprintf("%020d", e.seq), Time: time.Now(), Type: typ, Tree: e.root, Path: abs, Source: "test"}
}

func (e *env) move(oldAbs, newAbs string) *model.Job {
	j := e.jobAbs(model.JobMove, newAbs)
	j.OldPath = oldAbs
	return j
}

// run pushes jobs and processes the queue until it is empty.
func (e *env) run(js ...*model.Job) {
	e.t.Helper()
	e.q.push(js...)
	e.drain()
}

func (e *env) drain() {
	e.t.Helper()
	ctx := context.Background()
	var carry []*model.Job
	for {
		var j *model.Job
		if len(carry) > 0 {
			j, carry = carry[0], carry[1:]
		} else {
			j, _ = e.q.TryNext()
		}
		if j == nil {
			return
		}
		rest, stop, err := e.ix.runBatch(ctx, j, carry)
		if err != nil || stop {
			e.t.Fatalf("batch: stop=%v err=%v", stop, err)
		}
		carry = rest
	}
}

func (e *env) rescan(rel string) {
	e.t.Helper()
	e.run(e.job(model.JobRescan, rel))
}

// ---- filesystem helpers ----

func (e *env) write(rel, data string) {
	e.t.Helper()
	p := e.p(rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) mkdir(rel string) {
	e.t.Helper()
	if err := os.MkdirAll(e.p(rel), 0o755); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) rename(from, to string) {
	e.t.Helper()
	if err := os.Rename(e.p(from), e.p(to)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) remove(rel string) {
	e.t.Helper()
	if err := os.RemoveAll(e.p(rel)); err != nil {
		e.t.Fatal(err)
	}
}

// ---- database helpers ----

type entryRow struct {
	id        int64
	path      string
	kind      string
	deleted   bool
	versions  int
	hash      string
	mask      int64
	thumb     bool
	versionID int64
}

func (e *env) entry(rel string) *entryRow {
	e.t.Helper()
	var r entryRow
	var deleted *int64
	var thumb *int64
	err := e.st.DB.QueryRow(`SELECT entry_id, path, kind, deleted_ns, versions, hash, change_mask, thumb_id, version_id
		FROM current WHERE path = ? ORDER BY deleted_ns IS NULL DESC, entry_id DESC LIMIT 1`, e.p(rel)).
		Scan(&r.id, &r.path, &r.kind, &deleted, &r.versions, &r.hash, &r.mask, &thumb, &r.versionID)
	if err != nil {
		return nil
	}
	r.deleted = deleted != nil
	r.thumb = thumb != nil
	return &r
}

// live returns the live entry at rel or fails.
func (e *env) live(rel string) *entryRow {
	e.t.Helper()
	r := e.entry(rel)
	if r == nil || r.deleted {
		e.t.Fatalf("%s: not live (%+v)", rel, r)
	}
	return r
}

func (e *env) gone(rel string) {
	e.t.Helper()
	if r := e.entry(rel); r != nil && !r.deleted {
		e.t.Fatalf("%s: still live (%+v)", rel, r)
	}
}

// livePaths lists live paths relative to the root ("" for the root).
func (e *env) livePaths() []string {
	e.t.Helper()
	rows, err := e.st.DB.Query(`SELECT path FROM entries WHERE deleted_ns IS NULL ORDER BY path`)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		rows.Scan(&p)
		rel, err := filepath.Rel(e.root, p)
		if err != nil {
			e.t.Fatal(err)
		}
		if rel == "." {
			rel = ""
		}
		out = append(out, rel)
	}
	return out
}

type eventRow struct {
	typ, path, oldPath, detail string
	hasVersion                 bool
}

func (e *env) events() []eventRow {
	e.t.Helper()
	rows, err := e.st.DB.Query(`SELECT type, path, old_path, detail, version_id FROM events ORDER BY id`)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []eventRow
	for rows.Next() {
		var r eventRow
		var v *int64
		rows.Scan(&r.typ, &r.path, &r.oldPath, &r.detail, &v)
		r.hasVersion = v != nil
		r.path = e.rel(r.path)
		r.oldPath = e.rel(r.oldPath)
		out = append(out, r)
	}
	return out
}

func (e *env) rel(p string) string {
	if p == "" || p == e.root {
		return p
	}
	if r, err := filepath.Rel(e.root, p); err == nil && !filepath.IsAbs(r) && r != ".." && (len(r) < 3 || r[:3] != "../") {
		return r
	}
	return p
}

// eventsOf returns the events of the given types (in order) as "type path".
func (e *env) eventsOf(types ...string) []string {
	e.t.Helper()
	want := map[string]bool{}
	for _, t := range types {
		want[t] = true
	}
	var out []string
	for _, ev := range e.events() {
		if len(want) == 0 || want[ev.typ] {
			s := ev.typ + " " + ev.path
			if ev.oldPath != "" {
				s += " <- " + ev.oldPath
			}
			out = append(out, s)
		}
	}
	return out
}

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.st.DB.QueryRow(q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) tree() model.TreeState {
	e.t.Helper()
	trees, err := e.st.Trees(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	for _, t := range trees {
		if t.Path == e.root {
			return t
		}
	}
	e.t.Fatalf("tree %s not in the database", e.root)
	return model.TreeState{}
}

func sorted(s []string) []string {
	s = append([]string(nil), s...)
	sort.Strings(s)
	return s
}

var (
	defaultFullForTest  = fsmeta.Lstat
	defaultBasicForTest = fsmeta.LstatBasic
	syscallEIO          = syscall.EIO
)

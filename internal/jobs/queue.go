package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/snowflake"
)

// DefaultWindow is the number of upcoming jobs the queue keeps parsed so that
// PendingFor can look ahead.
const DefaultWindow = 4096

// ErrClosed is returned by Next and TryNext after Close.
var ErrClosed = errors.New("jobs: queue closed")

// readFile reads a job file and readDir lists the queue directory (replaced
// in tests to inject errors).
var (
	readFile = os.ReadFile
	readDir  = os.ReadDir
)

// errSkipped reports a job file that is no longer pending: it vanished, or
// it was corrupt and has been moved to .bad.
var errSkipped = errors.New("jobs: job file skipped")

// Backoff of Next while the next job file cannot be read (EMFILE, ENFILE,
// ENOMEM, EIO, ...). Such errors say nothing about the job itself, so the
// file stays pending and is read again later; jobs are never reordered
// around it.
const (
	readRetryMin = 50 * time.Millisecond
	readRetryMax = 5 * time.Second
)

// Option configures a Queue.
type Option func(*Queue)

// WithLogger sets the logger (default slog.Default()).
func WithLogger(l *slog.Logger) Option {
	return func(q *Queue) {
		if l != nil {
			q.log = l
		}
	}
}

// WithWindow sets the size of the parsed look-ahead window (default
// DefaultWindow).
func WithWindow(n int) Option {
	return func(q *Queue) {
		if n > 0 {
			q.window = n
		}
	}
}

// Queue reads jobs in ascending id order (indexer side). It is safe for
// concurrent use.
//
// The queue keeps the ids of all pending job files in a sorted slice, fed by
// an initial directory listing and by change notifications on the directory
// (inotify on Linux, periodic listing elsewhere). Job files are parsed
// lazily, except for a look-ahead window of the next jobs, which is kept
// parsed for PendingFor.
//
// Several writers share the directory (the watcher and the indexer node), so
// a job may appear with an id lower than one already returned; it is still
// returned (as the next job), never skipped.
//
// The jobs of one Writer are returned in id order: a job is never returned
// while an older job of the same writer may still be unseen. A Writer
// publishes its files in id order, so this holds for jobs learnt from
// inotify, which reports renames in order. A directory listing does not:
// it is not a snapshot, and while files are renamed in it can return a newer
// file and miss an older one (both ext4 and APFS list in hash order, so the
// older name may sort behind the listing's position). Ids found by a listing
// are therefore provisional: Next does not return a provisional job until it
// is confirmed, by its inotify event or by a later listing, one that started
// after the listing that found it had ended. A file that existed during the
// whole of a listing is always returned by it, so that later listing sees
// every file that was already in the directory when the job was found,
// including all older jobs of its writer.
type Queue struct {
	dir    string
	log    *slog.Logger
	window int

	// listMu serializes directory listings, so that a listing that
	// confirms provisional ids (see resync) started after the listings that
	// found them ended.
	listMu sync.Mutex

	mu          sync.Mutex
	listGen     uint64           // number of listings started
	provisional map[int64]uint64 // pending ids found by a listing, not yet confirmed: listing number
	pending     []int64          // sorted ascending; the live part is pending[head:]
	head        int
	inflight    map[int64]struct{} // returned by Next/TryNext, not yet Done
	bad         map[int64]struct{} // corrupt files that could not be moved away
	cache       map[int64]*model.Job
	byPath      map[string]int // path and old_path of cached jobs
	departs     map[string]int // path and old_path of cached delete and move jobs
	needParse   []int64        // ids that entered the window and may need parsing
	wake        chan struct{}  // closed (and replaced) whenever jobs are added or confirmed
	retry       time.Duration  // current read-error backoff of Next (0 = none)
	done        chan struct{}  // closed by Close
	closed      bool
	notifier    interface{ close() error }
}

// OpenQueue opens the queue directory, creating it if needed.
func OpenQueue(dir string, opts ...Option) (*Queue, error) {
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return nil, fmt.Errorf("jobs: create %s: %w", dir, err)
	}
	q := &Queue{
		dir:         dir,
		log:         slog.Default(),
		window:      DefaultWindow,
		provisional: map[int64]uint64{},
		inflight:    map[int64]struct{}{},
		bad:         map[int64]struct{}{},
		cache:       map[int64]*model.Job{},
		byPath:      map[string]int{},
		departs:     map[string]int{},
		wake:        make(chan struct{}),
		done:        make(chan struct{}),
	}
	for _, o := range opts {
		o(q)
	}
	// Start watching before listing, so that no file is missed in between.
	n, err := startNotifier(q)
	if err != nil {
		return nil, err
	}
	q.notifier = n
	if err := q.resync(); err != nil {
		// Not just n.close(): it waits for the notifier, which may be in
		// resyncRetrying and stops only once the queue is closed.
		_ = q.Close()
		return nil, err
	}
	return q, nil
}

// Next blocks until a job is available or ctx is done and returns the job
// with the smallest pending id. It does not poll: it waits for directory
// change notifications. If the next job file cannot be read (a resource or
// I/O error such as EMFILE or EIO), Next keeps it pending and tries again
// with exponential backoff.
func (q *Queue) Next(ctx context.Context) (*model.Job, error) {
	for {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return nil, ErrClosed
		}
		j, err := q.nextLocked()
		if j != nil {
			q.mu.Unlock()
			return j, nil
		}
		if err != nil {
			q.retry = min(max(2*q.retry, readRetryMin), readRetryMax)
			delay := q.retry
			q.mu.Unlock()
			q.log.Warn("jobs: cannot read the next job file; retrying", "err", err, "retry_in", delay)
			t := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				t.Stop()
				return nil, ctx.Err()
			case <-q.done:
				t.Stop()
			case <-t.C:
			}
			continue
		}
		wake := q.wake
		q.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wake:
		}
	}
}

// TryNext returns the next job without blocking (nil if none is known, or if
// the next one was found by a directory listing and is not confirmed yet;
// see Queue). If the next job file cannot be read (see Next), TryNext
// returns the error; the job stays pending and a later call returns it.
func (q *Queue) TryNext() (*model.Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return nil, ErrClosed
	}
	return q.nextLocked()
}

// PendingFor reports whether a not-yet-returned job for path is known: a
// job within the look-ahead window whose path or old_path equals path.
//
// It is best-effort: jobs beyond the window (more than WithWindow pending
// jobs ahead) and jobs whose files have not been noticed yet are not
// considered, so false does not guarantee that no later job exists. True is
// reliable at the time of the call.
func (q *Queue) PendingFor(path string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || path == "" {
		return false
	}
	q.ensureWindowLocked()
	return q.byPath[path] > 0
}

// PendingDepartures returns the known not-yet-returned delete and move
// jobs within the look-ahead window, in queue order, whose path or old_path
// is p or a directory above p: the jobs that may take a file away from p.
// It is best-effort like PendingFor. The jobs are shared with the queue and
// must not be modified.
func (q *Queue) PendingDepartures(p string) []*model.Job {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || p == "" {
		return nil
	}
	q.ensureWindowLocked()
	hit := false
	for a := p; ; a = filepath.Dir(a) {
		if q.departs[a] > 0 {
			hit = true
			break
		}
		if filepath.Dir(a) == a {
			break
		}
	}
	if !hit {
		return nil
	}
	live := q.live()
	if len(live) > q.window {
		live = live[:q.window]
	}
	var out []*model.Job
	for _, id := range live {
		j := q.cache[id]
		if j != nil && departing(j) && (pathAt(j.Path, p) || pathAt(j.OldPath, p)) {
			out = append(out, j)
		}
	}
	return out
}

// departing reports whether j may take a file away from its paths.
func departing(j *model.Job) bool { return j.Type == model.JobDelete || j.Type == model.JobMove }

// pathAt reports whether a (non-empty) is p or a directory above p.
func pathAt(a, p string) bool {
	switch {
	case a == "":
		return false
	case a == p || a == "/":
		return true
	}
	return len(p) > len(a) && p[len(a)] == '/' && p[:len(a)] == a
}

// Done removes the job file. A job file that is already gone is not an
// error.
func (q *Queue) Done(j *model.Job) error {
	if j == nil {
		return errors.New("jobs: nil job")
	}
	id, ok := idFromName(j.ID + fileSuffix)
	if !ok {
		return fmt.Errorf("jobs: invalid job id %q", j.ID)
	}
	err := os.Remove(filepath.Join(q.dir, j.ID+fileSuffix))
	q.mu.Lock()
	delete(q.inflight, id)
	q.mu.Unlock()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("jobs: remove job %s: %w", j.ID, err)
	}
	return nil
}

// Len is the number of known pending jobs (not yet returned).
func (q *Queue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.pending) - q.head
}

// Close releases resources. Blocked Next calls return ErrClosed.
func (q *Queue) Close() error {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return nil
	}
	q.closed = true
	close(q.wake)
	close(q.done)
	n := q.notifier
	q.mu.Unlock()
	if n != nil {
		return n.close()
	}
	return nil
}

// resync lists the directory and adds every job file not known yet, as
// provisional (see Queue). It is used at open, after the notification queue
// overflowed, and periodically where there are no notifications.
//
// If the listing found new jobs, the directory is listed a second time
// right away, which confirms them. Jobs first found by that second listing
// stay provisional until their notification arrives (they were renamed in
// after the first listing started, so after the watch was set up) or the
// next resync.
func (q *Queue) resync() error {
	q.listMu.Lock()
	defer q.listMu.Unlock()
	found, err := q.listLocked()
	if err != nil || !found {
		return err
	}
	_, err = q.listLocked()
	return err
}

// resyncRetrying is resync for a notifier that has no other way to learn of
// the files: it retries with backoff until a resync succeeds or the queue
// is closed. A failed listing may have missed jobs whose notifications were
// lost, and may leave jobs provisional that only a listing can confirm.
func (q *Queue) resyncRetrying(what string) {
	delay := readRetryMin
	for {
		err := q.resync()
		if err == nil {
			return
		}
		q.log.Error("jobs: "+what+"; retrying", "err", err, "retry_in", delay)
		t := time.NewTimer(delay)
		select {
		case <-q.done:
			t.Stop()
			return
		case <-t.C:
		}
		delay = min(2*delay, readRetryMax)
	}
}

// listLocked lists the directory once (q.listMu held): it adds the job files
// not known yet as provisional and confirms the ids found by earlier
// listings. It reports whether it added any job.
func (q *Queue) listLocked() (bool, error) {
	q.mu.Lock()
	q.listGen++
	gen := q.listGen
	q.mu.Unlock()

	ents, err := readDir(q.dir)
	if err != nil {
		return false, fmt.Errorf("jobs: list %s: %w", q.dir, err)
	}
	ids := make([]int64, 0, len(ents))
	for _, e := range ents {
		if id, ok := idFromName(e.Name()); ok && e.Type().IsRegular() {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)

	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false, nil
	}
	// Listings do not overlap (listMu), so every listing before gen has
	// ended, and this one saw every file that existed when it started.
	confirmed := false
	for id, g := range q.provisional {
		if g < gen {
			delete(q.provisional, id)
			confirmed = true
		}
	}
	added := false
	for _, id := range ids {
		if q.insertLocked(id) {
			q.provisional[id] = gen
			added = true
		}
	}
	if added || confirmed {
		q.wakeLocked()
	}
	return added, nil
}

// addName adds the job file name reported by a change notification. The
// job is confirmed: notifications report the renames of a writer in order,
// so every older job of the same writer is known already.
func (q *Queue) addName(name string) {
	if id, ok := idFromName(name); ok {
		q.add([]int64{id})
	}
}

// add inserts ids (in any order) as confirmed, confirms those that were
// provisional, and wakes waiters if anything changed.
func (q *Queue) add(ids []int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	changed := false
	for _, id := range ids {
		if _, ok := q.provisional[id]; ok {
			delete(q.provisional, id)
			changed = true
		}
		if q.insertLocked(id) {
			changed = true
		}
	}
	if changed {
		q.wakeLocked()
	}
}

// hasProvisional reports whether some pending job awaits confirmation by a
// later listing.
func (q *Queue) hasProvisional() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.provisional) > 0
}

// wakeLocked wakes the waiting Next calls.
func (q *Queue) wakeLocked() {
	close(q.wake)
	q.wake = make(chan struct{})
}

func (q *Queue) live() []int64 { return q.pending[q.head:] }

func (q *Queue) insertLocked(id int64) bool {
	if _, ok := q.inflight[id]; ok {
		return false
	}
	if _, ok := q.bad[id]; ok {
		return false
	}
	live := q.live()
	pos, found := slices.BinarySearch(live, id)
	if found {
		return false
	}
	if pos == len(live) {
		q.pending = append(q.pending, id)
	} else {
		q.pending = slices.Insert(q.pending, q.head+pos, id)
	}
	if pos < q.window {
		q.needParse = append(q.needParse, id)
		// The job previously last in the window was pushed out of it.
		if live := q.live(); len(live) > q.window {
			q.evictLocked(live[q.window])
		}
	}
	return true
}

// popLocked removes and returns the smallest pending id.
func (q *Queue) popLocked() (int64, bool) {
	live := q.live()
	if len(live) == 0 {
		return 0, false
	}
	id := live[0]
	q.head++
	if live := q.live(); len(live) >= q.window {
		q.needParse = append(q.needParse, live[q.window-1])
	}
	// Compact once the consumed prefix dominates the slice.
	if q.head > 1024 && q.head*2 > len(q.pending) {
		n := copy(q.pending, q.pending[q.head:])
		q.pending = q.pending[:n]
		q.head = 0
	}
	if len(q.pending) == q.head {
		q.pending = q.pending[:0]
		q.head = 0
	}
	return id, true
}

// removeLocked drops a pending id (a vanished or corrupt file).
func (q *Queue) removeLocked(id int64) {
	live := q.live()
	pos, found := slices.BinarySearch(live, id)
	if !found {
		return
	}
	q.pending = slices.Delete(q.pending, q.head+pos, q.head+pos+1)
	delete(q.provisional, id)
	q.evictLocked(id)
	if pos == 0 && len(q.live()) > 0 {
		// Defensive: a Next waiting behind the old head re-checks the new
		// one. (Next only waits behind a provisional head it has read and
		// cached, which is not removed here, so this is not expected to
		// matter today.)
		q.wakeLocked()
	}
	if pos < q.window {
		if live := q.live(); len(live) >= q.window {
			q.needParse = append(q.needParse, live[q.window-1])
		}
	}
}

func (q *Queue) evictLocked(id int64) *model.Job {
	j, ok := q.cache[id]
	if !ok {
		return nil
	}
	delete(q.cache, id)
	q.unindexLocked(j)
	return j
}

func (q *Queue) indexLocked(j *model.Job) {
	for _, m := range q.indexes(j) {
		if j.Path != "" {
			m[j.Path]++
		}
		if j.OldPath != "" && j.OldPath != j.Path {
			m[j.OldPath]++
		}
	}
}

// indexes returns the path indexes that cover j.
func (q *Queue) indexes(j *model.Job) []map[string]int {
	if departing(j) {
		return []map[string]int{q.byPath, q.departs}
	}
	return []map[string]int{q.byPath}
}

func (q *Queue) unindexLocked(j *model.Job) {
	for _, m := range q.indexes(j) {
		dec := func(p string) {
			if n := m[p]; n <= 1 {
				delete(m, p)
			} else {
				m[p] = n - 1
			}
		}
		if j.Path != "" {
			dec(j.Path)
		}
		if j.OldPath != "" && j.OldPath != j.Path {
			dec(j.OldPath)
		}
	}
}

// ensureWindowLocked parses the jobs that entered the look-ahead window.
func (q *Queue) ensureWindowLocked() {
	for len(q.needParse) > 0 {
		id := q.needParse[len(q.needParse)-1]
		q.needParse = q.needParse[:len(q.needParse)-1]
		if _, ok := q.cache[id]; ok {
			continue
		}
		pos, found := slices.BinarySearch(q.live(), id)
		if !found || pos >= q.window {
			continue
		}
		j, err := q.loadLocked(id)
		switch {
		case errors.Is(err, errSkipped):
			q.removeLocked(id)
			continue
		case err != nil:
			// Not readable right now: it stays pending (unparsed, so
			// PendingFor does not see it) and is read again when it is
			// next in line.
			q.log.Debug("jobs: cannot read job file for look-ahead", "id", id, "err", err)
			continue
		}
		q.cache[id] = j
		q.indexLocked(j)
	}
}

// nextLocked returns the job with the smallest pending id and marks it in
// flight, skipping vanished and corrupt files. It returns nil, nil if no
// job is pending or the smallest pending id is still provisional (an older
// job of its writer may not have been seen yet), and nil plus the error if
// the next job file cannot be read right now; that job then stays pending
// (it is never skipped, which would apply later jobs before it).
func (q *Queue) nextLocked() (*model.Job, error) {
	for {
		live := q.live()
		if len(live) == 0 {
			return nil, nil
		}
		id := live[0]
		j := q.cache[id]
		if _, ok := q.provisional[id]; ok {
			// Not returned before it is confirmed. But if its file is
			// already gone when it is first read (often one a listing saw
			// just before Done removed it), it is skipped now rather than
			// waited for. A cached job is not checked again.
			if j == nil {
				var err error
				j, err = q.loadLocked(id)
				if errors.Is(err, errSkipped) {
					q.removeLocked(id)
					continue
				}
				if err != nil {
					// Reported like the read error of a confirmed job:
					// Next backs off and reads it again.
					return nil, err
				}
				// The head is inside the look-ahead window.
				q.cache[id] = j
				q.indexLocked(j)
				q.retry = 0
			}
			return nil, nil
		}
		if j == nil {
			var err error
			j, err = q.loadLocked(id)
			if errors.Is(err, errSkipped) {
				q.removeLocked(id)
				continue
			}
			if err != nil {
				return nil, err
			}
		}
		q.popLocked()
		q.evictLocked(id)
		q.inflight[id] = struct{}{}
		q.retry = 0
		return j, nil
	}
}

// loadLocked reads and validates a job file. It returns errSkipped if the
// file vanished or is corrupt (then it has been moved to .bad), and the read
// error if the file could not be read for another reason (descriptor or
// memory shortage, I/O error): such a file is left in place, since nothing
// is known to be wrong with it.
func (q *Queue) loadLocked(id int64) (*model.Job, error) {
	name := snowflake.Format(id) + fileSuffix
	path := filepath.Join(q.dir, name)
	data, err := readFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, errSkipped
	case errors.Is(err, syscall.EISDIR):
		// Not a job file at all (a directory with a job name); reading
		// it again would never succeed.
	case err != nil:
		return nil, fmt.Errorf("jobs: read %s: %w", name, err)
	default:
		j, derr := decode(id, data)
		if derr == nil {
			return j, nil
		}
		err = derr
	}
	q.quarantineLocked(id, name, err)
	return nil, errSkipped
}

func (q *Queue) quarantineLocked(id int64, name string, cause error) {
	badDir := filepath.Join(q.dir, badDirName)
	err := os.MkdirAll(badDir, dirMode)
	if err == nil {
		err = os.Rename(filepath.Join(q.dir, name), filepath.Join(badDir, name))
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		// Remember it so a later listing does not bring it back.
		q.bad[id] = struct{}{}
		q.log.Error("jobs: corrupt job file could not be moved aside; skipping it",
			"file", name, "cause", cause, "err", err)
		return
	}
	q.log.Warn("jobs: corrupt job file moved to "+badDirName, "file", name, "err", cause)
}

var knownTypes = map[model.JobType]bool{
	model.JobCreate: true, model.JobModify: true, model.JobCloseWrite: true,
	model.JobAttrib: true, model.JobDelete: true, model.JobMove: true,
	model.JobRescan: true, model.JobTreeOffline: true, model.JobTreeOnline: true,
}

func decode(id int64, data []byte) (*model.Job, error) {
	var j model.Job
	if err := json.Unmarshal(data, &j); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if j.V != model.JobVersion {
		return nil, fmt.Errorf("unsupported job version %d", j.V)
	}
	if want := snowflake.Format(id); j.ID != want {
		return nil, fmt.Errorf("job id %s does not match file name %s", strconv.Quote(j.ID), want)
	}
	if !knownTypes[j.Type] {
		return nil, fmt.Errorf("unknown job type %q", j.Type)
	}
	return &j, nil
}

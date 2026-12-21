package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/snowflake"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func newWriter(t *testing.T, dir string, node int) *Writer {
	t.Helper()
	g, err := snowflake.New(node)
	if err != nil {
		t.Fatal(err)
	}
	w, err := NewWriter(dir, g)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func openQueue(t *testing.T, dir string, opts ...Option) *Queue {
	t.Helper()
	q, err := OpenQueue(dir, append([]Option{WithLogger(quiet)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	return q
}

func next(t *testing.T, q *Queue) *model.Job {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	j, err := q.Next(ctx)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	return j
}

func writeID(t *testing.T, w *Writer, id int64, path string) {
	t.Helper()
	if err := w.Write(&model.Job{ID: snowflake.Format(id), Type: model.JobCreate, Path: path}); err != nil {
		t.Fatal(err)
	}
}

func TestWriter(t *testing.T) {
	dir := t.TempDir()
	w := newWriter(t, dir, 3)
	j := &model.Job{Type: model.JobMove, Tree: "/t", Path: "/t/b", OldPath: "/t/a"}
	if err := w.Write(j); err != nil {
		t.Fatal(err)
	}
	if len(j.ID) != snowflake.Width || j.V != model.JobVersion || j.Time.IsZero() {
		t.Fatalf("fields not assigned: %+v", j)
	}
	id, _ := snowflake.Parse(j.ID)
	if snowflake.Node(id) != 3 {
		t.Errorf("node = %d", snowflake.Node(id))
	}
	data, err := os.ReadFile(filepath.Join(dir, j.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var got model.Job
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != j.ID || got.Type != model.JobMove || got.OldPath != "/t/a" || !got.Time.Equal(j.Time) {
		t.Errorf("round trip: %+v", got)
	}
	fi, err := os.Stat(filepath.Join(dir, j.ID+".json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("file mode: %v %v", fi.Mode(), err)
	}
	if ents, _ := os.ReadDir(filepath.Join(dir, ".tmp")); len(ents) != 0 {
		t.Errorf(".tmp not empty: %v", ents)
	}
	if err := w.Write(&model.Job{ID: "123", Type: model.JobCreate}); err == nil {
		t.Error("invalid id accepted")
	}
	if _, err := NewWriter(dir, nil); err == nil {
		t.Error("nil generator accepted")
	}
}

func TestValidName(t *testing.T) {
	good := snowflake.Format(42) + ".json"
	if id, ok := idFromName(good); !ok || id != 42 {
		t.Errorf("idFromName(%q) = %d %v", good, id, ok)
	}
	for _, n := range []string{".tmp", ".bad", "." + good, good + ".tmp", "0000000000000000004.json",
		"0000000000000000000a.json", snowflake.Format(42) + ".jso", "x"} {
		if _, ok := idFromName(n); ok {
			t.Errorf("idFromName(%q) accepted", n)
		}
	}
}

func TestOrdering(t *testing.T) {
	dir := t.TempDir()
	w := newWriter(t, dir, 0)
	ids := []int64{50, 10, 40, 20, 30}
	for _, id := range ids {
		writeID(t, w, id, "/p/"+strconv.FormatInt(id, 10))
	}
	// Noise that must be ignored.
	os.WriteFile(filepath.Join(dir, ".hidden.json"), []byte("{"), 0o600)
	os.WriteFile(filepath.Join(dir, "README"), []byte("x"), 0o600)
	os.Mkdir(filepath.Join(dir, snowflake.Format(5)+".json"), 0o700)

	q := openQueue(t, dir)
	if q.Len() != 5 {
		t.Fatalf("Len = %d", q.Len())
	}
	slices.Sort(ids)
	for _, want := range ids {
		j := next(t, q)
		if j.ID != snowflake.Format(want) {
			t.Fatalf("got %s, want %d", j.ID, want)
		}
		if err := q.Done(j); err != nil {
			t.Fatal(err)
		}
		if err := q.Done(j); err != nil {
			t.Fatalf("second Done: %v", err)
		}
	}
	if j, err := q.TryNext(); j != nil || err != nil {
		t.Fatalf("TryNext on empty queue: %v %v", j, err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".hidden.json")); err != nil {
		t.Error("dotfile touched")
	}
}

func TestLiveArrivalAndLowerID(t *testing.T) {
	dir := t.TempDir()
	q := openQueue(t, dir)
	w := newWriter(t, dir, 0)

	got := make(chan *model.Job, 1)
	go func() {
		j, err := q.Next(context.Background())
		if err != nil {
			t.Error(err)
		}
		got <- j
	}()
	time.Sleep(50 * time.Millisecond)
	writeID(t, w, 1000, "/a")
	select {
	case j := <-got:
		if j.ID != snowflake.Format(1000) {
			t.Fatalf("got %s", j.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Next did not return after a job arrived")
	}
	// A second writer (another node) produces a lower id afterwards: it must
	// still be returned.
	writeID(t, w, 500, "/b")
	writeID(t, w, 2000, "/c")
	waitLen(t, q, 2)
	if j := next(t, q); j.ID != snowflake.Format(500) {
		t.Fatalf("got %s, want 500", j.ID)
	}
	if j := next(t, q); j.ID != snowflake.Format(2000) {
		t.Fatalf("got %s, want 2000", j.ID)
	}
}

func waitLen(t *testing.T, q *Queue, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for q.Len() < n {
		if time.Now().After(deadline) {
			t.Fatalf("queue length %d, want %d", q.Len(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// listOnce lists the queue directory once, as a notifier would.
func listOnce(t *testing.T, q *Queue) {
	t.Helper()
	q.listMu.Lock()
	defer q.listMu.Unlock()
	if _, err := q.listLocked(); err != nil {
		t.Fatal(err)
	}
}

// TestListedJobsAwaitConfirmation checks that a job found by a directory
// listing is not returned before a later listing (or its notification) has
// confirmed it: a listing racing with renames can return a newer job of a
// writer and miss an older one, which the next listing finds.
func TestListedJobsAwaitConfirmation(t *testing.T) {
	dir := t.TempDir()
	w := newWriter(t, dir, 0)
	q := openQueue(t, dir)
	q.notifier.close() // drive the listings by hand
	list := func() { t.Helper(); listOnce(t, q) }
	tryNext := func() *model.Job {
		t.Helper()
		j, err := q.TryNext()
		if err != nil {
			t.Fatal(err)
		}
		return j
	}

	// The listing sees job 20 but missed job 10, renamed in just before.
	writeID(t, w, 20, "/b")
	list()
	if j := tryNext(); j != nil {
		t.Fatalf("provisional job returned: %+v", j)
	}
	writeID(t, w, 10, "/a")
	list() // confirms 20, finds 10
	if j := tryNext(); j != nil {
		t.Fatalf("provisional job returned before the confirmed one behind it: %+v", j)
	}
	if !q.PendingFor("/a") || !q.PendingFor("/b") {
		t.Fatal("provisional jobs are not visible to PendingFor")
	}
	list() // confirms 10
	for _, want := range []string{"/a", "/b"} {
		j := tryNext()
		if j == nil || j.Path != want {
			t.Fatalf("got %+v, want %s", j, want)
		}
		q.Done(j)
	}

	// A notification confirms at once.
	writeID(t, w, 30, "/c")
	list()
	q.addName(snowflake.Format(30) + ".json")
	if j := tryNext(); j == nil || j.Path != "/c" {
		t.Fatalf("got %+v, want /c", j)
	} else {
		q.Done(j)
	}

	// A provisional job whose file is gone (a listing read it just before
	// Done removed it) does not hold back the confirmed jobs behind it.
	writeID(t, w, 50, "/e")
	list()
	list() // 50 confirmed
	writeID(t, w, 40, "/d")
	list()
	os.Remove(filepath.Join(dir, snowflake.Format(40)+".json"))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	j, err := q.Next(ctx)
	if err != nil || j.Path != "/e" {
		t.Fatalf("got %+v, %v; want /e", j, err)
	}
}

// TestConfirmationWakesNext: a Next waiting for a provisional head returns
// once the head is confirmed, by its notification or by a later listing.
func TestConfirmationWakesNext(t *testing.T) {
	for _, tc := range []struct {
		name    string
		confirm func(*testing.T, *Queue)
	}{
		{"notification", func(_ *testing.T, q *Queue) { q.addName(snowflake.Format(10) + fileSuffix) }},
		{"listing", listOnce},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			w := newWriter(t, dir, 0)
			q := openQueue(t, dir)
			q.notifier.close() // drive the queue by hand
			writeID(t, w, 10, "/a")
			listOnce(t, q)

			got := make(chan *model.Job, 1)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				j, _ := q.Next(ctx)
				got <- j
			}()
			select {
			case j := <-got:
				t.Fatalf("Next returned %+v before the job was confirmed", j)
			case <-time.After(50 * time.Millisecond):
			}
			tc.confirm(t, q)
			if j := <-got; j == nil || j.Path != "/a" {
				t.Fatalf("Next = %+v, want /a", j)
			}
		})
	}
}

// TestListingsDoNotOverlap: a listing may confirm the ids found by earlier
// listings only because those had ended before it started.
func TestListingsDoNotOverlap(t *testing.T) {
	q := openQueue(t, t.TempDir())
	q.notifier.close() // drive the listings by hand
	var active, overlaps atomic.Int32
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	orig := readDir
	readDir = func(name string) ([]os.DirEntry, error) {
		if active.Add(1) > 1 {
			overlaps.Add(1)
		}
		defer active.Add(-1)
		entered <- struct{}{}
		<-release
		return orig(name)
	}
	t.Cleanup(func() { readDir = orig })

	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := q.resync(); err != nil {
				t.Error(err)
			}
		}()
	}
	<-entered
	time.Sleep(50 * time.Millisecond) // let the other resync reach its listing
	close(release)
	wg.Wait()
	if overlaps.Load() > 0 {
		t.Error("two listings ran at once")
	}
}

func TestConcurrentWritersAndConsumer(t *testing.T) {
	dir := t.TempDir()
	q := openQueue(t, dir, WithWindow(64))
	const writers, perWriter = 8, 300
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		w := newWriter(t, dir, i)
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for k := 0; k < perWriter; k++ {
				p := "/t/" + strconv.Itoa(i) + "/" + strconv.Itoa(k)
				if err := w.Write(&model.Job{Type: model.JobModify, Path: p}); err != nil {
					t.Error(err)
					return
				}
			}
		}(i)
	}
	// A concurrent observer exercising PendingFor/Len under the race detector.
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				q.PendingFor("/t/0/1")
				q.Len()
			}
		}
	}()
	seen := map[string]bool{}
	perWriterLast := map[int]int64{}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for len(seen) < writers*perWriter {
		j, err := q.Next(ctx)
		if err != nil {
			t.Fatalf("Next after %d jobs: %v", len(seen), err)
		}
		if seen[j.ID] {
			t.Fatalf("job %s returned twice", j.ID)
		}
		seen[j.ID] = true
		id, _ := snowflake.Parse(j.ID)
		node := snowflake.Node(id)
		if id <= perWriterLast[node] {
			t.Errorf("jobs of writer %d out of order: %d after %d", node, id, perWriterLast[node])
		}
		perWriterLast[node] = id
		if err := q.Done(j); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if e.Name() != ".tmp" {
			t.Errorf("left over: %s", e.Name())
		}
	}
}

func TestBadFiles(t *testing.T) {
	dir := t.TempDir()
	w := newWriter(t, dir, 0)
	writeID(t, w, 10, "/ok1")
	put := func(id int64, content string) {
		os.WriteFile(filepath.Join(dir, snowflake.Format(id)+".json"), []byte(content), 0o600)
	}
	put(20, "{not json")
	put(30, `{"v":1,"id":"00000000000000000999","type":"create"}`) // id mismatch
	put(40, `{"v":1,"id":"00000000000000000040","type":"explode"}`)
	put(50, `{"v":99,"id":"00000000000000000050","type":"create"}`)
	writeID(t, w, 60, "/ok2")

	q := openQueue(t, dir)
	if j := next(t, q); j.Path != "/ok1" {
		t.Fatalf("got %+v", j)
	}
	if j := next(t, q); j.Path != "/ok2" {
		t.Fatalf("got %+v", j)
	}
	for _, id := range []int64{20, 30, 40, 50} {
		name := snowflake.Format(id) + ".json"
		if _, err := os.Stat(filepath.Join(dir, ".bad", name)); err != nil {
			t.Errorf("%s not quarantined: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still in queue dir", name)
		}
	}
	if q.Len() != 0 {
		t.Errorf("Len = %d", q.Len())
	}
}

func TestBadFileInWindow(t *testing.T) {
	dir := t.TempDir()
	w := newWriter(t, dir, 0)
	writeID(t, w, 10, "/a")
	os.WriteFile(filepath.Join(dir, snowflake.Format(20)+".json"), []byte("garbage"), 0o600)
	writeID(t, w, 30, "/c")
	q := openQueue(t, dir, WithWindow(2))
	// Parsing the window quarantines 20 and pulls 30 into the window.
	if !q.PendingFor("/c") {
		t.Error("PendingFor(/c) = false")
	}
	if q.Len() != 2 {
		t.Errorf("Len = %d, want 2", q.Len())
	}
}

func TestVanishedFile(t *testing.T) {
	dir := t.TempDir()
	w := newWriter(t, dir, 0)
	writeID(t, w, 10, "/a")
	writeID(t, w, 20, "/b")
	q := openQueue(t, dir)
	os.Remove(filepath.Join(dir, snowflake.Format(10)+".json"))
	if j := next(t, q); j.Path != "/b" {
		t.Fatalf("got %+v", j)
	}
}

func TestPendingFor(t *testing.T) {
	dir := t.TempDir()
	w := newWriter(t, dir, 0)
	w.Write(&model.Job{ID: snowflake.Format(10), Type: model.JobModify, Path: "/a"})
	w.Write(&model.Job{ID: snowflake.Format(20), Type: model.JobMove, Path: "/new", OldPath: "/old"})
	w.Write(&model.Job{ID: snowflake.Format(30), Type: model.JobModify, Path: "/a"})
	w.Write(&model.Job{ID: snowflake.Format(40), Type: model.JobModify, Path: "/far"})
	q := openQueue(t, dir, WithWindow(3))

	for _, p := range []string{"/a", "/new", "/old"} {
		if !q.PendingFor(p) {
			t.Errorf("PendingFor(%s) = false", p)
		}
	}
	if q.PendingFor("/far") {
		t.Error("/far is beyond the window and should not be known yet")
	}
	if q.PendingFor("/none") || q.PendingFor("") {
		t.Error("unknown path reported pending")
	}
	j := next(t, q) // 1 (/a); 3 (/a) still pending
	if j.Path != "/a" || !q.PendingFor("/a") {
		t.Errorf("after first: %+v pending(/a)=%v", j, q.PendingFor("/a"))
	}
	if !q.PendingFor("/far") {
		t.Error("/far entered the window but is not known")
	}
	next(t, q) // 2
	if q.PendingFor("/old") || q.PendingFor("/new") {
		t.Error("returned job still reported pending")
	}
	next(t, q) // 3
	if q.PendingFor("/a") {
		t.Error("/a still pending")
	}
	// A late job with a lower id enters the window at the front.
	w.Write(&model.Job{ID: snowflake.Format(35), Type: model.JobDelete, Path: "/late"})
	waitLen(t, q, 2)
	if !q.PendingFor("/late") || !q.PendingFor("/far") {
		t.Error("late job not in window")
	}
}

// TestWindowInvariant checks the look-ahead bookkeeping against a model
// under random inserts, pops and removals.
func TestWindowInvariant(t *testing.T) {
	dir := t.TempDir()
	w := newWriter(t, dir, 0)
	q := openQueue(t, dir, WithWindow(8))
	q.notifier.close() // drive the queue by hand
	r := rand.New(rand.NewPCG(1, 2))
	present := map[int64]bool{}
	for step := 0; step < 3000; step++ {
		switch op := r.IntN(10); {
		case op < 5:
			id := int64(r.IntN(500) + 1)
			if !present[id] && !q.isInflight(id) {
				typ := model.JobCreate
				if id%3 == 0 {
					typ = model.JobDelete // indexed in departs too
				}
				if err := w.Write(&model.Job{ID: snowflake.Format(id), Type: typ, Path: "/p/" + strconv.FormatInt(id, 10)}); err != nil {
					t.Fatal(err)
				}
				present[id] = true
			}
			q.add([]int64{id})
		case op < 8:
			j, _ := q.TryNext()
			if j != nil {
				id, _ := snowflake.Parse(j.ID)
				delete(present, id)
				if r.IntN(2) == 0 {
					q.Done(j)
				} else {
					q.Done(j)
					// a re-added id after Done has no file and is skipped
					q.add([]int64{id})
				}
			}
		default:
			q.PendingFor("/p/1")
		}
		q.mu.Lock()
		q.ensureWindowLocked()
		live := q.live()
		n := min(len(live), q.window)
		if len(q.cache) != n {
			// every id inside the window must be parsed (files of re-added
			// ids that were already Done are dropped on parse)
			q.mu.Unlock()
			t.Fatalf("step %d: cache %d, window %d", step, len(q.cache), n)
		}
		for _, id := range live[:n] {
			if _, ok := q.cache[id]; !ok {
				q.mu.Unlock()
				t.Fatalf("step %d: id %d in window but not parsed", step, id)
			}
		}
		paths, departs, wantDeparts := 0, 0, 0
		for _, c := range q.byPath {
			paths += c
		}
		for _, c := range q.departs {
			departs += c
		}
		for _, id := range live[:n] {
			if departing(q.cache[id]) {
				wantDeparts++
			}
		}
		if paths != n || departs != wantDeparts {
			q.mu.Unlock()
			t.Fatalf("step %d: byPath total %d, want %d; departs %d, want %d", step, paths, n, departs, wantDeparts)
		}
		if !slices.IsSorted(live) {
			q.mu.Unlock()
			t.Fatalf("step %d: pending not sorted", step)
		}
		q.mu.Unlock()
	}
}

func (q *Queue) isInflight(id int64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	_, ok := q.inflight[id]
	return ok
}

func TestCancellationAndClose(t *testing.T) {
	q := openQueue(t, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := q.Next(ctx)
		errc <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Next after cancel: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Next did not return after cancel")
	}

	go func() {
		_, err := q.Next(context.Background())
		errc <- err
	}()
	time.Sleep(20 * time.Millisecond)
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errc:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("Next after Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Next did not return after Close")
	}
	if _, err := q.TryNext(); !errors.Is(err, ErrClosed) {
		t.Errorf("TryNext after Close: %v", err)
	}
	if err := q.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

func TestIndexerNode(t *testing.T) {
	if IndexerNode(0) != 512 || IndexerNode(600) != 88 {
		t.Error("IndexerNode")
	}
}

func TestPendingDepartures(t *testing.T) {
	dir := t.TempDir()
	w := newWriter(t, dir, 0)
	w.Write(&model.Job{ID: snowflake.Format(10), Type: model.JobModify, Path: "/t/d/a"})
	w.Write(&model.Job{ID: snowflake.Format(15), Type: model.JobRescan, Path: "/t"})
	w.Write(&model.Job{ID: snowflake.Format(20), Type: model.JobMove, Path: "/t/e", OldPath: "/t/d"})
	w.Write(&model.Job{ID: snowflake.Format(30), Type: model.JobDelete, Path: "/t/d/a"})
	w.Write(&model.Job{ID: snowflake.Format(40), Type: model.JobDelete, Path: "/t/dd"})
	w.Write(&model.Job{ID: snowflake.Format(50), Type: model.JobMove, Path: "/t/d/a/far", OldPath: "/t/x"})
	q := openQueue(t, dir, WithWindow(5))
	ids := func(js []*model.Job) (out []string) {
		for _, j := range js {
			out = append(out, j.ID)
		}
		return out
	}
	// Ancestor (20) and exact (30) matches in queue order; the modify and
	// the rescan of an ancestor are not departures; /t/dd is no ancestor.
	if got, want := ids(q.PendingDepartures("/t/d/a")), []string{snowflake.Format(20), snowflake.Format(30)}; !slices.Equal(got, want) {
		t.Errorf("PendingDepartures(/t/d/a) = %v, want %v", got, want)
	}
	if js := q.PendingDepartures("/t/y"); js != nil {
		t.Errorf("PendingDepartures(/t/y) = %v", ids(js))
	}
	// 50 is beyond the window until a job has been returned.
	if got := ids(q.PendingDepartures("/t/d/a/far")); len(got) != 2 {
		t.Errorf("/t/d/a/far beyond the window: %v", got)
	}
	next(t, q)
	if got, want := ids(q.PendingDepartures("/t/d/a/far")), []string{snowflake.Format(20), snowflake.Format(30), snowflake.Format(50)}; !slices.Equal(got, want) {
		t.Errorf("after one: %v, want %v", got, want)
	}
	if got, want := ids(q.PendingDepartures("/t/x")), []string{snowflake.Format(50)}; !slices.Equal(got, want) {
		t.Errorf("old path: %v, want %v", got, want)
	}
	for range 5 { // the rest
		next(t, q)
	}
	if js := q.PendingDepartures("/t/d/a/far"); js != nil {
		t.Errorf("after all returned: %v", ids(js))
	}
}

package indexer

// Regressions found reviewing the departure rules (DESIGN §7.2 step 3):
// which pending jobs rule a missed move out, and which do not.

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/daropotter/index-watcher/internal/model"
)

func createsDeletes(e *env, n int) []string {
	var out []string
	for _, ev := range e.events()[n:] {
		if ev.typ == model.EventCreate || ev.typ == model.EventDelete {
			out = append(out, ev.typ+" "+ev.path)
		}
	}
	return out
}

// fanotify, cross-batch: "chmod/append p/d/x; mv p/d q/d; rmdir p", all
// read in one batch after the rmdir. The child event resolves through d's
// handle to q/d/x; the FAN_RENAME's old directory p is gone, so the dir
// move is written as a move-in ("" -> q/d); "delete p" resolves through
// the root. q/d/x is p/d/x moved with its directory.
func TestDirMovedThenOldParentRemoved(t *testing.T) {
	for _, typ := range []model.JobType{model.JobAttrib, model.JobModify} {
		t.Run(string(typ), func(t *testing.T) {
			withLinks(t, func(t *testing.T, e *env, keep func(string)) {
				e.write("p/d/x", "data\n")
				e.mkdir("q")
				keep("p/d/x")
				e.rescan("")
				x := e.live("p/d/x").id
				n := len(e.events())
				if typ == model.JobAttrib {
					if err := os.Chmod(e.p("p/d/x"), 0o600); err != nil {
						t.Fatal(err)
					}
				} else {
					appendTo(t, e, "p/d/x", "more\n")
				}
				e.rename("p/d", "q/d")
				e.remove("p")
				in := dirMove(e, "d", "q/d")
				in.OldPath = ""
				del := e.job(model.JobDelete, "p")
				isDir := true
				del.IsDir = &isDir
				// fanotify: only its directory deletes count (§7.2 step 3).
				del.Source, in.Source = "fanotify", "fanotify"
				e.run(e.job(typ, "q/d/x"), in, del)
				e.gone("p/d/x")
				got := e.live("q/d/x").id
				cd := createsDeletes(e, n)
				t.Logf("q/d/x id %d (p/d/x was %d); creates/deletes %q", got, x, cd)
				if got != x {
					t.Errorf("q/d/x is entry %d, want p/d/x's %d; events %v", got, x, e.eventsOf())
				}
				// Except without birth times, with a second link, after a
				// modify (no pending move confirms it, so size and mtime must
				// match, and they do not: DESIGN §7.5), the
				// child is moved with its directory: no create/delete of it.
				l4 := typ == model.JobModify && strings.HasSuffix(t.Name(), "nlink2/nobtime")
				if !l4 && !slices.Equal(cd, []string{"delete p"}) {
					t.Errorf("creates/deletes %q, want only \"delete p\"", cd)
				}
			})
		})
	}
}

// inotify overflow: "mv d/f g/f" lost with the overflow; then "rm -r d"
// read after it (inotify reports each child it removes; d/f is no longer
// there, so only d). The overflow rescan runs with "delete d" pending.
func TestOverflowRescanWithPendingParentDelete(t *testing.T) {
	withLinks(t, func(t *testing.T, e *env, keep func(string)) {
		e.write("d/f", "data")
		e.write("d/junk", "j")
		e.mkdir("g")
		keep("d/f")
		e.rescan("")
		f := e.live("d/f").id
		e.rename("d/f", "g/f")
		if err := os.RemoveAll(e.p("d")); err != nil {
			t.Fatal(err)
		}
		rs := e.job(model.JobRescan, "")
		dj := e.job(model.JobDelete, "d/junk")
		del := e.job(model.JobDelete, "d")
		rs.Source, dj.Source, del.Source = "inotify", "inotify", "inotify" // inotify reports each child
		e.run(rs, dj, del)
		e.gone("d/f")
		if got := e.live("g/f").id; got != f {
			t.Errorf("g/f is entry %d, want d/f's %d; events %v", got, f, e.eventsOf())
		}
	})
}

// inotify: "ln a b; mv a /outside". IN_MOVED_FROM a has no IN_MOVED_TO; the
// mover expires it with ReasonDestinationUnknown. b must not take a's
// history.
func TestLinkThenMoveOutInotify(t *testing.T) {
	withLinks(t, func(t *testing.T, e *env, keep func(string)) {
		e.write("a", "data")
		keep("a")
		e.rescan("")
		a := e.live("a").id
		if err := os.Link(e.p("a"), e.p("b")); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(filepath.Dir(e.root), "outside")
		if err := os.Mkdir(outside, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(e.p("a"), filepath.Join(outside, "a")); err != nil {
			t.Fatal(err)
		}
		out := e.move(e.p("a"), "")
		out.Reason = model.ReasonDestinationUnknown // mover.expire
		e.run(e.job(model.JobCreate, "b"), out)
		e.gone("a")
		if got := e.live("b"); got == nil || got.id == a {
			t.Errorf("b continues a after mv a /outside; events %v", e.eventsOf())
		}
	})
}

// inotify: "mkdir n; mv d/f n/f; rmdir d" before the watch of n was added:
// IN_CREATE n (create n + "new directory" rescan of n), IN_MOVED_FROM d/f
// without IN_MOVED_TO (expired: move d/f -> "" with an unknown
// destination), IN_DELETE d. The rescan of n runs with both pending.
func TestMoveIntoNewDirThenRemoveOld(t *testing.T) {
	withLinks(t, func(t *testing.T, e *env, keep func(string)) {
		e.write("d/f", "data")
		keep("d/f")
		e.rescan("")
		f := e.live("d/f").id
		e.mkdir("n")
		e.rename("d/f", "n/f")
		e.remove("d")
		out := e.move(e.p("d/f"), "")
		out.Reason = model.ReasonDestinationUnknown
		del := e.job(model.JobDelete, "d")
		isDir := true
		del.IsDir = &isDir
		e.run(e.job(model.JobCreate, "n"), e.job(model.JobRescan, "n"), out, del)
		e.gone("d/f")
		if got := e.live("n/f").id; got != f {
			t.Errorf("n/f is entry %d, want d/f's %d; events %v", got, f, e.eventsOf())
		}
	})
}

// The clock stepped back after the watcher wrote a backlog: the job times
// lie ahead of now. Their age is unknown, so unconfirmed missed moves among
// them are not waited for (one settle each would stall the backlog).
func TestSettleSkipsJobsFromTheFuture(t *testing.T) {
	const n = 20
	const settle = 250 * time.Millisecond
	e := newEnv(t)
	e.ix.opt.MissedMoveSettle = settle
	for i := 0; i < n; i++ {
		e.write(fmt.Sprintf("a%03d", i), fmt.Sprintf("data %d", i))
	}
	e.rescan("")
	var js []*model.Job
	ids := map[int]int64{}
	for i := 0; i < n; i++ {
		ids[i] = e.live(fmt.Sprintf("a%03d", i)).id
		e.rename(fmt.Sprintf("a%03d", i), fmt.Sprintf("b%03d", i))
		j := e.job(model.JobCreate, fmt.Sprintf("b%03d", i))
		j.Time = j.Time.Add(time.Hour)
		js = append(js, j)
	}
	start := time.Now()
	e.run(js...)
	if el := time.Since(start); el > 2*settle {
		t.Errorf("%d jobs from the future took %v: each waited the settle", n, el)
	}
	for i := 0; i < n; i++ {
		if got := e.live(fmt.Sprintf("b%03d", i)).id; got != ids[i] {
			t.Errorf("b%03d is entry %d, want %d", i, got, ids[i])
		}
	}
}

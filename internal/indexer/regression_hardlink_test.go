package indexer

import (
	"fmt"
	"os"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/daropotter/index-watcher/internal/fsmeta"
	"github.com/daropotter/index-watcher/internal/model"
)

// Files with several hard links and missed moves (DESIGN §7.2 step 3,
// §7.5). Every path is its own entry. A name that vanished is continued at
// a new name of the same file only if no pending job reports what became
// of it, and it is the only such name (or the only one in the new name's
// directory). Jobs are pushed together after all filesystem changes, i.e.
// they are applied with a backlog, as in production under load. The
// sections below are numbered S1-S9; test/e2e/hardlink_test.go refers to
// them.

func (e *env) link(from, to string) {
	e.t.Helper()
	if err := os.Link(e.p(from), e.p(to)); err != nil {
		e.t.Fatal(err)
	}
}

// noBtime hides birth times (filesystems or kernels without statx btime);
// remap, if set, may change the stat result further.
func noBtime(f StatFunc, remap func(*model.FileMeta)) StatFunc {
	return func(p string) (*model.FileMeta, error) {
		m, err := f(p)
		if m != nil {
			m.BtimeNs = nil
			if remap != nil {
				remap(m)
			}
		}
		return m, err
	}
}

func noBtimeIndexer(e *env, remap func(*model.FileMeta)) *Indexer {
	return e.newIndexer(Options{
		Lstat: e.wrapStat(noBtime(func(p string) (*model.FileMeta, error) {
			return fsmeta.LstatAt(e.rootFor(p), p)
		}, remap)),
		LstatBasic: e.wrapStat(noBtime(func(p string) (*model.FileMeta, error) {
			return fsmeta.LstatBasicAt(e.rootFor(p), p)
		}, remap)),
	})
}

// withAndWithoutBtime runs f with real birth times and without them.
func withAndWithoutBtime(t *testing.T, f func(t *testing.T, e *env)) {
	t.Run("btime", func(t *testing.T) { f(t, newEnv(t)) })
	t.Run("nobtime", func(t *testing.T) {
		e := newEnv(t)
		e.ix = noBtimeIndexer(e, nil)
		f(t, e)
	})
}

// withLinks runs f for a file with one link (nlink1) and with an extra
// link "keep" (nlink2), with and without birth times; f calls keep(rel)
// right after creating the file.
func withLinks(t *testing.T, f func(t *testing.T, e *env, keep func(rel string))) {
	for _, extra := range []bool{false, true} {
		name := "nlink1"
		if extra {
			name = "nlink2"
		}
		t.Run(name, func(t *testing.T) {
			withAndWithoutBtime(t, func(t *testing.T, e *env) {
				f(t, e, func(rel string) {
					if extra {
						e.link(rel, "keep")
					}
				})
			})
		})
	}
}

func (e *env) countEvents(typ string) int {
	e.t.Helper()
	return e.count(`SELECT COUNT(*) FROM events WHERE type = ?`, typ)
}

// noCreateDeleteAfter fails if events after the first n create or delete
// anything (phantom events of a move that was applied in two steps).
func (e *env) noCreateDeleteAfter(n int) {
	e.t.Helper()
	for _, ev := range e.events()[n:] {
		if ev.typ == model.EventCreate || ev.typ == model.EventDelete {
			e.t.Fatalf("create/delete events: %v", e.eventsOf())
		}
	}
}

// ---- S1, S5: a rename of one link whose event was missed ----

func TestHardLinkMissedMove(t *testing.T) {
	withAndWithoutBtime(t, func(t *testing.T, e *env) {
		e.write("a", "data")
		e.link("a", "b")
		e.link("a", "c")
		e.rescan("")
		a, b, c := e.live("a").id, e.live("b").id, e.live("c").id
		e.rename("a", "d")
		e.run(e.job(model.JobCreate, "d"))
		e.gone("a")
		if e.live("d").id != a || e.live("b").id != b || e.live("c").id != c {
			t.Fatalf("live %q; events %v", e.livePaths(), e.eventsOf())
		}
		if ev := lastEventOf(e); ev.typ != "move" || ev.path != "d" || ev.oldPath != "a" || ev.detail != "missed move" {
			t.Fatalf("event %+v", ev)
		}
		if n := e.countEvents(model.EventDelete); n != 0 {
			t.Fatalf("events %v", e.eventsOf())
		}
	})
}

func lastEventOf(e *env) eventRow {
	evs := e.events()
	return evs[len(evs)-1]
}

// FAN_RENAME whose old directory was removed before the event was read:
// a move-in job, then the removal of the old directory.
func TestHardLinkMovedInFromRemovedDir(t *testing.T) {
	withAndWithoutBtime(t, func(t *testing.T, e *env) {
		e.write("d/x", "data")
		e.link("d/x", "keep")
		e.rescan("")
		x := e.live("d/x").id
		e.mkdir("e")
		e.rename("d/x", "e/x")
		e.remove("d")
		dd := e.job(model.JobDelete, "d")
		dd.Source = "fanotify" // only fanotify directory deletes count (§7.2 step 3)
		e.run(e.move("", e.p("e/x")), e.job(model.JobCreate, "e"), dd)
		if e.live("e/x").id != x {
			t.Fatalf("e/x is not d/x; events %v", e.eventsOf())
		}
		e.live("keep")
		if got := e.eventsOf(model.EventDelete); !slices.Equal(got, []string{"delete d"}) {
			t.Fatalf("delete events %q", got)
		}
	})
}

// The old name is created again after the missed move; its create job is
// still pending and says nothing about where the old file went.
func TestHardLinkMissedMoveOldNameRecreated(t *testing.T) {
	withLinks(t, func(t *testing.T, e *env, keep func(string)) {
		e.write("h1", "x")
		keep("h1")
		e.rescan("")
		h1 := e.live("h1").id
		e.rename("h1", "h3")
		e.write("h1", "a new file")
		e.run(e.job(model.JobCreate, "h3"), e.job(model.JobCreate, "h1"))
		if e.live("h3").id != h1 {
			t.Fatalf("move lost; events %v", e.eventsOf())
		}
		if e.live("h1").id == h1 {
			t.Fatal("h1 is still the old entry")
		}
	})
}

// With a delete of the old name pending, the disk and the jobs are those
// of "ln h1 h3; rm h1": recorded as a creation and a deletion.
func TestHardLinkMissedMoveWithPendingDelete(t *testing.T) {
	e := newEnv(t)
	e.write("h1", "data")
	e.link("h1", "h2")
	e.rescan("")
	e.rename("h1", "h3")
	e.run(e.job(model.JobCreate, "h3"), e.job(model.JobDelete, "h1"))
	if tail := e.eventsOf(); !slices.Equal(tail[len(tail)-2:], []string{"create h3", "delete h1"}) {
		t.Fatalf("events %q", tail)
	}
	e.live("h2")
}

// ---- S2: a new link of a file whose names all remain ----

func TestNewHardLinkIsNotAMove(t *testing.T) {
	withAndWithoutBtime(t, func(t *testing.T, e *env) {
		e.write("a", "data")
		e.rescan("")
		a := e.live("a").id
		e.link("a", "b")
		e.link("a", "c")
		appendTo(t, e, "a", "x")
		e.run(e.job(model.JobCreate, "b"), e.job(model.JobCreate, "c"), e.job(model.JobModify, "a"))
		ids := []int64{e.live("a").id, e.live("b").id, e.live("c").id}
		if ids[0] != a || ids[1] == a || ids[2] == a || ids[1] == ids[2] {
			t.Fatalf("ids %v (a was %d); events %v", ids, a, e.eventsOf())
		}
		if e.countEvents(model.EventMove)+e.countEvents(model.EventDelete) != 0 {
			t.Fatalf("events %v", e.eventsOf())
		}
	})
}

// The other links answer lstat with the same file: no directory listing
// is read for them (only a case-only respelling needs one).
func TestNewHardLinkListsNoDirectory(t *testing.T) {
	e := newEnv(t)
	e.write("l0", "x")
	for i := 1; i < 20; i++ {
		e.link("l0", fmt.Sprintf("l%d", i))
	}
	e.rescan("")
	n := 0
	e.ix.readDir = func(name string) ([]os.DirEntry, error) { n++; return os.ReadDir(name) }
	e.link("l0", "new")
	e.run(e.job(model.JobCreate, "new"))
	if n != 0 {
		t.Fatalf("%d directory listings for one new link", n)
	}
	if got := len(e.livePaths()); got != 22 {
		t.Fatalf("%d live entries, want 22", got)
	}
}

// ---- S3: "ln a b; rm a" is a link and an unlink ----

func TestLinkThenUnlinkIsNotAMove(t *testing.T) {
	withLinks(t, func(t *testing.T, e *env, keep func(string)) {
		e.write("a", "data")
		keep("a")
		e.rescan("")
		a := e.live("a").id
		e.link("a", "b")
		e.remove("a")
		e.run(e.job(model.JobCreate, "b"), e.job(model.JobDelete, "a"))
		e.gone("a")
		if e.live("b").id == a {
			t.Fatalf("b took a's history; events %v", e.eventsOf())
		}
		if tail := e.eventsOf(); !slices.Equal(tail[len(tail)-2:], []string{"create b", "delete a"}) {
			t.Fatalf("events %q", tail)
		}
	})
}

// "ln a b; rm a; touch a" by one process: fanotify merges the deletion
// and the creation of a into one event, which the watcher emits as create
// a, delete a. The pending delete still reports the unlink of the old a.
func TestLinkUnlinkRecreateMergedEvent(t *testing.T) {
	withLinks(t, func(t *testing.T, e *env, keep func(string)) {
		e.write("a", "old")
		keep("a")
		e.rescan("")
		a := e.live("a").id
		e.link("a", "b")
		e.remove("a")
		e.write("a", "new file")
		e.run(e.job(model.JobCreate, "b"), e.job(model.JobCreate, "a"), e.job(model.JobDelete, "a"))
		if e.live("b").id == a || e.live("a").id == a {
			t.Fatalf("events %v", e.eventsOf())
		}
		if n := e.countEvents(model.EventMove); n != 0 {
			t.Fatalf("events %v", e.eventsOf())
		}
	})
}

// The events were lost (overflow): the disk is that of "mv a b".
func TestLinkThenUnlinkByRescan(t *testing.T) {
	e := newEnv(t)
	e.write("a", "x")
	e.rescan("")
	a := e.live("a").id
	e.link("a", "b")
	e.remove("a")
	e.rescan("")
	if e.live("b").id != a {
		t.Fatalf("events %v", e.eventsOf())
	}
	if ev := lastEventOf(e); ev.typ != "move" || ev.detail != "rescan" {
		t.Fatalf("event %+v", ev)
	}
}

// A rescan applied after "ln a b; rm a", whose jobs are queued behind it,
// records what those jobs report.
func TestRescanConsultsJobsQueuedAfterIt(t *testing.T) {
	withAndWithoutBtime(t, func(t *testing.T, e *env) {
		e.write("a", "x")
		e.rescan("")
		a := e.live("a").id
		e.link("a", "b")
		e.remove("a")
		e.run(e.job(model.JobRescan, ""), e.job(model.JobCreate, "b"), e.job(model.JobDelete, "a"))
		e.gone("a")
		if e.live("b").id == a || e.countEvents(model.EventMove) != 0 {
			t.Fatalf("events %v", e.eventsOf())
		}
	})
}

// ---- reported renames, overwrites and deletions of the old name ----

func TestLinkThenRenameOfOldName(t *testing.T) {
	withAndWithoutBtime(t, func(t *testing.T, e *env) {
		e.write("a", "x")
		e.rescan("")
		a := e.live("a").id
		e.link("a", "b")
		e.rename("a", "c")
		e.run(e.job(model.JobCreate, "b"), e.move(e.p("a"), e.p("c")))
		e.gone("a")
		if e.live("c").id != a || e.live("b").id == a {
			t.Fatalf("events %v", e.eventsOf())
		}
		if got := e.eventsOf(model.EventMove); !slices.Equal(got, []string{"move c <- a"}) {
			t.Fatalf("moves %q", got)
		}
	})
}

// "ln d/a b; mv d e" (and a second rename "mv e f"): the directory moves
// carry d/a; b is a new link.
func TestLinkThenRenameOfParent(t *testing.T) {
	for _, twice := range []bool{false, true} {
		t.Run(fmt.Sprintf("twice=%v", twice), func(t *testing.T) {
			withAndWithoutBtime(t, func(t *testing.T, e *env) {
				e.write("d/a", "x")
				e.rescan("")
				a := e.live("d/a").id
				e.link("d/a", "b")
				e.rename("d", "e")
				js := []*model.Job{e.job(model.JobCreate, "b"), dirMove(e, "d", "e")}
				final := "e/a"
				if twice {
					e.rename("e", "f")
					js = append(js, dirMove(e, "e", "f"))
					final = "f/a"
				}
				e.run(js...)
				if e.live(final).id != a || e.live("b").id == a {
					t.Fatalf("events %v", e.eventsOf())
				}
				if n := e.countEvents(model.EventDelete); n != 0 {
					t.Fatalf("events %v", e.eventsOf())
				}
			})
		})
	}
}

// "ln a b; mv x a": a's name was overwritten by a rename.
func TestLinkThenOverwriteOfOldName(t *testing.T) {
	withAndWithoutBtime(t, func(t *testing.T, e *env) {
		e.write("a", "x")
		e.write("x", "other")
		e.rescan("")
		a, x := e.live("a").id, e.live("x").id
		e.link("a", "b")
		e.rename("x", "a")
		e.run(e.job(model.JobCreate, "b"), e.move(e.p("x"), e.p("a")))
		if e.live("b").id == a || e.live("a").id != x {
			t.Fatalf("events %v", e.eventsOf())
		}
		if n := e.count(`SELECT COUNT(*) FROM entries WHERE id = ? AND deleted_ns IS NOT NULL`, a); n != 1 {
			t.Fatalf("a's old entry not deleted; events %v", e.eventsOf())
		}
	})
}

// The old name is renamed and then removed: "ln a b; mv a c; rm c" and
// "ln d/a b; mv d e; rm e/a".
func TestLinkThenRenameThenDelete(t *testing.T) {
	t.Run("file", func(t *testing.T) {
		withAndWithoutBtime(t, func(t *testing.T, e *env) {
			e.write("a", "x")
			e.rescan("")
			a := e.live("a").id
			e.link("a", "b")
			e.rename("a", "c")
			e.remove("c")
			e.run(e.job(model.JobCreate, "b"), e.move(e.p("a"), e.p("c")), e.job(model.JobDelete, "c"))
			if e.live("b").id == a {
				t.Fatalf("b took a's history; events %v", e.eventsOf())
			}
			if n := e.count(`SELECT COUNT(*) FROM events WHERE type = 'delete' AND path = ?`, e.p("c")); n != 1 {
				t.Fatalf("events %v", e.eventsOf())
			}
		})
	})
	t.Run("dir", func(t *testing.T) {
		withAndWithoutBtime(t, func(t *testing.T, e *env) {
			e.write("d/a", "x")
			e.rescan("")
			a := e.live("d/a").id
			e.link("d/a", "b")
			e.rename("d", "e")
			e.remove("e/a")
			e.run(e.job(model.JobCreate, "b"), dirMove(e, "d", "e"), e.job(model.JobDelete, "e/a"))
			if e.live("b").id == a {
				t.Fatalf("b took d/a's history; events %v", e.eventsOf())
			}
			if n := e.count(`SELECT COUNT(*) FROM events WHERE type = 'delete' AND path = ?`, e.p("e/a")); n != 1 {
				t.Fatalf("events %v", e.eventsOf())
			}
		})
	})
}

// "ln a c; exchange a b" (renameat2 RENAME_EXCHANGE, reported as a->b and
// b->a): following the reported renames of a leads back to a, which now
// holds b's file. c is a new link.
func TestLinkThenExchange(t *testing.T) {
	withAndWithoutBtime(t, func(t *testing.T, e *env) {
		e.write("a", "A")
		e.write("b", "BB")
		e.rescan("")
		a, b := e.live("a").id, e.live("b").id
		e.link("a", "c")
		e.rename("a", "tmp") // the exchange, in three steps
		e.rename("b", "a")
		e.rename("tmp", "b")
		e.run(e.job(model.JobCreate, "c"), e.move(e.p("a"), e.p("b")), e.move(e.p("b"), e.p("a")))
		if id := e.live("c").id; id == a || id == b {
			t.Fatalf("c took a history; events %v", e.eventsOf())
		}
		if e.live("b").id != a || e.live("a").id != b {
			t.Fatalf("exchange; events %v", e.eventsOf())
		}
	})
}

// ---- S4: unlink of one link, then a new link ----

func TestUnlinkThenNewLink(t *testing.T) {
	for _, order := range []string{"inorder", "reordered", "recreated"} {
		t.Run(order, func(t *testing.T) {
			withAndWithoutBtime(t, func(t *testing.T, e *env) {
				e.write("h1", "x")
				e.link("h1", "h2")
				e.rescan("")
				h1, h2 := e.live("h1").id, e.live("h2").id
				var js []*model.Job
				if order == "inorder" {
					e.remove("h1")
					e.link("h2", "h4")
					js = []*model.Job{e.job(model.JobDelete, "h1"), e.job(model.JobCreate, "h4")}
				} else {
					e.link("h2", "h4")
					e.remove("h1")
					js = []*model.Job{e.job(model.JobCreate, "h4"), e.job(model.JobDelete, "h1")}
					if order == "recreated" {
						e.write("h1", "another file")
						js = append(js, e.job(model.JobCreate, "h1"))
					}
				}
				e.run(js...)
				if id := e.live("h4").id; id == h1 || id == h2 {
					t.Fatalf("h4 is entry %d; events %v", id, e.eventsOf())
				}
				if e.live("h2").id != h2 || e.countEvents(model.EventMove) != 0 {
					t.Fatalf("events %v", e.eventsOf())
				}
				if n := e.count(`SELECT COUNT(*) FROM events WHERE type = 'delete' AND path = ?`, e.p("h1")); n != 1 {
					t.Fatalf("events %v", e.eventsOf())
				}
			})
		})
	}
}

// ---- S5: several links renamed ----

func TestTwoLinksRenamedInTheirDirectories(t *testing.T) {
	withAndWithoutBtime(t, func(t *testing.T, e *env) {
		e.write("p/f", "x")
		e.mkdir("q")
		e.link("p/f", "q/f")
		e.rescan("")
		p, q := e.live("p/f").id, e.live("q/f").id
		e.rename("p/f", "p/g")
		e.rename("q/f", "q/h")
		e.run(e.job(model.JobCreate, "q/h"), e.job(model.JobCreate, "p/g"))
		if e.live("p/g").id != p || e.live("q/h").id != q {
			t.Fatalf("histories swapped or lost: %v", e.eventsOf())
		}
	})
}

// ---- S6: case-insensitive filesystems with hard links (casefold) ----

func TestHardLinkCaseOnlyRename(t *testing.T) {
	for _, live := range []bool{true, false} {
		t.Run(fmt.Sprintf("live=%v", live), func(t *testing.T) {
			e := newEnv(t)
			e.ix = caseInsensitiveIndexer(e)
			e.write("Photo.JPG", "img")
			e.link("Photo.JPG", "other")
			e.rescan("")
			id, other := e.live("Photo.JPG").id, e.live("other").id
			e.rename("Photo.JPG", "photo.jpg")
			if live {
				e.run(e.job(model.JobCreate, "photo.jpg"))
			} else {
				e.rescan("")
			}
			e.gone("Photo.JPG")
			if e.live("photo.jpg").id != id || e.live("other").id != other {
				t.Fatalf("live %q; events %v", e.livePaths(), e.eventsOf())
			}
			if n := e.countEvents(model.EventDelete); n != 0 {
				t.Fatalf("events %v", e.eventsOf())
			}
		})
	}
}

// z/A is renamed to z/a and linked as y/x; y is walked first. z/A answers
// lookups as an alias of z/a, not of y/x.
func TestCaseAliasNotClaimedByLinkElsewhere(t *testing.T) {
	e := newEnv(t)
	e.ix = caseInsensitiveIndexer(e)
	e.write("z/A", "img")
	e.link("z/A", "B")
	e.mkdir("y")
	e.rescan("")
	idA, idB := e.live("z/A").id, e.live("B").id
	e.rename("z/A", "z/a")
	e.link("z/a", "y/x")
	e.rescan("")
	if id := e.live("y/x").id; id == idA || id == idB {
		t.Fatalf("y/x took a history; events %v", e.eventsOf())
	}
	if e.live("z/a").id != idA || e.live("B").id != idB {
		t.Fatalf("events %v", e.eventsOf())
	}
}

// ---- S7: inode reuse without birth times ----

// p/a and q/b (links) are removed without their events reaching the
// indexer; an unrelated file p/z, linked as q/w, gets the freed inode.
func TestInodeReuseWithoutBtimeIsNotAMove(t *testing.T) {
	e := newEnv(t)
	var fakeFrom, fakeTo uint64
	e.ix = noBtimeIndexer(e, func(m *model.FileMeta) {
		if fakeFrom != 0 && m.Inode == fakeFrom {
			m.Inode = fakeTo
		}
	})
	e.write("p/a", "old content")
	e.mkdir("q")
	e.link("p/a", "q/b")
	e.rescan("")
	a, b := e.live("p/a").id, e.live("q/b").id
	var st syscall.Stat_t
	if err := syscall.Lstat(e.p("p/a"), &st); err != nil {
		t.Fatal(err)
	}
	fakeTo = uint64(st.Ino)
	e.remove("p/a")
	e.remove("q/b")
	e.write("p/z", "new")
	e.link("p/z", "q/w")
	if err := syscall.Lstat(e.p("p/z"), &st); err != nil {
		t.Fatal(err)
	}
	fakeFrom = uint64(st.Ino)
	e.run(e.job(model.JobCreate, "p/z"), e.job(model.JobCreate, "q/w"))
	for _, rel := range []string{"p/z", "q/w"} {
		if id := e.live(rel).id; id == a || id == b {
			t.Fatalf("%s took a history; events %v", rel, e.eventsOf())
		}
	}
}

// ---- S8: directory renames ----

// fanotify resolved the child's job after the rename of its directory:
// it names the new path and precedes the move (§6.1).
func TestHardLinkChildEventBeforeDirMove(t *testing.T) {
	withAndWithoutBtime(t, func(t *testing.T, e *env) {
		e.write("d/x", "old\n")
		e.link("d/x", "elsewhere")
		e.rescan("")
		x := e.live("d/x").id
		n := len(e.events())
		appendTo(t, e, "d/x", "more\n")
		e.rename("d", "e")
		e.run(e.job(model.JobModify, "e/x"), dirMove(e, "d", "e"))
		if e.live("e/x").id != x {
			t.Fatalf("e/x is not d/x; events %v", e.eventsOf())
		}
		e.noCreateDeleteAfter(n)
		e.live("elsewhere")
	})
}

// The directory's own move was missed too: the child's job, then the
// directory's.
func TestHardLinkInMissedDirMove(t *testing.T) {
	withAndWithoutBtime(t, func(t *testing.T, e *env) {
		e.write("d/h", "x")
		e.link("d/h", "other")
		e.rescan("")
		h, d := e.live("d/h").id, e.live("d").id
		e.rename("d", "e")
		e.run(e.job(model.JobAttrib, "e/h"), e.job(model.JobCreate, "e"))
		if e.live("e/h").id != h || e.live("e").id != d {
			t.Fatalf("events %v", e.eventsOf())
		}
		if n := e.countEvents(model.EventDelete); n != 0 {
			t.Fatalf("events %v", e.eventsOf())
		}
		e.gone("d/h")
	})
}

// Links in two directories, both renamed, child jobs first. The link
// whose directory move comes first has the higher entry id.
func TestLinksInTwoMovedDirs(t *testing.T) {
	withAndWithoutBtime(t, func(t *testing.T, e *env) {
		e.write("a/f", "x")
		e.mkdir("m")
		e.link("a/f", "m/f")
		e.rescan("")
		af, mf := e.live("a/f").id, e.live("m/f").id
		n := len(e.events())
		e.rename("m", "n")
		e.rename("a", "b")
		e.run(e.job(model.JobModify, "n/f"), dirMove(e, "m", "n"), e.job(model.JobModify, "b/f"), dirMove(e, "a", "b"))
		if e.live("n/f").id != mf || e.live("b/f").id != af {
			t.Fatalf("events %v", e.eventsOf())
		}
		e.noCreateDeleteAfter(n)
	})
}

// The child's job was resolved after two renames of its directory.
func TestChildEventBeforeTwoDirRenames(t *testing.T) {
	withLinks(t, func(t *testing.T, e *env, keep func(string)) {
		e.write("d/f", "old\n")
		keep("d/f")
		e.rescan("")
		f := e.live("d/f").id
		n := len(e.events())
		appendTo(t, e, "d/f", "more\n")
		e.rename("d", "e")
		e.rename("e", "g")
		e.run(e.job(model.JobModify, "g/f"), dirMove(e, "d", "e"), dirMove(e, "e", "g"))
		if e.live("g/f").id != f {
			t.Fatalf("g/f is not d/f; events %v", e.eventsOf())
		}
		e.noCreateDeleteAfter(n)
	})
}

// "mv d/a d/b" resolved after the next "mv d e": move e/a -> e/b, then the
// directory move.
func TestInnerRenameResolvedAfterDirRename(t *testing.T) {
	withLinks(t, func(t *testing.T, e *env, keep func(string)) {
		e.write("d/a", "data")
		keep("d/a")
		e.rescan("")
		a := e.live("d/a").id
		e.rename("d/a", "d/b")
		e.rename("d", "e")
		e.run(e.move(e.p("e/a"), e.p("e/b")), dirMove(e, "d", "e"))
		if e.live("e/b").id != a || e.countEvents(model.EventDelete) != 0 {
			t.Fatalf("events %v", e.eventsOf())
		}
		e.gone("e/a")
		e.gone("d/a")
	})
}

// An editor's save by rename inside a directory renamed right after,
// resolved after the directory rename.
func TestSaveByRenameResolvedAfterDirRename(t *testing.T) {
	e := newEnv(t)
	e.write("d/x", "old")
	e.rescan("")
	e.write("d/x.tmp", "new")
	e.run(e.job(model.JobCreate, "d/x.tmp"))
	tmp := e.live("d/x.tmp").id
	e.rename("d/x.tmp", "d/x")
	e.rename("d", "e")
	e.run(e.move(e.p("e/x.tmp"), e.p("e/x")), dirMove(e, "d", "e"))
	if r := e.live("e/x"); r.id != tmp || r.hash != sha("new") {
		t.Fatalf("e/x %+v, want x.tmp's entry %d; events %v", r, tmp, e.eventsOf())
	}
	if got := e.livePaths(); !slices.Equal(got, []string{"", "e", "e/x"}) {
		t.Fatalf("live %q", got)
	}
}

// ---- S9: rescans (after an overflow) ----

// A renamed link continues its history, a new link is a new entry,
// link + unlink is a move (the events are lost), other links stay.
func TestRescanHardLinks(t *testing.T) {
	withAndWithoutBtime(t, func(t *testing.T, e *env) {
		e.write("p/a", "A")
		e.mkdir("q")
		e.link("p/a", "q/b")
		e.write("p/c", "C")
		e.link("p/c", "q/d")
		e.rescan("")
		a, b, c, d := e.live("p/a").id, e.live("q/b").id, e.live("p/c").id, e.live("q/d").id
		e.rename("p/a", "q/a2")
		e.link("q/d", "p/c2")
		e.remove("p/c")
		e.link("q/b", "r")
		e.rescan("")
		if got := e.livePaths(); !slices.Equal(got, []string{"", "p", "p/c2", "q", "q/a2", "q/b", "q/d", "r"}) {
			t.Fatalf("live %q", got)
		}
		if e.live("q/b").id != b || e.live("q/d").id != d || e.live("p/c2").id != c {
			t.Fatalf("events %v", e.eventsOf())
		}
		// q/a2 (renamed) and r (new link) cannot be told apart without
		// events: one continues p/a (r: the root is walked first).
		a2, r := e.live("q/a2").id, e.live("r").id
		if (a2 == a) == (r == a) || a2 == b || r == b {
			t.Fatalf("q/a2 %d, r %d, p/a was %d; events %v", a2, r, a, e.eventsOf())
		}
		if n := e.countEvents(model.EventDelete); n != 0 {
			t.Fatalf("events %v", e.eventsOf())
		}
	})
}

// Two names of one file vanished and two new ones appeared in other
// directories: only the rename within a directory is paired.
func TestRescanAmbiguousLinksNotPaired(t *testing.T) {
	withAndWithoutBtime(t, func(t *testing.T, e *env) {
		e.write("p/f", "x")
		e.mkdir("q")
		e.mkdir("a")
		e.link("p/f", "q/f")
		e.rescan("")
		p, q := e.live("p/f").id, e.live("q/f").id
		e.rename("q/f", "a/h") // a/ is walked before p/
		e.rename("p/f", "p/g")
		e.rescan("")
		if e.live("p/g").id != p {
			t.Fatalf("p/g; events %v", e.eventsOf())
		}
		if id := e.live("a/h").id; id == p || id == q {
			t.Fatalf("a/h took a history; events %v", e.eventsOf())
		}
		e.gone("p/f")
		e.gone("q/f")
	})
}

// inotify: "mkdir n; mv a n/b" before the watch of the new directory n was
// added: IN_CREATE n, then IN_MOVED_FROM a without IN_MOVED_TO. create n and
// the "new directory" rescan of n go out at once; the moved-from expires
// and is written as a move with an empty new path and an unknown
// destination. With a backlog the rescan runs while it is pending: the file
// never left the tree, so n/b continues a (also with one link).
func TestUnpairedMovedFromIntoNewDir(t *testing.T) {
	withLinks(t, func(t *testing.T, e *env, keep func(string)) {
		e.write("a", "data")
		keep("a")
		e.rescan("")
		a := e.live("a").id
		e.mkdir("n")
		e.rename("a", "n/b")
		out := e.move(e.p("a"), "")
		out.Reason = model.ReasonDestinationUnknown
		e.run(e.job(model.JobCreate, "n"), e.job(model.JobRescan, "n"), out)
		e.gone("a")
		if got := e.live("n/b").id; got != a {
			t.Fatalf("n/b is entry %d, want a's %d; events %v", got, a, e.eventsOf())
		}
	})
}

// A move out of the trees (the watcher saw the destination outside) still
// rules the old name out: "ln a b; mv a /outside" is a link and a departure.
func TestLinkThenMoveOutOfTrees(t *testing.T) {
	withLinks(t, func(t *testing.T, e *env, keep func(string)) {
		e.write("a", "data")
		keep("a")
		e.rescan("")
		a := e.live("a").id
		e.link("a", "b")
		e.remove("a")
		e.run(e.job(model.JobCreate, "b"), e.move(e.p("a"), ""))
		if got := e.live("b"); got == nil || got.id == a {
			t.Fatalf("b continues a after a moved out of the trees; events %v", e.eventsOf())
		}
		e.gone("a")
	})
}

// fanotify: "mv d/a d/b" resolved after "mv d e" (move e/a -> e/b); between
// the read of that batch and the dir rename the old name was created and
// removed (next batch, unapplied to d/a): create d/a, delete d/a, move d ->
// e. The delete concerns the later file at d/a: e/b continues d/a.
func TestLateInnerRenameThenOldNameTempFile(t *testing.T) {
	withLinks(t, func(t *testing.T, e *env, keep func(string)) {
		e.write("d/a", "data")
		keep("d/a")
		e.rescan("")
		a := e.live("d/a").id
		e.rename("d/a", "d/b")
		e.write("d/a", "tmp")
		e.remove("d/a")
		e.rename("d", "e")
		e.run(e.move(e.p("e/a"), e.p("e/b")), e.job(model.JobCreate, "d/a"), e.job(model.JobDelete, "d/a"), dirMove(e, "d", "e"))
		if got := e.live("e/b").id; got != a {
			t.Fatalf("e/b is entry %d, want d/a's %d; events %v", got, a, e.eventsOf())
		}
	})
}

// fanotify: "ln d/f out/n; rm -rf d". The deletes of d's children cannot be
// resolved once d is gone, so only "delete d" is reported. out/n is a new
// link, not d/f moved: it must not take over d/f's history (with or without
// another link of the file left).
func TestLinkOutThenRemoveDir(t *testing.T) {
	withLinks(t, func(t *testing.T, e *env, keep func(string)) {
		e.write("d/f", "data")
		e.write("d/other", "o")
		e.mkdir("out")
		keep("d/f")
		e.rescan("")
		f := e.live("d/f").id
		e.link("d/f", "out/n")
		if err := os.RemoveAll(e.p("d")); err != nil {
			t.Fatal(err)
		}
		del := e.job(model.JobDelete, "d")
		del.Source = "fanotify"
		e.run(e.job(model.JobCreate, "out/n"), del)
		if got := e.live("out/n"); got == nil || got.id == f {
			t.Fatalf("out/n continues d/f; events %v", e.eventsOf())
		}
		e.gone("d/f")
	})
}

// "ln a b; rm a" with the indexer applying "create b" after the unlink but
// before the watcher wrote "delete a" (it holds later jobs for its
// rename-pairing window). The missed move is accepted only once the job is
// MissedMoveSettle old, and the delete written meanwhile rules it out.
func TestMissedMoveWaitsForLateJobs(t *testing.T) {
	for _, settle := range []bool{true, false} {
		t.Run(fmt.Sprintf("settle=%v", settle), func(t *testing.T) {
			withLinks(t, func(t *testing.T, e *env, keep func(string)) {
				if settle {
					e.ix.opt.MissedMoveSettle = 300 * time.Millisecond // keeps the btime variant's stat functions
				}
				e.write("a", "data")
				keep("a")
				e.rescan("")
				a := e.live("a").id
				e.link("a", "b")
				e.remove("a")
				del := e.job(model.JobDelete, "a")
				go func() {
					time.Sleep(50 * time.Millisecond)
					e.q.push(del)
				}()
				e.run(e.job(model.JobCreate, "b"))
				time.Sleep(100 * time.Millisecond) // the delete is queued by now
				e.drain()
				moved := e.live("b").id == a
				if settle && moved {
					t.Fatalf("b continues a although a was unlinked; events %v", e.eventsOf())
				}
				if !settle && !moved {
					// Without the wait this is the documented race: the
					// unlink is not known yet, and a link and an unlink
					// look like a rename.
					t.Fatalf("expected the race to give a move without settling; events %v", e.eventsOf())
				}
				e.gone("a")
			})
		})
	}
}

package indexer

import (
	"os"
	"slices"
	"testing"

	"github.com/daropotter/index-watcher/internal/model"
)

// Regression tests for directory moves applied after the filesystem moved
// on (DESIGN §7.4): jobs are applied against the filesystem as it is when
// the indexer gets to them, and fanotify resolves the paths of child events
// when it reads them, which may be after a rename of their directory.

// liveSize returns the size recorded for the live entry at rel.
func liveSize(t *testing.T, e *env, rel string) int64 {
	t.Helper()
	var n int64
	if err := e.st.DB.QueryRow(`SELECT size FROM current WHERE path = ? AND deleted_ns IS NULL`, e.p(rel)).Scan(&n); err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	return n
}

func appendTo(t *testing.T, e *env, rel, data string) {
	t.Helper()
	f, err := os.OpenFile(e.p(rel), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(data); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func dirMove(e *env, from, to string) *model.Job {
	j := e.move(e.p(from), e.p(to))
	isDir := true
	j.IsDir = &isDir
	return j
}

// Children created or modified just before their directory is renamed:
// their jobs name the old path (inotify, or fanotify reading before the
// rename) and find nothing there. The move rescans the destination.
func TestMoveIndexesChildrenChangedBeforeRename(t *testing.T) {
	e := newEnv(t)
	e.write("d/old.txt", "old\n")
	e.rescan("")

	e.write("d/new.txt", "brand new\n")
	appendTo(t, e, "d/old.txt", "appended\n")
	e.rename("d", "e")
	e.run(
		e.job(model.JobCreate, "d/new.txt"),
		e.job(model.JobModify, "d/new.txt"),
		e.job(model.JobCloseWrite, "d/new.txt"),
		e.job(model.JobModify, "d/old.txt"),
		e.job(model.JobCloseWrite, "d/old.txt"),
		dirMove(e, "d", "e"),
	)
	e.live("e")
	if r := e.live("e/new.txt"); r.hash != sha("brand new\n") {
		t.Errorf("e/new.txt hash %q", r.hash)
	}
	if got, want := liveSize(t, e, "e/old.txt"), int64(len("old\nappended\n")); got != want {
		t.Errorf("e/old.txt size %d, want %d (stale)", got, want)
	}
	if n := e.count(`SELECT COUNT(*) FROM events WHERE type = ?`, model.EventDelete); n != 0 {
		t.Errorf("%d delete events: %v", n, e.eventsOf())
	}
}

// fanotify resolved the child events after the rename: they name the new
// path and come before the move. The entries recorded there are real files
// and must survive the move (they used to be deleted silently).
func TestMoveKeepsChildrenRecordedAtNewPath(t *testing.T) {
	e := newEnv(t)
	e.write("d/old.txt", "old\n")
	e.rescan("")
	oldID := e.live("d/old.txt").id

	e.write("d/new.txt", "brand new\n")
	appendTo(t, e, "d/old.txt", "more\n")
	e.rename("d", "e")
	e.run(
		e.job(model.JobCreate, "e/new.txt"),
		e.job(model.JobCloseWrite, "e/new.txt"),
		e.job(model.JobModify, "e/old.txt"), // a missed move of d/old.txt for the indexer
		dirMove(e, "d", "e"),
	)
	for _, rel := range []string{"e", "e/new.txt", "e/old.txt"} {
		e.live(rel)
	}
	if r := e.live("e/old.txt"); r.id != oldID {
		t.Errorf("e/old.txt is entry %d, want the original %d", r.id, oldID)
	}
	if got, want := liveSize(t, e, "e/old.txt"), int64(len("old\nmore\n")); got != want {
		t.Errorf("e/old.txt size %d, want %d", got, want)
	}
	if n := e.count(`SELECT COUNT(*) FROM events WHERE type = ?`, model.EventDelete); n != 0 {
		t.Errorf("%d delete events: %v", n, e.eventsOf())
	}
	if got := e.livePaths(); !slices.Equal(got, []string{"", "e", "e/new.txt", "e/old.txt"}) {
		t.Errorf("live %q", got)
	}
}

// Same for a directory found by a missed move (create job for the
// directory, its own move event lost): the entries already recorded below
// the destination stay.
func TestMissedMoveKeepsChildrenRecordedAtNewPath(t *testing.T) {
	e := newEnv(t)
	e.mkdir("d")
	e.rescan("")
	e.rename("d", "e")
	e.write("e/x", "data")
	e.run(e.job(model.JobCreate, "e/x"), e.job(model.JobCreate, "e"))
	e.live("e")
	e.live("e/x")
	if n := e.count(`SELECT COUNT(*) FROM events WHERE type = ?`, model.EventDelete); n != 0 {
		t.Errorf("%d delete events: %v", n, e.eventsOf())
	}
}

// rm d/old.txt; mv d e, with the delete resolved after the rename (it names
// e/old.txt, where nothing is recorded yet): the move must not leave a live
// entry for the deleted file.
func TestMoveDropsChildDeletedBeforeRename(t *testing.T) {
	e := newEnv(t)
	e.write("d/old.txt", "old\n")
	e.rescan("")
	e.remove("d/old.txt")
	e.rename("d", "e")
	e.run(e.job(model.JobDelete, "e/old.txt"), dirMove(e, "d", "e"))
	e.live("e")
	e.gone("e/old.txt")
	if n := e.count(`SELECT COUNT(*) FROM events WHERE type = ? AND path = ?`, model.EventDelete, e.p("e/old.txt")); n != 1 {
		t.Errorf("%d delete events for e/old.txt: %v", n, e.eventsOf())
	}
}

// A moved child and an entry recorded at its destination describe
// different files: the one on disk stays, the other is deleted with an
// event (here d/x was replaced by another file just before the rename).
func TestMoveCollisionKeepsTheFileOnDisk(t *testing.T) {
	e := newEnv(t)
	e.write("d/x", "first")
	e.rescan("")
	oldX := e.live("d/x").id

	e.write("d/y", "second")
	e.rename("d/y", "d/x") // a distinct inode (no inode reuse)
	e.rename("d", "e")
	e.run(e.job(model.JobCreate, "e/x"), dirMove(e, "d", "e"))
	r := e.live("e/x")
	if r.id == oldX || r.hash != sha("second") {
		t.Fatalf("e/x is %+v, want the new file", r)
	}
	if n := e.count(`SELECT COUNT(*) FROM entries WHERE id = ? AND deleted_ns IS NOT NULL`, oldX); n != 1 {
		t.Errorf("the replaced file's entry is not deleted: %v", e.eventsOf())
	}
}

// Log rotation processed with lag: "append a; mv a b; create a". The
// modify job of a already sees the new a; the move must still carry the
// original entry (with its history) to b, and the new a is a new entry.
func TestLogRotationKeepsHistory(t *testing.T) {
	e := newEnv(t)
	e.write("a.log", "line1\n")
	e.rescan("")
	orig := e.live("a.log").id

	appendTo(t, e, "a.log", "line2\n")
	e.rename("a.log", "b.log")
	e.write("a.log", "new\n")
	e.run(
		e.job(model.JobModify, "a.log"),
		e.job(model.JobCloseWrite, "a.log"),
		e.move(e.p("a.log"), e.p("b.log")),
		e.job(model.JobCreate, "a.log"),
		e.job(model.JobModify, "a.log"),
		e.job(model.JobCloseWrite, "a.log"),
	)
	b := e.live("b.log")
	if b.id != orig {
		t.Errorf("b.log is entry %d, want the rotated file's entry %d; events %v", b.id, orig, e.eventsOf())
	}
	if got, want := liveSize(t, e, "b.log"), int64(len("line1\nline2\n")); got != want || b.hash != sha("line1\nline2\n") {
		t.Errorf("b.log size %d hash %q, want %d bytes", got, b.hash, want)
	}
	a := e.live("a.log")
	if a.id == orig || a.hash != sha("new\n") {
		t.Errorf("a.log is %+v, want a new entry for the new file", a)
	}
	if n := e.count(`SELECT COUNT(*) FROM events WHERE type = ?`, model.EventDelete); n != 0 {
		t.Errorf("%d delete events: %v", n, e.eventsOf())
	}
}

// The same when the jobs arrive one by one (no look-ahead possible): the
// modify job replaces the entry at a.log, and the move must not carry the
// new file's entry to b.log. Both files end up indexed.
func TestLogRotationWithoutLookahead(t *testing.T) {
	e := newEnv(t)
	e.write("a.log", "line1\n")
	e.rescan("")

	appendTo(t, e, "a.log", "line2\n")
	e.rename("a.log", "b.log")
	e.write("a.log", "new\n")
	for _, j := range []*model.Job{
		e.job(model.JobCloseWrite, "a.log"),
		e.move(e.p("a.log"), e.p("b.log")),
		e.job(model.JobCreate, "a.log"),
		e.job(model.JobCloseWrite, "a.log"),
	} {
		e.run(j)
	}
	if b := e.live("b.log"); b.hash != sha("line1\nline2\n") {
		t.Errorf("b.log %+v", b)
	}
	if a := e.live("a.log"); a.hash != sha("new\n") {
		t.Errorf("a.log %+v", a)
	}
	if got := e.livePaths(); !slices.Equal(got, []string{"", "a.log", "b.log"}) {
		t.Errorf("live %q", got)
	}
}

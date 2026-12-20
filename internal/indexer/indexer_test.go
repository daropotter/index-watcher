package indexer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/fsmeta"
	"github.com/daropotter/index-watcher/internal/model"
)

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestCreateModifyAttrib(t *testing.T) {
	e := newEnv(t)
	e.write("f.txt", "one")
	e.run(e.job(model.JobCreate, "f.txt"))
	r := e.live("f.txt")
	if r.versions != 1 || r.hash != sha("one") || r.mask != int64(model.ChangeCreated) || r.kind != model.KindFile {
		t.Fatalf("after create: %+v", r)
	}

	time.Sleep(10 * time.Millisecond)
	e.write("f.txt", "two!")
	e.run(e.job(model.JobModify, "f.txt"), e.job(model.JobCloseWrite, "f.txt"))
	r2 := e.live("f.txt")
	if r2.id != r.id || r2.versions != 2 || r2.hash != sha("two!") || r2.mask&int64(model.ChangeContent) == 0 {
		t.Fatalf("after modify: %+v", r2)
	}

	if err := os.Chmod(e.p("f.txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.run(e.job(model.JobAttrib, "f.txt"))
	r3 := e.live("f.txt")
	if r3.versions != 3 || r3.mask&int64(model.ChangeMode) == 0 || r3.mask&int64(model.ChangeContent) != 0 || r3.hash != sha("two!") {
		t.Fatalf("after chmod: %+v", r3)
	}

	// Nothing changed: an event without a version.
	e.run(e.job(model.JobAttrib, "f.txt"))
	if r4 := e.live("f.txt"); r4.versions != 3 {
		t.Fatalf("version without change: %+v", r4)
	}
	evs := e.events()
	want := []string{"create", "modify", "modify", "attrib", "attrib"}
	var got []string
	for _, ev := range evs {
		got = append(got, ev.typ)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("events %v want %v", got, want)
	}
	// The modify job (close_write pending) produced the version without a
	// hash; close_write filled the hash in place (no new version).
	if !evs[1].hasVersion || evs[2].hasVersion || evs[2].detail != "close_write" || evs[4].hasVersion {
		t.Fatalf("event details %+v", evs)
	}
}

func TestDiffMask(t *testing.T) {
	base := model.FileMeta{Path: "/t/f", Name: "f", ParentPath: "/t", Kind: model.KindFile, Size: 3, Mode: 0o100644,
		UID: 1, GID: 1, Nlink: 1, Dev: 1, Inode: 2, MtimeNs: 10, CtimeNs: 10, AtimeNs: 10, HashAlgo: "sha256", Hash: "aa"}
	mod := func(f func(m *model.FileMeta)) *model.FileMeta { m := base; f(&m); return &m }
	cases := []struct {
		name string
		cur  *model.FileMeta
		want uint32
	}{
		{"same", mod(func(m *model.FileMeta) {}), 0},
		{"atime only", mod(func(m *model.FileMeta) { m.AtimeNs = 99 }), 0},
		{"ctime only (e.g. atime set)", mod(func(m *model.FileMeta) { m.CtimeNs = 11 }), 0},
		{"touch (same hash)", mod(func(m *model.FileMeta) { m.MtimeNs = 11; m.CtimeNs = 11 }), model.ChangeTimes},
		{"mtime, hash unknown", mod(func(m *model.FileMeta) { m.MtimeNs = 11; m.Hash = "" }), model.ChangeContent},
		{"new hash", mod(func(m *model.FileMeta) { m.Hash = "bb" }), model.ChangeContent},
		{"other algo", mod(func(m *model.FileMeta) { m.HashAlgo = "blake3"; m.Hash = "bb" }), 0},
		{"size", mod(func(m *model.FileMeta) { m.Size = 4 }), model.ChangeContent},
		{"chmod", mod(func(m *model.FileMeta) { m.Mode = 0o100600; m.CtimeNs = 11 }), model.ChangeMode},
		{"chown", mod(func(m *model.FileMeta) { m.GID = 2 }), model.ChangeOwner},
		{"nlink", mod(func(m *model.FileMeta) { m.Nlink = 2 }), model.ChangeNlink},
		{"flags", mod(func(m *model.FileMeta) { m.Flags = 0x10 }), model.ChangeFlags},
		{"xattr", mod(func(m *model.FileMeta) { m.Xattrs = map[string][]byte{"user.a": {1}} }), model.ChangeXattr},
		{"acl", mod(func(m *model.FileMeta) { m.ACL = &model.ACL{} }), model.ChangeXattr},
		{"btime", mod(func(m *model.FileMeta) { b := int64(5); m.BtimeNs = &b }), model.ChangeTimes},
		{"link", mod(func(m *model.FileMeta) { m.SymlinkTarget = "x" }), model.ChangeLink},
		{"rename", mod(func(m *model.FileMeta) { m.Name = "g"; m.ParentPath = "/u" }), model.ChangeName | model.ChangePath},
		{"kind", mod(func(m *model.FileMeta) { m.Kind = model.KindDir; m.Mode = 0o040644 }), model.ChangeKind},
	}
	for _, c := range cases {
		if got := diffMask(&base, c.cur); got != c.want {
			t.Errorf("%s: mask %b want %b", c.name, got, c.want)
		}
	}
	dir := base
	dir.Kind, dir.Mode, dir.Hash, dir.HashAlgo = model.KindDir, 0o040755, "", ""
	dir2 := dir
	dir2.MtimeNs = 20
	if got := diffMask(&dir, &dir2); got != model.ChangeTimes {
		t.Errorf("dir mtime: %b", got)
	}
}

func TestRenameFile(t *testing.T) {
	e := newEnv(t)
	e.write("a", "x")
	e.run(e.job(model.JobCreate, "a"))
	before := e.live("a")
	e.rename("a", "b")
	e.run(e.move(e.p("a"), e.p("b")))
	e.gone("a")
	after := e.live("b")
	if after.id != before.id || after.versions != 2 || after.mask&int64(model.ChangeName) == 0 || after.hash != sha("x") {
		t.Fatalf("after rename %+v (before %+v)", after, before)
	}
	if got := e.eventsOf("move"); !reflect.DeepEqual(got, []string{"move b <- a"}) {
		t.Fatalf("events %q", got)
	}
}

func TestDirRenameWithDescendants(t *testing.T) {
	e := newEnv(t)
	e.write("d/sub/f1", "1")
	e.write("d/f2", "2")
	e.write("dx/keep", "k") // sibling with a common prefix
	e.rescan("")
	ids := map[string]int64{}
	for _, p := range []string{"d", "d/sub", "d/sub/f1", "d/f2"} {
		ids[p] = e.live(p).id
	}
	e.rename("d", "e")
	e.run(e.move(e.p("d"), e.p("e")))
	if got, want := e.livePaths(), []string{"", "dx", "dx/keep", "e", "e/f2", "e/sub", "e/sub/f1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("live %q want %q", got, want)
	}
	for old, id := range ids {
		np := "e" + strings.TrimPrefix(old, "d")
		r := e.live(np)
		if r.id != id {
			t.Errorf("%s: entry %d want %d", np, r.id, id)
		}
		wantMask := int64(model.ChangePath)
		if old == "d" {
			wantMask = int64(model.ChangeName | model.ChangePath)
		}
		if r.mask&wantMask != wantMask {
			t.Errorf("%s: mask %b", np, r.mask)
		}
	}
	if r := e.live("dx/keep"); r.versions != 1 {
		t.Fatalf("sibling touched: %+v", r)
	}
}

func TestDeleteAndRecursiveDelete(t *testing.T) {
	e := newEnv(t)
	e.write("f", "1")
	e.write("dir/a/b", "2")
	e.write("dir/c", "3")
	e.write("dirx/d", "4")
	e.rescan("")

	e.remove("f")
	e.run(e.job(model.JobDelete, "f"))
	e.gone("f")

	e.remove("dir")
	e.run(e.job(model.JobDelete, "dir"))
	for _, p := range []string{"dir", "dir/a", "dir/a/b", "dir/c"} {
		e.gone(p)
	}
	if got, want := e.livePaths(), []string{"", "dirx", "dirx/d"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("live %q want %q", got, want)
	}
	if got := e.eventsOf("delete"); !reflect.DeepEqual(got, []string{"delete f", "delete dir"}) {
		t.Fatalf("delete events %q", got)
	}
	// A delete job for a path that exists again is a creation.
	e.write("f", "again")
	e.run(e.job(model.JobDelete, "f"))
	if r := e.live("f"); r.hash != sha("again") {
		t.Fatalf("recreated %+v", r)
	}
}

func TestReplaceWithNewInode(t *testing.T) {
	e := newEnv(t)
	e.write("a", "old")
	e.run(e.job(model.JobCreate, "a"))
	old := e.live("a")
	// Editors replace files by renaming a temporary file over them.
	e.write("a.tmp", "new")
	e.rename("a.tmp", "a")
	e.run(e.job(model.JobCloseWrite, "a"))
	cur := e.live("a")
	if cur.id == old.id || cur.versions != 1 || cur.hash != sha("new") {
		t.Fatalf("replacement %+v (old %+v)", cur, old)
	}
	if n := e.count(`SELECT COUNT(*) FROM entries WHERE id = ? AND deleted_ns IS NOT NULL`, old.id); n != 1 {
		t.Fatal("old entry not deleted")
	}
	if got := e.eventsOf("create", "delete"); !reflect.DeepEqual(got, []string{"create a", "delete a", "create a"}) {
		t.Fatalf("events %q", got)
	}
	// A file replaced by a directory.
	e.remove("a")
	e.mkdir("a")
	e.run(e.job(model.JobCreate, "a"))
	if r := e.live("a"); r.kind != model.KindDir || r.id == cur.id {
		t.Fatalf("dir replacement %+v", r)
	}
}

func TestMissedMoveByInode(t *testing.T) {
	e := newEnv(t)
	e.write("a", "content")
	e.run(e.job(model.JobCreate, "a"))
	before := e.live("a")
	e.rename("a", "b")
	e.run(e.job(model.JobCreate, "b")) // the move event was lost
	e.gone("a")
	after := e.live("b")
	if after.id != before.id {
		t.Fatalf("not matched as a move: %+v vs %+v", after, before)
	}
	evs := e.events()
	last := evs[len(evs)-1]
	if last.typ != "move" || last.path != "b" || last.oldPath != "a" || last.detail != "missed move" {
		t.Fatalf("event %+v", last)
	}
	// A new link of a file that is still at its path is not a move.
	e.write("h1", "h")
	e.run(e.job(model.JobCreate, "h1"))
	if err := os.Link(e.p("h1"), e.p("h2")); err != nil {
		t.Fatal(err)
	}
	e.run(e.job(model.JobCreate, "h2"))
	if e.live("h1").id == e.live("h2").id {
		t.Fatal("hard link treated as one entry")
	}
}

func TestRescanCreateModifyDeleteMove(t *testing.T) {
	e := newEnv(t)
	e.write("keep", "k")
	e.write("mod", "m1")
	e.write("del", "d")
	e.write("mv/inner", "i")
	e.write("file-mv", "f")
	e.write("deldir/x/y", "y")
	e.rescan("")
	if got, want := e.livePaths(), []string{"", "del", "deldir", "deldir/x", "deldir/x/y", "file-mv", "keep", "mod", "mv", "mv/inner"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("initial live %q", got)
	}
	if e.tree().LastScanNs == 0 {
		t.Fatal("last_scan_ns not set")
	}
	mvID, innerID, fileID := e.live("mv").id, e.live("mv/inner").id, e.live("file-mv").id
	nEvents := len(e.events())

	// Unchanged rescan records nothing.
	e.rescan("")
	if n := len(e.events()); n != nEvents {
		t.Fatalf("idle rescan added %d events", n-nEvents)
	}

	time.Sleep(10 * time.Millisecond)
	e.write("mod", "m2-longer")
	e.write("new/n", "n")
	e.remove("del")
	e.remove("deldir")
	e.rename("mv", "moved")
	e.rename("file-mv", "moved/file")
	e.rescan("")

	if got, want := e.livePaths(), []string{"", "keep", "mod", "moved", "moved/file", "moved/inner", "new", "new/n"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("live %q want %q", got, want)
	}
	if e.live("moved").id != mvID || e.live("moved/inner").id != innerID || e.live("moved/file").id != fileID {
		t.Fatal("moves not matched by inode")
	}
	if r := e.live("mod"); r.hash != sha("m2-longer") || r.versions != 2 {
		t.Fatalf("mod %+v", r)
	}
	evs := e.eventsOf("create", "modify", "delete", "move")
	tail := sorted(evs[len(evs)-7:])
	want := sorted([]string{"modify mod", "create new", "create new/n", "delete del", "delete deldir",
		"move moved <- mv", "move moved/file <- file-mv"})
	if !reflect.DeepEqual(tail, want) {
		t.Fatalf("events %q\nwant %q\nall %q", tail, want, evs)
	}
	for _, ev := range e.events()[nEvents:] {
		if !strings.HasPrefix(ev.detail, "rescan") {
			t.Fatalf("rescan event detail %+v", ev)
		}
	}
}

func TestRescanSubtreeAndMetadataChange(t *testing.T) {
	e := newEnv(t)
	e.write("a/f", "1")
	e.write("b/g", "2")
	e.rescan("")
	if err := os.Chmod(e.p("a/f"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.remove("b/g")
	e.rescan("a") // only a is examined
	e.live("b/g")
	if r := e.live("a/f"); r.mask&int64(model.ChangeMode) == 0 {
		t.Fatalf("chmod not found: %+v", r)
	}
	if got := e.eventsOf("attrib"); !reflect.DeepEqual(got, []string{"attrib a/f"}) {
		t.Fatalf("events %q", got)
	}
	e.rescan("b")
	e.gone("b/g")
	e.live("b")
}

func TestOfflineGuardDeleteJob(t *testing.T) {
	e := newEnv(t)
	e.write("f", "1")
	e.write("d/x", "2")
	e.rescan("")

	e.mounts.set(func(f *fakeMounts) {
		f.identity = model.MountIdentity{MountPoint: "/", FSType: "ext4", Source: "/dev/other"}
	})
	e.remove("f")
	e.remove("d")
	e.run(e.job(model.JobDelete, "f"), e.job(model.JobDelete, "d"))
	e.live("f")
	e.live("d/x")
	if ts := e.tree(); ts.State != model.TreeOffline || !strings.HasPrefix(ts.StateReason, indexerReason) {
		t.Fatalf("tree state %+v", ts)
	}
	if got := e.eventsOf("tree_offline"); len(got) != 1 {
		t.Fatalf("offline events %q", got)
	}
	// Rescan while the mount is wrong: skipped, nothing deleted.
	e.rescan("")
	e.live("f")
	e.live("d/x")
}

func TestOfflineGuardUnmountedTreeLooksEmpty(t *testing.T) {
	e := newEnv(t)
	e.write("a/b/c", "1")
	e.write("top", "2")
	e.rescan("")
	// Simulate an unmount: the tree root becomes an empty directory of the
	// parent filesystem, and the mount found for it changes.
	e.remove("a")
	e.remove("top")
	e.mounts.set(func(f *fakeMounts) {
		f.identity = model.MountIdentity{MountPoint: "/", FSType: "xfs", Source: "/dev/root"}
	})
	e.rescan("")
	e.run(e.job(model.JobDelete, "top"), e.job(model.JobDelete, "a"))
	for _, p := range []string{"a", "a/b", "a/b/c", "top"} {
		e.live(p)
	}
	if n := e.count(`SELECT COUNT(*) FROM events WHERE type = 'delete'`); n != 0 {
		t.Fatalf("%d delete events", n)
	}
}

func TestOfflineGuardTreeGoesOfflineDuringRescan(t *testing.T) {
	e := newEnv(t)
	e.write("a", "1")
	e.write("b", "2")
	e.rescan("")
	e.remove("a")
	// Online at the start of the scan, offline at the end.
	start := e.mounts.numCalls()
	e.mounts.set(func(f *fakeMounts) {
		f.script = func(call int) bool { return call <= start+1 }
	})
	e.rescan("")
	e.live("a")
	e.mounts.set(func(f *fakeMounts) { f.script = nil })
	e.run(e.job(model.JobTreeOnline, ""))
	e.rescan("")
	e.gone("a")
}

func TestUnavailableMarksOfflineAndSelfHeals(t *testing.T) {
	e := newEnv(t)
	e.write("f", "1")
	e.write("g", "2")
	e.rescan("")
	e.breakPath(e.root)
	e.write("f", "changed")
	e.run(e.job(model.JobCloseWrite, "f"))
	ts := e.tree()
	if ts.State != model.TreeOffline || !strings.Contains(ts.StateReason, "not connected") {
		t.Fatalf("tree %+v", ts)
	}
	// A rescan during the outage deletes nothing.
	e.rescan("")
	e.live("f")
	e.live("g")
	// Recovery: the next job succeeds, the tree goes back online and a
	// rescan of the whole tree is requested.
	e.breakPath("")
	e.run(e.job(model.JobCloseWrite, "f"))
	if ts := e.tree(); ts.State != model.TreeOnline {
		t.Fatalf("tree not back online: %+v", ts)
	}
	if r := e.live("f"); r.hash != sha("changed") {
		t.Fatalf("f %+v", r)
	}
	w := e.w.written()
	if len(w) != 1 || w[0].Type != model.JobRescan || w[0].Path != e.root {
		t.Fatalf("emitted %+v", w)
	}
	if got := e.eventsOf("tree_offline", "tree_online"); !slices.Contains(got, "tree_online "+e.root) {
		t.Fatalf("tree events %q", got)
	}
}

func TestWatcherOfflineIsNotOverriddenAndGuardsDeletions(t *testing.T) {
	e := newEnv(t)
	e.write("f", "1")
	e.rescan("")
	off := e.job(model.JobTreeOffline, "")
	off.Reason = "mount changed: share unmounted"
	e.run(off)
	if ts := e.tree(); ts.State != model.TreeOffline || ts.StateReason != off.Reason {
		t.Fatalf("tree %+v", ts)
	}
	// Creations are still true observations and get recorded, but the tree
	// stays offline until the watcher says otherwise.
	e.write("new", "n")
	e.run(e.job(model.JobCreate, "new"))
	e.live("new")
	if ts := e.tree(); ts.State != model.TreeOffline {
		t.Fatalf("watcher's offline overridden: %+v", ts)
	}
	if len(e.w.written()) != 0 {
		t.Fatal("rescan emitted for a watcher-offline tree")
	}
	on := e.job(model.JobTreeOnline, "")
	id := model.MountIdentity{MountPoint: "/", FSType: "ext4", Source: "/dev/test"}
	on.Identity = &id
	e.run(on)
	ts := e.tree()
	if ts.State != model.TreeOnline || ts.Identity == nil || *ts.Identity != id {
		t.Fatalf("tree after online %+v", ts)
	}
}

func TestTreeIdentityRecordedAndChecked(t *testing.T) {
	e := newEnv(t)
	e.write("f", "1")
	e.rescan("")
	ts := e.tree()
	if ts.Identity == nil || *ts.Identity != testIdentity || ts.State != model.TreeOnline {
		t.Fatalf("identity not recorded on first contact: %+v", ts)
	}
	// tree_online with a new identity (reset-mount) replaces it.
	newID := model.MountIdentity{MountPoint: "/mnt", FSType: "nfs4", Source: "srv:/x"}
	on := e.job(model.JobTreeOnline, "")
	on.Identity = &newID
	e.run(on)
	if ts := e.tree(); *ts.Identity != newID {
		t.Fatalf("identity %+v", ts.Identity)
	}
	// Now the real mount (testIdentity) does not match: no deletions.
	e.remove("f")
	e.run(e.job(model.JobDelete, "f"))
	e.live("f")
}

func TestTreeRootDeleted(t *testing.T) {
	e := newEnv(t)
	e.write("d/f", "1")
	e.rescan("")
	if err := os.RemoveAll(e.root); err != nil {
		t.Fatal(err)
	}
	e.run(e.job(model.JobDelete, ""))
	if got := e.livePaths(); len(got) != 0 {
		t.Fatalf("live after root deletion %q", got)
	}
}

func TestIdempotentReplay(t *testing.T) {
	e := newEnv(t)
	e.write("f", "1")
	j := e.job(model.JobCreate, "f")
	e.run(j)
	n := len(e.events())
	// The same job again (crash after commit, before the file was removed).
	e.run(j)
	if len(e.events()) != n {
		t.Fatal("replayed job applied twice")
	}
	if done := e.q.doneIDs(); len(done) != 2 || done[0] != j.ID || done[1] != j.ID {
		t.Fatalf("done %v", done)
	}
	if c := e.count(`SELECT COUNT(*) FROM jobs_done WHERE job_id = ?`, j.ID); c != 1 {
		t.Fatalf("jobs_done %d", c)
	}
	// Replaying a move after it was applied changes nothing either.
	e.rename("f", "g")
	mv := e.move(e.p("f"), e.p("g"))
	e.run(mv)
	n = len(e.events())
	e.run(mv)
	if len(e.events()) != n {
		t.Fatal("move replayed")
	}
}

func TestHashCoalescingLookAhead(t *testing.T) {
	e := newEnv(t)
	e.write("big", "data")
	// Both jobs are queued: the first must not hash (a later job follows).
	e.q.push(e.job(model.JobCreate, "big"), e.job(model.JobModify, "big"))
	j, _ := e.q.TryNext()
	if _, _, err := e.ix.runBatch(context.Background(), j, nil); err != nil {
		t.Fatal(err)
	}
	evs := e.events()
	if len(evs) != 2 {
		t.Fatalf("events %+v", evs)
	}
	r := e.live("big")
	if r.hash != sha("data") || r.versions != 1 {
		t.Fatalf("hash after coalescing: %+v", r)
	}
	// The first job produced the version without a hash; the second filled
	// it in place.
	if n := e.count(`SELECT COUNT(*) FROM versions v JOIN entries en ON en.id = v.entry_id WHERE en.path = ?`, e.p("big")); n != 1 {
		t.Fatalf("versions %d", n)
	}
}

func TestHashSkippedWhenFileChangesWhileHashing(t *testing.T) {
	e := newEnv(t)
	e.write("f", "aaaa")
	calls := 0
	e.ix = e.newIndexer(Options{Fstat: func(f *os.File) (*model.FileMeta, error) {
		m, err := fsmeta.Fstat(f)
		if err == nil && f.Name() == e.p("f") {
			calls++
			if calls == 2 {
				m.MtimeNs++ // pretend it was written while it was read
			}
		}
		return m, err
	}})
	e.run(e.job(model.JobCloseWrite, "f"))
	if r := e.live("f"); r.hash != "" {
		t.Fatalf("hash kept although the file changed: %+v", r)
	}
	if calls != 2 {
		t.Fatalf("%d fstat calls, want 2 (verification before and after reading)", calls)
	}
}

func TestEventFilterDeleteDisabled(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Events = []string{"create", "modify", "attrib", "move"} })
	e.write("f", "1")
	e.write("g", "2")
	e.write("h", "3")
	e.rescan("")
	e.remove("f")
	e.run(e.job(model.JobDelete, "f"))
	e.live("f")
	e.remove("g")
	e.rescan("")
	e.live("g")
	// A replacement becomes a new version of the existing entry.
	old := e.live("h")
	e.remove("h")
	e.write("h", "replaced")
	e.run(e.job(model.JobCreate, "h"))
	r := e.live("h")
	if r.id != old.id || r.versions != 2 || r.hash != sha("replaced") {
		t.Fatalf("replacement %+v", r)
	}
	if n := e.count(`SELECT COUNT(*) FROM entries WHERE deleted_ns IS NOT NULL`); n != 0 {
		t.Fatalf("%d entries deleted with delete disabled", n)
	}
	if n := e.count(`SELECT COUNT(*) FROM events WHERE type = 'delete'`); n != 0 {
		t.Fatalf("%d delete events", n)
	}
}

func TestEventFilterMoveDisabled(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Events = []string{"create", "modify", "attrib", "delete"} })
	e.write("a", "1")
	e.rescan("")
	old := e.live("a")
	e.rename("a", "b")
	e.run(e.move(e.p("a"), e.p("b")))
	e.gone("a")
	if r := e.live("b"); r.id == old.id {
		t.Fatal("move recorded although disabled")
	}
	if n := e.count(`SELECT COUNT(*) FROM events WHERE type = 'move'`); n != 0 {
		t.Fatalf("%d move events", n)
	}
}

func TestIgnorePatterns(t *testing.T) {
	e := newEnv(t, func(c *config.Config) {
		c.Ignore = []string{"*.tmp"}
		c.Trees[0].Ignore = []string{"build/"}
	})
	e.write("x.tmp", "t")
	e.write("keep.txt", "k")
	e.write("build/out.o", "o")
	e.write("sub/build/deep", "d")
	e.run(e.job(model.JobCreate, "x.tmp"), e.job(model.JobCreate, "build/out.o"))
	if got := e.livePaths(); len(got) != 0 {
		t.Fatalf("ignored paths indexed: %q", got)
	}
	e.rescan("")
	if got, want := e.livePaths(), []string{"", "keep.txt", "sub"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("live %q want %q", got, want)
	}
	// A rename into an ignored name is a move out of the observed area.
	e.rename("keep.txt", "keep.tmp")
	e.run(e.move(e.p("keep.txt"), e.p("keep.tmp")))
	e.gone("keep.txt")
	if got := e.eventsOf("move"); !reflect.DeepEqual(got, []string{"move keep.tmp <- keep.txt"}) {
		t.Fatalf("events %q", got)
	}
}

func TestPathsOutsideTreesAndDataDirDropped(t *testing.T) {
	e := newEnv(t)
	// A tree that contains the data dir.
	e.cfg.DataDir = e.p(".iw-data")
	if err := e.ix.Reload(e.cfg); err != nil {
		t.Fatal(err)
	}
	e.write(".iw-data/index.tmp", "x")
	e.write("f", "1")
	outside := t.TempDir() + "/o"
	os.WriteFile(outside, []byte("o"), 0o644)
	e.run(e.job(model.JobCreate, ".iw-data/index.tmp"), e.jobAbs(model.JobCreate, outside),
		e.jobAbs(model.JobCreate, e.root+"/../tree/f")) // not clean
	if got := e.livePaths(); len(got) != 0 {
		t.Fatalf("indexed %q", got)
	}
	e.rescan("")
	if got, want := e.livePaths(), []string{"", "f"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("live %q want %q", got, want)
	}
}

func TestMoveOutAndMoveIn(t *testing.T) {
	e := newEnv(t)
	outside := t.TempDir()
	e.write("out", "o")
	e.rescan("")
	if err := os.Rename(e.p("out"), outside+"/out"); err != nil {
		t.Fatal(err)
	}
	e.run(e.move(e.p("out"), outside+"/out"))
	e.gone("out")
	evs := e.events()
	last := evs[len(evs)-1]
	if last.typ != "move" || last.path != outside+"/out" || last.oldPath != "out" {
		t.Fatalf("move-out event %+v", last)
	}
	// Moved out with an unknown destination (unpaired inotify event).
	e.write("out2", "o")
	e.run(e.job(model.JobCreate, "out2"))
	os.Remove(e.p("out2"))
	j := e.job(model.JobMove, "-")
	j.OldPath = e.p("out2")
	e.run(j)
	e.gone("out2")

	// A directory moved in gets a subtree scan.
	if err := os.MkdirAll(outside+"/in/sub", 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(outside+"/in/sub/f", []byte("f"), 0o644)
	if err := os.Rename(outside+"/in", e.p("in")); err != nil {
		t.Fatal(err)
	}
	e.run(e.move(outside+"/in", e.p("in")))
	for _, p := range []string{"in", "in/sub", "in/sub/f"} {
		e.live(p)
	}
	if r := e.live("in/sub/f"); r.hash != sha("f") {
		t.Fatalf("moved-in file %+v", r)
	}
}

func TestMoveOverExistingDestination(t *testing.T) {
	e := newEnv(t)
	e.write("a", "A")
	e.write("b", "B")
	e.rescan("")
	a, b := e.live("a"), e.live("b")
	e.rename("a", "b")
	e.run(e.move(e.p("a"), e.p("b")))
	e.gone("a")
	r := e.live("b")
	if r.id != a.id || r.hash != sha("A") {
		t.Fatalf("b %+v", r)
	}
	if n := e.count(`SELECT COUNT(*) FROM entries WHERE id = ? AND deleted_ns IS NOT NULL`, b.id); n != 1 {
		t.Fatal("overwritten entry not deleted")
	}
}

func TestThumbnails(t *testing.T) {
	e := newEnv(t, func(c *config.Config) {
		c.Thumbnails.Enabled = true
		c.Thumbnails.Size = 16
		c.Thumbnails.Format = "png"
	})
	img := image.NewNRGBA(image.Rect(0, 0, 64, 32))
	for y := 0; y < 32; y++ {
		for x := 0; x < 64; x++ {
			img.Set(x, y, color.NRGBA{R: uint8(x * 4), G: uint8(y * 8), B: 100, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	e.write("pic.PNG", buf.String())
	e.write("notes.txt", "no thumbnail")
	e.run(e.job(model.JobCloseWrite, "pic.PNG"), e.job(model.JobCloseWrite, "notes.txt"))
	r := e.live("pic.PNG")
	if !r.thumb {
		t.Fatalf("no thumbnail: %+v", r)
	}
	if e.live("notes.txt").thumb {
		t.Fatal("thumbnail for a text file")
	}
	var w, h int
	var mime string
	if err := e.st.DB.QueryRow(`SELECT t.width, t.height, t.mime FROM thumbnails t JOIN versions v ON v.thumb_id = t.id WHERE v.id = ?`,
		r.versionID).Scan(&w, &h, &mime); err != nil {
		t.Fatal(err)
	}
	if w != 16 || h != 8 || mime != "image/png" {
		t.Fatalf("thumbnail %dx%d %s", w, h, mime)
	}
	// Unchanged content keeps the thumbnail; a chmod carries it over.
	if err := os.Chmod(e.p("pic.PNG"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.run(e.job(model.JobAttrib, "pic.PNG"))
	if r2 := e.live("pic.PNG"); !r2.thumb || r2.versions != 2 {
		t.Fatalf("after chmod %+v", r2)
	}
	if n := e.count(`SELECT COUNT(*) FROM thumbnails`); n != 1 {
		t.Fatalf("%d thumbnails", n)
	}
}

func TestRescanNeverDeletesChildrenOfUnreadableDirs(t *testing.T) {
	e := newEnv(t)
	e.write("locked/a", "1")
	e.write("locked/sub/b", "2")
	e.write("open/c", "3")
	e.rescan("")
	e.ix.readDir = func(name string) ([]os.DirEntry, error) {
		if name == e.p("locked") {
			return nil, &os.PathError{Op: "open", Path: name, Err: os.ErrPermission}
		}
		return os.ReadDir(name)
	}
	e.remove("open/c")
	e.rescan("")
	for _, p := range []string{"locked", "locked/a", "locked/sub", "locked/sub/b"} {
		e.live(p)
	}
	e.gone("open/c")
}

func TestRescanAbortsDeletionsOnUnavailableErrors(t *testing.T) {
	e := newEnv(t)
	e.write("ok/a", "1")
	e.write("flaky/b", "2")
	e.rescan("")
	e.remove("ok/a")
	e.ix.readDir = func(name string) ([]os.DirEntry, error) {
		if name == e.p("flaky") {
			return nil, &os.PathError{Op: "open", Path: name, Err: syscallEIO}
		}
		return os.ReadDir(name)
	}
	e.rescan("")
	e.live("ok/a") // an unavailable error anywhere disables all deletions
	if e.tree().LastScanNs == 0 {
		t.Fatal("initial scan not recorded")
	}
}

func TestOrphansAreSwept(t *testing.T) {
	e := newEnv(t)
	e.write("d/sub/f", "1")
	e.rescan("")
	// Corrupt the history: the parent entry disappears from the database.
	tx, err := e.st.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	d, _ := tx.LiveEntryByPath(e.p("d"))
	if _, err := tx.MarkDeleted(d.EntryID, 1, nil, false); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	e.remove("d")
	e.rescan("")
	if got := e.livePaths(); !reflect.DeepEqual(got, []string{""}) {
		t.Fatalf("live %q", got)
	}
}

func TestRunProcessesAndStopsOnCancel(t *testing.T) {
	e := newEnv(t)
	e.write("f", "1")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.ix.Run(ctx) }()
	e.q.push(e.job(model.JobCreate, "f"), e.job(model.JobCreate, ""))
	deadline := time.Now().Add(10 * time.Second)
	for e.ix.Status().JobsProcessed < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("jobs not processed: %+v", e.ix.Status())
		}
		time.Sleep(5 * time.Millisecond)
	}
	st := e.ix.Status()
	if st.LastJobID == "" || st.LastJobAt == "" || st.QueueLen != 0 {
		t.Fatalf("status %+v", st)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop")
	}
	e.live("f")
	e.live("")
}

func TestPoisonJobIsSkipped(t *testing.T) {
	e := newEnv(t)
	e.write("f", "1")
	e.write("g", "2")
	boom := e.job(model.JobCreate, "f")
	e.ix = e.newIndexer(Options{Lstat: func(p string) (*model.FileMeta, error) {
		m, err := defaultFullForTest(p)
		if err == nil && p == e.p("f") {
			m.Kind = "" // the store refuses incomplete metadata
		}
		return m, err
	}})
	e.run(boom, e.job(model.JobCreate, "g"))
	e.live("g")
	if r := e.entry("f"); r != nil {
		t.Fatalf("poison job recorded %+v", r)
	}
	st := e.ix.Status()
	if st.JobsFailed != 1 || st.LastError == "" || st.JobsProcessed != 2 {
		t.Fatalf("status %+v", st)
	}
	if c := e.count(`SELECT COUNT(*) FROM jobs_done WHERE job_id = ?`, boom.ID); c != 1 {
		t.Fatal("poison job not marked done")
	}
}

func TestReloadSwapsConfiguration(t *testing.T) {
	e := newEnv(t)
	e.write("a.log", "1")
	cfg := *e.cfg
	cfg.Ignore = []string{"*.log"}
	if err := e.ix.Reload(&cfg); err != nil {
		t.Fatal(err)
	}
	e.run(e.job(model.JobCreate, "a.log"))
	if e.entry("a.log") != nil {
		t.Fatal("ignore pattern from reload not applied")
	}
	bad := cfg
	bad.Hash.Algorithm = "md5"
	if err := e.ix.Reload(&bad); err == nil {
		t.Fatal("invalid configuration accepted")
	}
	// Removing the tree drops its jobs.
	none := cfg
	none.Trees = nil
	if err := e.ix.Reload(&none); err != nil {
		t.Fatal(err)
	}
	e.write("b", "1")
	e.run(e.job(model.JobCreate, "b"))
	if e.entry("b") != nil {
		t.Fatal("job outside the configured trees applied")
	}
}

func TestSymlinksAndSpecialNames(t *testing.T) {
	e := newEnv(t)
	names := []string{"quote'\"", "per%cent_under", "new\nline", "ünïcödé", "sp ace"}
	for _, n := range names {
		e.write(n+"/f", n)
	}
	if err := os.Symlink("../escape", e.p("link")); err != nil {
		t.Fatal(err)
	}
	e.rescan("")
	for _, n := range names {
		if r := e.live(n + "/f"); r.hash != sha(n) {
			t.Fatalf("%q: %+v", n, r)
		}
	}
	if r := e.live("link"); r.kind != model.KindSymlink {
		t.Fatalf("link %+v", r)
	}
	var target string
	e.st.DB.QueryRow(`SELECT symlink_target FROM current WHERE path = ?`, e.p("link")).Scan(&target)
	if target != "../escape" {
		t.Fatalf("target %q", target)
	}
	// Rename a directory with an odd name; siblings stay.
	e.rename("per%cent_under", "moved")
	e.run(e.move(e.p("per%cent_under"), e.p("moved")))
	e.live("moved/f")
	e.gone("per%cent_under/f")
	e.live("sp ace/f")
}

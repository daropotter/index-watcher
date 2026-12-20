package store

import (
	"errors"
	"reflect"
	"testing"

	"github.com/daropotter/index-watcher/internal/model"
)

// Live entries below a move destination that no moved descendant would
// take are not a conflict: they are kept (events resolved after a rename
// put real files there before the move is applied).
func TestMovePathKeepsNonCollidingDescendants(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	tr, _ := tx.EnsureTree("/t")
	d := create(t, tx, tr.ID, "/t/d", model.KindDir, 1)
	create(t, tx, tr.ID, "/t/d/old", model.KindFile, 1)
	create(t, tx, tr.ID, "/t/e/new", model.KindFile, 1)

	if cs, err := tx.MoveCollisions("/t/d", "/t/e"); err != nil || len(cs) != 0 {
		t.Fatalf("collisions %v %v", cs, err)
	}
	if err := tx.MovePath(d.EntryID, "/t/e", 2, ev(model.EventMove, "/t/e", 2)); err != nil {
		t.Fatal(err)
	}
	if got := livePaths(t, tx, "/t"); !reflect.DeepEqual(got, []string{"/t/e", "/t/e/new", "/t/e/old"}) {
		t.Fatalf("live %q", got)
	}
}

func TestMoveCollisions(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	tr, _ := tx.EnsureTree("/t")
	d := create(t, tx, tr.ID, "/t/d", model.KindDir, 1)
	x := create(t, tx, tr.ID, "/t/d/x", model.KindFile, 1)
	create(t, tx, tr.ID, "/t/d/y", model.KindFile, 1)
	ex := create(t, tx, tr.ID, "/t/e/x", model.KindFile, 1)
	create(t, tx, tr.ID, "/t/e/z", model.KindFile, 1)

	cs, err := tx.MoveCollisions("/t/d", "/t/e")
	if err != nil || len(cs) != 1 || cs[0].Moving.EntryID != x.EntryID || cs[0].Occupant.EntryID != ex.EntryID {
		t.Fatalf("collisions %+v %v", cs, err)
	}
	if err := tx.MovePath(d.EntryID, "/t/e", 2, nil); !errors.Is(err, ErrPathConflict) {
		t.Fatalf("colliding descendant accepted: %v", err)
	}
	if _, err := tx.MarkDeleted(ex.EntryID, 2, ev(model.EventDelete, "/t/e/x", 2), false); err != nil {
		t.Fatal(err)
	}
	if err := tx.MovePath(d.EntryID, "/t/e", 2, nil); err != nil {
		t.Fatal(err)
	}
	if got := livePaths(t, tx, "/t"); !reflect.DeepEqual(got, []string{"/t/e", "/t/e/x", "/t/e/y", "/t/e/z"}) {
		t.Fatalf("live %q", got)
	}
}

func TestExchangePaths(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	tr, _ := tx.EnsureTree("/t")
	a := create(t, tx, tr.ID, "/t/a", model.KindDir, 1)
	ax := create(t, tx, tr.ID, "/t/a/x", model.KindFile, 1)
	b := create(t, tx, tr.ID, "/t/bb", model.KindDir, 1)
	by := create(t, tx, tr.ID, "/t/bb/sub/y", model.KindFile, 1)

	if err := tx.ExchangePaths(a.EntryID, b.EntryID, 5,
		ev(model.EventMove, "/t/bb", 5), ev(model.EventMove, "/t/a", 5)); err != nil {
		t.Fatal(err)
	}
	want := map[int64]string{a.EntryID: "/t/bb", ax.EntryID: "/t/bb/x", b.EntryID: "/t/a", by.EntryID: "/t/a/sub/y"}
	for id, p := range want {
		e, err := tx.LiveEntryByID(id)
		if err != nil || e == nil {
			t.Fatalf("entry %d: %v %v", id, e, err)
		}
		if e.Meta.Path != p {
			t.Errorf("entry %d at %q, want %q", id, e.Meta.Path, p)
		}
		parent, name := SplitPath(p)
		if e.Meta.ParentPath != parent || e.Meta.Name != name {
			t.Errorf("entry %d: parent %q name %q", id, e.Meta.ParentPath, e.Meta.Name)
		}
		if e.VersionSeq != 2 {
			t.Errorf("entry %d: version %d, want 2", id, e.VersionSeq)
		}
	}
	var bad int
	if err := tx.queryRow(`SELECT COUNT(*) FROM entries e JOIN versions v ON v.id = e.current_version_id
		WHERE e.path <> v.path OR e.parent_path <> v.parent_path OR e.name <> v.name`).Scan(&bad); err != nil || bad != 0 {
		t.Fatalf("%d entries disagree with their current version (%v)", bad, err)
	}
	if err := tx.ExchangePaths(a.EntryID, ax.EntryID, 6, nil, nil); err == nil {
		t.Fatal("exchange with a descendant accepted")
	}
}

func TestRemapDev(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	t1, _ := tx.EnsureTree("/t")
	t2, _ := tx.EnsureTree("/u")
	a := create(t, tx, t1.ID, "/t/a", model.KindFile, 1)
	gone := create(t, tx, t1.ID, "/t/gone", model.KindFile, 1)
	other := create(t, tx, t2.ID, "/u/a", model.KindFile, 1) // same dev, other tree
	if _, err := tx.MarkDeleted(gone.EntryID, 2, nil, false); err != nil {
		t.Fatal(err)
	}
	n, err := tx.RemapDev(t1.ID, 2049, 77)
	if err != nil || n != 1 {
		t.Fatalf("remapped %d %v", n, err)
	}
	if e, _ := tx.LiveEntryByID(a.EntryID); e.Meta.Dev != 77 || e.VersionSeq != 1 {
		t.Fatalf("a: dev %d, version %d", e.Meta.Dev, e.VersionSeq)
	}
	if es, _ := tx.LiveEntriesByInode(77, a.Meta.Inode, model.KindFile); len(es) != 1 {
		t.Fatalf("lookup by the new dev: %d entries", len(es))
	}
	if e, _ := tx.LiveEntryByID(other.EntryID); e.Meta.Dev != 2049 {
		t.Fatalf("entry of another tree remapped: %d", e.Meta.Dev)
	}
}

func TestUpdateVersionTimes(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	tr, _ := tx.EnsureTree("/t")
	a := create(t, tx, tr.ID, "/t/a", model.KindFile, 1)
	if err := tx.UpdateVersionTimes(a.VersionID, 50, 60); err != nil {
		t.Fatal(err)
	}
	e, _ := tx.LiveEntryByID(a.EntryID)
	if e.Meta.CtimeNs != 50 || e.Meta.AtimeNs != 60 || e.VersionSeq != 1 {
		t.Fatalf("ctime %d atime %d version %d", e.Meta.CtimeNs, e.Meta.AtimeNs, e.VersionSeq)
	}
}

// The mount identity round-trips with the fields added in migration 0002;
// an identity without them (recorded by older versions) stays without them.
func TestTreeIdentityRootAndFSID(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	a, _ := tx.EnsureTree("/a")
	full := &model.MountIdentity{MountPoint: "/mnt", FSType: "ext4", Source: "/dev/sdb1", Root: "/data", FSID: "0123456789abcdef"}
	if err := tx.SetTreeState(a.ID, model.TreeOnline, "", 5, full); err != nil {
		t.Fatal(err)
	}
	if got, _ := tx.TreeByID(a.ID); got.Identity == nil || *got.Identity != *full {
		t.Fatalf("identity %+v", got.Identity)
	}
	old := &model.MountIdentity{MountPoint: "/mnt", FSType: "ext4", Source: "/dev/sdb1"}
	if err := tx.SetTreeState(a.ID, model.TreeOnline, "", 6, old); err != nil {
		t.Fatal(err)
	}
	if got, _ := tx.TreeByID(a.ID); got.Identity == nil || *got.Identity != *old {
		t.Fatalf("identity %+v", got.Identity)
	}
}

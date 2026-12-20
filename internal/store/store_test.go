package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"testing"

	"github.com/daropotter/index-watcher/internal/model"
)

func openTest(t *testing.T) (*Store, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "index.db")
	s, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, p
}

func begin(t *testing.T, s *Store) *Tx {
	t.Helper()
	tx, err := s.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback() })
	return tx
}

func commit(t *testing.T, tx *Tx) {
	t.Helper()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

var inodeSeq uint64 = 100

func meta(p, kind string) *model.FileMeta {
	inodeSeq++
	parent, name := SplitPath(p)
	mode := uint32(0o100644)
	if kind == model.KindDir {
		mode = 0o040755
	}
	return &model.FileMeta{
		Path: p, Name: name, ParentPath: parent, Kind: kind, Size: 10, Mode: mode,
		UID: 1000, GID: 1000, Nlink: 1, Dev: 2049, Inode: inodeSeq,
		MtimeNs: 1, CtimeNs: 2, AtimeNs: 3,
	}
}

func ev(typ, p string, at int64) *model.EventRecord {
	return &model.EventRecord{JobID: fmt.Sprintf("job-%s-%d", typ, at), TimeNs: at, Type: typ, Path: p, Source: "test"}
}

func create(t *testing.T, tx *Tx, treeID int64, p, kind string, at int64) *model.EntryState {
	t.Helper()
	e, err := tx.CreateEntry(treeID, meta(p, kind), ev(model.EventCreate, p, at))
	if err != nil {
		t.Fatalf("create %s: %v", p, err)
	}
	return e
}

func livePaths(t *testing.T, tx *Tx, prefix string) []string {
	t.Helper()
	var out []string
	if err := tx.LiveEntriesUnder(prefix, func(e *model.EntryState) error {
		out = append(out, e.Meta.Path)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func count(t *testing.T, s *Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := s.DB.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func TestOpenMigratesAndReopens(t *testing.T) {
	s, p := openTest(t)
	var v int
	if err := s.DB.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != SchemaVersion() || v < 2 {
		t.Fatalf("user_version %d %v", v, err)
	}
	var mode string
	if err := s.DB.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode %q %v", mode, err)
	}
	var fk int
	if err := s.DB.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("foreign_keys %d %v", fk, err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("db mode %v %v", fi.Mode(), err)
		}
	}
	// The read pool refuses writes.
	if _, err := s.DB.Exec("INSERT INTO meta(key, value) VALUES('a', 'b')"); err == nil {
		t.Fatal("read pool accepted a write")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	s2.Close()
}

func TestPathWithSpecialCharacters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "we?ird #dir %41")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "index.db")
	s, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("database not created at the literal path: %v", err)
	}
	ro, err := OpenReadOnly(p)
	if err != nil {
		t.Fatal(err)
	}
	ro.Close()
}

func TestReadOnly(t *testing.T) {
	s, p := openTest(t)
	tx := begin(t, s)
	tr, _ := tx.EnsureTree("/data")
	create(t, tx, tr.ID, "/data", model.KindDir, 10)
	commit(t, tx)

	// Concurrently with the writer.
	ro, err := OpenReadOnly(p)
	if err != nil {
		t.Fatal(err)
	}
	if n := count(t, ro, "SELECT COUNT(*) FROM entries"); n != 1 {
		t.Fatalf("entries %d", n)
	}
	if _, err := ro.Begin(context.Background()); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("Begin on read-only: %v", err)
	}
	if _, err := ro.DB.Exec("DELETE FROM entries"); err == nil {
		t.Fatal("read-only store accepted a write")
	}
	ro.Close()
	s.Close()

	// After the writer closed (WAL checkpointed and removed).
	ro, err = OpenReadOnly(p)
	if err != nil {
		t.Fatal(err)
	}
	if trees, err := ro.Trees(context.Background()); err != nil || len(trees) != 1 {
		t.Fatalf("trees %v %v", trees, err)
	}
	ro.Close()

	if _, err := OpenReadOnly(filepath.Join(t.TempDir(), "missing.db")); err == nil {
		t.Fatal("opened a missing database")
	}
}

func TestSchemaTooNew(t *testing.T) {
	s, p := openTest(t)
	if _, err := s.wdb.Exec("PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := Open(p); !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("Open: %v", err)
	}
	if _, err := OpenReadOnly(p); !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("OpenReadOnly: %v", err)
	}
}

func TestTrees(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	a, err := tx.EnsureTree("/a")
	if err != nil || a.State != model.TreeUnknown || a.Identity != nil {
		t.Fatalf("%+v %v", a, err)
	}
	a2, _ := tx.EnsureTree("/a")
	if a2.ID != a.ID {
		t.Fatal("EnsureTree created a duplicate")
	}
	id := &model.MountIdentity{MountPoint: "/", FSType: "ext4", Source: "/dev/sda1"}
	if err := tx.SetTreeState(a.ID, model.TreeOnline, "", 5, id); err != nil {
		t.Fatal(err)
	}
	if err := tx.SetTreeState(a.ID, model.TreeOffline, "gone", 6, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.SetTreeScanned(a.ID, 7); err != nil {
		t.Fatal(err)
	}
	if err := tx.SetTreeState(9999, model.TreeOnline, "", 1, nil); err == nil {
		t.Fatal("unknown tree id accepted")
	}
	got, _ := tx.EnsureTree("/a")
	want := &model.TreeState{ID: a.ID, Path: "/a", State: model.TreeOffline, StateReason: "gone", StateChangedNs: 6, Identity: id, LastScanNs: 7}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if byID, _ := tx.TreeByID(a.ID); !reflect.DeepEqual(byID, want) {
		t.Fatalf("TreeByID %+v", byID)
	}
	if err := tx.ResetTreeIdentity(a.ID); err != nil {
		t.Fatal(err)
	}
	commit(t, tx)
	trees, err := s.Trees(context.Background())
	if err != nil || len(trees) != 1 || trees[0].Identity != nil {
		t.Fatalf("%+v %v", trees, err)
	}
}

func TestEntryRoundTrip(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	tr, _ := tx.EnsureTree("/t")
	th := &model.Thumbnail{MIME: "image/png", Width: 2, Height: 3, Data: []byte{1, 2, 3}}
	thID, err := tx.PutThumbnail(th)
	if err != nil {
		t.Fatal(err)
	}
	bt := int64(-5)
	m := &model.FileMeta{
		Path: "/t/f'o\"o%_\n€.txt", ParentPath: "/t", Name: "f'o\"o%_\n€.txt", Kind: model.KindFile,
		Size: 1 << 40, Mode: 0o104755, UID: 4294967294, GID: 7, Nlink: 3,
		Dev: 1<<63 + 5, Inode: 1<<64 - 1, MtimeNs: -1, CtimeNs: 1<<62 + 1, AtimeNs: 9,
		BtimeNs: &bt, SymlinkTarget: "", Flags: 0x80000 | 0x10,
		Xattrs:   map[string][]byte{"user.a": {0, 1, 2}, "security.selinux": []byte("ctx\x00")},
		ACL:      &model.ACL{Entries: []model.ACLEntry{{Tag: "user_obj", Perm: 7}, {Tag: "user", ID: 5, Perm: 4}}},
		HashAlgo: "xxh3-128", Hash: "00ff", ThumbID: &thID,
	}
	e, err := tx.CreateEntry(tr.ID, m, ev(model.EventCreate, m.Path, 100))
	if err != nil {
		t.Fatal(err)
	}
	got, err := tx.LiveEntryByPath(m.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, e) {
		t.Fatalf("got  %+v\nwant %+v", got, e)
	}
	if got.VersionSeq != 1 || got.FirstSeenNs != 100 || *got.CreatedNs != bt || got.DeletedNs != nil {
		t.Fatalf("entry fields %+v", got)
	}
	byInode, err := tx.LiveEntriesByInode(m.Dev, m.Inode, model.KindFile)
	if err != nil || len(byInode) != 1 || byInode[0].EntryID != e.EntryID {
		t.Fatalf("by inode %v %v", byInode, err)
	}
	if es, _ := tx.LiveEntriesByInode(m.Dev, m.Inode, model.KindDir); len(es) != 0 {
		t.Fatal("kind not part of the identity")
	}
	if none, err := tx.LiveEntryByPath("/t/missing"); none != nil || err != nil {
		t.Fatalf("missing: %v %v", none, err)
	}
	in, err := tx.LiveEntriesIn("/t")
	if err != nil || len(in) != 1 {
		t.Fatalf("LiveEntriesIn %v %v", in, err)
	}
	commit(t, tx)

	var evType string
	var evEntry, evVersion int64
	if err := s.DB.QueryRow("SELECT type, entry_id, version_id FROM events").Scan(&evType, &evEntry, &evVersion); err != nil {
		t.Fatal(err)
	}
	if evType != model.EventCreate || evEntry != e.EntryID || evVersion != e.VersionID {
		t.Fatalf("event %s %d %d", evType, evEntry, evVersion)
	}
	var mask int64
	s.DB.QueryRow("SELECT change_mask FROM versions WHERE id = ?", e.VersionID).Scan(&mask)
	if uint32(mask) != model.ChangeCreated {
		t.Fatalf("mask %d", mask)
	}
	ls, err := s.LatestState(context.Background(), m.Path)
	if err != nil || !reflect.DeepEqual(*ls, *m) {
		t.Fatalf("LatestState %+v %v", ls, err)
	}
	gotTh, err := s.Thumbnail(context.Background(), thID)
	if err != nil || gotTh.SHA256 != th.SHA256 || gotTh.Width != 2 || string(gotTh.Data) != "\x01\x02\x03" {
		t.Fatalf("thumbnail %+v %v", gotTh, err)
	}
	if none, err := s.Thumbnail(context.Background(), 12345); none != nil || err != nil {
		t.Fatalf("missing thumbnail %v %v", none, err)
	}
}

func TestAddVersion(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	tr, _ := tx.EnsureTree("/t")
	e := create(t, tx, tr.ID, "/t/f", model.KindFile, 100)
	first := e.VersionID
	m2 := e.Meta
	m2.Size = 99
	vid, err := tx.AddVersion(e, &m2, model.ChangeContent, ev(model.EventModify, "/t/f", 200))
	if err != nil {
		t.Fatal(err)
	}
	if e.VersionID != vid || e.VersionSeq != 2 || e.Meta.Size != 99 {
		t.Fatalf("entry not updated: %+v", e)
	}
	// An event older than the current version must not produce a negative interval.
	m3 := m2
	m3.Mode = 0o100600
	if _, err := tx.AddVersion(e, &m3, model.ChangeMode, ev(model.EventAttrib, "/t/f", 150)); err != nil {
		t.Fatal(err)
	}
	commit(t, tx)

	rows, err := s.DB.Query("SELECT seq, valid_from_ns, valid_to_ns, change_mask, size FROM versions WHERE entry_id = ? ORDER BY seq", e.EntryID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type row struct {
		seq, from int64
		to        *int64
		mask      int64
		size      int64
	}
	var got []row
	for rows.Next() {
		var r row
		rows.Scan(&r.seq, &r.from, &r.to, &r.mask, &r.size)
		got = append(got, r)
	}
	if len(got) != 3 || got[0].to == nil || *got[0].to != 200 || got[1].from != 200 || got[1].to == nil ||
		*got[1].to != 200 || got[2].from != 200 || got[2].to != nil || got[2].mask != int64(model.ChangeMode) {
		t.Fatalf("versions %+v", got)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM events WHERE entry_id = ? AND version_id IS NOT NULL", e.EntryID); n != 3 {
		t.Fatalf("linked events %d", n)
	}
	var cur int64
	s.DB.QueryRow("SELECT current_version_id FROM entries WHERE id = ?", e.EntryID).Scan(&cur)
	if cur == first || cur != e.VersionID {
		t.Fatal("current_version_id not updated")
	}
}

// Odd names that would break LIKE-based or char-length-based subtree logic.
var oddNames = []string{"a", "a%", "a_b", "a'q", "a\"q", "a\nb", "ä€😀", "a b", "a\\b", "a.b", "a0", "a-"}

func TestMovePathDirectoryWithDescendants(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	tr, _ := tx.EnsureTree("/t")
	tr2, _ := tx.EnsureTree("/u")
	create(t, tx, tr.ID, "/t", model.KindDir, 1)
	create(t, tx, tr.ID, "/t/a", model.KindDir, 1)
	dir := create(t, tx, tr.ID, "/t/a/b", model.KindDir, 1)
	var desc []string
	for _, n := range oddNames {
		p := "/t/a/b/" + n
		create(t, tx, tr.ID, p, model.KindDir, 1)
		desc = append(desc, p)
		create(t, tx, tr.ID, p+"/x", model.KindFile, 1)
		desc = append(desc, p+"/x")
	}
	// Siblings with a common prefix must not move.
	siblings := []string{"/t/a/bc", "/t/a/b0", "/t/a/b-", "/t/a/b%", "/t/a/b_"}
	for _, p := range siblings {
		create(t, tx, tr.ID, p, model.KindFile, 1)
	}
	// One descendant was deleted before: it must stay deleted at its old path.
	gone := create(t, tx, tr.ID, "/t/a/b/gone", model.KindFile, 1)
	if _, err := tx.MarkDeleted(gone.EntryID, 5, nil, false); err != nil {
		t.Fatal(err)
	}

	moveEv := ev(model.EventMove, "/u/ünï", 10)
	moveEv.OldPath = "/t/a/b"
	moveEv.TreeID = tr2.ID
	if err := tx.MovePath(dir.EntryID, "/u/ünï", 10, moveEv); err != nil {
		t.Fatal(err)
	}
	for _, p := range desc {
		if e, _ := tx.LiveEntryByPath(p); e != nil {
			t.Errorf("old path %q still live", p)
		}
		np := "/u/ünï" + p[len("/t/a/b"):]
		e, err := tx.LiveEntryByPath(np)
		if err != nil || e == nil {
			t.Fatalf("new path %q missing: %v", np, err)
		}
		parent, name := SplitPath(np)
		if e.Meta.ParentPath != parent || e.Meta.Name != name || e.VersionSeq != 2 || e.TreeID != tr2.ID {
			t.Errorf("%q: %+v", np, e)
		}
	}
	moved, _ := tx.LiveEntryByPath("/u/ünï")
	if moved == nil || moved.EntryID != dir.EntryID || moved.Meta.Name != "ünï" || moved.Meta.ParentPath != "/u" {
		t.Fatalf("moved dir %+v", moved)
	}
	for _, p := range siblings {
		e, _ := tx.LiveEntryByPath(p)
		if e == nil || e.VersionSeq != 1 || e.TreeID != tr.ID {
			t.Errorf("sibling %q changed: %+v", p, e)
		}
	}
	if e, _ := tx.LiveEntryByPath("/u/ünï/gone"); e != nil {
		t.Fatal("deleted descendant resurrected")
	}
	commit(t, tx)

	// Masks: NAME|PATH for the entry, PATH for descendants; all linked to the event.
	var evID, evEntry, evVersion int64
	s.DB.QueryRow("SELECT id, entry_id, version_id FROM events WHERE type = 'move'").Scan(&evID, &evEntry, &evVersion)
	if evEntry != dir.EntryID || evVersion != moved.VersionID {
		t.Fatalf("move event links %d %d", evEntry, evVersion)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM versions WHERE event_id = ? AND change_mask = ?", evID, model.ChangeName|model.ChangePath); n != 1 {
		t.Fatalf("self versions %d", n)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM versions WHERE event_id = ? AND change_mask = ?", evID, model.ChangePath); n != len(desc) {
		t.Fatalf("descendant versions %d want %d", n, len(desc))
	}
	if n := count(t, s, "SELECT COUNT(*) FROM versions WHERE seq = 1 AND valid_to_ns IS NULL AND entry_id IN (SELECT id FROM entries WHERE path LIKE '/u/%')"); n != 0 {
		t.Fatalf("%d old versions not closed", n)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM entries e JOIN versions v ON v.id = e.current_version_id WHERE e.path != v.path OR e.parent_path != v.parent_path OR e.name != v.name"); n != 0 {
		t.Fatalf("%d entries disagree with their current version", n)
	}
}

func TestMovePathConflictsAndErrors(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	tr, _ := tx.EnsureTree("/t")
	a := create(t, tx, tr.ID, "/t/a", model.KindDir, 1)
	create(t, tx, tr.ID, "/t/a/x", model.KindFile, 1)
	create(t, tx, tr.ID, "/t/b", model.KindFile, 1)
	create(t, tx, tr.ID, "/t/c/x", model.KindFile, 1) // descendant of a destination without its own entry

	if err := tx.MovePath(a.EntryID, "/t/b", 2, nil); !errors.Is(err, ErrPathConflict) {
		t.Fatalf("dest exists: %v", err)
	}
	if err := tx.MovePath(a.EntryID, "/t/c", 2, nil); !errors.Is(err, ErrPathConflict) {
		t.Fatalf("dest descendant exists: %v", err)
	}
	if err := tx.MovePath(a.EntryID, "/t/a/x/y", 2, nil); err == nil {
		t.Fatal("move into own subtree accepted")
	}
	if err := tx.MovePath(99999, "/t/z", 2, nil); !errors.Is(err, ErrNoEntry) {
		t.Fatalf("missing entry: %v", err)
	}
	if err := tx.MovePath(a.EntryID, "relative", 2, nil); err == nil {
		t.Fatal("relative destination accepted")
	}
	// Nothing changed.
	if got := livePaths(t, tx, "/t"); !reflect.DeepEqual(got, []string{"/t/a", "/t/a/x", "/t/b", "/t/c/x"}) {
		t.Fatalf("live %q", got)
	}
	// Free the destination, then move.
	b, _ := tx.LiveEntryByPath("/t/b")
	if n, err := tx.MarkDeleted(b.EntryID, 3, ev(model.EventDelete, "/t/b", 3), false); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if err := tx.MovePath(a.EntryID, "/t/b", 3, ev(model.EventMove, "/t/b", 3)); err != nil {
		t.Fatal(err)
	}
	if got := livePaths(t, tx, "/t"); !reflect.DeepEqual(got, []string{"/t/b", "/t/b/x", "/t/c/x"}) {
		t.Fatalf("live %q", got)
	}
}

func TestMarkDeletedRecursive(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	tr, _ := tx.EnsureTree("/t")
	b := create(t, tx, tr.ID, "/t/a/b", model.KindDir, 1)
	for _, p := range []string{"/t/a/b/c", "/t/a/b/c/d", "/t/a/bc", "/t/a/bc/d", "/t/a/b%", "/t/a/b_", "/t/a/b0", "/t/a/b.x"} {
		create(t, tx, tr.ID, p, model.KindFile, 1)
	}
	n, err := tx.MarkDeleted(b.EntryID, 50, ev(model.EventDelete, "/t/a/b", 50), true)
	if err != nil || n != 3 {
		t.Fatalf("n=%d %v", n, err)
	}
	if got := livePaths(t, tx, "/t"); !reflect.DeepEqual(got, []string{"/t/a/b%", "/t/a/b.x", "/t/a/b0", "/t/a/b_", "/t/a/bc", "/t/a/bc/d"}) {
		t.Fatalf("live %q", got)
	}
	// Again: no-op.
	if n, err := tx.MarkDeleted(b.EntryID, 60, nil, true); err != nil || n != 0 {
		t.Fatalf("second delete %d %v", n, err)
	}
	// Non-recursive leaves children alone.
	bc, _ := tx.LiveEntryByPath("/t/a/bc")
	if n, err := tx.MarkDeleted(bc.EntryID, 70, nil, false); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if e, _ := tx.LiveEntryByPath("/t/a/bc/d"); e == nil {
		t.Fatal("non-recursive delete removed a child")
	}
	commit(t, tx)
	if c := count(t, s, "SELECT COUNT(*) FROM entries WHERE deleted_ns = 50"); c != 3 {
		t.Fatalf("deleted at 50: %d", c)
	}
	if c := count(t, s, "SELECT COUNT(*) FROM versions v JOIN entries e ON e.id = v.entry_id WHERE e.deleted_ns IS NOT NULL AND v.valid_to_ns IS NULL"); c != 0 {
		t.Fatalf("%d open versions of deleted entries", c)
	}
	if c := count(t, s, "SELECT COUNT(*) FROM events WHERE type = 'delete' AND entry_id = ?", b.EntryID); c != 1 {
		t.Fatalf("delete events %d", c)
	}
	// LatestState falls back to the deleted entry.
	ls, err := s.LatestState(context.Background(), "/t/a/b/c/d")
	if err != nil || ls == nil || ls.Path != "/t/a/b/c/d" {
		t.Fatalf("LatestState of deleted: %+v %v", ls, err)
	}
}

func TestMarkDeletedUnder(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	tr, _ := tx.EnsureTree("/t")
	for _, p := range []string{"/t/a", "/t/a/x", "/t/a/x/y", "/t/ab"} {
		create(t, tx, tr.ID, p, model.KindFile, 1)
	}
	n, err := tx.MarkDeletedUnder("/t/a", 5, nil)
	if err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
	if got := livePaths(t, tx, "/t"); !reflect.DeepEqual(got, []string{"/t/a", "/t/ab"}) {
		t.Fatalf("live %q", got)
	}
}

func TestRootTree(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	tr, _ := tx.EnsureTree("/")
	root := create(t, tx, tr.ID, "/", model.KindDir, 1)
	if root.Meta.ParentPath != "" || root.Meta.Name != "/" {
		t.Fatalf("root meta %+v", root.Meta)
	}
	for _, p := range []string{"/a", "/a/b", "/b", "/%", "/_"} {
		create(t, tx, tr.ID, p, model.KindDir, 1)
	}
	if got := livePaths(t, tx, "/"); !reflect.DeepEqual(got, []string{"/%", "/_", "/a", "/a/b", "/b"}) {
		t.Fatalf("under / %q", got)
	}
	in, _ := tx.LiveEntriesIn("/")
	if len(in) != 4 { // /%, /_, /a, /b (the root itself has parent "")
		t.Fatalf("children of / %d", len(in))
	}
	a, _ := tx.LiveEntryByPath("/a")
	if err := tx.MovePath(a.EntryID, "/c", 2, nil); err != nil {
		t.Fatal(err)
	}
	if e, _ := tx.LiveEntryByPath("/c/b"); e == nil || e.Meta.ParentPath != "/c" {
		t.Fatalf("/c/b %+v", e)
	}
	if err := tx.MovePath(root.EntryID, "/x", 3, nil); err == nil {
		t.Fatal("moving the root accepted")
	}
	n, err := tx.MarkDeleted(root.EntryID, 4, nil, true)
	if err != nil || n != 6 {
		t.Fatalf("delete root: %d %v", n, err)
	}
	if !IsUnder("/x/y", "/") || !IsUnder("/", "/") || IsUnder("/ab", "/a") || !IsUnder("/a/b", "/a") {
		t.Fatal("IsUnder")
	}
}

func TestLiveEntriesUnderPaginationAndMutation(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	tr, _ := tx.EnsureTree("/t")
	const n = 2*pageSize + 17
	for i := 0; i < n; i++ {
		create(t, tx, tr.ID, fmt.Sprintf("/t/d/%05d", i), model.KindFile, 1)
	}
	seen := 0
	err := tx.LiveEntriesUnder("/t/d", func(e *model.EntryState) error {
		seen++
		// Mutating during iteration is allowed.
		_, err := tx.MarkDeleted(e.EntryID, 2, nil, false)
		return err
	})
	if err != nil || seen != n {
		t.Fatalf("seen %d %v", seen, err)
	}
	if got := livePaths(t, tx, "/t"); len(got) != 0 {
		t.Fatalf("%d left", len(got))
	}
	stop := errors.New("stop")
	create(t, tx, tr.ID, "/t/z", model.KindFile, 1)
	if err := tx.LiveEntriesUnder("/t", func(*model.EntryState) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("callback error not propagated: %v", err)
	}
}

func TestReviseAndUpdateContent(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	tr, _ := tx.EnsureTree("/t")
	e := create(t, tx, tr.ID, "/t/f", model.KindFile, 1)
	if err := tx.MovePath(e.EntryID, "/t/g", 2, ev(model.EventMove, "/t/g", 2)); err != nil {
		t.Fatal(err)
	}
	e, _ = tx.LiveEntryByPath("/t/g")
	m := e.Meta
	m.CtimeNs = 77
	m.Path = "/ignored" // path fields are kept
	if err := tx.ReviseCurrentVersion(e, &m, model.ChangeTimes); err != nil {
		t.Fatal(err)
	}
	if err := tx.UpdateVersionContent(e.VersionID, "sha256", "abcd", nil); err != nil {
		t.Fatal(err)
	}
	got, _ := tx.LiveEntryByPath("/t/g")
	if got.VersionSeq != 2 || got.Meta.CtimeNs != 77 || got.Meta.Path != "/t/g" || got.Meta.Hash != "abcd" || got.Meta.HashAlgo != "sha256" {
		t.Fatalf("revised %+v", got)
	}
	commit(t, tx)
	var mask int64
	s.DB.QueryRow("SELECT change_mask FROM versions WHERE id = ?", got.VersionID).Scan(&mask)
	if uint32(mask) != model.ChangeName|model.ChangePath|model.ChangeTimes {
		t.Fatalf("mask %b", mask)
	}
}

func TestSavepoints(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	tr, _ := tx.EnsureTree("/t")
	create(t, tx, tr.ID, "/t/keep", model.KindFile, 1)
	if err := tx.Savepoint("u"); err != nil {
		t.Fatal(err)
	}
	create(t, tx, tr.ID, "/t/drop", model.KindFile, 1)
	if err := tx.RollbackTo("u"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Savepoint("u"); err != nil {
		t.Fatal(err)
	}
	create(t, tx, tr.ID, "/t/kept2", model.KindFile, 1)
	if err := tx.Release("u"); err != nil {
		t.Fatal(err)
	}
	commit(t, tx)
	tx = begin(t, s)
	if got := livePaths(t, tx, "/t"); !reflect.DeepEqual(got, []string{"/t/keep", "/t/kept2"}) {
		t.Fatalf("live %q", got)
	}
}

func TestUniqueLivePath(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	tr, _ := tx.EnsureTree("/t")
	create(t, tx, tr.ID, "/t/f", model.KindFile, 1)
	if _, err := tx.CreateEntry(tr.ID, meta("/t/f", model.KindFile), ev(model.EventCreate, "/t/f", 2)); err == nil {
		t.Fatal("two live entries at one path")
	} else if IsTransient(err) {
		t.Fatalf("constraint violation classified as transient: %v", err)
	}
}

func TestThumbnailDedupAndJobs(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	id1, err := tx.PutThumbnail(&model.Thumbnail{MIME: "image/jpeg", Width: 1, Height: 1, Data: []byte("same")})
	if err != nil {
		t.Fatal(err)
	}
	id2, _ := tx.PutThumbnail(&model.Thumbnail{MIME: "image/jpeg", Width: 1, Height: 1, Data: []byte("same")})
	id3, _ := tx.PutThumbnail(&model.Thumbnail{MIME: "image/jpeg", Width: 1, Height: 1, Data: []byte("other")})
	if id1 != id2 || id1 == id3 {
		t.Fatalf("dedup %d %d %d", id1, id2, id3)
	}
	if _, err := tx.PutThumbnail(&model.Thumbnail{}); err == nil {
		t.Fatal("empty thumbnail accepted")
	}
	done, err := tx.JobDone("00000000000000000001")
	if err != nil || done {
		t.Fatalf("%v %v", done, err)
	}
	if err := tx.MarkJobDone("00000000000000000001", 5); err != nil {
		t.Fatal(err)
	}
	if err := tx.MarkJobDone("00000000000000000001", 6); err != nil {
		t.Fatal(err)
	}
	if done, _ := tx.JobDone("00000000000000000001"); !done {
		t.Fatal("job not done")
	}
	commit(t, tx)
}

func TestPrune(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	tr, _ := tx.EnsureTree("/t")
	thOld, _ := tx.PutThumbnail(&model.Thumbnail{MIME: "image/png", Data: []byte("old")})
	thNew, _ := tx.PutThumbnail(&model.Thumbnail{MIME: "image/png", Data: []byte("new")})

	// live entry with history: v1 [10,20), v2 [20,60), v3 [60,-)
	live := create(t, tx, tr.ID, "/t/live", model.KindFile, 10)
	m := live.Meta
	m.ThumbID = &thOld
	m.Size = 1
	tx.AddVersion(live, &m, model.ChangeContent, ev(model.EventModify, "/t/live", 20))
	m.Size = 2
	m.ThumbID = &thNew
	tx.AddVersion(live, &m, model.ChangeContent, ev(model.EventModify, "/t/live", 60))

	// deleted long ago: gone entirely; deleted recently: kept with its last version.
	old := create(t, tx, tr.ID, "/t/old", model.KindFile, 10)
	tx.MarkDeleted(old.EntryID, 50, ev(model.EventDelete, "/t/old", 50), false)
	recent := create(t, tx, tr.ID, "/t/recent", model.KindFile, 10)
	m = recent.Meta
	m.Size = 5
	tx.AddVersion(recent, &m, model.ChangeContent, ev(model.EventModify, "/t/recent", 30))
	tx.MarkDeleted(recent.EntryID, 500, ev(model.EventDelete, "/t/recent", 500), false)

	tx.InsertEvent(&model.EventRecord{TimeNs: 40, Type: model.EventTreeOffline, TreeID: tr.ID})
	tx.InsertEvent(&model.EventRecord{TimeNs: 400, Type: model.EventTreeOnline, TreeID: tr.ID})
	tx.MarkJobDone("old-job", 1)
	tx.MarkJobDone("new-job", 1<<62)
	commit(t, tx)

	n, err := s.Prune(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("nothing pruned")
	}
	// live: v1 and v2 gone, v3 kept.
	if c := count(t, s, "SELECT COUNT(*) FROM versions WHERE entry_id = ?", live.EntryID); c != 1 {
		t.Fatalf("live versions %d", c)
	}
	if c := count(t, s, "SELECT COUNT(*) FROM entries WHERE id = ?", old.EntryID); c != 0 {
		t.Fatal("old deleted entry kept")
	}
	if c := count(t, s, "SELECT COUNT(*) FROM versions WHERE entry_id = ?", old.EntryID); c != 0 {
		t.Fatal("old deleted entry's versions kept")
	}
	// recent: v1 [10,30) pruned, last version (closed at 500) kept.
	if c := count(t, s, "SELECT COUNT(*) FROM versions WHERE entry_id = ?", recent.EntryID); c != 1 {
		t.Fatalf("recent versions %d", c)
	}
	var cur int64
	s.DB.QueryRow("SELECT current_version_id FROM entries WHERE id = ?", recent.EntryID).Scan(&cur)
	if c := count(t, s, "SELECT COUNT(*) FROM versions WHERE id = ?", cur); c != 1 {
		t.Fatal("last version of a deleted entry pruned")
	}
	if c := count(t, s, "SELECT COUNT(*) FROM thumbnails WHERE id = ?", thOld); c != 0 {
		t.Fatal("orphan thumbnail kept")
	}
	if c := count(t, s, "SELECT COUNT(*) FROM thumbnails WHERE id = ?", thNew); c != 1 {
		t.Fatal("referenced thumbnail pruned")
	}
	if c := count(t, s, "SELECT COUNT(*) FROM events WHERE type = 'tree_offline'"); c != 0 {
		t.Fatal("old event kept")
	}
	if c := count(t, s, "SELECT COUNT(*) FROM events WHERE type = 'tree_online'"); c != 1 {
		t.Fatal("new event pruned")
	}
	if c := count(t, s, "SELECT COUNT(*) FROM events e JOIN versions v ON v.event_id = e.id"); c == 0 {
		t.Fatal("events of remaining versions pruned")
	}
	if c := count(t, s, "SELECT COUNT(*) FROM events WHERE version_id IS NOT NULL AND version_id NOT IN (SELECT id FROM versions)"); c != 0 {
		t.Fatal("dangling event version ids")
	}
	var jobs []string
	rows, _ := s.DB.Query("SELECT job_id FROM jobs_done")
	for rows.Next() {
		var j string
		rows.Scan(&j)
		jobs = append(jobs, j)
	}
	rows.Close()
	sort.Strings(jobs)
	if !reflect.DeepEqual(jobs, []string{"new-job"}) {
		t.Fatalf("jobs_done %v", jobs)
	}
	// Idempotent.
	if n, err := s.Prune(context.Background(), 100); err != nil || n != 0 {
		t.Fatalf("second prune %d %v", n, err)
	}
}

func TestCodecs(t *testing.T) {
	if s, _ := EncodeXattrs(nil); s != "" {
		t.Fatal("nil xattrs")
	}
	x := map[string][]byte{"user.b": {1}, "user.a": {}}
	s1, _ := EncodeXattrs(x)
	if s1 != `{"user.a":"","user.b":"AQ=="}` {
		t.Fatalf("encoded %s", s1)
	}
	back, err := DecodeXattrs(s1)
	if err != nil || len(back) != 2 || back["user.b"][0] != 1 {
		t.Fatalf("%v %v", back, err)
	}
	if a, _ := DecodeACL(""); a != nil {
		t.Fatal("empty acl")
	}
	acl := &model.ACL{Entries: []model.ACLEntry{{Tag: "user", ID: 3, Perm: 6}}}
	enc, _ := EncodeACL(acl)
	if enc != `{"e":[{"t":"user","id":3,"p":6}]}` {
		t.Fatalf("acl json %s", enc)
	}
	dec, _ := DecodeACL(enc)
	if !reflect.DeepEqual(dec, acl) {
		t.Fatalf("acl %+v", dec)
	}
}

func TestLiveOrphansUnder(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	tr, _ := tx.EnsureTree("/t")
	for _, p := range []string{"/t", "/t/a", "/t/a/x", "/t/top", "/t/gone/o1", "/t/gone/o1/child", "/t/gone2/deep/o2", "/t/gonex"} {
		create(t, tx, tr.ID, p, model.KindDir, 1)
	}
	var got []string
	if err := tx.LiveOrphansUnder("/t", func(e *model.EntryState) error {
		got = append(got, e.Meta.Path)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{"/t/gone/o1", "/t/gone2/deep/o2"}) {
		t.Fatalf("orphans %q", got)
	}
	// Direct children of the prefix are never orphans, even without a prefix entry.
	got = nil
	tx.LiveOrphansUnder("/t/gone", func(e *model.EntryState) error {
		got = append(got, e.Meta.Path)
		return nil
	})
	if len(got) != 0 {
		t.Fatalf("orphans under /t/gone %q", got)
	}
}

func TestAddVersionFollowsIdentity(t *testing.T) {
	s, _ := openTest(t)
	tx := begin(t, s)
	tr, _ := tx.EnsureTree("/t")
	e := create(t, tx, tr.ID, "/t/f", model.KindFile, 1)
	m := meta("/t/f", model.KindDir) // new inode and kind
	if _, err := tx.AddVersion(e, m, model.ChangeKind, ev(model.EventModify, "/t/f", 2)); err != nil {
		t.Fatal(err)
	}
	got, err := tx.LiveEntriesByInode(m.Dev, m.Inode, model.KindDir)
	if err != nil || len(got) != 1 || got[0].EntryID != e.EntryID {
		t.Fatalf("by new inode: %+v %v", got, err)
	}
	commit(t, tx)
}

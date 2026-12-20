package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daropotter/index-watcher/internal/access"
	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/store"
)

// addMovedOutOfHiddenDir adds a file that lived in /data/alice (0700 alice,
// hidden from bob) and was then moved to the public /data/pub.
func addMovedOutOfHiddenDir(v *env) {
	v1 := file("/data/alice/plan-q3-layoffs.txt", 0o644, 1000, 1000, 77, h1)
	v1.at = at(1)
	v2 := file("/data/pub/plan.txt", 0o644, 1000, 1000, 77, h1)
	v2.at, v2.event, v2.mask = at(2), "move", 128|256
	id := v.f.entry(1, 0, v1, v2)
	v.f.exec(`UPDATE events SET old_path = '/data/alice/plan-q3-layoffs.txt' WHERE entry_id = ? AND type = 'move'`, id)
}

// The request path of changes matches ev.old_path too. A row must only be
// returned when a side of the event within the request path is visible,
// otherwise the scope confirms hidden names.
func TestChangesScopeDoesNotProbeHiddenNames(t *testing.T) {
	v := newEnv(t)
	addMovedOutOfHiddenDir(v)

	hit, _ := v.must(t, bob, Request{Op: OpChanges, Path: "/data/alice/plan-q3-layoffs.txt"})
	miss, _ := v.must(t, bob, Request{Op: OpChanges, Path: "/data/alice/plan-q4.txt"})
	if len(hit) != 0 || len(miss) != 0 {
		t.Errorf("changes scope is an oracle for hidden names: correct guess -> %v, wrong guess -> %v", hit, miss)
	}
	// Scoping to the hidden directory does not list what moved out of it.
	rows, _ := v.must(t, bob, Request{Op: OpChanges, Path: "/data/alice"})
	eqPaths(t, "bob changes alice", rows, "/data/alice")
	// The visible destination still shows the move, with the hidden source nulled.
	rows, _ = v.must(t, bob, Request{Op: OpChanges, Path: "/data/pub/plan.txt"})
	if len(rows) != 1 || rows[0]["event"] != "move" || rows[0]["old_path"] != nil {
		t.Errorf("bob changes of the destination: %v", rows)
	}
	// Root is not restricted.
	rows, _ = v.must(t, root, Request{Op: OpChanges, Path: "/data/alice/plan-q3-layoffs.txt"})
	if len(rows) != 2 {
		t.Errorf("root changes of the source: %v", rows)
	}
}

// history selects entries by any version or event at the path. A hidden
// path, or one where the entry was only while hidden, must give the same
// (empty) answer as a path that never existed.
func TestHistoryScopeDoesNotProbeHiddenNames(t *testing.T) {
	v := newEnv(t)
	addMovedOutOfHiddenDir(v)

	hit, _ := v.must(t, bob, Request{Op: OpHistory, Path: "/data/alice/plan-q3-layoffs.txt"})
	miss, _ := v.must(t, bob, Request{Op: OpHistory, Path: "/data/alice/plan-q4.txt"})
	if len(hit) != 0 || len(miss) != 0 {
		t.Errorf("history of a hidden path is an oracle for hidden names: correct guess -> %v, wrong guess -> %v", hit, miss)
	}
	rows, _ := v.must(t, bob, Request{Op: OpHistory, Path: "/data/pub/plan.txt"})
	eqPaths(t, "bob history of the destination", rows, "/data/pub/plan.txt")
	rows, _ = v.must(t, root, Request{Op: OpHistory, Path: "/data/alice/plan-q3-layoffs.txt"})
	eqPaths(t, "root history of the source", rows, "/data/alice/plan-q3-layoffs.txt", "/data/pub/plan.txt")

	// The path is visible now (carol's new directory), but the entry was
	// there only while the directory was alice's private one: its later,
	// visible life must not confirm the name.
	addRecreatedProject(v)
	m1 := file("/data/proj/merger-terms.txt", 0o644, 1000, 1000, 1234, h3)
	m1.at = at(1)
	m2 := file("/data/pub/merger.txt", 0o644, 1000, 1000, 1234, h3)
	m2.at, m2.event, m2.mask = at(2), "move", 128
	v.f.entry(1, 0, m1, m2)
	rows, _ = v.must(t, carol, Request{Op: OpHistory, Path: "/data/proj/merger-terms.txt"})
	if len(rows) != 0 {
		t.Errorf("carol confirms a name of alice's former private directory: %v", rows)
	}
	rows, _ = v.must(t, carol, Request{Op: OpHistory, Path: "/data/pub/merger.txt"})
	eqPaths(t, "carol history of the visible file", rows, "/data/pub/merger.txt")
}

// dupes must order groups by their visible members only: the order of two
// groups of bob's own files must not depend on the size of a hidden file
// sharing a group key.
func TestDupesGroupOrderUsesVisibleMembers(t *testing.T) {
	v := newEnv(t)
	data := int64(1)
	v.f.entry(data, 0, dir("/data/pub/x1", 0o755, 1001, 1001))
	v.f.entry(data, 0, dir("/data/pub/x2", 0o755, 1001, 1001))
	v.f.entry(data, 0, file("/data/pub/x1/probe.bin", 0o644, 1001, 1001, 10, ""))
	v.f.entry(data, 0, file("/data/pub/x2/probe.bin", 0o644, 1001, 1001, 10, ""))
	v.f.entry(data, 0, file("/data/pub/x1/ref.bin", 0o644, 1001, 1001, 20, ""))
	v.f.entry(data, 0, file("/data/pub/x2/ref.bin", 0o644, 1001, 1001, 20, ""))
	// alice's hidden file (bob cannot list /data/alice).
	v.f.entry(data, 0, file("/data/alice/probe.bin", 0o600, 1000, 1000, 1<<30, ""))

	req := Request{Op: OpDupes, DupesBy: []string{"name"}, Fields: []string{"group", "size", "path"}}
	rows, sum := v.must(t, bob, req)
	if sum.Groups != 2 {
		t.Fatalf("groups = %d, rows %v", sum.Groups, rows)
	}
	want := []string{"/data/pub/x1/ref.bin", "/data/pub/x2/ref.bin", "/data/pub/x1/probe.bin", "/data/pub/x2/probe.bin"}
	if got := paths(rows); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("group order depends on a hidden file: %v", rows)
	}
	if fmt.Sprint(col(rows, "group")) != "[1 1 2 2]" {
		t.Errorf("group numbers %v", col(rows, "group"))
	}
	// Limit counts groups in the final order.
	req.Limit = 1
	rows, sum = v.must(t, bob, req)
	if sum.Groups != 1 || len(rows) != 2 || !strings.HasSuffix(paths(rows)[0], "ref.bin") {
		t.Errorf("limited: %+v %v", sum, rows)
	}
	// Root sees alice's file: the probe group (1 GiB member) comes first.
	req.Limit = 0
	rows, _ = v.must(t, root, req)
	if len(rows) == 0 || !strings.HasSuffix(paths(rows)[0], "probe.bin") {
		t.Errorf("root order: %v", rows)
	}
}

// trees must not hand state_reason (which can name files) or the mount
// source to non-root callers.
func TestTreesRedactsReasonForNonRoot(t *testing.T) {
	v := newEnv(t)
	const reason = "indexer: statx /data/alice/salary-2027.ods: input/output error"
	v.f.exec(`UPDATE trees SET state = 'offline', state_reason = ? WHERE path = '/data'`, reason)
	fields := []string{"path", "state", "reason", "mount_source"}
	rows, _ := v.must(t, bob, Request{Op: OpTrees, Fields: fields})
	if len(rows) != 1 || rows[0]["reason"] != "(hidden)" || rows[0]["mount_source"] != nil || rows[0]["state"] != "offline" {
		t.Errorf("bob trees: %v", rows)
	}
	rows, _ = v.must(t, root, Request{Op: OpTrees, Fields: fields})
	if rows[0]["reason"] != reason || rows[0]["mount_source"] != "/dev/sda1" {
		t.Errorf("root trees: %v", rows)
	}
	// Reasons without a path are kept.
	v.f.exec(`UPDATE trees SET state_reason = 'unmounted' WHERE path = '/data'`)
	rows, _ = v.must(t, bob, Request{Op: OpTrees, Fields: fields})
	if rows[0]["reason"] != "unmounted" {
		t.Errorf("bob trees: %v", rows)
	}
}

// Entry-level fields (status, deleted, versions, first_seen) of a visible
// version must not reveal the entry's life at hidden paths, neither as
// values nor through filters or the deleted mode.
func TestVersionsHideLifecycleAtHiddenPaths(t *testing.T) {
	v := newEnv(t)
	v1 := file("/data/pub/handover.txt", 0o644, 1000, 1000, 5, "")
	v1.at = at(1)
	v2 := file("/data/alice/handover.txt", 0o644, 1000, 1000, 5, "")
	v2.at, v2.event, v2.mask = at(2), "move", 128|256
	v3 := file("/data/alice/handover.txt", 0o644, 1000, 1000, 900, "")
	v3.at = at(3)
	v.f.entry(1, at(7), v1, v2, v3)

	ch, _ := v.must(t, bob, Request{Op: OpChanges, Path: "/data/alice/handover.txt"})
	if len(ch) != 0 {
		t.Fatalf("changes under /data/alice visible to bob: %v", ch)
	}
	fields := []string{"path", "status", "deleted", "versions", "first_seen"}
	rows, _ := v.must(t, bob, Request{Op: OpFind, Versions: true, Deleted: "include",
		Path: "/data/pub/handover.txt", Fields: fields})
	if len(rows) != 1 {
		t.Fatalf("bob rows %v", rows)
	}
	if r := rows[0]; r["deleted"] != nil || r["status"] != nil || r["versions"] != int64(1) || r["first_seen"] != at(1) {
		t.Errorf("visible old version reveals the hidden later life of the entry: %v", r)
	}
	// The deleted mode and filters on hidden entry fields select nothing,
	// whatever the hidden truth is.
	for _, req := range []Request{
		{Op: OpFind, Versions: true, Deleted: "only", Path: "/data/pub/handover.txt"},
		{Op: OpFind, Versions: true, Path: "/data/pub/handover.txt"},
		{Op: OpFind, Versions: true, Deleted: "include", Path: "/data/pub/handover.txt", Expr: "status = deleted"},
		{Op: OpFind, Versions: true, Deleted: "include", Path: "/data/pub/handover.txt", Expr: "versions > 1"},
		{Op: OpFind, Versions: true, Deleted: "include", Path: "/data/pub/handover.txt", Sort: []string{"deleted"}},
		{Op: OpHistory, Path: "/data/pub/handover.txt", Expr: "status = deleted"},
	} {
		if rows, _ := v.must(t, bob, req); len(rows) != 0 {
			t.Errorf("%+v: %v", req, rows)
		}
	}
	rows, _ = v.must(t, bob, Request{Op: OpHistory, Path: "/data/pub/handover.txt", Fields: fields})
	if len(rows) != 1 || rows[0]["status"] != nil || rows[0]["versions"] != int64(1) {
		t.Errorf("bob history: %v", rows)
	}
	rows, _ = v.must(t, root, Request{Op: OpFind, Versions: true, Deleted: "include",
		Path: "/data/pub/handover.txt", Fields: fields})
	if len(rows) != 1 || rows[0]["status"] != "deleted" || rows[0]["deleted"] != at(7) || rows[0]["versions"] != int64(3) {
		t.Errorf("root rows %v", rows)
	}
	// Fully visible entries keep their fields.
	rows, _ = v.must(t, bob, Request{Op: OpFind, Deleted: "only", Fields: fields})
	if len(rows) != 1 || rows[0]["status"] != "deleted" || rows[0]["deleted"] != at(5) || rows[0]["versions"] != int64(1) {
		t.Errorf("bob deleted rows %v", rows)
	}
}

// addRecreatedProject records /data/proj as alice's private directory
// (deleted at at(5), with a readable file inside) and a new /data/proj
// owned by carol created at at(6).
func addRecreatedProject(v *env) {
	v.f.entry(1, at(5), dir("/data/proj", 0o700, 1000, 1000))
	v.f.entry(1, at(5), file("/data/proj/merger-terms.txt", 0o644, 1000, 1000, 1234, h3))
	nd := dir("/data/proj", 0o755, 1002, 1002)
	nd.at = at(6)
	v.f.entry(1, 0, nd)
}

// Deleted entries are judged by their ancestors as they were when the
// entry existed (and as they are now): a directory recreated under the
// same name does not expose the old directory's deleted files.
func TestRecreatedAncestorHidesDeletedChildren(t *testing.T) {
	v := newEnv(t)
	addRecreatedProject(v)

	for _, req := range []Request{
		{Op: OpFind, Deleted: "only", Path: "/data/proj", Fields: []string{"path", "size", "hash"}},
		{Op: OpFind, Deleted: "include", Versions: true, Path: "/data/proj"},
		{Op: OpChanges, Path: "/data/proj/merger-terms.txt"},
		{Op: OpHistory, Path: "/data/proj/merger-terms.txt"},
		{Op: OpHash, Hash: h3, Deleted: "include"},
	} {
		rows, _ := v.must(t, carol, req)
		for _, r := range rows {
			if r["path"] == "/data/proj/merger-terms.txt" {
				t.Errorf("%+v: carol sees a file of alice's former private directory: %v", req, r)
			}
		}
	}
	// Both directories lie in the public /data, so their own events are
	// visible; the old one's contents are not.
	rows, _ := v.must(t, carol, Request{Op: OpChanges, Path: "/data/proj"})
	eqPaths(t, "carol changes of /data/proj", rows, "/data/proj", "/data/proj", "/data/proj")
	if fmt.Sprint(col(rows, "event")) != "[create delete create]" {
		t.Errorf("carol changes of /data/proj: %v", rows)
	}
	// alice could see her file at the time, but the new directory (0755)
	// does not grant her less: she still sees it.
	rows, _ = v.must(t, alice, Request{Op: OpFind, Deleted: "only", Path: "/data/proj/merger-terms.txt"})
	eqPaths(t, "alice", rows, "/data/proj/merger-terms.txt")
	rows, _ = v.must(t, root, Request{Op: OpFind, Deleted: "only", Path: "/data/proj"})
	eqPaths(t, "root", rows, "/data/proj", "/data/proj/merger-terms.txt")
}

// A directory that is private now hides its past too, even if it was open
// when the rows were recorded.
func TestPastRowsNeedCurrentVisibilityToo(t *testing.T) {
	v := newEnv(t)
	d1 := dir("/data/team", 0o755, 1000, 1000)
	d1.at = at(1)
	d2 := dir("/data/team", 0o700, 1000, 1000)
	d2.at, d2.event = at(4), "attrib"
	v.f.entry(1, 0, d1, d2)
	v.f.entry(1, at(2), file("/data/team/old.txt", 0o644, 1000, 1000, 1, ""))
	rows, _ := v.must(t, bob, Request{Op: OpFind, Deleted: "only", Path: "/data/team"})
	eqPaths(t, "bob", rows)
	rows, _ = v.must(t, bob, Request{Op: OpChanges, Path: "/data/team/old.txt"})
	eqPaths(t, "bob changes", rows)
}

// Symlinks above the trees: every link of a chain is followed only if the
// caller may search the directories leading to its target, as the kernel
// requires.
func TestSymlinkChainChecksEveryHop(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	priv := filepath.Join(base, "priv") // 0700 root in the fake live view
	pub := filepath.Join(base, "pub")
	for _, d := range []string{priv, filepath.Join(pub, "tree")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	hop := filepath.Join(priv, "hop")
	link := filepath.Join(base, "link")
	direct := filepath.Join(base, "direct")
	if err := os.Symlink(pub, hop); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hop, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("pub", direct); err != nil { // relative, all public
		t.Fatal(err)
	}

	for _, tc := range []struct {
		via  string
		want int
	}{{link, 0}, {direct, 2}} {
		treeRoot := filepath.Join(tc.via, "tree")
		db := openDB(t)
		f := &fixture{t: t, db: db, paths: map[string]int64{}}
		tid := f.tree(treeRoot)
		f.entry(tid, 0, dir(treeRoot, 0o755, 0, 0))
		f.entry(tid, 0, file(filepath.Join(treeRoot, "f.txt"), 0o644, 0, 0, 1, ""))

		cfg := config.Default()
		cfg.Trees = []config.Tree{{Path: treeRoot}}
		e := New(&store.Store{DB: db}, cfg)
		e.SetLiveStat(func(p string) (*LiveInfo, error) {
			if p == priv {
				return &LiveInfo{Perm: access.Perm{Mode: sIFDIR | 0o700}}, nil
			}
			fi, err := os.Lstat(p)
			if err != nil {
				return nil, &fs.PathError{Op: "lstat", Path: p, Err: err}
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				return &LiveInfo{Perm: access.Perm{Mode: 0o120777}, Symlink: true}, nil
			}
			return &LiveInfo{Perm: access.Perm{Mode: sIFDIR | 0o755}}, nil
		})
		v := &env{e: e, f: f, db: db, cfg: cfg}
		rows, _ := v.must(t, bob, Request{Op: OpFind})
		if len(rows) != tc.want {
			t.Errorf("via %s: bob sees %v, want %d rows", tc.via, paths(rows), tc.want)
		}
		if rows, _ := v.must(t, root, Request{Op: OpFind}); len(rows) != 2 {
			t.Errorf("via %s: root sees %v", tc.via, paths(rows))
		}
	}
}

// Op names are matched exactly; variant spellings are usage errors.
func TestOpNamesMatchedExactly(t *testing.T) {
	v := newEnv(t)
	for _, op := range []string{"Find", "STATUS", " status", "status ", ""} {
		_, _, err := v.exec(t, bob, Request{Op: op})
		var ue *UsageError
		if !errors.As(err, &ue) {
			t.Errorf("op %q: err = %v, want usage error", op, err)
		}
	}
}

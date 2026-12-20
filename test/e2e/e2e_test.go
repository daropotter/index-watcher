//go:build e2e && linux

package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/csv"
	"encoding/json"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/daropotter/index-watcher/internal/hashing"
)

// TestE2E runs the scenarios in order against one daemon; later scenarios
// rely on the state built by earlier ones only where noted.
func TestE2E(t *testing.T) {
	e := theEnv
	t.Run("startup", func(t *testing.T) { testStartup(t, e) })
	t.Run("file operations and history", func(t *testing.T) { testFileOps(t, e) })
	t.Run("queries", func(t *testing.T) { testQueries(t, e) })
	t.Run("output formats", func(t *testing.T) { testOutputFormats(t, e) })
	t.Run("fanotify file operations", func(t *testing.T) { testFanotifyOps(t, e) })
	t.Run("tmpfs offline and online", func(t *testing.T) { testTmpfs(t, e) })
	t.Run("permissions", func(t *testing.T) { testPermissions(t, e) })
	t.Run("config and trees", func(t *testing.T) { testConfigAndTrees(t, e) })
	t.Run("second instance", func(t *testing.T) { testSecondInstance(t, e) })
}

func testStartup(t *testing.T, e *env) {
	e.waitIdle(t)
	rows, err := e.statusRows(nil)
	if err != nil {
		t.Fatal(err)
	}
	ix := roleRow(rows, "indexer")
	if ix["state"] != "running" || ix["hash_algo"] != "xxh3-128" {
		t.Errorf("indexer status: %v", ix)
	}
	if w := roleRow(rows, "watcher"); w["state"] != "running" {
		t.Errorf("watcher status: %v", w)
	}
	for _, tr := range []string{e.plain, e.tmpfs, e.home} {
		if r := treeRow(rows, tr); r == nil || r["state"] != "online" {
			t.Errorf("tree %s: %v", tr, r)
		}
	}
	// The startup scan indexed the file that existed before the daemon.
	if got := e.rows(t, nil, "ls", e.plain); !hasPath(got, filepath.Join(e.plain, "preexisting.txt")) {
		t.Errorf("preexisting file not indexed: %v", paths(got))
	}
	if out := e.ok(t, nil, "version"); !strings.HasPrefix(out, "index-watcher ") {
		t.Errorf("version: %q", out)
	}
}

// The scenario of one file, step by step: every step is indexed before the
// next one so the history shows each state.
func testFileOps(t *testing.T, e *env) {
	docs := filepath.Join(e.plain, "docs")
	a := filepath.Join(docs, "a.txt")
	b := filepath.Join(docs, "b.txt")
	start := time.Now().UTC()

	mkdir(t, docs, 0o755, 0, 0)
	writeFile(t, a, []byte("hello\n"), 0o644, 0, 0)
	e.waitIdle(t)
	appendFile(t, a, []byte("world\n"))
	e.waitIdle(t)
	if err := os.Chmod(a, 0o600); err != nil {
		t.Fatal(err)
	}
	e.waitIdle(t)
	if err := os.Chown(a, aliceUID, aliceUID); err != nil {
		t.Fatal(err)
	}
	e.waitIdle(t)
	if err := unix.Setxattr(a, "user.tag", []byte("blue"), 0); err != nil {
		t.Fatal(err)
	}
	e.waitIdle(t)
	if err := os.Rename(a, b); err != nil {
		t.Fatal(err)
	}
	e.waitIdle(t)
	appendFile(t, b, []byte("more\n"))
	e.waitIdle(t)

	// Directory move with contents.
	dir1 := filepath.Join(e.plain, "dir1")
	writeFile(t, filepath.Join(dir1, "sub", "x1.txt"), []byte("x1\n"), 0o644, 0, 0)
	writeFile(t, filepath.Join(dir1, "sub", "x2.txt"), []byte("x2\n"), 0o644, 0, 0)
	e.waitIdle(t)
	dir2 := filepath.Join(e.plain, "dir2")
	if err := os.Rename(dir1, dir2); err != nil {
		t.Fatal(err)
	}
	e.waitIdle(t)

	// Delete one file and a whole subtree.
	del := filepath.Join(docs, "del.txt")
	writeFile(t, del, []byte("short-lived\n"), 0o644, 0, 0)
	trash := filepath.Join(e.plain, "trash")
	for _, p := range []string{"t1.txt", "deep/t2.txt", "deep/deeper/t3.txt"} {
		writeFile(t, filepath.Join(trash, p), []byte(p), 0o644, 0, 0)
	}
	e.waitIdle(t)
	if err := os.Remove(del); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(trash); err != nil {
		t.Fatal(err)
	}
	// An ignored file never shows up.
	writeFile(t, filepath.Join(docs, ".b.txt.swp"), []byte("swap"), 0o644, 0, 0)
	e.waitIdle(t)
	end := time.Now().UTC()

	// Current state of b.txt.
	rows := e.rows(t, nil, "find", e.plain, "--name", "b.txt", "-f", "path,perms,uid,gid,user,xattr,size,kind")
	if len(rows) != 1 {
		t.Fatalf("find b.txt: %v", rows)
	}
	r := rows[0]
	if r["path"] != b || r["perms"] != "-rw-------" || num(r["uid"]) != aliceUID || r["user"] != "alice" ||
		!strings.Contains(str(r["xattr"]), "user.tag") || num(r["size"]) != int64(len("hello\nworld\nmore\n")) || r["kind"] != "file" {
		t.Errorf("b.txt state: %v", r)
	}
	if got := e.rows(t, nil, "find", e.plain, "--name", "a.txt"); len(got) != 0 {
		t.Errorf("a.txt still live: %v", got)
	}
	if got := e.rows(t, nil, "find", e.plain, "--name", "*.swp", "--deleted"); len(got) != 0 {
		t.Errorf("ignored file indexed: %v", got)
	}

	// History: one entry, versions in order, old name then new name.
	hist := e.rows(t, nil, "history", b, "-f", "version,event,change,path,entry,size")
	if len(hist) < 5 {
		t.Fatalf("history too short: %v", hist)
	}
	entries := map[string]bool{}
	var lastVersion int64 = -1
	moved := false
	changes := ""
	for _, h := range hist {
		if h["entry"] == nil {
			t.Errorf("history row without entry: %v", h)
		}
		entries[str(h["entry"])] = true
		if v := num(h["version"]); v < lastVersion {
			t.Errorf("history out of order: %v", hist)
		} else if v > 0 {
			lastVersion = v
		}
		if h["event"] == "move" {
			moved = true
		}
		switch str(h["path"]) {
		case a:
			if moved {
				t.Errorf("old name after the move: %v", hist)
			}
		case b:
		default:
			t.Errorf("unexpected path in history: %v", h)
		}
		changes += str(h["change"]) + ","
	}
	if len(entries) != 1 {
		t.Errorf("history spans %d entries: %v", len(entries), hist)
	}
	if !moved || str(hist[0]["path"]) != a || str(hist[len(hist)-1]["path"]) != b {
		t.Errorf("history does not show the rename: %v", hist)
	}
	for _, c := range []string{"created", "content", "mode", "owner", "xattr", "name"} {
		if !strings.Contains(changes, c) {
			t.Errorf("history lacks a %q change: %v", c, hist)
		}
	}

	// Directory move: new paths live, old ones gone, same entries.
	got := e.rows(t, nil, "ls", "-R", dir2)
	for _, p := range []string{filepath.Join(dir2, "sub"), filepath.Join(dir2, "sub", "x1.txt"), filepath.Join(dir2, "sub", "x2.txt")} {
		if !hasPath(got, p) {
			t.Errorf("ls -R %s lacks %s: %v", dir2, p, paths(got))
		}
	}
	if got := e.rows(t, nil, "find", e.plain, "--where", "path ~ '"+dir1+"/*'"); len(got) != 0 {
		t.Errorf("old directory paths still live: %v", paths(got))
	}
	if h := e.rows(t, nil, "history", filepath.Join(dir2, "sub", "x1.txt"), "-f", "event,path"); len(h) < 2 ||
		str(h[0]["path"]) != filepath.Join(dir1, "sub", "x1.txt") {
		t.Errorf("x1.txt history does not start under dir1: %v", h)
	}

	// Deletions.
	deleted := e.rows(t, nil, "find", e.plain, "--only-deleted", "-f", "path,status,deleted")
	for _, p := range []string{del, trash, filepath.Join(trash, "deep", "deeper", "t3.txt")} {
		if !hasPath(deleted, p) {
			t.Errorf("--only-deleted lacks %s: %v", p, paths(deleted))
		}
	}
	for _, r := range deleted {
		if r["status"] != "deleted" || r["deleted"] == nil {
			t.Errorf("deleted row: %v", r)
		}
	}
	if hasPath(e.rows(t, nil, "ls", e.plain), trash) {
		t.Error("ls shows the removed trash directory")
	}
	if !hasPath(e.rows(t, nil, "ls", e.plain, "--deleted"), trash) {
		t.Error("ls --deleted does not show the removed trash directory")
	}

	// Changes in the time range, filtered by event type.
	since, until := start.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano)
	moves := e.rows(t, nil, "changes", e.plain, "--since", since, "--until", until, "--event", "move", "-f", "time,event,path,old_path")
	foundFile, foundDir := false, false
	for _, m := range moves {
		if m["event"] != "move" {
			t.Errorf("--event move returned %v", m)
		}
		if m["path"] == b && m["old_path"] == a {
			foundFile = true
		}
		if m["path"] == dir2 && m["old_path"] == dir1 {
			foundDir = true
		}
	}
	if !foundFile || !foundDir {
		t.Errorf("moves in range: %v", moves)
	}
	dels := e.rows(t, nil, "changes", e.plain, "--since", since, "--event", "delete,move")
	if !hasPath(dels, del) || !hasPath(dels, trash) {
		t.Errorf("delete events: %v", paths(dels))
	}
	before := e.rows(t, nil, "changes", e.plain, "--until", start.Add(-time.Second).Format(time.RFC3339Nano), "--event", "move")
	if hasPath(before, b) {
		t.Errorf("--until before the operations returned them: %v", before)
	}
	creates := e.rows(t, nil, "changes", docs, "--since", since, "--event", "create")
	if !hasPath(creates, a) {
		t.Errorf("create of a.txt not in changes: %v", paths(creates))
	}
}

func testQueries(t *testing.T, e *env) {
	dup := make([]byte, 64<<10)
	rand.Read(dup)
	uniq := make([]byte, 64<<10)
	rand.Read(uniq)
	writeFile(t, filepath.Join(e.plain, "dups", "dup1.bin"), dup, 0o644, 0, 0)
	writeFile(t, filepath.Join(e.plain, "dups", "nested", "dup2.bin"), dup, 0o644, 0, 0)
	writeFile(t, filepath.Join(e.plain, "dups", "unique.bin"), uniq, 0o644, 0, 0)
	sizes := filepath.Join(e.plain, "sizes")
	writeFile(t, filepath.Join(sizes, "s1k"), bytes.Repeat([]byte("a"), 1000), 0o644, 0, 0)
	writeFile(t, filepath.Join(sizes, "s10k"), bytes.Repeat([]byte("b"), 10000), 0o644, 0, 0)
	writeFile(t, filepath.Join(sizes, "s100k"), bytes.Repeat([]byte("c"), 100000), 0o644, 0, 0)
	pic := filepath.Join(e.plain, "pics", "pic.png")
	writeFile(t, pic, pngBytes(t, 64, 48), 0o644, 0, 0)
	e.waitIdle(t)

	// --where combinations.
	check := func(name string, got []Row, want ...string) {
		t.Helper()
		slices.Sort(want)
		if p := paths(got); !slices.Equal(p, want) {
			t.Errorf("%s:\n got %v\nwant %v", name, p, want)
		}
	}
	s := func(n string) string { return filepath.Join(sizes, n) }
	check("where name+size", e.rows(t, nil, "find", sizes, "--type", "file", "--where", "name ~ 's*k' and size >= 10000"), s("s10k"), s("s100k"))
	check("where or/not", e.rows(t, nil, "find", sizes, "--type", "file", "--where", "not (size > 5000) or name = s100k"), s("s1k"), s("s100k"))
	check("where in", e.rows(t, nil, "find", sizes, "--type", "file", "--where", "name in (s1k, 's10k')"), s("s1k"), s("s10k"))
	check("where between", e.rows(t, nil, "find", sizes, "--type", "file", "--where", "size between 1KB and 10KB"), s("s1k"), s("s10k"))
	check("where regex", e.rows(t, nil, "find", sizes, "--type", "file", "--where", "name =~ '^s1[0]+k$'"), s("s10k"), s("s100k"))
	check("ext + type", e.rows(t, nil, "find", e.plain, "--ext", "bin", "--type", "f"),
		filepath.Join(e.plain, "dups", "dup1.bin"), filepath.Join(e.plain, "dups", "nested", "dup2.bin"), filepath.Join(e.plain, "dups", "unique.bin"))
	check("dirs", e.rows(t, nil, "find", filepath.Join(e.plain, "dups"), "--type", "dir"),
		filepath.Join(e.plain, "dups"), filepath.Join(e.plain, "dups", "nested"))
	check("where + shortcut", e.rows(t, nil, "find", e.plain, "--where", "size > 50K", "--ext", "bin", "--name", "dup*"),
		filepath.Join(e.plain, "dups", "dup1.bin"), filepath.Join(e.plain, "dups", "nested", "dup2.bin"))
	check("modified since", e.rows(t, nil, "find", sizes, "--type", "file", "--since", "1h"), s("s1k"), s("s10k"), s("s100k"))
	check("modified until past", e.rows(t, nil, "find", sizes, "--type", "file", "--until", "2001-01-01"))

	// Size ranges.
	check("size range", e.rows(t, nil, "find", sizes, "--type", "file", "--size", "5K..50K"), s("s10k"))
	check("size open end", e.rows(t, nil, "find", sizes, "--type", "file", "--size", "50K.."), s("s100k"))
	check("size open start", e.rows(t, nil, "find", sizes, "--type", "file", "--size", "..1000"), s("s1k"))
	check("min/max size", e.rows(t, nil, "find", sizes, "--type", "file", "--min-size", "1000", "--max-size", "10000"), s("s1k"), s("s10k"))
	check("sort+limit", e.rows(t, nil, "find", sizes, "--type", "file", "--sort", "-size", "--limit", "1"), s("s100k"))

	// Duplicates.
	drows := e.rows(t, nil, "dupes", e.plain, "-f", "group,size,hash,path")
	check("dupes", drows, filepath.Join(e.plain, "dups", "dup1.bin"), filepath.Join(e.plain, "dups", "nested", "dup2.bin"))
	if len(drows) == 2 && str(drows[0]["group"]) != str(drows[1]["group"]) {
		t.Errorf("dupes in different groups: %v", drows)
	}

	// Hash lookup by value and by local file.
	want, err := hashing.HashReader("xxh3-128", bytes.NewReader(dup))
	if err != nil {
		t.Fatal(err)
	}
	hrows := e.rows(t, nil, "find", filepath.Join(e.plain, "dups"), "--name", "dup1.bin", "-f", "path,hash,hash_algo")
	if len(hrows) != 1 || hrows[0]["hash"] != want || hrows[0]["hash_algo"] != "xxh3-128" {
		t.Fatalf("stored hash %v, want %s", hrows, want)
	}
	check("hash HASH", e.rows(t, nil, "hash", want),
		filepath.Join(e.plain, "dups", "dup1.bin"), filepath.Join(e.plain, "dups", "nested", "dup2.bin"))
	check("hash --file", e.rows(t, nil, "hash", "--file", filepath.Join(e.plain, "dups", "dup1.bin")),
		filepath.Join(e.plain, "dups", "dup1.bin"), filepath.Join(e.plain, "dups", "nested", "dup2.bin"))
	check("find --hash", e.rows(t, nil, "find", "--hash", strings.ToUpper(want)),
		filepath.Join(e.plain, "dups", "dup1.bin"), filepath.Join(e.plain, "dups", "nested", "dup2.bin"))

	// Thumbnail extraction.
	out := filepath.Join(e.base, "thumb-out.jpg")
	e.ok(t, nil, "thumb", pic, "-o", out)
	f, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(f)
	f.Close()
	if err != nil {
		t.Fatalf("thumbnail is not a JPEG: %v", err)
	}
	if b := img.Bounds(); b.Dx() != 32 || b.Dy() != 24 {
		t.Errorf("thumbnail size %v, want 32x24", b)
	}
	if _, errOut, code := e.run(nil, "thumb", pic, "-o", out); code == 0 || !strings.Contains(errOut, "exists") {
		t.Errorf("thumb overwrote without --force: %d %s", code, errOut)
	}
	e.ok(t, nil, "thumb", pic, "-o", out, "--force")
	if r := e.rows(t, nil, "find", pic, "-f", "path,thumb"); len(r) != 1 || r[0]["thumb"] != true {
		t.Errorf("thumb field: %v", r)
	}
}

func testOutputFormats(t *testing.T, e *env) {
	dir := filepath.Join(e.plain, "dups")
	for _, format := range []string{"default", "table", "tree", "tsv"} {
		if out := e.ok(t, nil, "find", dir, "-o", format); strings.TrimSpace(out) == "" {
			t.Errorf("-o %s: empty output", format)
		}
	}
	tree := e.ok(t, nil, "ls", "-R", dir, "-o", "tree")
	if !strings.Contains(tree, "──") || !strings.Contains(tree, "dup2.bin") {
		t.Errorf("tree output:\n%s", tree)
	}
	recs, err := csv.NewReader(strings.NewReader(e.ok(t, nil, "find", dir, "-o", "csv", "-f", "path,size"))).ReadAll()
	if err != nil || len(recs) < 2 || !slices.Equal(recs[0], []string{"path", "size"}) {
		t.Errorf("csv: %v %v", recs, err)
	}
	if recs, _ := csv.NewReader(strings.NewReader(e.ok(t, nil, "find", dir, "-o", "csv", "--no-header", "-f", "path"))).ReadAll(); len(recs) == 0 || recs[0][0] == "path" {
		t.Errorf("csv --no-header: %v", recs)
	}
	nd := strings.Split(strings.TrimSpace(e.ok(t, nil, "find", dir, "-o", "ndjson")), "\n")
	for _, line := range nd {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Errorf("ndjson line %q: %v", line, err)
		}
	}
	if len(nd) < 4 {
		t.Errorf("ndjson: %d lines", len(nd))
	}
	tmpl := e.ok(t, nil, "find", dir, "--type", "f", "--template", "{{.name}}|{{.size}}")
	if !strings.Contains(tmpl, "dup1.bin|") || !strings.Contains(tmpl, "unique.bin|") {
		t.Errorf("template: %q", tmpl)
	}
	tsv := e.ok(t, nil, "find", dir, "-o", "tsv", "-f", "name,size", "--size-format", "bytes")
	if !strings.Contains(tsv, "unique.bin\t65536") {
		t.Errorf("tsv bytes: %q", tsv)
	}
	if out := e.ok(t, nil, "find", dir, "-o", "json", "--date-format", "unix", "-f", "path,modified"); !strings.Contains(out, "modified") {
		t.Errorf("json unix dates: %q", out)
	}
	if out := e.ok(t, nil, "status"); !strings.Contains(out, "indexer") || !strings.Contains(out, e.plain) {
		t.Errorf("status text: %q", out)
	}
	if out := e.ok(t, nil, "tree", "list"); !strings.Contains(out, e.tmpfs) {
		t.Errorf("tree list: %q", out)
	}
}

// testFanotifyOps repeats the core operations on the tmpfs tree, which uses
// the fanotify backend (the container's overlay filesystem does not support
// file handles, so the plain tree falls back to inotify).
func testFanotifyOps(t *testing.T, e *env) {
	rows, err := e.statusRows(nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := treeRow(rows, e.tmpfs); str(r["backend"]) != "fanotify" {
		t.Logf("note: tmpfs tree backend is %q, not fanotify", str(r["backend"]))
	}
	ops := filepath.Join(e.tmpfs, "ops")
	a := filepath.Join(ops, "a.txt")
	b := filepath.Join(ops, "b.txt")
	mkdir(t, ops, 0o755, 0, 0)
	e.waitIdle(t)
	writeFile(t, a, []byte("v1\n"), 0o644, 0, 0)
	e.waitIdle(t)
	if err := os.Chmod(a, 0o640); err != nil {
		t.Fatal(err)
	}
	e.waitIdle(t)
	if err := os.Rename(a, b); err != nil {
		t.Fatal(err)
	}
	e.waitIdle(t)
	appendFile(t, b, []byte("v2\n"))
	e.waitIdle(t)
	hist := e.rows(t, nil, "history", b, "-f", "version,event,change,path,entry")
	entries := map[string]bool{}
	for _, h := range hist {
		if h["entry"] == nil {
			t.Errorf("history row without entry: %v", h)
		}
		entries[str(h["entry"])] = true
	}
	if len(entries) != 1 || len(hist) < 3 || str(hist[0]["path"]) != a || str(hist[len(hist)-1]["path"]) != b {
		t.Errorf("fanotify history: %v", hist)
	}
	if r := e.rows(t, nil, "find", ops, "--name", "b.txt", "-f", "path,perms,size"); len(r) != 1 ||
		r[0]["perms"] != "-rw-r-----" || num(r[0]["size"]) != 6 {
		t.Errorf("b.txt state: %v", r)
	}

	// Directory move and recursive delete.
	src := filepath.Join(ops, "src")
	writeFile(t, filepath.Join(src, "deep", "f.txt"), []byte("f\n"), 0o644, 0, 0)
	e.waitIdle(t)
	dst := filepath.Join(ops, "dst")
	if err := os.Rename(src, dst); err != nil {
		t.Fatal(err)
	}
	e.waitIdle(t)
	if got := e.rows(t, nil, "ls", "-R", ops); !hasPath(got, filepath.Join(dst, "deep", "f.txt")) || hasPath(got, filepath.Join(src, "deep", "f.txt")) {
		t.Errorf("after directory move: %v", paths(got))
	}
	if err := os.RemoveAll(dst); err != nil {
		t.Fatal(err)
	}
	e.waitIdle(t)
	del := paths(e.rows(t, nil, "find", ops, "--only-deleted"))
	for _, p := range []string{dst, filepath.Join(dst, "deep"), filepath.Join(dst, "deep", "f.txt")} {
		if !slices.Contains(del, p) {
			t.Errorf("not marked deleted: %s (deleted: %v)", p, del)
		}
	}
	if got := e.rows(t, nil, "ls", "-R", ops); hasPath(got, dst) {
		t.Errorf("removed directory still live: %v", paths(got))
	}
}

func testTmpfs(t *testing.T, e *env) {
	f1 := filepath.Join(e.tmpfs, "f1.txt")
	f2 := filepath.Join(e.tmpfs, "d", "f2.txt")
	writeFile(t, f1, []byte("one\n"), 0o644, 0, 0)
	writeFile(t, f2, []byte("two\n"), 0o644, 0, 0)
	e.waitIdle(t)
	if got := e.rows(t, nil, "ls", "-R", e.tmpfs); !hasPath(got, f1) || !hasPath(got, f2) {
		t.Fatalf("tmpfs files not indexed: %v", paths(got))
	}
	f2History := e.rows(t, nil, "history", f2, "-f", "version,event,change")

	// Unmount: the tree goes offline and nothing is recorded as deleted.
	deletedBefore := paths(e.rows(t, nil, "find", e.tmpfs, "--only-deleted"))
	offlineAt := time.Now().UTC()
	if err := e.unbindTmpfs(); err != nil {
		t.Fatal(err)
	}
	e.waitTreeState(t, e.tmpfs, "offline")
	e.waitIdle(t)
	// An explicit rescan of an offline tree must not delete anything either.
	e.run(nil, "rescan", e.tmpfs)
	e.waitIdle(t)
	if got := paths(e.rows(t, nil, "find", e.tmpfs, "--only-deleted")); !slices.Equal(got, deletedBefore) {
		t.Errorf("entries marked deleted after unmount: %v (before: %v)", got, deletedBefore)
	}
	if got := e.rows(t, nil, "changes", e.tmpfs, "--since", offlineAt.Format(time.RFC3339Nano), "--event", "delete,move"); len(got) != 0 {
		t.Errorf("delete/move events after unmount: %v", got)
	}
	if got := e.rows(t, nil, "ls", "-R", e.tmpfs); !hasPath(got, f1) || !hasPath(got, f2) {
		t.Errorf("entries not live while offline: %v", paths(got))
	}
	if got := e.rows(t, nil, "changes", e.tmpfs, "--since", offlineAt.Format(time.RFC3339Nano), "--event", "tree_offline"); len(got) == 0 {
		t.Error("no tree_offline event recorded")
	}

	// While offline the content changes behind the mount.
	if err := os.Remove(filepath.Join(e.tmpfsStore, "f1.txt")); err != nil {
		t.Fatal(err)
	}
	f3 := filepath.Join(e.tmpfs, "f3.txt")
	writeFile(t, filepath.Join(e.tmpfsStore, "f3.txt"), []byte("three\n"), 0o644, 0, 0)

	// Remount + rescan: online again and consistent with the filesystem.
	if err := e.bindTmpfs(); err != nil {
		t.Fatal(err)
	}
	e.waitTreeState(t, e.tmpfs, "online")
	e.ok(t, nil, "rescan", e.tmpfs)
	e.waitIdle(t)
	live := e.rows(t, nil, "ls", "-R", e.tmpfs)
	if hasPath(live, f1) || !hasPath(live, f2) || !hasPath(live, f3) {
		t.Errorf("after remount: live %v", paths(live))
	}
	wantDeleted := append(slices.Clone(deletedBefore), f1)
	slices.Sort(wantDeleted)
	if del := paths(e.rows(t, nil, "find", e.tmpfs, "--only-deleted")); !slices.Equal(del, wantDeleted) {
		t.Errorf("after remount: deleted %v, want %v", del, wantDeleted)
	}
	if h := e.rows(t, nil, "history", f2, "-f", "version,event,change"); len(h) != len(f2History) {
		t.Errorf("f2 history changed across the remount:\nbefore %v\nafter  %v", f2History, h)
	}
}

func testPermissions(t *testing.T, e *env) {
	h := e.home
	priv := filepath.Join(h, "alice")         // 0700 alice
	shared := filepath.Join(h, "alice-share") // 0750 alice:shared
	pub := filepath.Join(h, "pub")            // 0755 alice
	acl := filepath.Join(h, "acl")            // 0700 alice + ACL user:bob:r-x
	mkdir(t, priv, 0o700, aliceUID, aliceUID)
	mkdir(t, shared, 0o750, aliceUID, sharedGID)
	mkdir(t, pub, 0o755, aliceUID, aliceUID)
	mkdir(t, acl, 0o700, aliceUID, aliceUID)

	dupContent := []byte("same content in three places\n")
	writeFile(t, filepath.Join(priv, "private.txt"), []byte("alice's diary\n"), 0o644, aliceUID, aliceUID)
	writeFile(t, filepath.Join(priv, "dup.dat"), dupContent, 0o644, aliceUID, aliceUID)
	writeFile(t, filepath.Join(priv, "p.png"), pngBytes(t, 40, 40), 0o644, aliceUID, aliceUID)
	writeFile(t, filepath.Join(shared, "s.txt"), []byte("shared notes\n"), 0o644, aliceUID, sharedGID)
	writeFile(t, filepath.Join(shared, "secret.txt"), []byte("top secret\n"), 0o600, aliceUID, aliceUID)
	writeFile(t, filepath.Join(pub, "pub.txt"), []byte("public\n"), 0o644, aliceUID, aliceUID)
	writeFile(t, filepath.Join(pub, "dup.dat"), dupContent, 0o644, aliceUID, aliceUID)
	writeFile(t, filepath.Join(pub, "dup-copy.dat"), dupContent, 0o644, aliceUID, aliceUID)
	writeFile(t, filepath.Join(acl, "a.txt"), []byte("acl readable\n"), 0o644, aliceUID, aliceUID)
	blob := aclBlob(
		aclEntry{aclUserObj, 7, aclNoID},
		aclEntry{aclUser, 5, bobUID},
		aclEntry{aclGroupObj, 0, aclNoID},
		aclEntry{aclMask, 5, aclNoID},
		aclEntry{aclOther, 0, aclNoID},
	)
	if err := unix.Setxattr(acl, "system.posix_acl_access", blob, 0); err != nil {
		t.Fatalf("set ACL: %v", err)
	}
	e.waitIdle(t)

	hashes := map[string]string{}
	for _, r := range e.rows(t, nil, "find", h, "--type", "f", "-f", "path,hash") {
		hashes[str(r["path"])] = str(r["hash"])
	}
	secretHash := hashes[filepath.Join(shared, "secret.txt")]
	privHash := hashes[filepath.Join(priv, "private.txt")]
	if secretHash == "" || privHash == "" {
		t.Fatalf("root does not see hashes: %v", hashes)
	}

	// Visibility.
	bobSees := paths(e.rows(t, bob, "find", h))
	for _, p := range []string{filepath.Join(priv, "private.txt"), filepath.Join(priv, "dup.dat")} {
		if slices.Contains(bobSees, p) {
			t.Errorf("bob sees %s inside alice's private directory", p)
		}
	}
	for _, p := range []string{priv, shared, filepath.Join(shared, "s.txt"), filepath.Join(shared, "secret.txt"),
		filepath.Join(pub, "pub.txt"), filepath.Join(acl, "a.txt")} {
		if !slices.Contains(bobSees, p) {
			t.Errorf("bob does not see %s: %v", p, bobSees)
		}
	}
	if got := e.rows(t, bob, "ls", priv); len(got) != 0 {
		t.Errorf("bob lists alice's private directory: %v", paths(got))
	}
	if got := e.rows(t, alice, "ls", priv); !hasPath(got, filepath.Join(priv, "private.txt")) {
		t.Errorf("alice cannot list her own directory: %v", paths(got))
	}
	// A hidden file is reported exactly like a path the index does not know
	// (exit 1, no rows), so the answer reveals nothing.
	hidden, nonexistent := filepath.Join(priv, "private.txt"), filepath.Join(priv, "no-such-file.txt")
	out, errOut, code := e.run(bob, "history", hidden, "-o", "json")
	_, errNone, codeNone := e.run(bob, "history", nonexistent, "-o", "json")
	if strings.TrimSpace(out) != "[]" || code != 1 || codeNone != 1 ||
		strings.ReplaceAll(errOut, hidden, "P") != strings.ReplaceAll(errNone, nonexistent, "P") {
		t.Errorf("bob's history of alice's private file: exit %d, stdout %q, stderr %q (nonexistent: exit %d, %q)",
			code, out, errOut, codeNone, errNone)
	}

	// Content: hashes only of readable files; content filters drop rows.
	bobHashes := map[string]any{}
	for _, r := range e.rows(t, bob, "find", h, "--type", "f", "-f", "path,size") {
		bobHashes[str(r["path"])] = r["size"]
	}
	if _, ok := bobHashes[filepath.Join(shared, "secret.txt")]; !ok {
		t.Error("bob does not see the metadata of secret.txt")
	}
	withHash := e.rows(t, bob, "find", h, "--type", "f", "-f", "path,hash")
	if hasPath(withHash, filepath.Join(shared, "secret.txt")) {
		t.Error("bob gets a row with the hash of secret.txt")
	}
	if r := rowFor(withHash, filepath.Join(pub, "pub.txt")); r == nil || r["hash"] != hashes[filepath.Join(pub, "pub.txt")] {
		t.Errorf("bob does not get the hash of pub.txt: %v", r)
	}
	if r := rowFor(withHash, filepath.Join(acl, "a.txt")); r == nil || r["hash"] == nil {
		t.Errorf("bob does not get the hash of the ACL-readable file: %v", r)
	}
	if got := e.rows(t, bob, "hash", secretHash); len(got) != 0 {
		t.Errorf("bob can probe the hash of secret.txt: %v", got)
	}
	if got := e.rows(t, bob, "find", "--hash", secretHash); len(got) != 0 {
		t.Errorf("bob can probe via --hash: %v", got)
	}
	if got := e.rows(t, bob, "hash", privHash); len(got) != 0 {
		t.Errorf("bob can probe the hash of alice's private file: %v", got)
	}
	if got := e.rows(t, alice, "hash", secretHash); !hasPath(got, filepath.Join(shared, "secret.txt")) {
		t.Errorf("alice cannot look up her own file: %v", got)
	}
	// A user without the shared group sees nothing inside alice-share.
	carol := &who{name: "carol", uid: 1004, gid: 1004}
	for _, p := range paths(e.rows(t, carol, "find", h)) {
		if strings.HasPrefix(p, shared+"/") || strings.HasPrefix(p, acl+"/") || strings.HasPrefix(p, priv+"/") {
			t.Errorf("carol sees %s", p)
		}
	}

	// Duplicates: groups count visible members only.
	rootDupes := e.rows(t, nil, "dupes", h)
	if len(rootDupes) != 3 {
		t.Errorf("root dupes: %v", paths(rootDupes))
	}
	bobDupes := e.rows(t, bob, "dupes", h)
	if !slices.Equal(paths(bobDupes), []string{filepath.Join(pub, "dup-copy.dat"), filepath.Join(pub, "dup.dat")}) {
		t.Errorf("bob dupes: %v", paths(bobDupes))
	}

	// Thumbnails are content.
	if out, _, code := e.run(bob, "thumb", filepath.Join(priv, "p.png"), "-o", "-"); code == 0 || out != "" {
		t.Error("bob extracted the thumbnail of alice's private image")
	}
	if out, errOut, code := e.run(alice, "thumb", filepath.Join(priv, "p.png"), "-o", "-"); code != 0 || len(out) == 0 {
		t.Errorf("alice cannot extract her thumbnail: %d %s", code, errOut)
	}

	// Status works for users; admin operations do not.
	rows, err := e.statusRows(bob)
	if err != nil {
		t.Fatal(err)
	}
	if roleRow(rows, "indexer")["hash_algo"] != "xxh3-128" {
		t.Errorf("bob status: %v", rows)
	}
	if out := e.ok(t, bob, "hash", "--file", filepath.Join(pub, "pub.txt"), "-f", "path"); !strings.Contains(out, "pub.txt") {
		t.Errorf("bob hash --file: %q", out)
	}
	for _, args := range [][]string{{"rescan"}, {"prune", "--before", "2000-01-01"}, {"tree", "reset-mount", e.tmpfs}} {
		if _, errOut, code := e.run(bob, args...); code == 0 || !strings.Contains(errOut, "permission denied") {
			t.Errorf("bob %v: exit %d %s", args, code, errOut)
		}
	}
	if _, errOut, code := e.run(bob, "--direct", "find"); code != 2 || !strings.Contains(errOut, "root") {
		t.Errorf("bob --direct: exit %d %s", code, errOut)
	}
	if _, _, code := e.run(bob, "--config", e.cfgPath, "config", "show"); code == 0 {
		t.Error("bob can read the configuration")
	}
	if _, _, code := e.run(bob, "--config", e.cfgPath, "tree", "add", pub); code == 0 {
		t.Error("bob can add a tree")
	}
}

func testConfigAndTrees(t *testing.T, e *env) {
	if out := e.ok(t, nil, "config", "get", "hash.algorithm"); strings.TrimSpace(out) != "xxh3-128" {
		t.Errorf("config get: %q", out)
	}
	extra := filepath.Join(e.base, "extra")
	mkdir(t, extra, 0o755, 0, 0)
	writeFile(t, filepath.Join(extra, "e.txt"), []byte("extra\n"), 0o644, 0, 0)
	out := e.ok(t, nil, "tree", "add", extra)
	if !strings.Contains(out, "reloaded") {
		t.Errorf("tree add did not reload the daemon: %q", out)
	}
	e.waitTreeState(t, extra, "online")
	e.waitIdle(t)
	if got := e.rows(t, nil, "ls", extra); !hasPath(got, filepath.Join(extra, "e.txt")) {
		t.Errorf("new tree not indexed: %v", paths(got))
	}
	if _, errOut, code := e.run(nil, "tree", "add", filepath.Join(extra, "nested")); code == 0 {
		t.Errorf("nested tree accepted: %s", errOut)
	}
	e.ok(t, nil, "tree", "remove", extra)
	rows, err := e.statusRows(nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := treeRow(rows, extra); r != nil && r["state"] != "removed" {
		t.Errorf("removed tree status: %v", r)
	}
	// --direct reads the database in-process.
	if got := e.rows(t, nil, "--direct", "find", e.plain, "--name", "b.txt"); len(got) != 1 {
		t.Errorf("--direct find: %v", got)
	}
}

func testSecondInstance(t *testing.T, e *env) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, e.bin, "daemon", "--config", e.cfgPath)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("second daemon instance started: %s", out)
	}
	if ctx.Err() != nil {
		t.Fatalf("second instance did not exit: %s", out)
	}
	if !strings.Contains(string(out), "another instance") {
		t.Errorf("second instance error: %s", out)
	}
	// The first daemon is unaffected.
	if _, err := e.statusRows(nil); err != nil {
		t.Errorf("daemon broken after second instance attempt: %v", err)
	}
}

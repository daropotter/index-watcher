package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/daropotter/index-watcher/internal/access"
	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/model"
)

func eqPaths(t *testing.T, what string, got []Row, want ...string) {
	t.Helper()
	if g := paths(got); !slices.Equal(g, want) {
		t.Errorf("%s:\n got  %q\n want %q", what, g, want)
	}
}

var (
	allLive = []string{
		"/data", "/data/alice", "/data/alice/secret.txt", "/data/pub", "/data/pub/a.txt", "/data/pub/acl.txt",
		"/data/pub/b.txt", "/data/pub/c.txt", "/data/pub/doc.txt", "/data/pub/hidden.txt", "/data/pub/sub",
		"/data/pub/sub/x.txt", "/data/shared", "/data/shared/private.txt", "/data/shared/report.txt",
		"/root/vault", "/root/vault/v.txt",
	}
	bobLive = []string{
		"/data", "/data/alice", "/data/pub", "/data/pub/a.txt", "/data/pub/acl.txt", "/data/pub/b.txt",
		"/data/pub/c.txt", "/data/pub/doc.txt", "/data/pub/hidden.txt", "/data/pub/sub",
		"/data/shared", "/data/shared/private.txt", "/data/shared/report.txt",
	}
	carolLive = []string{
		"/data", "/data/alice", "/data/pub", "/data/pub/a.txt", "/data/pub/acl.txt", "/data/pub/b.txt",
		"/data/pub/c.txt", "/data/pub/doc.txt", "/data/pub/hidden.txt", "/data/pub/sub", "/data/shared",
	}
)

func TestFindVisibility(t *testing.T) {
	v := newEnv(t)
	for _, tc := range []struct {
		name string
		c    access.Creds
		want []string
	}{
		{"root", root, allLive},
		{"bob", bob, bobLive},
		{"carol", carol, carolLive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, _ := v.must(t, tc.c, Request{Op: OpFind})
			eqPaths(t, "find", rows, tc.want...)
			if len(rows) > 0 {
				r := rows[0]
				if len(r) != 4 || r["perms"] != "drwxr-xr-x" || r["size"] != int64(4096) || r["modified"] != t0 {
					t.Errorf("default fields: %#v", r)
				}
			}
		})
	}
}

func TestContentFieldsDropRows(t *testing.T) {
	v := newEnv(t)
	rows, _ := v.must(t, bob, Request{Op: OpFind, Fields: []string{"path", "hash"}})
	eqPaths(t, "bob find path,hash", rows,
		"/data", "/data/pub", "/data/pub/a.txt", "/data/pub/b.txt", "/data/pub/c.txt", "/data/shared", "/data/shared/report.txt")
	for _, r := range rows {
		if r["path"] == "/data/pub/a.txt" && r["hash"] != h2 {
			t.Errorf("a.txt hash = %v", r["hash"])
		}
		if r["path"] == "/data" && r["hash"] != nil {
			t.Errorf("dir hash = %v, want nil", r["hash"])
		}
	}

	// Sorting by a content field also counts as a reference.
	rows, _ = v.must(t, bob, Request{Op: OpFind, Expr: "kind = f", Sort: []string{"hash_algo", "path"}})
	eqPaths(t, "bob sort by hash_algo", rows,
		"/data/pub/a.txt", "/data/pub/b.txt", "/data/pub/c.txt", "/data/shared/report.txt")

	// Carol reads acl.txt through her named ACL entry.
	rows, _ = v.must(t, carol, Request{Op: OpFind, Expr: "kind = f", Fields: []string{"path", "hash"}})
	eqPaths(t, "carol path,hash", rows, "/data/pub/a.txt", "/data/pub/acl.txt", "/data/pub/b.txt", "/data/pub/c.txt")
}

func TestHashProbingBlocked(t *testing.T) {
	v := newEnv(t)
	for _, tc := range []struct {
		c    access.Creds
		want []string
	}{
		{root, []string{"/data/pub/acl.txt", "/data/pub/hidden.txt"}},
		{alice, []string{"/data/pub/acl.txt", "/data/pub/hidden.txt"}},
		{carol, []string{"/data/pub/acl.txt"}},
		{bob, nil},
	} {
		rows, _ := v.must(t, tc.c, Request{Op: OpHash, Hash: h3})
		eqPaths(t, fmt.Sprintf("hash op uid %d", tc.c.UID), rows, tc.want...)
		rows, _ = v.must(t, tc.c, Request{Op: OpFind, Expr: "hash = " + h3, Fields: []string{"path"}})
		eqPaths(t, fmt.Sprintf("hash expr uid %d", tc.c.UID), rows, tc.want...)
	}
	// h4 lives in alice's private directory and the root-only tree.
	rows, _ := v.must(t, bob, Request{Op: OpHash, Hash: strings.ToUpper(h4)})
	eqPaths(t, "bob h4", rows)
	rows, _ = v.must(t, root, Request{Op: OpHash, Hash: h4})
	eqPaths(t, "root h4", rows, "/data/alice/secret.txt", "/data/pub/sub/x.txt", "/root/vault/v.txt")
	if f := rows[0]; f["hash"] != h4 || f["size"] != int64(50) || len(f) != 4 {
		t.Errorf("hash row %#v", f)
	}
}

func TestHashPrefix(t *testing.T) {
	v := newEnv(t)
	rows, sum := v.must(t, root, Request{Op: OpHash, Hash: "33333333"})
	eqPaths(t, "prefix", rows, "/data/pub/acl.txt", "/data/pub/hidden.txt")
	if sum.Message == "" {
		t.Error("prefix match should be reported in the summary")
	}
	rows, _ = v.must(t, root, Request{Op: OpHash, Hash: "3333333"})
	eqPaths(t, "short prefix", rows)
	rows, _ = v.must(t, bob, Request{Op: OpHash, Hash: "33333333"})
	eqPaths(t, "bob prefix", rows)
	if _, _, err := v.exec(t, root, Request{Op: OpHash, Hash: "xyz"}); err == nil {
		t.Error("invalid hash accepted")
	}
}

func groupsOf(rows []Row) [][]string {
	var out [][]string
	last := int64(-1)
	for _, r := range rows {
		g := r["group"].(int64)
		if g != last {
			out = append(out, nil)
			last = g
		}
		out[len(out)-1] = append(out[len(out)-1], r["path"].(string))
	}
	return out
}

func TestDupes(t *testing.T) {
	v := newEnv(t)
	tests := []struct {
		name string
		c    access.Creds
		req  Request
		want [][]string
	}{
		{"root by hash", root, Request{Op: OpDupes}, [][]string{
			{"/data/pub/c.txt", "/data/shared/private.txt", "/data/shared/report.txt"},
			{"/data/pub/a.txt", "/data/pub/b.txt"},
			{"/data/pub/acl.txt", "/data/pub/hidden.txt"},
		}},
		{"bob: unreadable member removed", bob, Request{Op: OpDupes}, [][]string{
			{"/data/pub/c.txt", "/data/shared/report.txt"},
			{"/data/pub/a.txt", "/data/pub/b.txt"},
		}},
		{"carol: groups need two visible members", carol, Request{Op: OpDupes}, [][]string{
			{"/data/pub/a.txt", "/data/pub/b.txt"},
		}},
		{"carol by size", carol, Request{Op: OpDupes, DupesBy: []string{"size"}}, [][]string{
			{"/data/pub/a.txt", "/data/pub/b.txt"},
			{"/data/pub/acl.txt", "/data/pub/hidden.txt"},
		}},
		{"limit counts groups", root, Request{Op: OpDupes, Limit: 2}, [][]string{
			{"/data/pub/c.txt", "/data/shared/private.txt", "/data/shared/report.txt"},
			{"/data/pub/a.txt", "/data/pub/b.txt"},
		}},
		{"subtree", root, Request{Op: OpDupes, Path: "/data/pub"}, [][]string{
			{"/data/pub/a.txt", "/data/pub/b.txt"},
			{"/data/pub/acl.txt", "/data/pub/hidden.txt"},
		}},
		{"deleted included", root, Request{Op: OpDupes, Path: "/data/pub", Deleted: "include", DupesBy: []string{"hash"}}, [][]string{
			{"/data/pub/a.txt", "/data/pub/b.txt", "/data/pub/doc.txt", "/data/pub/old.txt"},
			{"/data/pub/acl.txt", "/data/pub/hidden.txt"},
		}},
		{"by name", root, Request{Op: OpDupes, DupesBy: []string{"ext"}, Expr: "size < 100"}, [][]string{
			{"/data/alice/secret.txt", "/data/pub/doc.txt", "/data/pub/sub/x.txt", "/root/vault/v.txt"},
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rows, sum := v.must(t, tc.c, tc.req)
			got := groupsOf(rows)
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("groups:\n got  %q\n want %q", got, tc.want)
			}
			if sum.Groups != len(tc.want) {
				t.Errorf("summary groups = %d, want %d", sum.Groups, len(tc.want))
			}
		})
	}

	// Without hash criteria, content fields of unreadable members are nulled.
	rows, _ := v.must(t, carol, Request{Op: OpDupes, DupesBy: []string{"size"}})
	for _, r := range rows {
		want := any(nil)
		switch r["path"] {
		case "/data/pub/acl.txt":
			want = h3
		case "/data/pub/a.txt", "/data/pub/b.txt":
			want = h2
		}
		if r["hash"] != want {
			t.Errorf("%v hash = %v, want %v", r["path"], r["hash"], want)
		}
	}

	if _, _, err := v.exec(t, root, Request{Op: OpDupes, DupesBy: []string{"mode"}}); err == nil {
		t.Error("invalid dupes criterion accepted")
	}
}

func TestLimitAfterFiltering(t *testing.T) {
	v := newEnv(t)
	rows, _ := v.must(t, root, Request{Op: OpFind, Expr: "kind = f", Limit: 3})
	eqPaths(t, "root", rows, "/data/alice/secret.txt", "/data/pub/a.txt", "/data/pub/acl.txt")
	rows, sum := v.must(t, bob, Request{Op: OpFind, Expr: "kind = f", Limit: 3})
	eqPaths(t, "bob", rows, "/data/pub/a.txt", "/data/pub/acl.txt", "/data/pub/b.txt")
	if sum.Count != 3 {
		t.Errorf("count = %d", sum.Count)
	}
}

func TestExpressionsAndSort(t *testing.T) {
	v := newEnv(t)
	tests := []struct {
		req  Request
		c    access.Creds
		want []string
	}{
		{Request{Expr: "ext = txt and size > 250 and kind = f"}, root,
			[]string{"/data/pub/a.txt", "/data/pub/b.txt", "/data/pub/c.txt", "/data/shared/private.txt", "/data/shared/report.txt"}},
		{Request{Expr: "kind = file and size >= 200", Sort: []string{"-size", "path"}}, root,
			[]string{"/data/pub/c.txt", "/data/shared/private.txt", "/data/shared/report.txt", "/data/pub/a.txt",
				"/data/pub/b.txt", "/data/pub/acl.txt", "/data/pub/hidden.txt"}},
		{Request{Expr: "uid = 1001"}, root, []string{"/data/pub/a.txt"}},
		{Request{Expr: "perms = -rw-------"}, root, []string{"/data/pub/doc.txt", "/data/pub/hidden.txt", "/data/shared/private.txt"}},
		{Request{Expr: "mode = 0600"}, root, []string{"/data/pub/doc.txt", "/data/pub/hidden.txt", "/data/shared/private.txt"}},
		{Request{Expr: "thumb = true"}, root, []string{"/data/pub/a.txt", "/data/pub/hidden.txt"}},
		{Request{Expr: "thumb = true"}, bob, []string{"/data/pub/a.txt"}},
		{Request{Expr: "name ~~ 'A*' and kind = f"}, root, []string{"/data/pub/a.txt", "/data/pub/acl.txt"}},
		{Request{Expr: "path =~ '^/data/pub/[ab]\\.txt$'"}, root, []string{"/data/pub/a.txt", "/data/pub/b.txt"}},
		{Request{Expr: "dir = /data/shared or name in (v.txt, x.txt)"}, bob, []string{"/data/shared/private.txt", "/data/shared/report.txt"}},
		{Request{Expr: "modified > @" + fmt.Sprint(at(2)/1e9) + " and modified < @" + fmt.Sprint(at(4)/1e9)}, root, []string{"/data/pub/doc.txt"}},
		{Request{Path: "/data/shared", Sort: []string{"-path"}}, root, []string{"/data/shared/report.txt", "/data/shared/private.txt", "/data/shared"}},
		{Request{Path: "/data/pub/sub"}, bob, []string{"/data/pub/sub"}},
		{Request{Path: "/data/pub/sub"}, root, []string{"/data/pub/sub", "/data/pub/sub/x.txt"}},
	}
	for _, tc := range tests {
		tc.req.Op = OpFind
		rows, _ := v.must(t, tc.c, tc.req)
		eqPaths(t, fmt.Sprintf("%+v uid %d", tc.req, tc.c.UID), rows, tc.want...)
	}
}

func TestDeletedHandling(t *testing.T) {
	v := newEnv(t)
	rows, _ := v.must(t, root, Request{Op: OpFind, Deleted: "only"})
	eqPaths(t, "only", rows, "/data/pub/old.txt")
	rows, _ = v.must(t, root, Request{Op: OpFind, Deleted: "include", Path: "/data/pub", Expr: "status = deleted",
		Fields: []string{"path", "status", "deleted"}})
	eqPaths(t, "include+status", rows, "/data/pub/old.txt")
	if rows[0]["status"] != "deleted" || rows[0]["deleted"] != at(5) {
		t.Errorf("row %#v", rows[0])
	}
	rows, _ = v.must(t, root, Request{Op: OpFind, Path: "/data/pub/old.txt"})
	eqPaths(t, "excluded by default", rows)
	rows, _ = v.must(t, bob, Request{Op: OpFind, Deleted: "only"})
	eqPaths(t, "bob only", rows, "/data/pub/old.txt")
	if _, _, err := v.exec(t, root, Request{Op: OpFind, Deleted: "maybe"}); err == nil {
		t.Error("invalid deleted mode accepted")
	}
}

func TestVersions(t *testing.T) {
	v := newEnv(t)
	req := Request{Op: OpFind, Versions: true, Path: "/data/pub", Expr: "name ~ 'd*.txt'", Fields: []string{"path", "version", "hash"}}
	rows, _ := v.must(t, root, req)
	eqPaths(t, "root versions", rows, "/data/pub/doc.txt", "/data/pub/doc.txt", "/data/pub/draft.txt")
	if got := col(rows, "version"); fmt.Sprint(got) != "[2 3 1]" {
		t.Errorf("versions %v", got)
	}
	// doc.txt is 0600 now: its older versions' hashes are not shown to bob.
	// The draft.txt path's latest known state (0644) and the version
	// itself both grant read.
	rows, _ = v.must(t, bob, req)
	eqPaths(t, "bob versions with hash", rows, "/data/pub/draft.txt")
	req.Fields = nil
	rows, _ = v.must(t, bob, req)
	eqPaths(t, "bob versions", rows, "/data/pub/doc.txt", "/data/pub/doc.txt", "/data/pub/draft.txt")
}

func TestLs(t *testing.T) {
	v := newEnv(t)
	rows, _ := v.must(t, root, Request{Op: OpLs})
	eqPaths(t, "roots", rows, "/data", "/root/vault")
	rows, _ = v.must(t, bob, Request{Op: OpLs})
	eqPaths(t, "bob roots", rows, "/data")
	pub := []string{"/data/pub/a.txt", "/data/pub/acl.txt", "/data/pub/b.txt", "/data/pub/c.txt",
		"/data/pub/doc.txt", "/data/pub/hidden.txt", "/data/pub/sub"}
	rows, _ = v.must(t, root, Request{Op: OpLs, Path: "/data/pub/"})
	eqPaths(t, "ls pub", rows, pub...)
	rows, _ = v.must(t, root, Request{Op: OpLs, Path: "/data/pub", Recursive: true})
	eqPaths(t, "ls -R pub", rows, append(slices.Clone(pub), "/data/pub/sub/x.txt")...)
	rows, _ = v.must(t, bob, Request{Op: OpLs, Path: "/data/pub", Recursive: true})
	eqPaths(t, "bob ls -R pub", rows, pub...)
	rows, _ = v.must(t, root, Request{Op: OpLs, Path: "/data/pub/a.txt"})
	eqPaths(t, "ls file", rows, "/data/pub/a.txt")
	rows, _ = v.must(t, bob, Request{Op: OpLs, Path: "/data/alice"})
	eqPaths(t, "bob ls alice", rows)
	rows, _ = v.must(t, root, Request{Op: OpLs, Path: "/data/pub", Deleted: "only"})
	eqPaths(t, "ls deleted", rows, "/data/pub/old.txt")
	if _, _, err := v.exec(t, root, Request{Op: OpLs, Path: "relative"}); err == nil {
		t.Error("relative path accepted")
	}
}

func TestHistory(t *testing.T) {
	v := newEnv(t)
	for _, p := range []string{"/data/pub/doc.txt", "/data/pub/draft.txt"} {
		// By default the attrib event that changed nothing recorded is
		// left out.
		rows, _ := v.must(t, root, Request{Op: OpHistory, Path: p})
		if got := fmt.Sprint(col(rows, "event"), col(rows, "change")); got != "[create move attrib] [created name mode]" {
			t.Errorf("%s default events/changes %s", p, got)
		}
		rows, _ = v.must(t, root, Request{Op: OpHistory, Path: p, AllEvents: true})
		if got := fmt.Sprint(col(rows, "version")); got != "[1 2 3 3]" {
			t.Errorf("%s versions %s", p, got)
		}
		if got := fmt.Sprint(col(rows, "event")); got != "[create move attrib attrib]" {
			t.Errorf("%s events %s", p, got)
		}
		if got := fmt.Sprint(col(rows, "change")); got != "[created name mode <nil>]" {
			t.Errorf("%s changes %s", p, got)
		}
		eqPaths(t, p, rows, "/data/pub/draft.txt", "/data/pub/doc.txt", "/data/pub/doc.txt", "/data/pub/doc.txt")
		if rows[0]["time"] != at(1) || rows[0]["hash"] != h2 {
			t.Errorf("first row %#v", rows[0])
		}
	}
	rows, _ := v.must(t, root, Request{Op: OpHistory, Path: "/data/pub/doc.txt", Fields: []string{"time", "event", "old_path"}, AllEvents: true})
	if got := fmt.Sprint(col(rows, "time")); got != fmt.Sprint([]any{at(1), at(2), at(3), at(4)}) {
		t.Errorf("times %s", got)
	}
	if rows[1]["old_path"] != "/data/pub/draft.txt" || rows[0]["old_path"] != nil {
		t.Errorf("old paths %v", col(rows, "old_path"))
	}

	// Bob sees the history, but content only where readable (draft.txt).
	rows, _ = v.must(t, bob, Request{Op: OpHistory, Path: "/data/pub/doc.txt", AllEvents: true})
	if got := fmt.Sprint(col(rows, "hash")); got != fmt.Sprintf("[%s <nil> <nil> <nil>]", h2) {
		t.Errorf("bob hashes %s", got)
	}
	// Requesting the hash explicitly drops the unreadable rows.
	rows, _ = v.must(t, bob, Request{Op: OpHistory, Path: "/data/pub/doc.txt", Fields: []string{"version", "hash"}})
	if got := fmt.Sprint(col(rows, "version")); got != "[1]" {
		t.Errorf("bob explicit hash versions %s", got)
	}

	rows, _ = v.must(t, root, Request{Op: OpHistory, Path: "/data/pub/old.txt", Fields: []string{"event", "version", "time"}})
	if got := fmt.Sprint(col(rows, "event")); got != "[create delete]" {
		t.Errorf("old.txt events %s", got)
	}
	rows, _ = v.must(t, bob, Request{Op: OpHistory, Path: "/data/alice/secret.txt"})
	if len(rows) != 0 {
		t.Errorf("bob sees history of a hidden file: %v", rows)
	}
	rows, _ = v.must(t, root, Request{Op: OpHistory, Path: "/data/pub/doc.txt", Expr: "event = attrib", AllEvents: true})
	if len(rows) != 2 {
		t.Errorf("filtered history: %v", rows)
	}
	rows, _ = v.must(t, root, Request{Op: OpHistory, Path: "/data/pub/doc.txt", Expr: "event = attrib"})
	if len(rows) != 1 || rows[0]["change"] != "mode" {
		t.Errorf("filtered default history: %v", rows)
	}
	if _, _, err := v.exec(t, root, Request{Op: OpHistory}); err == nil {
		t.Error("history without a path accepted")
	}
}

func TestChanges(t *testing.T) {
	v := newEnv(t)
	rows, _ := v.must(t, root, Request{Op: OpChanges, Expr: fmt.Sprintf("time >= @%d", at(4)/1e9)})
	eqPaths(t, "since at(4)", rows, "/data/pub/doc.txt", "/data/pub/old.txt", "/data")
	if got := fmt.Sprint(col(rows, "event")); got != "[attrib delete tree_offline]" {
		t.Errorf("events %s", got)
	}
	rows, _ = v.must(t, root, Request{Op: OpChanges, Expr: "event = move", Fields: []string{"path", "old_path", "size", "change"}})
	if len(rows) != 1 || rows[0]["old_path"] != "/data/pub/draft.txt" || rows[0]["size"] != int64(10) || rows[0]["change"] != "name" {
		t.Errorf("move rows %v", rows)
	}
	rows, _ = v.must(t, bob, Request{Op: OpChanges, Path: "/data/alice"})
	eqPaths(t, "bob alice", rows, "/data/alice")
	rows, _ = v.must(t, root, Request{Op: OpChanges, Path: "/data/alice"})
	eqPaths(t, "root alice", rows, "/data/alice", "/data/alice/secret.txt")
	// Subtree matches old paths too.
	rows, _ = v.must(t, root, Request{Op: OpChanges, Path: "/data/pub/draft.txt"})
	eqPaths(t, "old path", rows, "/data/pub/draft.txt", "/data/pub/doc.txt")
	rows, _ = v.must(t, root, Request{Op: OpChanges, Sort: []string{"-time"}, Limit: 1})
	eqPaths(t, "latest", rows, "/data")
	rows, _ = v.must(t, bob, Request{Op: OpChanges, Expr: "path ~ '/root/*'"})
	eqPaths(t, "bob root-only tree", rows)
}

func TestThumb(t *testing.T) {
	v := newEnv(t)
	rows, _ := v.must(t, bob, Request{Op: OpThumb, Path: "/data/pub/a.txt"})
	if len(rows) != 1 {
		t.Fatalf("rows %v", rows)
	}
	r := rows[0]
	if r["data"] != "/9j/2Q==" || r["mime"] != "image/jpeg" || r["width"] != int64(4) || r["height"] != int64(3) || r["path"] != "/data/pub/a.txt" {
		t.Errorf("thumb row %#v", r)
	}
	_, _, errHidden := v.exec(t, bob, Request{Op: OpThumb, Path: "/data/pub/hidden.txt"})
	_, _, errNone := v.exec(t, bob, Request{Op: OpThumb, Path: "/data/pub/b.txt"})
	_, _, errMissing := v.exec(t, bob, Request{Op: OpThumb, Path: "/data/pub/nope.jpg"})
	if errHidden == nil || errNone == nil || errMissing == nil {
		t.Fatalf("errors: %v / %v / %v", errHidden, errNone, errMissing)
	}
	if strings.ReplaceAll(errHidden.Error(), "hidden.txt", "X") != strings.ReplaceAll(errNone.Error(), "b.txt", "X") {
		t.Errorf("errors reveal the difference: %q vs %q", errHidden, errNone)
	}
	if _, _, err := v.exec(t, root, Request{Op: OpThumb, Path: "/data/pub/hidden.txt"}); err != nil {
		t.Errorf("root: %v", err)
	}
}

func TestStatusAndTrees(t *testing.T) {
	v := newEnv(t)
	v.e.SetStatus(func() []Row {
		return []Row{
			{"key": "uptime", "value": "1h"},
			{"key": "tree", "tree": "/root/vault", "value": "online"},
			{"key": "tree", "path": "/data", "value": "online"},
		}
	})
	rows, _ := v.must(t, root, Request{Op: OpStatus})
	if len(rows) != 4 || rows[0]["key"] != "hash_algo" || rows[0]["value"] != "xxh3-128" {
		t.Errorf("root status %v", rows)
	}
	rows, _ = v.must(t, bob, Request{Op: OpStatus})
	if len(rows) != 3 || rows[2]["path"] != "/data" {
		t.Errorf("bob status %v", rows)
	}

	v.cfg.Trees = append(v.cfg.Trees, config.Tree{Path: "/srv"})
	v.e.SetLiveStat(liveFS{"/": {Mode: sIFDIR | 0o755}, "/root": {Mode: sIFDIR | 0o700}}.stat)
	rows, _ = v.must(t, root, Request{Op: OpTrees, Fields: []string{"path", "state", "entries", "configured", "backend", "fs_type"}})
	eqPaths(t, "root trees", rows, "/data", "/root/vault", "/srv")
	if rows[0]["entries"] != int64(15) || rows[0]["state"] != "online" || rows[0]["backend"] != "auto" || rows[0]["fs_type"] != "ext4" {
		t.Errorf("tree row %#v", rows[0])
	}
	if rows[2]["state"] != "unknown" || rows[2]["configured"] != true {
		t.Errorf("configured-only tree %#v", rows[2])
	}
	rows, _ = v.must(t, bob, Request{Op: OpTrees})
	eqPaths(t, "bob trees", rows, "/data", "/srv")
	if rows[0]["entries"] != nil {
		t.Errorf("bob sees entry counts: %#v", rows[0])
	}
}

type fakeWriter struct {
	mu   sync.Mutex
	jobs []model.Job
}

func (w *fakeWriter) Write(j *model.Job) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	j.ID = fmt.Sprintf("%020d", len(w.jobs)+1)
	w.jobs = append(w.jobs, *j)
	return nil
}

func TestAdminOps(t *testing.T) {
	v := newEnv(t)
	for _, op := range []string{OpRescan, OpPrune, OpResetMount} {
		_, _, err := v.exec(t, bob, Request{Op: op, Path: "/data", Before: 1})
		if !errors.Is(err, ErrPermission) {
			t.Errorf("%s as bob: %v", op, err)
		}
		var ue *UsageError
		if !errors.As(err, &ue) {
			t.Errorf("%s: not a usage error", op)
		}
	}

	w := &fakeWriter{}
	v.e.SetJobWriter(w)
	rows, sum := v.must(t, root, Request{Op: OpRescan, Path: "/data/pub/"})
	if len(w.jobs) != 1 || w.jobs[0].Type != model.JobRescan || w.jobs[0].Path != "/data/pub" || w.jobs[0].Tree != "/data" {
		t.Errorf("jobs %+v", w.jobs)
	}
	if rows[0]["id"] != w.jobs[0].ID || sum.Message == "" {
		t.Errorf("rescan rows %v %+v", rows, sum)
	}
	if _, _, err := v.exec(t, root, Request{Op: OpRescan, Path: "/elsewhere"}); err == nil {
		t.Error("rescan outside trees accepted")
	}
	rows, _ = v.must(t, root, Request{Op: OpRescan})
	eqPaths(t, "rescan all", rows, "/data", "/root/vault")

	var pruned int64
	v.e.SetPruneFunc(func(_ context.Context, before int64) (int64, error) { pruned = before; return 7, nil })
	if _, _, err := v.exec(t, root, Request{Op: OpPrune}); err == nil {
		t.Error("prune without before accepted")
	}
	_, sum = v.must(t, root, Request{Op: OpPrune, Before: at(1)})
	if pruned != at(1) || sum.Count != 7 {
		t.Errorf("prune: before=%d sum=%+v", pruned, sum)
	}

	// The database update itself is covered by TestResetMountOnRealStore.
	var reset, resetID string
	v.e.SetResetMountFunc(func(_ *config.Config, p string) error { reset = p; return nil })
	v.e.SetResetIdentityFunc(func(_ context.Context, p string) error { resetID = p; return nil })
	if _, _, err := v.exec(t, root, Request{Op: OpResetMount, Path: "/data/pub"}); err == nil {
		t.Error("reset-mount of a non-root accepted")
	}
	v.must(t, root, Request{Op: OpResetMount, Path: "/data"})
	if reset != "/data" || resetID != "/data" {
		t.Errorf("reset-mount: identity reset for %q, watcher notified for %q", resetID, reset)
	}
}

func TestValidation(t *testing.T) {
	v := newEnv(t)
	for _, req := range []Request{
		{Op: "bogus"},
		{Op: OpFind, Fields: []string{"bogus"}},
		{Op: OpFind, Fields: []string{"event"}},
		{Op: OpFind, Sort: []string{"-bogus"}},
		{Op: OpFind, Expr: "size >"},
		{Op: OpFind, Expr: "bogus = 1"},
		{Op: OpFind, Expr: "size = big"},
		{Op: OpFind, Limit: -1},
		{Op: OpTrees, Expr: "path = x"},
		{Op: OpFind, Path: "rel/path"},
	} {
		_, _, err := v.exec(t, root, req)
		var ue *UsageError
		if !errors.As(err, &ue) {
			t.Errorf("%+v: err = %v, want usage error", req, err)
		}
	}
	_, _, err := v.exec(t, root, Request{Op: OpFind, Sort: []string{"bogus"}})
	if err == nil || !strings.Contains(err.Error(), "modified") {
		t.Errorf("sort error should list valid fields: %v", err)
	}
}

func TestFieldValuesAndTypes(t *testing.T) {
	v := newEnv(t)
	rows, _ := v.must(t, root, Request{Op: OpFind, Path: "/data/pub/a.txt",
		Fields: []string{"modified", "size", "thumb", "mode", "uid", "user", "ext", "name", "dir", "tree", "kind",
			"versions", "version", "change", "xattr", "flags", "target", "status", "deleted", "first_seen", "entry"}})
	if len(rows) != 1 {
		t.Fatalf("rows %v", rows)
	}
	r := rows[0]
	checks := map[string]any{
		"modified": t0, "size": int64(300), "thumb": true, "mode": int64(sIFREG | 0o644), "uid": int64(1001),
		"ext": "txt", "name": "a.txt", "dir": "/data/pub", "tree": "/data", "kind": "file", "versions": int64(1),
		"version": int64(1), "change": "created", "xattr": nil, "flags": nil, "target": nil, "status": "live",
		"deleted": nil, "first_seen": t0,
	}
	for k, want := range checks {
		if r[k] != want {
			t.Errorf("%s = %#v (%T), want %#v", k, r[k], r[k], want)
		}
	}
	if _, ok := r["user"].(string); !ok {
		t.Errorf("user = %#v", r["user"])
	}

	ft := FieldTypes()
	for f, want := range map[string]string{"modified": "time", "size": "size", "mode": "mode", "thumb": "bool",
		"data": "base64", "kind": "enum", "path": "string", "uid": "int", "time": "time", "width": "int"} {
		if ft[f] != want {
			t.Errorf("FieldTypes[%s] = %q, want %q", f, ft[f], want)
		}
	}
	for _, op := range Ops {
		for _, f := range DefaultFields(op) {
			if names := FieldNames(op); names != nil && !slices.Contains(names, f) {
				t.Errorf("default field %q of %s not in FieldNames", f, op)
			}
			if _, ok := ft[f]; !ok && f != "group" {
				t.Errorf("default field %q of %s has no type", f, op)
			}
		}
	}
}

func TestUnknownAncestorsDeny(t *testing.T) {
	v := newEnv(t)
	// Without live information about "/", nothing is visible to non-root.
	v.e.SetLiveStat(func(string) (*LiveInfo, error) { return nil, errors.New("boom") })
	rows, _ := v.must(t, bob, Request{Op: OpFind})
	eqPaths(t, "no live info", rows)
	rows, _ = v.must(t, root, Request{Op: OpFind, Limit: 1})
	eqPaths(t, "root unaffected", rows, "/data")
}

func TestConcurrentExecute(t *testing.T) {
	v := newEnv(t)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := []access.Creds{root, bob, carol, alice}[i%4]
			var n int
			_, err := v.e.Execute(context.Background(), &Request{Op: OpDupes}, c, func(Row) error { n++; return nil })
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
}

func TestEmitErrorStops(t *testing.T) {
	v := newEnv(t)
	stop := errors.New("stop")
	n := 0
	_, err := v.e.Execute(context.Background(), &Request{Op: OpFind}, root, func(Row) error {
		n++
		return stop
	})
	if !errors.Is(err, stop) || n != 1 {
		t.Errorf("err=%v n=%d", err, n)
	}
}

func TestChangesHiddenOldPathNotProbeable(t *testing.T) {
	v := newEnv(t)
	o1 := file("/data/alice/orig.txt", 0o644, 1000, 1000, 7, h4)
	o1.at = at(7)
	o2 := file("/data/pub/moved.txt", 0o644, 1000, 1000, 7, h4)
	o2.at, o2.event, o2.mask = at(8), "move", 128
	id := v.f.entry(1, 0, o1, o2)
	v.f.exec(`UPDATE events SET old_path = '/data/alice/orig.txt' WHERE entry_id = ? AND type = 'move'`, id)

	rows, _ := v.must(t, bob, Request{Op: OpChanges, Expr: "event = move and path = /data/pub/moved.txt"})
	if len(rows) != 1 || rows[0]["old_path"] != nil || rows[0]["path"] != "/data/pub/moved.txt" {
		t.Fatalf("bob move rows %v", rows)
	}
	rows, _ = v.must(t, root, Request{Op: OpChanges, Expr: "event = move and path = /data/pub/moved.txt"})
	if len(rows) != 1 || rows[0]["old_path"] != "/data/alice/orig.txt" {
		t.Fatalf("root move rows %v", rows)
	}
	for _, expr := range []string{"old_path ~ '/data/alice/*'", "old_path is not null and path = /data/pub/moved.txt"} {
		rows, _ = v.must(t, bob, Request{Op: OpChanges, Expr: expr})
		if len(rows) != 0 {
			t.Errorf("%s: bob probes a hidden old path: %v", expr, rows)
		}
	}
	rows, _ = v.must(t, bob, Request{Op: OpChanges, Path: "/data/pub/moved.txt", Sort: []string{"old_path"}})
	if len(rows) != 0 {
		t.Errorf("sorting by a hidden field: %v", rows)
	}
	// History of the visible path shows the hidden earlier version to root only.
	rows, _ = v.must(t, bob, Request{Op: OpHistory, Path: "/data/pub/moved.txt"})
	eqPaths(t, "bob history", rows, "/data/pub/moved.txt")
	rows, _ = v.must(t, root, Request{Op: OpHistory, Path: "/data/pub/moved.txt"})
	eqPaths(t, "root history", rows, "/data/alice/orig.txt", "/data/pub/moved.txt")
}

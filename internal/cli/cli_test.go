package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/daropotter/index-watcher/internal/cli/qflags"
	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/engine"
	"github.com/daropotter/index-watcher/internal/ipc"
	"github.com/daropotter/index-watcher/internal/query"
)

// fakeBackend records requests and answers with canned rows.
//
// The "is this path indexed?" check the CLI sends after an empty result
// (see app.pathIndexed) is recorded in checks, not reqs, and answered with
// one row (the path is known) unless unknown is set.
type fakeBackend struct {
	reqs    []*engine.Request
	checks  []*engine.Request
	unknown bool
	rows    func(req *engine.Request) []engine.Row
	sum     engine.Summary
	err     error
	closed  int
	creates int
}

// isPathCheck recognizes the request of app.pathIndexed.
func isPathCheck(req *engine.Request) bool {
	return req.Op == engine.OpFind && req.Versions && req.Limit == 1 && req.Deleted == "include" &&
		req.Expr == "" && slices.Equal(req.Fields, []string{"path"})
}

func (f *fakeBackend) Do(_ context.Context, req *engine.Request, onRow func(engine.Row) error) (engine.Summary, error) {
	if isPathCheck(req) && f.err == nil {
		f.checks = append(f.checks, req)
		if f.unknown {
			return engine.Summary{}, nil
		}
		return engine.Summary{Count: 1}, onRow(engine.Row{"path": req.Path})
	}
	f.reqs = append(f.reqs, req)
	if f.err != nil {
		return engine.Summary{}, f.err
	}
	if f.rows != nil {
		for _, r := range f.rows(req) {
			if err := onRow(r); err != nil {
				return engine.Summary{}, err
			}
		}
	}
	return f.sum, nil
}

func (f *fakeBackend) Close() error { f.closed++; return nil }

func (f *fakeBackend) last(t *testing.T) *engine.Request {
	t.Helper()
	if len(f.reqs) == 0 {
		t.Fatal("no request sent")
	}
	return f.reqs[len(f.reqs)-1]
}

type result struct {
	stdout, stderr string
	code           int
}

func runCLI(t *testing.T, fb *fakeBackend, euid int, args ...string) result {
	t.Helper()
	var out, errb bytes.Buffer
	a := newApp(&out, &errb)
	a.euid = func() int { return euid }
	a.getenv = func(string) string { return "" }
	if fb != nil {
		a.newBackend = func() (backend, error) { fb.creates++; return fb, nil }
	}
	code := a.run(args)
	return result{out.String(), errb.String(), code}
}

func TestFindTranslation(t *testing.T) {
	fb := &fakeBackend{}
	r := runCLI(t, fb, 1000, "find", "/srv/data/", "--name", "*.jpg", "--size", "1M..2M", "--since", "7d",
		"--where", "user = alice or uid = 0", "--type", "file", "--sort", "-size,path", "--limit", "5",
		"-f", "path,size", "--tz", "UTC", "--deleted")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	req := fb.last(t)
	want := "(user = alice or uid = 0) and name ~ '*.jpg' and kind = 'file' and size >= '1M' and size <= '2M' and modified >= '7d'"
	if req.Op != "find" || req.Path != "/srv/data" || req.Expr != want {
		t.Errorf("request = %+v\nexpr want %s", req, want)
	}
	if !slices.Equal(req.Fields, []string{"path", "size"}) || !slices.Equal(req.Sort, []string{"-size", "path"}) ||
		req.Limit != 5 || req.TZ != "UTC" || req.Deleted != "include" || req.Versions {
		t.Errorf("request = %+v", req)
	}
}

func TestFindDefaultsAndRelativePath(t *testing.T) {
	fb := &fakeBackend{}
	dir := t.TempDir()
	t.Chdir(dir)
	r := runCLI(t, fb, 1000, "find", "sub", "--only-deleted", "--versions")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	req := fb.last(t)
	// Symlinks in the existing ancestors are resolved (the index stores
	// real paths); the missing last component is kept.
	real, _ := filepath.EvalSymlinks(dir)
	if wantPath := filepath.Join(real, "sub"); req.Path != wantPath || req.Expr != "" || req.Deleted != "only" || !req.Versions {
		t.Errorf("request = %+v, want path %s", req, wantPath)
	}
	// No -f: no fields are sent, the engine applies the op's defaults.
	if req.Fields != nil {
		t.Errorf("fields = %v", req.Fields)
	}
}

func TestChangesTranslation(t *testing.T) {
	fb := &fakeBackend{}
	r := runCLI(t, fb, 1000, "changes", "/t", "--since", "2026-01-01", "--until", "2026-01-31 12:00",
		"--event", "create,move", "--event", "delete")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	req := fb.last(t)
	want := "time >= '2026-01-01' and time <= '2026-01-31 12:00' and event in ('create', 'move', 'delete')"
	if req.Op != "changes" || req.Expr != want || req.Path != "/t" {
		t.Errorf("request = %+v\nwant expr %s", req, want)
	}
}

func TestHistoryAndLs(t *testing.T) {
	fb := &fakeBackend{}
	if r := runCLI(t, fb, 1000, "history", "/t/a.txt", "--event", "move"); r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	if req := fb.last(t); req.Op != "history" || req.Path != "/t/a.txt" || req.Expr != "event = 'move'" {
		t.Errorf("history request = %+v", req)
	}
	if r := runCLI(t, fb, 1000, "history"); r.code != 2 {
		t.Errorf("history without path: exit %d", r.code)
	}
	if r := runCLI(t, fb, 1000, "ls", "-R", "/t", "--ext", "go"); r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	if req := fb.last(t); req.Op != "ls" || !req.Recursive || req.Expr != "ext = 'go'" || req.Deleted != "exclude" {
		t.Errorf("ls request = %+v", req)
	}
	if r := runCLI(t, fb, 1000, "ls", "--event", "create"); r.code != 2 {
		t.Errorf("ls --event: exit %d", r.code)
	}
}

func TestDupesTranslation(t *testing.T) {
	fb := &fakeBackend{}
	if r := runCLI(t, fb, 1000, "dupes", "/t", "--by", "name,size", "--min-size", "10M", "--group", "0"); r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	req := fb.last(t)
	if req.Op != "dupes" || !slices.Equal(req.DupesBy, []string{"name", "size"}) || req.Expr != "size >= '10M' and gid = 0" {
		t.Errorf("request = %+v", req)
	}
	if r := runCLI(t, fb, 1000, "dupes", "--by", "color"); r.code != 2 || !strings.Contains(r.stderr, "unknown criterion") {
		t.Errorf("bad --by: %+v", r)
	}
}

func TestUsageErrors(t *testing.T) {
	fb := &fakeBackend{}
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"find", "-f", "path,bogus"}, "unknown field"},
		{[]string{"find", "--sort", "nope"}, "unknown field"},
		{[]string{"find", "--where", "size > and"}, "--where"},
		{[]string{"find", "--size", "1Q..2M"}, "invalid size"},
		{[]string{"find", "--deleted", "--only-deleted"}, "mutually exclusive"},
		{[]string{"find", "-o", "xml"}, "unknown output format"},
		{[]string{"find", "-o", "template"}, "--template"},
		{[]string{"find", "--tz", "Mars/Olympus"}, "time zone"},
		{[]string{"find", "--limit", "-1"}, "negative"},
		{[]string{"find", "--bogus-flag"}, "unknown flag"},
		{[]string{"find", "a", "b"}, "at most 1"},
		{[]string{"frobnicate"}, "unknown command"},
		{[]string{"hash", "xyz"}, "hexadecimal"},
		{[]string{"hash"}, "either HASH or --file"},
		{[]string{"prune"}, "required flag"},
		{[]string{"prune", "--before", "nonsense"}, "--before"},
		{[]string{"changes", "--event", "boom"}, "unknown event"},
	} {
		r := runCLI(t, fb, 1000, tt.args...)
		if r.code != ExitUsage || !strings.Contains(r.stderr, tt.want) || !strings.HasPrefix(r.stderr, "index-watcher: ") {
			t.Errorf("%v: exit %d, stderr %q (want %q)", tt.args, r.code, r.stderr, tt.want)
		}
	}
	if len(fb.reqs) != 0 {
		t.Errorf("usage errors sent requests: %v", fb.reqs)
	}
}

func TestWhereErrorShowsCaret(t *testing.T) {
	r := runCLI(t, &fakeBackend{}, 1000, "find", "--where", "size >> 3")
	if r.code != 2 || !strings.Contains(r.stderr, "^") {
		t.Errorf("exit %d, stderr %q", r.code, r.stderr)
	}
}

func TestFieldsPlusAndAll(t *testing.T) {
	fb := &fakeBackend{}
	runCLI(t, fb, 1000, "find", "-f", "+hash,size")
	want := append(engine.DefaultFields("find"), "hash")
	if got := fb.last(t).Fields; !slices.Equal(got, want) {
		t.Errorf("+fields = %v, want %v", got, want)
	}
	runCLI(t, fb, 1000, "find", "-f", "all")
	if got := fb.last(t).Fields; !slices.Equal(got, engine.FieldNames("find")) {
		t.Errorf("all = %v", got)
	}
	runCLI(t, fb, 1000, "find", "--template", "{{.name}} {{ size .size }} {{if .hash}}{{.hash}}{{end}} {{index .raw \"path\"}}")
	if got := fb.last(t).Fields; !slices.Equal(got, []string{"name", "size", "hash", "path"}) {
		t.Errorf("template fields = %v", got)
	}
}

func TestTemplateFields(t *testing.T) {
	for tmpl, want := range map[string][]string{
		"{{.path}}":                         {"path"},
		"{{range .x}}{{.y}}{{end}}":         {"x", "y"},
		"{{with .a}}{{.b}}{{else}}c{{end}}": {"a", "b"},
		"{{.raw.size}}":                     {"size"},
		"{{$.raw.hash}} {{$.path}}":         {"hash", "path"},
		"{{index .raw \"mode\"}}":           {"mode"},
		"{{index . \"uid\"}} {{.raw}}":      {"uid"},
		"{{define \"t\"}}{{.b}}{{end}}{{.a}}{{template \"t\" .}}": {"a", "b"},
		"{{": nil,
	} {
		if got := templateFields(tmpl); !slices.Equal(got, want) {
			t.Errorf("templateFields(%q) = %v, want %v", tmpl, got, want)
		}
	}
}

func TestQuoteRoundTripsThroughParser(t *testing.T) {
	for _, s := range []string{"plain", "it's", `back\slash`, `\n literal`, "tab\tnl\n", "and or", "'", `\`, "*?[]", "zażółć"} {
		n, err := query.Parse("name = " + qflags.Quote(s))
		if err != nil {
			t.Errorf("%q: %v", s, err)
			continue
		}
		c, ok := n.(*query.Comparison)
		if !ok || c.Value.Text != s {
			t.Errorf("%q parsed as %#v", s, n)
		}
	}
}

func TestOutputRendering(t *testing.T) {
	fb := &fakeBackend{
		rows: func(*engine.Request) []engine.Row {
			return []engine.Row{{"path": "/t/a", "size": int64(10), "perms": "-rw-r--r--", "modified": int64(1767225600000000000)}}
		},
		sum: engine.Summary{Count: 1},
	}
	r := runCLI(t, fb, 1000, "find", "-o", "json", "-f", "path,size")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &rows); err != nil || len(rows) != 1 || rows[0]["path"] != "/t/a" {
		t.Errorf("json output %q: %v", r.stdout, err)
	}
}

func TestRemoteErrorExit1(t *testing.T) {
	fb := &fakeBackend{err: &ipc.RemoteError{Message: "unknown field \"x\""}}
	r := runCLI(t, fb, 1000, "find")
	if r.code != 1 || r.stderr != "index-watcher: unknown field \"x\"\n" {
		t.Errorf("%+v", r)
	}
	if fb.closed != 1 {
		t.Errorf("backend closed %d times", fb.closed)
	}
}

func TestEngineUsageErrorExit2(t *testing.T) {
	fb := &fakeBackend{err: &engine.UsageError{Err: os.ErrInvalid}}
	if r := runCLI(t, fb, 0, "find"); r.code != 2 {
		t.Errorf("%+v", r)
	}
}

func TestHashFile(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "data.bin")
	content := []byte("hello index-watcher\n")
	os.WriteFile(f, content, 0o644)
	fb := &fakeBackend{rows: func(req *engine.Request) []engine.Row {
		if req.Op == "status" {
			return []engine.Row{{"role": "indexer", "state": "running", "hash_algo": "sha256"}, {"role": "watcher"}}
		}
		return nil
	}}
	r := runCLI(t, fb, 1000, "hash", "--file", f)
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	sum := sha256.Sum256(content)
	req := fb.last(t)
	if req.Op != "hash" || req.Hash != hex.EncodeToString(sum[:]) {
		t.Errorf("request = %+v", req)
	}
	if fb.reqs[0].Op != "status" {
		t.Errorf("first request %+v", fb.reqs[0])
	}
	// Hash argument is lowercased.
	runCLI(t, fb, 1000, "hash", "ABCDEF")
	if fb.last(t).Hash != "abcdef" {
		t.Errorf("hash = %q", fb.last(t).Hash)
	}
	// Disabled hashing.
	fbNone := &fakeBackend{rows: func(*engine.Request) []engine.Row { return []engine.Row{{"role": "indexer", "hash_algo": "none"}} }}
	if r := runCLI(t, fbNone, 1000, "hash", "--file", f); r.code != 1 || !strings.Contains(r.stderr, "disabled") {
		t.Errorf("none: %+v", r)
	}
	if r := runCLI(t, fb, 1000, "hash", "--file", dir); r.code == 0 {
		t.Error("hashing a directory succeeded")
	}
}

func TestThumb(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	png := []byte("\x89PNG fake")
	fb := &fakeBackend{rows: func(*engine.Request) []engine.Row {
		return []engine.Row{{"path": "/t/cat.png", "mime": "image/png", "width": int64(4), "height": int64(3),
			"data": base64.StdEncoding.EncodeToString(png)}}
	}}
	r := runCLI(t, fb, 1000, "thumb", "/t/cat.png")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "cat.png.png")); err != nil || !bytes.Equal(b, png) {
		t.Fatalf("thumb file: %q %v", b, err)
	}
	if req := fb.last(t); req.Op != "thumb" || req.Path != "/t/cat.png" {
		t.Errorf("request %+v", req)
	}
	if r := runCLI(t, fb, 1000, "thumb", "/t/cat.png"); r.code != 1 || !strings.Contains(r.stderr, "already exists") {
		t.Errorf("overwrite: %+v", r)
	}
	if r := runCLI(t, fb, 1000, "thumb", "/t/cat.png", "--force", "-o", "x.png"); r.code != 0 {
		t.Errorf("explicit output: %+v", r)
	}
	if r := runCLI(t, fb, 1000, "thumb", "/t/cat.png", "-o", "-"); r.code != 0 || r.stdout != string(png) {
		t.Errorf("stdout: %+v", r)
	}
	empty := &fakeBackend{}
	if r := runCLI(t, empty, 1000, "thumb", "/t/x.png", "-o", "y.png"); r.code != 1 || !strings.Contains(r.stderr, "no thumbnail") {
		t.Errorf("no row: %+v", r)
	}
}

func TestStatusOutput(t *testing.T) {
	rows := []engine.Row{
		{"role": "indexer", "state": "running", "pid": int64(10), "queue_len": int64(0), "hash_algo": "xxh3-128"},
		{"role": "watcher", "state": "running", "jobs_written": int64(5)},
		{"role": "tree", "path": "/t", "state": "online", "backend": "fanotify", "fs_type": "ext4"},
	}
	fb := &fakeBackend{rows: func(*engine.Request) []engine.Row { return rows }}
	r := runCLI(t, fb, 1000, "status")
	if r.code != 0 || !strings.Contains(r.stdout, "indexer") || !strings.Contains(r.stdout, "/t") || !strings.Contains(r.stdout, "queue 0") {
		t.Errorf("text: %+v", r)
	}
	r = runCLI(t, fb, 1000, "status", "-o", "json")
	var got []map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || len(got) != 3 || got[0]["queue_len"] != float64(0) {
		t.Errorf("json: %q %v", r.stdout, err)
	}
	r = runCLI(t, fb, 1000, "status", "-o", "ndjson")
	if n := strings.Count(r.stdout, "\n"); n != 3 {
		t.Errorf("ndjson lines %d: %q", n, r.stdout)
	}
	if r := runCLI(t, fb, 1000, "status", "-o", "csv"); r.code != 0 || !strings.Contains(r.stdout, "role,state") {
		t.Errorf("csv: %+v", r)
	}
}

func TestStatusFields(t *testing.T) {
	got := statusFields([]engine.Row{{"zz": 1, "state": "x", "role": "y"}, {"path": "/p"}})
	if !slices.Equal(got, []string{"role", "state", "path", "zz"}) {
		t.Errorf("statusFields = %v", got)
	}
}

func writeConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = filepath.Join(dir, "data")
	cfg.Socket = filepath.Join(dir, "nosock")
	p := filepath.Join(dir, "config.toml")
	if err := cfg.Save(p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConfigCommands(t *testing.T) {
	p := writeConfig(t)
	r := runCLI(t, nil, 0, "--config", p, "config", "path")
	if r.code != 0 || strings.TrimSpace(r.stdout) != p {
		t.Errorf("path: %+v", r)
	}
	r = runCLI(t, nil, 0, "--config", p, "config", "get", "hash.algorithm")
	if r.code != 0 || strings.TrimSpace(r.stdout) != "xxh3-128" {
		t.Errorf("get: %+v", r)
	}
	r = runCLI(t, nil, 0, "--config", p, "config", "set", "thumbnails.enabled", "true")
	if r.code != 0 || !strings.Contains(r.stderr, "not running") {
		t.Errorf("set: %+v", r)
	}
	if c, _ := config.Load(p); !c.Thumbnails.Enabled {
		t.Error("set did not persist")
	}
	if r := runCLI(t, nil, 0, "--config", p, "config", "set", "hash.algorithm", "md5"); r.code != 2 {
		t.Errorf("invalid value: %+v", r)
	}
	if r := runCLI(t, nil, 0, "--config", p, "config", "get", "no.such"); r.code != 2 {
		t.Errorf("unknown key: %+v", r)
	}
	if r := runCLI(t, nil, 1000, "--config", p, "config", "set", "hash.algorithm", "sha256"); r.code != 2 || !strings.Contains(r.stderr, "requires root") {
		t.Errorf("non-root set: %+v", r)
	}
	r = runCLI(t, nil, 0, "--config", p, "config", "show")
	if r.code != 0 || !strings.Contains(r.stdout, "algorithm = \"xxh3-128\"") {
		t.Errorf("show: %+v", r)
	}
}

func TestTreeAddRemove(t *testing.T) {
	p := writeConfig(t)
	tree := t.TempDir()
	r := runCLI(t, nil, 0, "--config", p, "tree", "add", tree, "--scan-interval", "30m", "--ignore", "*.tmp", "--backend", "inotify")
	if r.code != 0 {
		t.Fatalf("add: %+v", r)
	}
	c, _ := config.Load(p)
	real, _ := filepath.EvalSymlinks(tree)
	if len(c.Trees) != 1 || c.Trees[0].Path != real || c.Trees[0].Backend != "inotify" ||
		c.Trees[0].ScanInterval == nil || c.Trees[0].ScanInterval.String() != "30m" || !slices.Equal(c.Trees[0].Ignore, []string{"*.tmp"}) {
		t.Errorf("trees = %+v", c.Trees)
	}
	// Nested and duplicate trees are usage errors.
	sub := filepath.Join(real, "sub")
	os.Mkdir(sub, 0o755)
	if r := runCLI(t, nil, 0, "--config", p, "tree", "add", sub); r.code != 2 || !strings.Contains(r.stderr, "nested") {
		t.Errorf("nested: %+v", r)
	}
	missing := filepath.Join(t.TempDir(), "missing")
	if r := runCLI(t, nil, 0, "--config", p, "tree", "add", missing); r.code != 1 || !strings.Contains(r.stderr, "--force") {
		t.Errorf("missing: %+v", r)
	}
	if r := runCLI(t, nil, 0, "--config", p, "tree", "add", missing, "--force"); r.code != 0 {
		t.Errorf("missing --force: %+v", r)
	}
	if r := runCLI(t, nil, 1000, "--config", p, "tree", "add", t.TempDir()); r.code != 2 || !strings.Contains(r.stderr, "root") {
		t.Errorf("non-root: %+v", r)
	}
	if r := runCLI(t, nil, 0, "--config", p, "tree", "remove", real); r.code != 0 {
		t.Errorf("remove: %+v", r)
	}
	if r := runCLI(t, nil, 0, "--config", p, "tree", "remove", real); r.code != 2 {
		t.Errorf("remove again: %+v", r)
	}
	c, _ = config.Load(p)
	// 'tree add' stores the path with the symlinks of its existing
	// ancestors resolved (macOS: /var -> /private/var).
	realMissing, _ := filepath.EvalSymlinks(filepath.Dir(missing))
	realMissing = filepath.Join(realMissing, "missing")
	if len(c.Trees) != 1 || c.Trees[0].Path != realMissing {
		t.Errorf("trees after remove = %+v", c.Trees)
	}
}

func TestAdminRequests(t *testing.T) {
	fb := &fakeBackend{rows: func(req *engine.Request) []engine.Row {
		if req.Op == "rescan" {
			return []engine.Row{{"path": "/t", "tree": "/t", "id": "00000000000000000001"}}
		}
		return nil
	}, sum: engine.Summary{Count: 3}}
	if r := runCLI(t, fb, 0, "rescan", "/t"); r.code != 0 || !strings.Contains(r.stdout, "queued rescan of /t") {
		t.Errorf("rescan: %+v", r)
	}
	if r := runCLI(t, fb, 0, "prune", "--before", "2025-01-01"); r.code != 0 {
		t.Errorf("prune: %+v", r)
	}
	if req := fb.last(t); req.Op != "prune" || req.Before <= 0 {
		t.Errorf("prune request %+v", req)
	}
	if r := runCLI(t, fb, 0, "prune", "--before", "2999-01-01"); r.code != 2 {
		t.Errorf("future prune: %+v", r)
	}
	if r := runCLI(t, fb, 0, "tree", "reset-mount", "/mnt/x"); r.code != 0 {
		t.Errorf("reset-mount: %+v", r)
	}
	if req := fb.last(t); req.Op != "reset-mount" || req.Path != "/mnt/x" {
		t.Errorf("reset-mount request %+v", req)
	}
}

func TestDirectRequiresRoot(t *testing.T) {
	var out, errb bytes.Buffer
	a := newApp(&out, &errb)
	a.euid = func() int { return 1000 }
	if code := a.run([]string{"--direct", "find"}); code != 2 || !strings.Contains(errb.String(), "requires root") {
		t.Errorf("exit %d: %s", code, errb.String())
	}
}

func TestSocketResolution(t *testing.T) {
	p := writeConfig(t)
	a := newApp(&bytes.Buffer{}, &bytes.Buffer{})
	a.configPath = p
	c, _ := config.Load(p)
	if got := a.socketPath(); got != c.Socket {
		t.Errorf("from config: %q", got)
	}
	a.socket = "/x.sock"
	if got := a.socketPath(); got != "/x.sock" {
		t.Errorf("flag: %q", got)
	}
	a.socket = ""
	a.configPath = filepath.Join(t.TempDir(), "unreadable-dir", "c.toml")
	os.MkdirAll(a.configPath, 0o755) // a directory: Load fails
	if got := a.socketPath(); got != config.Default().Socket {
		t.Errorf("fallback: %q", got)
	}
}

func TestConfigEnvDefault(t *testing.T) {
	var out bytes.Buffer
	a := newApp(&out, &bytes.Buffer{})
	a.getenv = func(k string) string {
		if k == ConfigEnv {
			return "/custom/c.toml"
		}
		return ""
	}
	if code := a.run([]string{"config", "path"}); code != 0 || strings.TrimSpace(out.String()) != "/custom/c.toml" {
		t.Errorf("exit %d: %q", code, out.String())
	}
}

func TestVersionAndHelp(t *testing.T) {
	r := runCLI(t, nil, 1000, "version")
	if r.code != 0 || !strings.HasPrefix(r.stdout, "index-watcher "+Version) {
		t.Errorf("version: %+v", r)
	}
	r = runCLI(t, nil, 1000, "find", "--help")
	for _, want := range []string{"--where", "between", "modified (time)", "hash (string)", "Examples:", "--min-size"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("find --help lacks %q", want)
		}
	}
	if r := runCLI(t, nil, 1000, "--help"); r.code != 0 || !strings.Contains(r.stdout, "Query commands:") {
		t.Errorf("help: %+v", r)
	}
}

func TestDaemonRejectsBadLogLevel(t *testing.T) {
	if r := runCLI(t, nil, 0, "--log-level", "loud", "daemon"); r.code != 2 {
		t.Errorf("%+v", r)
	}
}

func TestLocalZoneName(t *testing.T) {
	t.Setenv("TZ", "Europe/Warsaw")
	if got := localZoneName(); got != "Europe/Warsaw" {
		t.Errorf("TZ name: %q", got)
	}
	t.Setenv("TZ", ":/usr/share/zoneinfo/America/New_York")
	if got := localZoneName(); got != "America/New_York" {
		t.Errorf("TZ file: %q", got)
	}
	t.Setenv("TZ", "No/Such_Zone")
	if got := localZoneName(); got != "" {
		t.Errorf("bad TZ: %q", got)
	}
}

// A value that does not survive Save+Load must not corrupt the file (works
// around a config.Duration formatting bug for e.g. 30s).
func TestEditConfigRestoresOnRoundTripFailure(t *testing.T) {
	p := writeConfig(t)
	before, _ := os.ReadFile(p)
	r := runCLI(t, nil, 0, "--config", p, "config", "set", "scan.network_interval", "30s")
	after, _ := os.ReadFile(p)
	if r.code == 0 {
		c, err := config.Load(p)
		if err != nil || c.Scan.NetworkInterval.String() == "" {
			t.Fatalf("saved a broken configuration: %v", err)
		}
		return // config.Duration is fixed
	}
	if !bytes.Equal(before, after) || !strings.Contains(r.stderr, "restored") {
		t.Errorf("exit %d, stderr %q; file changed: %v", r.code, r.stderr, !bytes.Equal(before, after))
	}
}

func TestStatusFallbackWithoutDaemon(t *testing.T) {
	p := writeConfig(t)
	r := runCLI(t, nil, 0, "--config", p, "status")
	if r.code != 1 || !strings.Contains(r.stdout, "indexer") || !strings.Contains(r.stderr, "cannot connect") {
		t.Errorf("%+v", r)
	}
	// Non-root without a readable configuration only gets the error.
	r = runCLI(t, nil, 1000, "--config", filepath.Join(t.TempDir(), "x", "c.toml"), "--socket", filepath.Join(t.TempDir(), "s"), "status")
	if r.code != 1 || !strings.Contains(r.stderr, "cannot connect") {
		t.Errorf("%+v", r)
	}
}

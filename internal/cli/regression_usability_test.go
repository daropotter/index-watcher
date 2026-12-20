package cli

import (
	"context"
	"database/sql"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/daropotter/index-watcher/internal/access"
	"github.com/daropotter/index-watcher/internal/cli/qflags"
	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/daemon"
	"github.com/daropotter/index-watcher/internal/engine"
	"github.com/daropotter/index-watcher/internal/ipc"
	"github.com/daropotter/index-watcher/internal/query"
)

// daemonLike answers like the daemon: rows carry only the requested fields
// (the op's defaults when none are requested).
func daemonLike(rows ...engine.Row) *fakeBackend {
	return &fakeBackend{rows: func(req *engine.Request) []engine.Row {
		fields := req.Fields
		if fields == nil {
			fields = engine.DefaultFields(req.Op)
		}
		var out []engine.Row
		for _, all := range rows {
			r := engine.Row{}
			for _, f := range fields {
				r[f] = all[f]
			}
			out = append(out, r)
		}
		return out
	}}
}

// Without -f the default fields must not be sent as explicitly requested
// fields: the engine counts requested content fields (hash) as a content
// reference and drops the rows of files the caller cannot read, so a
// non-root 'history' of a visible but unreadable file came back empty
// (DESIGN §10). With -f the selection is explicit.
func TestDefaultFieldsAreNotRequestedExplicitly(t *testing.T) {
	for _, args := range [][]string{
		{"history", "/t/a.txt"},
		{"dupes", "/t", "--by", "size"},
		{"find", "/t"},
		{"hash", "abcd"},
	} {
		fb := &fakeBackend{}
		if r := runCLI(t, fb, 1000, args...); r.code != 0 {
			t.Fatalf("%v: exit %d: %s", args, r.code, r.stderr)
		}
		if got := fb.last(t).Fields; got != nil {
			t.Errorf("%v: sent fields %v, want none (op defaults)", args, got)
		}
	}
	fb := &fakeBackend{}
	runCLI(t, fb, 1000, "history", "/t/a.txt", "-f", "+uid")
	if got, want := fb.last(t).Fields, append(engine.DefaultFields("history"), "uid"); !slices.Equal(got, want) {
		t.Errorf("-f +uid: fields %v, want %v", got, want)
	}

	// The op's default columns are still rendered, a nulled hash as empty.
	row := engine.Row{"version": int64(1), "valid_from": int64(0), "time": int64(0), "event": "create",
		"change": "", "size": int64(3), "hash": nil, "path": "/t/a.txt"}
	fb = daemonLike(row)
	r := runCLI(t, fb, 1000, "history", "/t/a.txt", "-o", "csv", "--date-format", "unix", "--size-format", "bytes")
	cols := engine.DefaultFields("history")
	vals := make([]string, len(cols))
	for i, c := range cols {
		switch v := row[c].(type) {
		case int64:
			vals[i] = strconv.FormatInt(v, 10)
		case string:
			vals[i] = v
		}
	}
	if want := strings.Join(cols, ",") + "\n" + strings.Join(vals, ",") + "\n"; r.code != 0 || r.stdout != want {
		t.Errorf("history output (exit %d, %s):\n%s\nwant\n%s", r.code, r.stderr, r.stdout, want)
	}
}

// The template functions size and date work on raw values: fields used
// only through .raw (or index) must be requested and present in the raw
// map, also when the daemon leaves them out of a row.
func TestTemplateRawFields(t *testing.T) {
	row := engine.Row{"path": "/srv/a.txt", "size": int64(2048), "modified": int64(1767225600000000000),
		"hash": "6bba86c7e069f56d5a10b435f1c8e49c", "perms": "-rw-r--r--"}
	for tmpl, want := range map[string]string{
		`{{.path}} {{date .raw.modified}}`:                           "/srv/a.txt 2026-01-01 00:00:00\n",
		`{{.raw.hash}}`:                                              "6bba86c7e069f56d5a10b435f1c8e49c\n",
		`{{.path}} {{size .raw.size}} {{.raw.size}}`:                 "/srv/a.txt 2.0 KiB 2048\n",
		`{{index .raw "perms"}} {{$.raw.path}}`:                      "-rw-r--r-- /srv/a.txt\n",
		`{{with .raw.size}}{{size .}}{{end}}|{{date .raw.modified}}`: "2.0 KiB|2026-01-01 00:00:00\n",
	} {
		fb := daemonLike(row)
		r := runCLI(t, fb, 0, "find", "--tz", "UTC", "--template", tmpl)
		if r.code != 0 || r.stdout != want {
			t.Errorf("template %q: exit %d, stderr %q, fields %v\ngot  %q\nwant %q",
				tmpl, r.code, r.stderr, fb.last(t).Fields, r.stdout, want)
		}
	}
	// A field the daemon nulled (no content permission) or omitted renders
	// as empty instead of failing the template.
	fb := &fakeBackend{rows: func(*engine.Request) []engine.Row { return []engine.Row{{"path": "/srv/a.txt"}} }}
	r := runCLI(t, fb, 1000, "find", "--template", `{{.path}} [{{size .raw.size}}] [{{date .raw.modified}}] [{{.hash}}]`)
	if want := "/srv/a.txt [] [] []\n"; r.code != 0 || r.stdout != want {
		t.Errorf("missing raw values: exit %d, stderr %q, got %q, want %q", r.code, r.stderr, r.stdout, want)
	}
}

// Query paths are resolved like the index records them: through symlinked
// ancestors (also a current directory entered through a symlink, $PWD) to
// the real path, while a missing last component (a deleted entry) and a
// symlink as the last component of 'history' are kept.
func TestQueryPathsResolveSymlinks(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(filepath.Join(real, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub", filepath.Join(real, "lnk")); err != nil {
		t.Fatal(err)
	}
	realResolved, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}

	check := func(args []string, want string) {
		t.Helper()
		fb := &fakeBackend{}
		if r := runCLI(t, fb, 0, args...); r.code != 0 {
			t.Fatalf("%v: exit %d: %s", args, r.code, r.stderr)
		}
		if got := fb.last(t).Path; got != want {
			t.Errorf("%v sent path %q, want %q", args, got, want)
		}
	}
	check([]string{"ls", filepath.Join(link, "sub")}, filepath.Join(realResolved, "sub"))
	check([]string{"ls", filepath.Join(link, "lnk")}, filepath.Join(realResolved, "sub")) // a directory scope follows the link
	check([]string{"history", filepath.Join(link, "lnk")}, filepath.Join(realResolved, "lnk"))
	check([]string{"history", filepath.Join(link, "gone", "deleted.txt")}, filepath.Join(realResolved, "gone", "deleted.txt"))
	check([]string{"changes", filepath.Join(link, "sub", "..", "sub")}, filepath.Join(realResolved, "sub"))

	// Relative argument from a cwd entered through the symlink (the shell
	// sets $PWD to the logical path).
	t.Chdir(link)
	t.Setenv("PWD", link)
	check([]string{"history", "./sub"}, filepath.Join(realResolved, "sub"))
	check([]string{"find", "."}, realResolved)
}

// A path the index does not know (a typo, outside every tree, not visible
// to the caller) is reported instead of looking like an empty directory.
func TestUnknownQueryPathIsReported(t *testing.T) {
	fb := &fakeBackend{unknown: true}
	r := runCLI(t, fb, 1000, "ls", "/nonexistent")
	if r.code != ExitError || !strings.Contains(r.stderr, "/nonexistent: no such path in the index") {
		t.Errorf("unknown path: exit %d, stderr %q", r.code, r.stderr)
	}
	if len(fb.checks) != 1 || fb.checks[0].Path != "/nonexistent" {
		t.Errorf("path checks = %+v", fb.checks)
	}

	// Known path, empty result: exit 0, nothing printed.
	fb = &fakeBackend{}
	if r := runCLI(t, fb, 1000, "history", "/t/a.txt", "--event", "move"); r.code != 0 || r.stdout != "" {
		t.Errorf("known path: %+v", r)
	}
	// Rows were returned, or no path was given: no check.
	fb = daemonLike(engine.Row{"path": "/t/a"})
	fb.unknown = true
	if r := runCLI(t, fb, 1000, "ls", "/t"); r.code != 0 || len(fb.checks) != 0 {
		t.Errorf("rows returned: %+v, checks %v", r, fb.checks)
	}
	fb = &fakeBackend{unknown: true}
	if r := runCLI(t, fb, 1000, "find", "--name", "x"); r.code != 0 || len(fb.checks) != 0 {
		t.Errorf("no path: %+v, checks %v", r, fb.checks)
	}
}

// 'tree add' stores the resolved path; 'tree remove' accepts the path as
// typed or through a symlink.
func TestTreeAddRemoveThroughSymlink(t *testing.T) {
	p := writeConfig(t)
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	realResolved, _ := filepath.EvalSymlinks(real)

	if r := runCLI(t, nil, 0, "--config", p, "tree", "add", link); r.code != 0 {
		t.Fatalf("tree add: %+v", r)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Trees) != 1 || cfg.Trees[0].Path != realResolved {
		t.Fatalf("trees = %+v, want %s", cfg.Trees, realResolved)
	}
	if r := runCLI(t, nil, 0, "--config", p, "tree", "remove", link); r.code != 0 || !strings.Contains(r.stdout, "removed tree "+realResolved) {
		t.Fatalf("tree remove through the symlink: %+v", r)
	}
	if cfg, _ := config.Load(p); len(cfg.Trees) != 0 {
		t.Errorf("trees after remove = %+v", cfg.Trees)
	}
}

// Repeated --where expressions are ANDed; none is silently dropped.
func TestWhereRepeatedIsANDed(t *testing.T) {
	fb := &fakeBackend{}
	r := runCLI(t, fb, 0, "find", "--where", "name = a.txt", "--where", "size > 1 or kind = dir", "--ext", "txt")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	if got, want := fb.last(t).Expr, "(name = a.txt) and (size > 1 or kind = dir) and ext = 'txt'"; got != want {
		t.Errorf("expr = %q, want %q", got, want)
	}
}

// A single exact instant for --modified/--created (7d, 2h, now) means
// "since then"; a single date still means that whole day.
func TestModifiedSingleRelativeValue(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	if err := query.Register(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE t (m INTEGER)`); err != nil {
		t.Fatal(err)
	}
	// Modified 1 hour, 3 days and 8 days ago, and at noon on 2026-11-20.
	for _, ts := range []time.Time{now.Add(-time.Hour), now.Add(-72 * time.Hour), now.Add(-8 * 24 * time.Hour),
		time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)} {
		if _, err := db.Exec(`INSERT INTO t VALUES (?)`, ts.UnixNano()); err != nil {
			t.Fatal(err)
		}
	}
	fields := map[string]query.Field{"modified": {Name: "modified", Type: query.Time, Column: "m"}}
	for val, want := range map[string]int{"7d": 2, "2h": 1, "10d": 3, "14d": 4, "now": 0, "2026-11-20": 1, "1d..": 1} {
		f := qflags.Filters{Modified: val}
		expr, err := f.Expr(qflags.Context{TimeField: "modified"})
		if err != nil {
			t.Fatalf("%s: %v", val, err)
		}
		n, err := query.Parse(expr)
		if err != nil {
			t.Fatal(err)
		}
		where, args, err := query.Compile(n, query.Options{Now: now, Loc: time.UTC, Fields: fields, Input: expr})
		if err != nil {
			t.Fatalf("%s: %v", expr, err)
		}
		var cnt int
		if err := db.QueryRow("SELECT count(*) FROM t WHERE "+where, args...).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != want {
			t.Errorf("--modified %s (%s) matches %d rows, want %d", val, expr, cnt, want)
		}
	}
}

// The default output separates duplicate groups with a blank line, also
// when -f does not show the group number (it is requested anyway).
func TestDupesDefaultOutputSeparatesGroups(t *testing.T) {
	fb := &fakeBackend{rows: func(req *engine.Request) []engine.Row {
		mk := func(g int64, p string) engine.Row {
			all := engine.Row{"group": g, "size": int64(6), "hash": "ab", "path": p}
			r := engine.Row{}
			for _, f := range req.Fields {
				r[f] = all[f]
			}
			return r
		}
		return []engine.Row{mk(1, "/a"), mk(1, "/b"), mk(2, "/c"), mk(2, "/d")}
	}}
	r := runCLI(t, fb, 0, "dupes", "-f", "path", "--color", "never")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	if want := "/a\n/b\n\n/c\n/d\n"; r.stdout != want {
		t.Errorf("default output:\n%s\nwant\n%s", r.stdout, want)
	}
	if got := fb.last(t).Fields; !slices.Equal(got, []string{"path", "group"}) {
		t.Errorf("fields = %v", got)
	}
	// Machine formats show exactly the selected fields, without blank lines.
	r = runCLI(t, fb, 0, "dupes", "-f", "path", "-o", "csv", "--no-header")
	if want := "/a\n/b\n/c\n/d\n"; r.stdout != want {
		t.Errorf("csv output:\n%s\nwant\n%s", r.stdout, want)
	}
}

// Expression errors are usage errors (exit 2) that point into the text the
// user typed: the column refers to the --where value (not to the combined
// expression), the expression is shown once with a caret, and shortcut
// values (times, sizes) are checked before anything is sent.
func TestExpressionErrorsPointIntoTypedText(t *testing.T) {
	for _, tt := range []struct {
		args []string
		want []string
	}{
		{[]string{"find", "--where", "foo = 1", "--name", "x"},
			[]string{"--where: expression: column 1: unknown field \"foo\"", "\n  foo = 1\n  ^\n"}},
		{[]string{"find", "--name", "x", "--where", "size > 1", "--where", "size > lots"},
			[]string{"column 8", "\n  size > lots\n         ^\n"}},
		{[]string{"find", "--where", "size >"}, []string{"\n  size >\n"}},
		{[]string{"find", "--since", "lastweek"}, []string{"--since: invalid time \"lastweek\""}},
		{[]string{"changes", "--until", "2026-13-01"}, []string{"--until: invalid time"}},
		{[]string{"find", "--modified", "2026-01-01..soon"}, []string{"--modified: invalid time \"soon\""}},
		{[]string{"find", "--created", "yesterdy"}, []string{"--created: invalid time"}},
		{[]string{"find", "--min-size", "lots"}, []string{"--min-size"}},
		{[]string{"find", "--where", "path ~ '/a/*' and event = move"}, []string{"unknown field \"event\""}},
	} {
		fb := &fakeBackend{}
		r := runCLI(t, fb, 0, tt.args...)
		if r.code != ExitUsage {
			t.Errorf("%v: exit %d, want %d (stderr %q)", tt.args, r.code, ExitUsage, r.stderr)
		}
		for _, w := range tt.want {
			if !strings.Contains(r.stderr, w) {
				t.Errorf("%v: stderr %q does not contain %q", tt.args, r.stderr, w)
			}
		}
		if strings.Count(r.stderr, "size >\n") > 1 {
			t.Errorf("%v: expression printed more than once:\n%s", tt.args, r.stderr)
		}
		if len(fb.reqs) != 0 {
			t.Errorf("%v: invalid expression was sent: %+v", tt.args, fb.reqs)
		}
	}

	// Expression errors only the daemon detects (enum values) are usage
	// errors too.
	fb := &fakeBackend{err: &ipc.RemoteError{Message: "expression: column 8: unknown kind \"bogus\""}}
	if r := runCLI(t, fb, 0, "find", "--type", "bogus"); r.code != ExitUsage || !strings.Contains(r.stderr, "unknown kind") {
		t.Errorf("remote expression error: %+v", r)
	}
	fb = &fakeBackend{err: &ipc.RemoteError{Message: "database is locked"}}
	if r := runCLI(t, fb, 0, "find"); r.code != ExitError {
		t.Errorf("other remote error: %+v", r)
	}
}

// 'config set socket' while the daemon runs: the daemon is notified on the
// socket it listens on (not the new one), the user is told that the change
// needs a restart, and later commands still reach the running daemon.
func TestConfigSetSocketKeepsTheRunningDaemonReachable(t *testing.T) {
	// Socket paths must fit into sun_path (104 bytes on macOS, whose
	// default TMPDIR is long).
	base := ""
	if len(os.TempDir()) > 60 {
		base = "/tmp"
	}
	dir, err := os.MkdirTemp(base, "iwcli")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	cfg := config.Default()
	cfg.DataDir = filepath.Join(dir, "data")
	cfg.Socket = filepath.Join(dir, "old.sock")
	if err := os.Mkdir(cfg.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "config.toml")
	if err := cfg.Save(p); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var ops []string
	srv, err := ipc.Listen(cfg.Socket, func(_ context.Context, req *engine.Request, _ access.Creds, emit func(engine.Row) error) (engine.Summary, error) {
		mu.Lock()
		ops = append(ops, req.Op)
		mu.Unlock()
		if req.Op == engine.OpLs {
			return engine.Summary{Count: 1}, emit(engine.Row{"path": "/srv/data"})
		}
		return engine.Summary{}, nil
	}, ipc.Options{PeerCreds: func(*net.UnixConn) (access.Creds, error) { return access.Root, nil }}) // SO_PEERCRED is Linux-only
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.Serve(ctx)

	newSock := filepath.Join(dir, "new.sock")
	r := runCLI(t, nil, 0, "--config", p, "config", "set", "socket", newSock)
	if r.code != 0 {
		t.Fatalf("config set socket: %+v", r)
	}
	if strings.Contains(r.stderr, "not running") || !strings.Contains(r.stdout, "the daemon reloaded the configuration") {
		t.Errorf("the running daemon was not notified on its socket:\nstdout %s\nstderr %s", r.stdout, r.stderr)
	}
	for _, w := range []string{"socket takes effect only when the daemons restart", "it still listens on " + cfg.Socket, "systemctl restart"} {
		if !strings.Contains(r.stderr, w) {
			t.Errorf("stderr lacks %q:\n%s", w, r.stderr)
		}
	}
	if c, _ := config.Load(p); c.Socket != newSock {
		t.Errorf("saved socket = %q", c.Socket)
	}

	// Without --socket the CLI dials the configured (new) socket, finds
	// nobody there and falls back to the running daemon's socket.
	r = runCLI(t, nil, 0, "--config", p, "ls", "-f", "path")
	if r.code != 0 || r.stdout != "/srv/data\n" {
		t.Errorf("ls after config set socket: %+v", r)
	}
	mu.Lock()
	got := slices.Clone(ops)
	mu.Unlock()
	if want := []string{daemon.OpReload, engine.OpLs}; !slices.Equal(got, want) {
		t.Errorf("daemon saw %v, want %v", got, want)
	}

	// Restart-only keys are flagged also when they are not the socket.
	r = runCLI(t, nil, 0, "--config", p, "config", "set", "node_id", "7")
	if r.code != 0 || !strings.Contains(r.stderr, "node_id takes effect only when the daemons restart") {
		t.Errorf("config set node_id: %+v", r)
	}
	// Ordinary keys are not.
	r = runCLI(t, nil, 0, "--config", p, "config", "set", "thumbnails.enabled", "true")
	if r.code != 0 || strings.Contains(r.stderr, "restart") {
		t.Errorf("config set thumbnails.enabled: %+v", r)
	}
}

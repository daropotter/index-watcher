package engine

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/daropotter/index-watcher/internal/access"
	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/store"
)

const (
	sIFREG = 0o100000
	sIFDIR = 0o040000
)

// Test users.
var (
	alice = access.Creds{UID: 1000, GID: 1000, PID: 11}
	bob   = access.Creds{UID: 1001, GID: 1001, Groups: []uint32{50}, PID: 12}
	carol = access.Creds{UID: 1002, GID: 1002, PID: 13}
	root  = access.Root
)

// t0 is the base time of the fixture.
var t0 = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC).UnixNano()

func at(h int) int64 { return t0 + int64(h)*int64(time.Hour) }

// Hashes used by the fixture.
const (
	h1 = "1111111111111111aaaaaaaaaaaaaaaa"
	h2 = "2222222222222222bbbbbbbbbbbbbbbb"
	h3 = "3333333333333333cccccccccccccccc"
	h4 = "4444444444444444dddddddddddddddd"
)

// ver is one version of a fixture entry.
type ver struct {
	path  string
	mode  uint32 // full st_mode
	uid   uint32
	gid   uint32
	size  int64
	hash  string
	acl   string
	at    int64  // valid_from and event time
	event string // event type ("" = create for the first version, modify otherwise)
	mask  uint32
	thumb int64
}

type fixture struct {
	t     *testing.T
	db    *sql.DB
	inode int64
	paths map[string]int64 // path -> entry id
}

// openDB creates an empty database with the authoritative schema.
func openDB(t *testing.T) *sql.DB {
	t.Helper()
	schema, err := os.ReadFile(filepath.Join("..", "store", "migrations", "0001_init.sql"))
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "index.db")+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(string(schema)); err != nil {
		t.Fatalf("apply schema: %v", err)
	}
	return db
}

func (f *fixture) exec(q string, args ...any) sql.Result {
	f.t.Helper()
	res, err := f.db.Exec(q, args...)
	if err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
	return res
}

func (f *fixture) tree(path string) int64 {
	res := f.exec(`INSERT INTO trees(path, state, mount_point, fs_type, mount_source) VALUES (?, 'online', '/', 'ext4', '/dev/sda1')`, path)
	id, _ := res.LastInsertId()
	return id
}

func dir(path string, perm, uid, gid uint32) ver {
	return ver{path: path, mode: sIFDIR | perm, uid: uid, gid: gid, size: 4096}
}

func file(path string, perm, uid, gid uint32, size int64, hash string) ver {
	return ver{path: path, mode: sIFREG | perm, uid: uid, gid: gid, size: size, hash: hash}
}

// entry inserts an entry with its versions (and one event per version).
// deletedAt > 0 marks it deleted (with a delete event).
func (f *fixture) entry(tree int64, deletedAt int64, vers ...ver) int64 {
	f.t.Helper()
	f.inode++
	first := vers[0]
	if first.at == 0 {
		first.at = t0
		vers[0].at = t0
	}
	kind := "file"
	if first.mode&0o170000 == sIFDIR {
		kind = "dir"
	}
	res := f.exec(`INSERT INTO entries(tree_id, path, parent_path, name, kind, dev, inode, first_seen_ns, created_ns)
		VALUES (?, ?, ?, ?, ?, 1, ?, ?, ?)`, tree, first.path, filepath.Dir(first.path), filepath.Base(first.path),
		kind, f.inode, first.at, first.at)
	eid, _ := res.LastInsertId()
	var vid int64
	last := vers[len(vers)-1]
	for i, v := range vers {
		if v.at == 0 {
			v.at = vers[i-1].at + int64(time.Minute)
			vers[i].at = v.at
		}
		evType := v.event
		if evType == "" {
			evType = "create"
			if i > 0 {
				evType = "modify"
			}
		}
		mask := v.mask
		if i == 0 {
			mask |= 1
		}
		var validTo any
		if i+1 < len(vers) {
			next := vers[i+1].at
			if next == 0 {
				next = v.at + int64(time.Minute)
			}
			validTo = next
		} else if deletedAt > 0 {
			validTo = deletedAt
		}
		evRes := f.exec(`INSERT INTO events(time_ns, type, tree_id, entry_id, path, source) VALUES (?, ?, ?, ?, ?, 'fanotify')`,
			v.at, evType, tree, eid, v.path)
		evID, _ := evRes.LastInsertId()
		var thumb any
		if v.thumb != 0 {
			thumb = v.thumb
		}
		algo := ""
		if v.hash != "" {
			algo = "xxh3-128"
		}
		vRes := f.exec(`INSERT INTO versions(entry_id, seq, valid_from_ns, valid_to_ns, path, parent_path, name, kind, size, mode,
			uid, gid, nlink, dev, inode, mtime_ns, ctime_ns, atime_ns, btime_ns, acl, hash_algo, hash, thumb_id, change_mask, event_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			eid, i+1, v.at, validTo, v.path, filepath.Dir(v.path), filepath.Base(v.path), kind, v.size, v.mode,
			v.uid, v.gid, f.inode, v.at, v.at, v.at, first.at, v.acl, algo, v.hash, thumb, mask, evID)
		vid, _ = vRes.LastInsertId()
		f.exec(`UPDATE events SET version_id = ? WHERE id = ?`, vid, evID)
	}
	var del any
	if deletedAt > 0 {
		del = deletedAt
		f.exec(`INSERT INTO events(time_ns, type, tree_id, entry_id, path, source) VALUES (?, 'delete', ?, ?, ?, 'fanotify')`,
			deletedAt, tree, eid, last.path)
	}
	f.exec(`UPDATE entries SET current_version_id = ?, deleted_ns = ?, path = ?, parent_path = ?, name = ? WHERE id = ?`,
		vid, del, last.path, filepath.Dir(last.path), filepath.Base(last.path), eid)
	f.paths[last.path] = eid
	return eid
}

// liveFS is a fake LiveStatFunc for the directories above the trees.
type liveFS map[string]access.Perm

func (l liveFS) stat(p string) (*LiveInfo, error) {
	perm, ok := l[p]
	if !ok {
		return nil, &fs.PathError{Op: "lstat", Path: p, Err: fs.ErrNotExist}
	}
	return &LiveInfo{Perm: perm}, nil
}

// env is a test engine over the standard fixture.
type env struct {
	e   *Engine
	f   *fixture
	db  *sql.DB
	cfg *config.Config
}

// newEnv builds the standard fixture:
//
//	/                      live 0755 root
//	/root                  live 0700 root
//	/data                  tree root, 0755 root
//	  alice/               0700 alice
//	    secret.txt         0644 alice   h4
//	  shared/              0750 alice:50
//	    report.txt         0640 alice:50 h1 500
//	    private.txt        0600 alice:50 h1 500
//	  pub/                 0755 root
//	    a.txt              0644 bob     h2 300 (thumbnail)
//	    b.txt              0644 alice   h2 300
//	    c.txt              0644 alice   h1 500
//	    hidden.txt         0600 alice   h3 200 (thumbnail)
//	    acl.txt            0600 alice + ACL user:carol:r, mask r   h3 200
//	    old.txt            deleted, 0644 alice h2 300
//	    doc.txt            renamed from draft.txt, then chmod 0600; 3 versions
//	    sub/               0711 root
//	      x.txt            0644 root
//	/root/vault            tree root, 0700 root
//	  v.txt                0644 root
func newEnv(t *testing.T) *env {
	t.Helper()
	db := openDB(t)
	f := &fixture{t: t, db: db, paths: map[string]int64{}}
	data := f.tree("/data")
	vault := f.tree("/root/vault")

	res := f.exec(`INSERT INTO thumbnails(sha256, mime, width, height, data) VALUES ('s1', 'image/jpeg', 4, 3, X'FFD8FFD9')`)
	thumbID, _ := res.LastInsertId()

	f.entry(data, 0, dir("/data", 0o755, 0, 0))
	f.entry(data, 0, dir("/data/alice", 0o700, 1000, 1000))
	f.entry(data, 0, file("/data/alice/secret.txt", 0o644, 1000, 1000, 50, h4))
	f.entry(data, 0, dir("/data/shared", 0o750, 1000, 50))
	f.entry(data, 0, file("/data/shared/report.txt", 0o640, 1000, 50, 500, h1))
	f.entry(data, 0, file("/data/shared/private.txt", 0o600, 1000, 50, 500, h1))
	f.entry(data, 0, dir("/data/pub", 0o755, 0, 0))
	a := file("/data/pub/a.txt", 0o644, 1001, 1001, 300, h2)
	a.thumb = thumbID
	f.entry(data, 0, a)
	f.entry(data, 0, file("/data/pub/b.txt", 0o644, 1000, 1000, 300, h2))
	f.entry(data, 0, file("/data/pub/c.txt", 0o644, 1000, 1000, 500, h1))
	hidden := file("/data/pub/hidden.txt", 0o600, 1000, 1000, 200, h3)
	hidden.thumb = thumbID
	f.entry(data, 0, hidden)
	acl := file("/data/pub/acl.txt", 0o640, 1000, 1000, 200, h3)
	acl.acl = `{"e":[{"t":"user_obj","p":6},{"t":"user","id":1002,"p":4},{"t":"group_obj","p":0},{"t":"mask","p":4},{"t":"other","p":0}]}`
	f.entry(data, 0, acl)
	f.entry(data, at(5), file("/data/pub/old.txt", 0o644, 1000, 1000, 300, h2))

	v1 := file("/data/pub/draft.txt", 0o644, 1000, 1000, 10, h2)
	v1.at = at(1)
	v2 := file("/data/pub/doc.txt", 0o644, 1000, 1000, 10, h2)
	v2.at, v2.event, v2.mask = at(2), "move", 128
	v3 := file("/data/pub/doc.txt", 0o600, 1000, 1000, 10, h2)
	v3.at, v3.event, v3.mask = at(3), "attrib", 4
	doc := f.entry(data, 0, v1, v2, v3)
	f.exec(`UPDATE events SET old_path = '/data/pub/draft.txt' WHERE entry_id = ? AND type = 'move'`, doc)
	// An event that produced no version (e.g. touch without recorded change).
	f.exec(`INSERT INTO events(time_ns, type, tree_id, entry_id, path, source) VALUES (?, 'attrib', ?, ?, '/data/pub/doc.txt', 'fanotify')`,
		at(4), data, doc)

	f.entry(data, 0, dir("/data/pub/sub", 0o711, 0, 0))
	f.entry(data, 0, file("/data/pub/sub/x.txt", 0o644, 0, 0, 1, h4))

	f.entry(vault, 0, dir("/root/vault", 0o700, 0, 0))
	f.entry(vault, 0, file("/root/vault/v.txt", 0o644, 0, 0, 5, h4))

	// Tree-level event without an entry.
	f.exec(`INSERT INTO events(time_ns, type, tree_id, path, source, detail) VALUES (?, 'tree_offline', ?, '/data', 'mount', 'unmounted')`, at(6), data)

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Trees = []config.Tree{{Path: "/data", Backend: "auto"}, {Path: "/root/vault", Backend: "inotify"}}

	e := New(&store.Store{DB: db}, cfg)
	e.SetLiveStat(liveFS{
		"/":     {Mode: sIFDIR | 0o755},
		"/root": {Mode: sIFDIR | 0o700},
	}.stat)
	e.now = func() time.Time { return time.Unix(0, at(10)) }
	e.SetResetMountFunc(func(*config.Config, string) error { return errors.New("unexpected reset-mount") })
	e.SetPruneFunc(func(context.Context, int64) (int64, error) { return 0, errors.New("unexpected prune") })
	return &env{e: e, f: f, db: db, cfg: cfg}
}

// exec runs a request and returns its rows.
func (v *env) exec(t *testing.T, c access.Creds, req Request) ([]Row, Summary, error) {
	t.Helper()
	var rows []Row
	sum, err := v.e.Execute(context.Background(), &req, c, func(r Row) error {
		rows = append(rows, r)
		return nil
	})
	return rows, sum, err
}

// must runs a request that must succeed.
func (v *env) must(t *testing.T, c access.Creds, req Request) ([]Row, Summary) {
	t.Helper()
	rows, sum, err := v.exec(t, c, req)
	if err != nil {
		t.Fatalf("Execute(%+v) as uid %d: %v", req, c.UID, err)
	}
	if sum.Count != len(rows) && req.Op != OpPrune {
		t.Fatalf("summary count %d, emitted %d", sum.Count, len(rows))
	}
	return rows, sum
}

// col extracts one field from rows.
func col(rows []Row, field string) []any {
	out := make([]any, len(rows))
	for i, r := range rows {
		out[i] = r[field]
	}
	return out
}

// paths extracts the path field as strings.
func paths(rows []Row) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		s, _ := r["path"].(string)
		out[i] = s
	}
	return out
}

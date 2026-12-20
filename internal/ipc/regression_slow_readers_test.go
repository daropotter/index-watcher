package ipc

import (
	"context"
	"database/sql"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daropotter/index-watcher/internal/access"
	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/engine"
	"github.com/daropotter/index-watcher/internal/store"
)

// A query holds a connection of the store's read pool while it streams
// rows. Clients that send a request and then do not read the response
// block the server in Write while it keeps that connection. One
// unprivileged user with as many such requests as the per-uid connection
// limit allows must not be able to stall other users' queries, and root's
// queries must always get through (engine read limits and the socket's root
// reserve).
func TestSlowReadersDoNotStarveOthers(t *testing.T) {
	dir := shortTempDir(t)
	dbPath := filepath.Join(dir, "index.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	w, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.Exec(`INSERT INTO trees(path, state) VALUES ('/srv/t', 'online')`); err != nil {
		t.Fatal(err)
	}
	// 50k tree-level events visible to everybody: far more than the
	// socket buffers hold.
	if _, err := w.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 50000)
		INSERT INTO events(time_ns, type, tree_id, path, source) SELECT i, 'tree_online', 1, '/srv/t', 'mount' FROM n`); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Trees = []config.Tree{{Path: "/srv/t", Backend: "auto"}}
	e := engine.New(st, cfg)
	e.SetLiveStat(func(string) (*engine.LiveInfo, error) {
		return &engine.LiveInfo{Perm: access.Perm{Mode: 0o040755}}, nil
	})
	const attackers = 8 // = the default per-uid connection limit (32/4)
	var n atomic.Int32
	var next atomic.Pointer[access.Creds]
	creds := func(*net.UnixConn) (access.Creds, error) {
		if n.Add(1) <= attackers {
			return access.Creds{UID: 1000, GID: 1000, PID: 7}, nil // the attacker
		}
		return *next.Load(), nil
	}
	sock, _, _ := startServer(t, Handler(e.Execute), Options{PeerCreds: creds})

	// Attacker: requests whose answers are never read.
	for i := 0; i < attackers; i++ {
		c, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		if _, err := c.Write([]byte(`{"request":{"op":"changes"}}` + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(time.Second) // let the server fill the socket buffers

	for _, c := range []access.Creds{access.Root, {UID: 1001, GID: 1001, PID: 8}} {
		next.Store(&c)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		start := time.Now()
		_, err = Do(ctx, sock, &engine.Request{Op: "trees"}, nil)
		cancel()
		if err != nil {
			t.Errorf("uid %d blocked by another user's unread requests: %v after %v", c.UID, err, time.Since(start))
		}
	}
}

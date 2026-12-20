package engine

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/daropotter/index-watcher/internal/access"
	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/store"
)

// The daemon builds the engine on the indexer's read-write store, whose
// Store.DB is the query_only read pool: reset-mount must write through the
// store's write connection.
func TestResetMountOnRealStore(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	tx, err := st.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ts, err := tx.EnsureTree("/data")
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.SetTreeState(ts.ID, model.TreeOffline, "mount changed", 1,
		&model.MountIdentity{MountPoint: "/data", FSType: "cifs", Source: "//old/share", Root: "/", FSID: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.DataDir = filepath.Join(dir, "data")
	cfg.Trees = []config.Tree{{Path: "/data"}, {Path: "/new"}}
	e := New(st, cfg)
	var notified []string
	e.SetResetMountFunc(func(_ *config.Config, p string) error { notified = append(notified, p); return nil })
	for _, p := range []string{"/data", "/new"} {
		if _, err := e.Execute(ctx, &Request{Op: OpResetMount, Path: p}, access.Root, func(Row) error { return nil }); err != nil {
			t.Fatalf("reset-mount %s on the daemon's store: %v", p, err)
		}
	}
	trees, err := st.Trees(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, ts := range trees {
		if ts.Identity != nil {
			t.Errorf("identity of %s not reset: %+v", ts.Path, ts.Identity)
		}
	}
	if len(trees) != 2 || len(notified) != 2 || notified[0] != "/data" || notified[1] != "/new" {
		t.Errorf("trees %+v, watcher notified for %v", trees, notified)
	}
}

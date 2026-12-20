package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/daropotter/index-watcher/internal/access"
	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/engine"
	"github.com/daropotter/index-watcher/internal/store"
)

// The daemon answers op "status" itself so that it can redact rows for
// non-root callers. Op names are matched exactly before any dispatch: a
// variant spelling ("Status", " status") must not bypass the daemon's
// handling and reach another handler with unredacted status data.
func TestStatusOpVariantsCannotBypassRedaction(t *testing.T) {
	d, _ := newTestDaemon(t)
	cfg := d.config()
	cfg.Trees = []config.Tree{{Path: "/srv-review-tree", Backend: "auto"}}
	if err := ensureDataDir(cfg.DataDir); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	d.store = st
	// Same wiring as daemon.setup.
	d.engine = engine.New(st, cfg)
	d.engine.SetLiveStat(func(p string) (*engine.LiveInfo, error) {
		// "/" is world readable/searchable (live lstat above the trees).
		return &engine.LiveInfo{Perm: access.Perm{Mode: 0o040755}}, nil
	})

	secret := "indexer: statx /srv-review-tree/alice/private/salary.ods: input/output error"
	tx, err := st.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ts, err := tx.EnsureTree("/srv-review-tree")
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.SetTreeState(ts.ID, "offline", secret, 1, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	user := access.Creds{UID: 1000, GID: 1000, PID: 1}
	run := func(op string) ([]engine.Row, error) {
		var rows []engine.Row
		_, err := d.handle(context.Background(), &engine.Request{Op: op}, user, func(r engine.Row) error {
			rows = append(rows, r)
			return nil
		})
		return rows, err
	}
	leaks := func(rows []engine.Row) bool {
		for _, r := range rows {
			for _, v := range r {
				if s, _ := v.(string); strings.Contains(s, "/alice/private/") {
					return true
				}
			}
		}
		return false
	}
	rows, err := run("status")
	if err != nil || len(rows) == 0 || leaks(rows) {
		t.Fatalf("op status: %v %v", rows, err)
	}
	for _, op := range []string{"Status", "STATUS", " status", "status\n", "reload ", "bogus"} {
		rows, err := run(op)
		var ue *engine.UsageError
		if !errors.As(err, &ue) || len(rows) != 0 {
			t.Errorf("op %q: rows %v, err %v; want an unknown-op usage error", op, rows, err)
		}
	}
}

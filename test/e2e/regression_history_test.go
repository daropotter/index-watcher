//go:build e2e && linux

package e2e

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A non-root user who can see a file but not read it gets its history with
// the hash nulled (DESIGN §10: default-only content fields are nulled per
// row), not an empty result, although the CLI sends the default fields it
// displays.
func TestHistoryOfVisibleUnreadableFile(t *testing.T) {
	e := theEnv
	dir := filepath.Join(e.home, "reg-hist")
	mkdir(t, dir, 0o755, 0, 0)
	f := filepath.Join(dir, "root-only.txt")
	writeFile(t, f, []byte("root only\n"), 0o600, 0, 0)
	e.waitIdle(t)

	if got := e.rows(t, nil, "history", f); len(got) == 0 {
		t.Fatalf("root has no history for %s", f)
	}
	if got := e.rows(t, bob, "ls", dir); !hasPath(got, f) {
		t.Fatalf("bob cannot see %s at all (test premise): %v", f, paths(got))
	}
	got := e.rows(t, bob, "history", f)
	if len(got) == 0 {
		t.Fatalf("bob sees %s in 'ls' but 'history' returns nothing", f)
	}
	for _, r := range got {
		if r["hash"] != nil {
			t.Errorf("bob sees the hash of an unreadable file: %v", r)
		}
	}
}

// The default history output carries the event time: a deletion is shown
// when it happened, not at the start of the previous version.
func TestHistoryDefaultShowsDeletionTime(t *testing.T) {
	e := theEnv
	dir := filepath.Join(e.plain, "reg-histdel")
	mkdir(t, dir, 0o755, 0, 0)
	f := filepath.Join(dir, "gone.txt")
	writeFile(t, f, []byte("x\n"), 0o644, 0, 0)
	e.waitIdle(t)
	time.Sleep(2 * time.Second)
	if err := os.Remove(f); err != nil {
		t.Fatal(err)
	}
	e.waitIdle(t)
	rows := e.rows(t, nil, "history", f, "--date-format", "unix")
	var created, deleted string
	for _, r := range rows {
		switch str(r["event"]) {
		case "create":
			created = str(r["time"])
		case "delete":
			deleted = str(r["time"])
		}
	}
	if created == "" || deleted == "" {
		t.Fatalf("default history lacks the create/delete times: %v", rows)
	}
	if deleted == created {
		t.Errorf("default history shows the delete event at the creation time (%s): %v", deleted, rows)
	}
}

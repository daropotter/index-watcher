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

// By default history lists only events that changed something recorded,
// plus deletions; --all-events adds the ones that changed nothing (the
// close_write after a write, a chmod/chown to the same values), shown
// without a change.
func TestHistoryHidesNoChangeEventsByDefault(t *testing.T) {
	e := theEnv
	dir := filepath.Join(e.plain, "reg-histquiet")
	mkdir(t, dir, 0o755, 0, 0)
	f := filepath.Join(dir, "log.txt")
	writeFile(t, f, []byte("one\n"), 0o644, 0, 0)
	e.waitIdle(t)
	writeFile(t, f, []byte("one\ntwo\n"), 0o644, 0, 0)
	e.waitIdle(t)
	if err := os.Remove(f); err != nil {
		t.Fatal(err)
	}
	e.waitIdle(t)

	all := e.rows(t, nil, "history", f, "--all-events", "-f", "event,change")
	quiet := 0
	for _, r := range all {
		if r["change"] == nil && str(r["event"]) != "delete" {
			quiet++
		}
	}
	if quiet == 0 {
		t.Fatalf("no event without a change (or --all-events ignored): %v", all)
	}
	def := e.rows(t, nil, "history", f, "-f", "event,change")
	if len(def) != len(all)-quiet {
		t.Fatalf("default history has %d rows, want %d (all %v, default %v)", len(def), len(all)-quiet, all, def)
	}
	var sawDelete bool
	for _, r := range def {
		ev := str(r["event"])
		if ev == "delete" {
			sawDelete = true
			continue
		}
		if r["change"] == nil {
			t.Errorf("default history lists an event without a change: %v", r)
		}
	}
	if !sawDelete {
		t.Errorf("default history lacks the deletion: %v", def)
	}
}

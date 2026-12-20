package engine

import (
	"fmt"
	"testing"
)

// History hides create/modify/attrib events without a version by default
// and keeps deletions, moves and entry-less tree events; AllEvents shows
// everything. Limit counts the rows after the filter; the filter applies
// to non-root callers, whatever fields are requested, and with --event.
func TestHistoryQuietEvents(t *testing.T) {
	v := newEnv(t)
	doc := v.f.paths["/data/pub/doc.txt"]
	old := v.f.paths["/data/pub/old.txt"]
	// More no-version events on doc.txt: a modify (close_write after a
	// write), a create (create job on an existing entry), and a move that
	// produced no version (kept: moves are always listed).
	for i, typ := range []string{"modify", "create", "move"} {
		v.f.exec(`INSERT INTO events(time_ns, type, tree_id, entry_id, path, source) VALUES (?, ?, 1, ?, '/data/pub/doc.txt', 'fanotify')`,
			at(7)+int64(i), typ, doc)
	}
	// A no-version attrib on the deleted old.txt before its deletion.
	v.f.exec(`INSERT INTO events(time_ns, type, tree_id, entry_id, path, source) VALUES (?, 'attrib', 1, ?, '/data/pub/old.txt', 'fanotify')`,
		at(4), old)

	ev := func(rows []Row) string { return fmt.Sprint(col(rows, "event")) }

	// doc.txt: default hides attrib@4, modify@7, create@7; keeps the move.
	rows, _ := v.must(t, root, Request{Op: OpHistory, Path: "/data/pub/doc.txt"})
	if got := ev(rows); got != "[create move attrib move]" {
		t.Errorf("default doc events %s", got)
	}
	rows, _ = v.must(t, root, Request{Op: OpHistory, Path: "/data/pub/doc.txt", AllEvents: true})
	if got := ev(rows); got != "[create move attrib attrib modify create move]" {
		t.Errorf("all doc events %s", got)
	}

	// Deleted file: the deletion is kept, the no-version attrib hidden.
	rows, _ = v.must(t, root, Request{Op: OpHistory, Path: "/data/pub/old.txt"})
	if got := ev(rows); got != "[create delete]" {
		t.Errorf("default old.txt events %s", got)
	}
	rows, _ = v.must(t, root, Request{Op: OpHistory, Path: "/data/pub/old.txt", AllEvents: true})
	if got := ev(rows); got != "[create attrib delete]" {
		t.Errorf("all old.txt events %s", got)
	}

	// Entry-less tree events at the path are kept by default.
	rows, _ = v.must(t, root, Request{Op: OpHistory, Path: "/data"})
	if got := ev(rows); got != "[create tree_offline]" {
		t.Errorf("default /data events %s", got)
	}

	// Non-root caller: same filter.
	rows, _ = v.must(t, bob, Request{Op: OpHistory, Path: "/data/pub/doc.txt"})
	if got := ev(rows); got != "[create move attrib move]" {
		t.Errorf("bob default doc events %s", got)
	}
	rows, _ = v.must(t, bob, Request{Op: OpHistory, Path: "/data/pub/doc.txt", AllEvents: true})
	if got := ev(rows); got != "[create move attrib attrib modify create move]" {
		t.Errorf("bob all doc events %s", got)
	}

	// The filter does not depend on the requested fields.
	rows, _ = v.must(t, root, Request{Op: OpHistory, Path: "/data/pub/doc.txt", Fields: []string{"time"}})
	if len(rows) != 4 {
		t.Errorf("fields [time]: %d rows, want 4: %v", len(rows), rows)
	}

	// Limit counts rows after the filter: newest first, one row is the
	// kept no-version move, the next the attrib that changed the mode.
	rows, _ = v.must(t, root, Request{Op: OpHistory, Path: "/data/pub/doc.txt", Sort: []string{"-time"}, Limit: 2})
	if got := fmt.Sprint(col(rows, "event"), col(rows, "change")); got != "[move attrib] [<nil> mode]" {
		t.Errorf("default -time limit 2: %s", got)
	}
	rows, _ = v.must(t, root, Request{Op: OpHistory, Path: "/data/pub/doc.txt", Limit: 10})
	if len(rows) != 4 {
		t.Errorf("default limit 10: %d rows", len(rows))
	}
	rows, _ = v.must(t, root, Request{Op: OpHistory, Path: "/data/pub/doc.txt", Sort: []string{"-time"}, Limit: 2, AllEvents: true})
	if got := ev(rows); got != "[move create]" {
		t.Errorf("all -time limit 2: %s", got)
	}

	// An event filter combines with the default: modify events of doc.txt
	// are all no-version ones.
	rows, _ = v.must(t, root, Request{Op: OpHistory, Path: "/data/pub/doc.txt", Expr: "event = modify"})
	if len(rows) != 0 {
		t.Errorf("default event=modify: %v", rows)
	}
	rows, _ = v.must(t, root, Request{Op: OpHistory, Path: "/data/pub/doc.txt", Expr: "event = modify", AllEvents: true})
	if len(rows) != 1 || rows[0]["change"] != nil {
		t.Errorf("all event=modify: %v", rows)
	}

	// changes is unaffected (AllEvents is a history option): every event at
	// doc.txt (the create of draft.txt is not at that path).
	rows, _ = v.must(t, root, Request{Op: OpChanges, Path: "/data/pub/doc.txt"})
	rowsAll, _ := v.must(t, root, Request{Op: OpChanges, Path: "/data/pub/doc.txt", AllEvents: true})
	if len(rows) != len(rowsAll) || len(rows) != 6 {
		t.Errorf("changes: %d rows, with AllEvents %d", len(rows), len(rowsAll))
	}
}

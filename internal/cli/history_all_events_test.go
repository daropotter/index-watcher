package cli

import "testing"

// --all-events maps to Request.AllEvents; without it history asks for the
// default (no-change events left out).
func TestHistoryAllEventsFlag(t *testing.T) {
	fb := &fakeBackend{}
	if r := runCLI(t, fb, 1000, "history", "/t/a.txt"); r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	if req := fb.last(t); req.AllEvents {
		t.Errorf("default history request sets AllEvents: %+v", req)
	}
	if r := runCLI(t, fb, 1000, "history", "/t/a.txt", "--all-events", "--event", "modify"); r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	if req := fb.last(t); !req.AllEvents || req.Expr != "event = 'modify'" {
		t.Errorf("--all-events request = %+v", req)
	}
	// Only history has the flag.
	if r := runCLI(t, fb, 1000, "changes", "/t", "--all-events"); r.code != 2 {
		t.Errorf("changes --all-events: exit %d", r.code)
	}
}

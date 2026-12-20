package config

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// watchHarness runs a watch function in the background and counts calls.
type watchHarness struct {
	calls  atomic.Int64
	notify chan struct{}
	cancel context.CancelFunc
	done   chan error
}

func startWatch(t *testing.T, fn func(ctx context.Context, path string, onChange func()) error, path string) *watchHarness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	h := &watchHarness{notify: make(chan struct{}, 100), cancel: cancel, done: make(chan error, 1)}
	go func() {
		h.done <- fn(ctx, path, func() {
			h.calls.Add(1)
			h.notify <- struct{}{}
		})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-h.done:
			if err != nil {
				t.Errorf("watch returned %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("watch did not return after cancel")
		}
	})
	return h
}

// waitCall waits for one onChange call.
func (h *watchHarness) waitCall(t *testing.T, what string) {
	t.Helper()
	select {
	case <-h.notify:
	case <-time.After(5 * time.Second):
		t.Fatalf("no onChange after %s", what)
	}
}

// expectQuiet asserts that no call arrives within d.
func (h *watchHarness) expectQuiet(t *testing.T, d time.Duration, what string) {
	t.Helper()
	select {
	case <-h.notify:
		t.Fatalf("unexpected onChange after %s", what)
	case <-time.After(d):
	}
}

func TestPollWatch(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.toml")
	writeFile(t, p, "a")
	fast := func(ctx context.Context, path string, onChange func()) error {
		return pollWatch(ctx, path, 20*time.Millisecond, onChange)
	}
	h := startWatch(t, fast, p)
	time.Sleep(50 * time.Millisecond)
	writeFile(t, p, "bb")
	h.waitCall(t, "write")
	writeFile(t, filepath.Join(dir, "other"), "x")
	h.expectQuiet(t, 300*time.Millisecond, "unrelated file")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	h.waitCall(t, "remove")
	if err := Default().Save(p); err != nil {
		t.Fatal(err)
	}
	h.waitCall(t, "save")
}

func TestWatchCancel(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.toml")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Watch(ctx, p, func() {}) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Watch = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Watch did not return")
	}
}

func TestWatchDetectsChanges(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.toml")
	writeFile(t, p, "a")
	h := startWatch(t, Watch, p)
	time.Sleep(100 * time.Millisecond) // let the watch get established

	// In-place write.
	writeFile(t, p, "b")
	h.waitCall(t, "in-place write")

	// Atomic replace (tmp + rename), as Config.Save does.
	if err := Default().Save(p); err != nil {
		t.Fatal(err)
	}
	h.waitCall(t, "atomic save")
	h.expectQuiet(t, 1500*time.Millisecond, "a single save")

	// Unrelated files in the same directory are ignored.
	writeFile(t, filepath.Join(dir, "unrelated.toml"), "x")
	h.expectQuiet(t, 1500*time.Millisecond, "unrelated file")

	// Deletion is a change too.
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	h.waitCall(t, "delete")
}

func TestWatchDebounces(t *testing.T) {
	if testing.Short() {
		t.Skip("timing test")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "config.toml")
	writeFile(t, p, "a")
	h := startWatch(t, Watch, p)
	time.Sleep(100 * time.Millisecond)
	for i := 0; i < 10; i++ {
		writeFile(t, p, string(rune('a'+i)))
		time.Sleep(20 * time.Millisecond)
	}
	h.waitCall(t, "burst")
	h.expectQuiet(t, 1500*time.Millisecond, "burst (debounced)")
	if n := h.calls.Load(); n != 1 {
		t.Errorf("calls = %d, want 1", n)
	}
}

func TestWatchDirectoryAppearsLater(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "etc")
	p := filepath.Join(dir, "config.toml")
	h := startWatch(t, Watch, p)
	time.Sleep(100 * time.Millisecond)
	if err := Default().Save(p); err != nil { // creates the directory
		t.Fatal(err)
	}
	h.waitCall(t, "directory created")
	// Once the directory exists, subsequent writes are seen.
	time.Sleep(2500 * time.Millisecond)
	for len(h.notify) > 0 {
		<-h.notify
	}
	writeFile(t, p, "x")
	h.waitCall(t, "write after directory appeared")
}

func TestWatchDirectoryRemovedAndRecreated(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "etc")
	p := filepath.Join(dir, "config.toml")
	if err := Default().Save(p); err != nil {
		t.Fatal(err)
	}
	h := startWatch(t, Watch, p)
	time.Sleep(100 * time.Millisecond)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	h.waitCall(t, "directory removed")
	if err := Default().Save(p); err != nil {
		t.Fatal(err)
	}
	h.waitCall(t, "directory recreated")
}

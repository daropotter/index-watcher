//go:build linux

package watch

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A directory removed while its handle is being resolved (rm -rf racing
// with the event reader) must not be reported under the path readlink
// gives for it then, "<path> (deleted)": the events below it are dropped
// instead (DESIGN §6.1).
func TestResolveDirRemovedDuringResolution(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("open_by_handle_at needs CAP_DAC_READ_SEARCH")
	}
	root := mountTmpfs(t, "iwresolve") // tmpfs: file handles work (overlayfs may lack them)
	dir := filepath.Join(root, "n")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	h, mountID, err := unix.NameToHandleAt(unix.AT_FDCWD, dir, 0)
	if err != nil {
		t.Skipf("file handles not supported here: %v", err)
	}
	rec := &fanRecord{handleType: h.Type(), handle: h.Bytes()}
	m := &fanRoot{path: root, mountID: mountID}
	newRS := func() *fanResolver { return &fanResolver{fds: map[string]int{}, cache: map[string]string{}} }

	if got := newRS().resolve(rec, m); got != dir {
		t.Fatalf("resolve = %q, want %q", got, dir)
	}

	testHookAfterReadlink = func() {
		if err := os.Remove(dir); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { testHookAfterReadlink = nil })
	if got := newRS().resolve(rec, m); got != "" {
		t.Fatalf("resolve of a directory removed meanwhile = %q, want none", got)
	}
}

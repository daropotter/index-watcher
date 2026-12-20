//go:build linux

package jobs

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestDescriptorShortageKeepsJobPending exhausts the descriptor limit for
// real (RLIMIT_NOFILE): reading a valid job file then fails with EMFILE.
// That says nothing about the job, so it must stay pending instead of being
// moved to .bad (which would lose the change it describes).
func TestDescriptorShortageKeepsJobPending(t *testing.T) {
	dir := t.TempDir()
	q := openQueue(t, dir)
	w := newWriter(t, dir, 0)
	writeID(t, w, 1001, "/t/a")
	waitLen(t, q, 1)

	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &old); err != nil {
		t.Fatal(err)
	}
	lim := old
	lim.Cur = uint64(len(ents) - 1) // every further open fails with EMFILE
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
		t.Fatal(err)
	}
	j, terr := q.TryNext()
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &old); err != nil {
		t.Fatal(err)
	}
	if j != nil {
		t.Skip("open did not fail; cannot simulate EMFILE here")
	}
	if terr == nil {
		t.Error("TryNext hid the read error")
	}
	bad, _ := os.ReadDir(filepath.Join(dir, badDirName))
	if len(bad) > 0 {
		t.Errorf("valid job moved to %s after a transient EMFILE: %v", badDirName, bad[0].Name())
	}
	if j, err := q.TryNext(); j == nil || err != nil {
		t.Errorf("valid job lost: not returned after the descriptor shortage ended (%v)", err)
	}
}

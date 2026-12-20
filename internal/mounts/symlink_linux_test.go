//go:build linux

package mounts

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A tree whose configured path goes through a symlink (e.g. /home ->
// /var/home on ostree systems, or a hand-edited config) lives on the mount
// the symlink leads to. CheckTree resolves the path before looking up its
// mount: the identity is the share's, and when the share is unmounted the
// tree is offline (it used to be reported online, with the probe following
// the symlink to the empty mount point, so a rescan deleted every entry).
func TestCheckTreeThroughSymlinkedPathTmpfs(t *testing.T) {
	requireRoot(t)
	base := t.TempDir()
	real := filepath.Join(base, "var", "share")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "var"), filepath.Join(base, "home")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount("iwsymshare", real, "tmpfs", 0, "size=1m"); err != nil {
		t.Fatalf("mount: %v", err)
	}
	mounted := true
	defer func() {
		if mounted {
			_ = unix.Unmount(real, unix.MNT_DETACH)
		}
	}()
	root := filepath.Join(base, "home", "share") // configured tree path

	st := CheckTree(root, nil, 5*time.Second)
	if !st.Online || st.Identity == nil {
		t.Fatalf("initial check: %+v", st)
	}
	if st.Identity.FSType != "tmpfs" {
		t.Errorf("recorded identity is %+v, not the tmpfs share the tree lives on", *st.Identity)
	}
	id := *st.Identity

	if err := unix.Unmount(real, 0); err != nil {
		t.Fatal(err)
	}
	mounted = false
	st = CheckTree(root, &id, 5*time.Second)
	if st.Online {
		t.Errorf("share unmounted but CheckTree reports the tree online (%+v): a rescan would delete all entries", st)
	}
}

//go:build linux

package indexer

import (
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func requireRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root (mount)")
	}
}

func TestRescanDoesNotCrossMounts(t *testing.T) {
	requireRoot(t)
	e := newEnv(t)
	e.write("local", "l")
	e.mkdir("mnt")
	if err := unix.Mount("tmpfs", e.p("mnt"), "tmpfs", 0, "size=1m"); err != nil {
		t.Skipf("cannot mount tmpfs: %v", err)
	}
	t.Cleanup(func() { unix.Unmount(e.p("mnt"), unix.MNT_DETACH) })
	e.write("mnt/inside", "i")
	e.rescan("")
	e.live("local")
	if r := e.entry("mnt/inside"); r != nil {
		t.Fatalf("crossed into another filesystem: %+v", r)
	}
	// Index the underlying directory, then make sure the mount point and
	// anything recorded below it are never deleted by later scans.
	if err := unix.Unmount(e.p("mnt"), 0); err != nil {
		t.Fatal(err)
	}
	e.write("mnt/under", "u")
	e.rescan("")
	e.live("mnt/under")
	if err := unix.Mount("tmpfs", e.p("mnt"), "tmpfs", 0, "size=1m"); err != nil {
		t.Fatal(err)
	}
	e.rescan("")
	e.live("mnt")
	e.live("mnt/under")
}

func TestRescanBindMountLoop(t *testing.T) {
	requireRoot(t)
	e := newEnv(t)
	e.write("a/f", "1")
	e.mkdir("a/loop")
	if err := unix.Mount(e.p("a"), e.p("a/loop"), "", unix.MS_BIND, ""); err != nil {
		t.Skipf("cannot bind mount: %v", err)
	}
	t.Cleanup(func() { unix.Unmount(e.p("a/loop"), unix.MNT_DETACH) })
	e.rescan("") // must terminate
	e.live("a/f")
	if r := e.entry("a/loop/loop"); r != nil {
		t.Fatalf("walked into the loop: %+v", r)
	}
}

func TestRescanUnreadableDirAsUser(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read everything")
	}
	e := newEnv(t)
	e.write("locked/a", "1")
	e.write("open/b", "2")
	e.rescan("")
	if err := os.Chmod(e.p("locked"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(e.p("locked"), 0o755) })
	e.remove("open/b")
	e.rescan("")
	e.live("locked/a")
	e.gone("open/b")
}

package mounts

import (
	"context"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func requireRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root (run in the privileged Docker container)")
	}
}

func TestReadSelf(t *testing.T) {
	ms, err := Read()
	if err != nil {
		t.Fatal(err)
	}
	if m := Find(ms, "/"); m == nil {
		t.Fatal("no root mount")
	}
}

func TestMonitorAndCheckTreeTmpfs(t *testing.T) {
	requireRoot(t)
	mp := t.TempDir()
	changes := make(chan struct{}, 16)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		errc <- Monitor(ctx, func() {
			select {
			case changes <- struct{}{}:
			default:
			}
		})
	}()
	time.Sleep(50 * time.Millisecond)
	waitChange := func(what string) {
		t.Helper()
		select {
		case <-changes:
		case <-time.After(5 * time.Second):
			t.Fatalf("no mount change notification after %s", what)
		}
	}

	if err := unix.Mount("iwtest", mp, "tmpfs", 0, "size=1m"); err != nil {
		t.Fatalf("mount: %v", err)
	}
	mounted := true
	defer func() {
		if mounted {
			_ = unix.Unmount(mp, unix.MNT_DETACH)
		}
	}()
	waitChange("mount")

	root := mp + "/tree"
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	st := CheckTree(root, nil, time.Second)
	if !st.Online || st.Identity == nil || st.Identity.FSType != "tmpfs" || st.Identity.MountPoint != mp || st.Identity.Source != "iwtest" {
		t.Fatalf("online check: %+v %+v", st, st.Identity)
	}
	id := *st.Identity

	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if st := CheckTree(root, &id, time.Second); !st.Deleted {
		t.Fatalf("deleted check: %+v", st)
	}
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}

	for len(changes) > 0 {
		<-changes
	}
	if err := unix.Unmount(mp, 0); err != nil {
		t.Fatalf("unmount: %v", err)
	}
	mounted = false
	waitChange("unmount")
	if st := CheckTree(root, &id, time.Second); st.Online || st.Deleted {
		t.Fatalf("after unmount: %+v", st)
	}

	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("Monitor: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Monitor did not stop")
	}
}

package mounts

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/daropotter/index-watcher/internal/model"
)

func fixture(t *testing.T) []Mount {
	t.Helper()
	data, err := os.ReadFile("testdata/mountinfo")
	if err != nil {
		t.Fatal(err)
	}
	ms, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	return ms
}

func TestParse(t *testing.T) {
	ms := fixture(t)
	if len(ms) != 10 {
		t.Fatalf("got %d mounts, want 10", len(ms))
	}
	root := ms[0]
	if root.ID != 22 || root.ParentID != 1 || root.Major != 8 || root.Minor != 1 ||
		root.Root != "/" || root.MountPoint != "/" || root.FSType != "ext4" ||
		root.Source != "/dev/sda1" || root.Options != "rw,relatime" ||
		root.SuperOptions != "rw,errors=remount-ro" {
		t.Errorf("root mount parsed wrong: %+v", root)
	}
	sys := ms[2]
	if sys.FSType != "sysfs" || sys.Source != "sysfs" || sys.MountPoint != "/sys" {
		t.Errorf("optional fields not skipped: %+v", sys)
	}
	share := ms[5]
	if share.MountPoint != "/mnt/My Share" || share.Source != "//srv/My Share" {
		t.Errorf("escapes not decoded: %+v", share)
	}
	if got := ms[8].Root; got != "/sub" {
		t.Errorf("bind root = %q", got)
	}
	if got := ms[9].MountPoint; got != "/mnt/back\\slash\ttab" {
		t.Errorf("escaped mount point = %q", got)
	}
}

func TestParseErrors(t *testing.T) {
	for _, in := range []string{
		"22 1 8:1 / / rw shared:1 ext4 /dev/sda1 rw", // no separator
		"x 1 8:1 / / rw - ext4 /dev/sda1 rw",
		"22 1 81 / / rw - ext4 /dev/sda1 rw",
		"22 1 8:1 / / rw -",
	} {
		if _, err := Parse([]byte(in)); err == nil {
			t.Errorf("Parse(%q) succeeded", in)
		}
	}
	if ms, err := Parse([]byte("\n\n")); err != nil || len(ms) != 0 {
		t.Errorf("empty input: %v %v", ms, err)
	}
}

func TestUnescape(t *testing.T) {
	cases := map[string]string{
		`plain`:         "plain",
		`a\040b`:        "a b",
		`a\134b`:        `a\b`,
		`trail\04`:      `trail\04`,
		`bad\0x9`:       `bad\0x9`,
		`\011\012`:      "\t\n",
		`high\777`:      `high\777`,
		`multi\040\040`: "multi  ",
	}
	for in, want := range cases {
		if got := unescape(in); got != want {
			t.Errorf("unescape(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFind(t *testing.T) {
	ms := fixture(t)
	cases := map[string]string{
		"/":                  "/",
		"/etc/passwd":        "/",
		"/home":              "/home",
		"/home/user":         "/home",
		"/home/a":            "/home/a",
		"/home/a/x":          "/home/a",
		"/home/ab":           "/home", // path-aware
		"/mnt/My Share/docs": "/mnt/My Share",
		"/mnt/My Sharex":     "/",
		"/home/a/../b":       "/home",
		"/srv/bind/x":        "/srv/bind",
	}
	for p, want := range cases {
		m := Find(ms, p)
		if m == nil || m.MountPoint != want {
			t.Errorf("Find(%q) = %+v, want %q", p, m, want)
		}
	}
	if m := Find(ms, "/mnt/stack/f"); m == nil || m.Source != "second" {
		t.Errorf("stacked mount: got %+v, want the last one", m)
	}
	if m := Find(nil, "/x"); m != nil {
		t.Errorf("empty table: %+v", m)
	}
	if m := Find(ms, ""); m != nil {
		t.Errorf("empty path: %+v", m)
	}
}

func TestIdentity(t *testing.T) {
	ms := fixture(t)
	id := Find(ms, "/mnt/My Share/x").Identity()
	want := model.MountIdentity{MountPoint: "/mnt/My Share", FSType: "cifs", Source: "//srv/My Share", Root: "/"}
	if id != want {
		t.Errorf("Identity = %+v, want %+v", id, want)
	}
}

func TestIsNetworkFS(t *testing.T) {
	for _, fs := range []string{"cifs", "smb3", "nfs", "nfs4", "9p", "ceph", "glusterfs",
		"fuse.glusterfs", "afs", "davfs", "fuse.sshfs", "fuse.rclone", "fuse.s3fs",
		"fuse.gcsfuse", "lustre", "beegfs", "gpfs", "virtiofs", "NFS4"} {
		if !IsNetworkFS(fs) {
			t.Errorf("IsNetworkFS(%q) = false", fs)
		}
	}
	for _, fs := range []string{"ext4", "xfs", "btrfs", "tmpfs", "overlay", "fuse", "fuse.lxcfs", "zfs", ""} {
		if IsNetworkFS(fs) {
			t.Errorf("IsNetworkFS(%q) = true", fs)
		}
	}
}

func TestUnavailable(t *testing.T) {
	for _, e := range unavailableErrnos {
		if !Unavailable(&fs.PathError{Op: "lstat", Path: "/x", Err: e}) {
			t.Errorf("Unavailable(%v) = false", e)
		}
	}
	if !Unavailable(fmt.Errorf("wrapped: %w", ErrProbeTimeout)) {
		t.Error("timeout not unavailable")
	}
	for _, err := range []error{nil, syscall.ENOENT, syscall.EACCES, errors.New("x"), fs.ErrNotExist} {
		if Unavailable(err) {
			t.Errorf("Unavailable(%v) = true", err)
		}
	}
}

func TestProbe(t *testing.T) {
	dir := t.TempDir()
	if r := Probe(dir, time.Second); !r.OK || !r.IsDir {
		t.Errorf("probe dir: %+v", r)
	}
	f := dir + "/f"
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if r := Probe(f, time.Second); !r.OK || r.IsDir {
		t.Errorf("probe file: %+v", r)
	}
	if r := Probe(dir+"/missing", time.Second); !r.NotExist || r.OK || r.Unavailable {
		t.Errorf("probe missing: %+v", r)
	}
	if r := Probe(f+"/sub", time.Second); !r.NotExist {
		t.Errorf("probe ENOTDIR: %+v", r)
	}
}

// withLstat replaces the lstat implementation for one test.
func withLstat(t *testing.T, fn func(string) (fs.FileInfo, error)) {
	t.Helper()
	old := lstat
	lstat = fn
	t.Cleanup(func() { lstat = old })
}

func TestProbeTimeoutNoPileUp(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	withLstat(t, func(p string) (fs.FileInfo, error) {
		calls.Add(1)
		<-release
		return nil, syscall.ENOENT
	})
	for i := 0; i < 5; i++ {
		r := Probe("/hung", 20*time.Millisecond)
		if !r.Unavailable || !errors.Is(r.Err, ErrProbeTimeout) {
			t.Fatalf("probe %d: %+v", i, r)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("lstat called %d times, want 1 (hung probes must not pile up)", n)
	}
	close(release)
	// The hung call finishes; a new probe gets a fresh result.
	deadline := time.Now().Add(2 * time.Second)
	for {
		r := Probe("/hung", time.Second)
		if r.NotExist {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("probe still not finished: %+v", r)
		}
	}
}

func TestProbeClassification(t *testing.T) {
	withLstat(t, func(p string) (fs.FileInfo, error) {
		switch p {
		case "/eio":
			return nil, &fs.PathError{Op: "lstat", Path: p, Err: syscall.EIO}
		case "/eacces":
			return nil, &fs.PathError{Op: "lstat", Path: p, Err: syscall.EACCES}
		}
		return nil, &fs.PathError{Op: "lstat", Path: p, Err: syscall.ENOTCONN}
	})
	if r := Probe("/eio", time.Second); !r.Unavailable {
		t.Errorf("EIO: %+v", r)
	}
	if r := Probe("/enotconn", time.Second); !r.Unavailable {
		t.Errorf("ENOTCONN: %+v", r)
	}
	if r := Probe("/eacces", time.Second); r.OK || r.NotExist || r.Unavailable || r.Err == nil {
		t.Errorf("EACCES: %+v", r)
	}
}

type fakeInfo struct {
	fs.FileInfo
	dir bool
}

func (f fakeInfo) IsDir() bool { return f.dir }

func withMounts(t *testing.T, fn func() ([]Mount, error)) {
	t.Helper()
	old := readMounts
	readMounts = fn
	t.Cleanup(func() { readMounts = old })
}

func TestCheckTree(t *testing.T) {
	share := Mount{ID: 40, MountPoint: "/mnt/share", FSType: "cifs", Source: "//srv/share"}
	rootfs := Mount{ID: 22, MountPoint: "/", FSType: "ext4", Source: "/dev/sda1"}
	shareID := share.Identity()
	table := []Mount{rootfs, share}
	withMounts(t, func() ([]Mount, error) { return table, nil })

	var lstatErr error
	isDir := true
	withLstat(t, func(p string) (fs.FileInfo, error) {
		if lstatErr != nil {
			return nil, lstatErr
		}
		return fakeInfo{dir: isDir}, nil
	})

	const root = "/mnt/share/docs"
	// Not yet recorded: online, identity reported.
	st := CheckTree(root, nil, time.Second)
	if !st.Online || st.Identity == nil || *st.Identity != shareID {
		t.Fatalf("first check: %+v", st)
	}
	// Recorded and matching.
	if st := CheckTree(root, &shareID, time.Second); !st.Online {
		t.Errorf("matching identity: %+v", st)
	}
	// Root not a directory: offline, never deleted.
	isDir = false
	if st := CheckTree(root, &shareID, time.Second); st.Online || st.Deleted {
		t.Errorf("not a dir: %+v", st)
	}
	isDir = true
	// Unavailable.
	lstatErr = &fs.PathError{Op: "lstat", Path: root, Err: syscall.EHOSTDOWN}
	if st := CheckTree(root, &shareID, time.Second); st.Online || st.Deleted || !strings.Contains(st.Reason, "unavailable") {
		t.Errorf("unavailable: %+v", st)
	}
	// Deleted (identity matches, root gone).
	lstatErr = &fs.PathError{Op: "lstat", Path: root, Err: syscall.ENOENT}
	if st := CheckTree(root, &shareID, time.Second); st.Online || !st.Deleted {
		t.Errorf("deleted: %+v", st)
	}
	// Missing but never recorded: not deleted.
	if st := CheckTree(root, nil, time.Second); st.Online || st.Deleted {
		t.Errorf("missing unrecorded: %+v", st)
	}
	// Share unmounted: the root now resolves to "/", which must be offline
	// and not deleted although the path does not exist.
	table = []Mount{rootfs}
	st = CheckTree(root, &shareID, time.Second)
	if st.Online || st.Deleted || !strings.Contains(st.Reason, "mount changed") {
		t.Errorf("unmounted: %+v", st)
	}
	if st.Identity == nil || st.Identity.MountPoint != "/" {
		t.Errorf("unmounted identity: %+v", st.Identity)
	}
}

func TestCheckTreeUnmountRace(t *testing.T) {
	share := Mount{ID: 40, MountPoint: "/mnt/share", FSType: "cifs", Source: "//srv/share"}
	rootfs := Mount{ID: 22, MountPoint: "/", FSType: "ext4", Source: "/dev/sda1"}
	shareID := share.Identity()
	var reads atomic.Int32
	withMounts(t, func() ([]Mount, error) {
		// The share is visible on the first read only: it is unmounted
		// while the probe runs.
		if reads.Add(1) == 1 {
			return []Mount{rootfs, share}, nil
		}
		return []Mount{rootfs}, nil
	})
	withLstat(t, func(p string) (fs.FileInfo, error) {
		return nil, &fs.PathError{Op: "lstat", Path: p, Err: syscall.ENOENT}
	})
	st := CheckTree("/mnt/share/docs", &shareID, time.Second)
	if st.Online || st.Deleted {
		t.Fatalf("unmount racing the probe produced %+v", st)
	}
}

func TestCheckTreeMountReadError(t *testing.T) {
	withMounts(t, func() ([]Mount, error) { return nil, errors.New("boom") })
	if st := CheckTree("/x", nil, time.Second); st.Online || st.Deleted || st.Reason == "" {
		t.Errorf("read error: %+v", st)
	}
}

func TestMonitorCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- Monitor(ctx, func() {}) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-errc:
		if err != nil && !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("Monitor: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Monitor did not return after cancel")
	}
}

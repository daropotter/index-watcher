package mounts

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/daropotter/index-watcher/internal/model"
)

func withStatfsID(t *testing.T, fn func(string, time.Duration) (string, error)) {
	t.Helper()
	old := statfsID
	statfsID = fn
	t.Cleanup(func() { statfsID = old })
}

func withEvalSymlinks(t *testing.T, fn func(string) (string, error)) {
	t.Helper()
	old := evalSymlinks
	evalSymlinks = fn
	t.Cleanup(func() { evalSymlinks = old })
}

// identityTestEnv: every path exists and is a directory; symlinks resolve
// to themselves unless the test replaces evalSymlinks.
func identityTestEnv(t *testing.T, table *[]Mount) {
	t.Helper()
	withMounts(t, func() ([]Mount, error) { return *table, nil })
	withLstat(t, func(string) (fs.FileInfo, error) { return fakeInfo{dir: true}, nil })
	withEvalSymlinks(t, func(p string) (string, error) { return p, nil })
}

// A bind mount of another directory of the same filesystem at the tree
// root is not the recorded mount: the mountinfo root differs.
func TestCheckTreeBindMountOfAnotherDirectory(t *testing.T) {
	rootfs := Mount{ID: 22, MountPoint: "/", FSType: "ext4", Source: "/dev/sda1", Major: 8, Minor: 1, Root: "/"}
	data := Mount{ID: 40, MountPoint: "/srv/tree", FSType: "tmpfs", Source: "disk", Root: "/data"}
	table := []Mount{rootfs, data}
	identityTestEnv(t, &table)

	st := CheckTree("/srv/tree", nil, time.Second)
	if !st.Online || st.Identity == nil || st.Identity.Root != "/data" {
		t.Fatalf("first check: %+v", st)
	}
	id := *st.Identity
	empty := data
	empty.ID, empty.Root = 41, "/empty"
	table = []Mount{rootfs, empty}
	st = CheckTree("/srv/tree", &id, time.Second)
	if st.Online || st.Deleted || !strings.Contains(st.Reason, "mount changed") {
		t.Fatalf("bind mount of another directory: %+v", st)
	}
	// An identity recorded before the mount root was part of it matches any
	// root (it is completed by the caller on the next online check).
	old := model.MountIdentity{MountPoint: id.MountPoint, FSType: id.FSType, Source: id.Source}
	if st := CheckTree("/srv/tree", &old, time.Second); !st.Online || st.Identity.Root != "/empty" {
		t.Fatalf("old identity: %+v", st)
	}
}

// For filesystems on block devices the filesystem id tells another disk on
// the same device node (or a re-created filesystem) apart.
func TestCheckTreeFilesystemID(t *testing.T) {
	rootfs := Mount{ID: 22, MountPoint: "/", FSType: "ext4", Source: "/dev/sda1", Major: 8, Minor: 1, Root: "/"}
	usb := Mount{ID: 50, MountPoint: "/media/usb", FSType: "ext4", Source: "/dev/sdb1", Major: 8, Minor: 17, Root: "/"}
	table := []Mount{rootfs, usb}
	identityTestEnv(t, &table)
	fsid, fsidErr := "aaaa", error(nil)
	var statfsPath string
	withStatfsID(t, func(p string, _ time.Duration) (string, error) {
		statfsPath = p
		return fsid, fsidErr
	})

	st := CheckTree("/media/usb/photos", nil, time.Second)
	if !st.Online || st.Identity == nil || st.Identity.FSID != "aaaa" {
		t.Fatalf("first check: %+v", st)
	}
	if statfsPath != "/media/usb" {
		t.Errorf("statfs of %q, want the mount point", statfsPath)
	}
	id := *st.Identity
	if st := CheckTree("/media/usb/photos", &id, time.Second); !st.Online {
		t.Fatalf("same disk: %+v", st)
	}
	fsid = "bbbb" // another disk appeared as /dev/sdb1
	if st := CheckTree("/media/usb/photos", &id, time.Second); st.Online || st.Deleted || !strings.Contains(st.Reason, "mount changed") {
		t.Fatalf("other disk: %+v", st)
	}
	fsid, fsidErr = "", errors.New("statfs failed")
	if st := CheckTree("/media/usb/photos", &id, time.Second); st.Online || st.Deleted {
		t.Fatalf("unidentifiable filesystem with a recorded id: %+v", st)
	}
	old := model.MountIdentity{MountPoint: id.MountPoint, FSType: id.FSType, Source: id.Source, Root: id.Root}
	if st := CheckTree("/media/usb/photos", &old, time.Second); !st.Online || st.Identity.FSID != "" {
		t.Fatalf("no id recorded, none found: %+v", st)
	}
	// Anonymous-dev filesystems are never asked for an id (not stable).
	statfsPath = ""
	tmp := Mount{ID: 60, MountPoint: "/tmp/t", FSType: "tmpfs", Source: "tmpfs", Root: "/"}
	table = []Mount{rootfs, usb, tmp}
	if st := CheckTree("/tmp/t", nil, time.Second); !st.Online || st.Identity.FSID != "" || statfsPath != "" {
		t.Fatalf("tmpfs: %+v (statfs %q)", st, statfsPath)
	}
}

// A tree configured through a symlinked path lives on the mount the
// symlink leads to; when that is unmounted the tree is offline.
func TestCheckTreeResolvesSymlinks(t *testing.T) {
	rootfs := Mount{ID: 22, MountPoint: "/", FSType: "ext4", Source: "/dev/sda1", Root: "/"}
	share := Mount{ID: 40, MountPoint: "/var/home/share", FSType: "cifs", Source: "//srv/share", Root: "/"}
	table := []Mount{rootfs, share}
	identityTestEnv(t, &table)
	withEvalSymlinks(t, func(p string) (string, error) {
		if p == "/home" || strings.HasPrefix(p, "/home/") {
			return "/var" + p, nil
		}
		return p, nil
	})
	st := CheckTree("/home/share/docs", nil, time.Second)
	if !st.Online || st.Identity == nil || st.Identity.FSType != "cifs" {
		t.Fatalf("first check: %+v", st)
	}
	id := *st.Identity
	table = []Mount{rootfs}
	if st := CheckTree("/home/share/docs", &id, time.Second); st.Online || st.Deleted {
		t.Fatalf("share unmounted: %+v", st)
	}
}

func TestResolvePathMissingTail(t *testing.T) {
	withEvalSymlinks(t, func(p string) (string, error) {
		switch p {
		case "/a":
			return "/real/a", nil
		case "/":
			return "/", nil
		}
		return "", &fs.PathError{Op: "lstat", Path: p, Err: fs.ErrNotExist}
	})
	got, err := ResolvePath("/a/b/c", time.Second)
	if err != nil || got != "/real/a/b/c" {
		t.Fatalf("ResolvePath = %q, %v", got, err)
	}
}

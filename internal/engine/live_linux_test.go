//go:build linux

package engine

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/daropotter/index-watcher/internal/access"
)

func TestLiveStat(t *testing.T) {
	dir := t.TempDir()
	li, err := LiveStat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !li.Perm.IsDir() || li.Symlink || li.Perm.UID != uint32(os.Getuid()) {
		t.Errorf("dir: %+v", li)
	}

	f := filepath.Join(dir, "f")
	if err := os.WriteFile(f, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f, 0o640); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "l")
	if err := os.Symlink(f, link); err != nil {
		t.Fatal(err)
	}
	if li, err := LiveStat(link); err != nil || !li.Symlink {
		t.Errorf("symlink: %+v %v", li, err)
	}
	if _, err := LiveStat(filepath.Join(dir, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}

	const undef = 0xffffffff
	acl := aclBytes(2, [3]uint32{0x01, 6, undef}, [3]uint32{0x02, 4, 4242}, [3]uint32{0x04, 4, undef},
		[3]uint32{0x10, 4, undef}, [3]uint32{0x20, 0, undef})
	if err := unix.Lsetxattr(f, aclXattr, acl, 0); err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) {
			t.Skip("filesystem without POSIX ACLs")
		}
		t.Fatal(err)
	}
	li, err = LiveStat(f)
	if err != nil {
		t.Fatal(err)
	}
	if li.Perm.ACL == nil || len(li.Perm.ACL.Entries) != 5 {
		t.Fatalf("acl: %+v", li.Perm.ACL)
	}
	if !access.Allowed(access.Creds{UID: 4242, GID: 4242}, li.Perm, access.R) {
		t.Error("named ACL user denied")
	}
}

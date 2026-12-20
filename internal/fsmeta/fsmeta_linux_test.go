//go:build linux

package fsmeta

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/daropotter/index-watcher/internal/model"
)

func TestLstatRegular(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(p, []byte("hello"), 0o640); err != nil {
		t.Fatal(err)
	}
	mt := time.Date(2025, 3, 4, 5, 6, 7, 123456789, time.UTC)
	if err := os.Chtimes(p, mt, mt); err != nil {
		t.Fatal(err)
	}
	m, err := Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	if m.Kind != model.KindFile || m.Size != 5 || m.Mode&0o7777 != 0o640 || m.Mode&unix.S_IFMT != unix.S_IFREG {
		t.Fatalf("unexpected meta %+v", m)
	}
	if m.Path != p || m.Name != "f.txt" || m.ParentPath != dir {
		t.Fatalf("path fields %q %q %q", m.Path, m.Name, m.ParentPath)
	}
	if m.MtimeNs != mt.UnixNano() {
		t.Fatalf("mtime %d want %d", m.MtimeNs, mt.UnixNano())
	}
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		t.Fatal(err)
	}
	if m.Inode != st.Ino || m.Dev != st.Dev || m.UID != st.Uid || m.GID != st.Gid || m.Nlink != 1 {
		t.Fatalf("identity mismatch: %+v vs %+v", m, st)
	}
	if m.CtimeNs == 0 || m.AtimeNs == 0 {
		t.Fatal("times not set")
	}
}

func TestLstatDirAndSymlink(t *testing.T) {
	dir := t.TempDir()
	m, err := Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if m.Kind != model.KindDir {
		t.Fatalf("kind %q", m.Kind)
	}
	link := filepath.Join(dir, "l")
	if err := os.Symlink("../does/not/exist", link); err != nil {
		t.Fatal(err)
	}
	m, err = Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if m.Kind != model.KindSymlink || m.SymlinkTarget != "../does/not/exist" || m.Flags != 0 {
		t.Fatalf("symlink meta %+v", m)
	}
	// A symlink to a directory is not followed.
	if err := os.Symlink(dir, filepath.Join(dir, "d")); err != nil {
		t.Fatal(err)
	}
	m, err = Lstat(filepath.Join(dir, "d"))
	if err != nil || m.Kind != model.KindSymlink {
		t.Fatalf("dir symlink: %+v %v", m, err)
	}
}

func TestLstatSpecialFilesDoNotBlock(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for p, want := range map[string]string{fifo: model.KindFIFO, sock: model.KindSocket, "/dev/null": model.KindCharDev} {
			m, err := Lstat(p)
			if err != nil {
				t.Errorf("%s: %v", p, err)
				continue
			}
			if m.Kind != want {
				t.Errorf("%s: kind %q want %q", p, m.Kind, want)
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Lstat blocked on a special file")
	}
}

func TestLstatNotExist(t *testing.T) {
	_, err := Lstat(filepath.Join(t.TempDir(), "missing"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v, want ErrNotExist", err)
	}
	_, err = Lstat(filepath.Join(t.TempDir(), "missing", "child"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v, want ErrNotExist", err)
	}
}

func TestLstatXattrsAndACL(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "x")
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setxattr(p, "user.test", []byte("v\x00al"), 0); err != nil {
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EPERM) {
			t.Skipf("user xattrs unsupported: %v", err)
		}
		t.Fatal(err)
	}
	big := make([]byte, 3000) // forces the ERANGE retry path
	for i := range big {
		big[i] = byte(i)
	}
	if err := unix.Setxattr(p, "user.big", big, 0); err != nil {
		t.Fatal(err)
	}
	m, err := Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(m.Xattrs["user.test"]) != "v\x00al" || len(m.Xattrs["user.big"]) != 3000 || m.Xattrs["user.big"][2999] != byte(2999%256) {
		t.Fatalf("xattrs %q", m.Xattrs)
	}

	acl := buildACL(2,
		[3]uint32{aclUserObj, 6, 0xffffffff},
		[3]uint32{aclUser, 4, 12345},
		[3]uint32{aclGroupObj, 4, 0xffffffff},
		[3]uint32{aclMask, 4, 0xffffffff},
		[3]uint32{aclOther, 4, 0xffffffff},
	)
	if err := unix.Setxattr(p, XattrACLAccess, acl, 0); err != nil {
		t.Logf("posix ACLs unsupported here: %v", err)
		return
	}
	m, err = Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	if m.ACL == nil || len(m.ACL.Entries) != 5 || m.ACL.Entries[1] != (model.ACLEntry{Tag: "user", ID: 12345, Perm: 4}) {
		t.Fatalf("acl %+v", m.ACL)
	}
	if _, ok := m.Xattrs[XattrACLAccess]; !ok {
		t.Fatal("raw ACL xattr missing")
	}
}

func TestLstatFlags(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f")
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	flags, err := unix.IoctlGetUint32(int(f.Fd()), unix.FS_IOC_GETFLAGS)
	if err != nil {
		t.Skipf("FS_IOC_GETFLAGS unsupported: %v", err)
	}
	if err := unix.IoctlSetPointerInt(int(f.Fd()), unix.FS_IOC_SETFLAGS, int(flags|FlagNoDump)); err != nil {
		t.Skipf("FS_IOC_SETFLAGS unsupported: %v", err)
	}
	m, err := Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	if m.Flags&FlagNoDump == 0 {
		t.Fatalf("flags %#x (%s) lack nodump", m.Flags, FlagLetters(m.Flags))
	}
}

func TestLstatBasicMatchesLstat(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f")
	if err := os.WriteFile(p, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	full, err := Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	basic, err := LstatBasic(p)
	if err != nil {
		t.Fatal(err)
	}
	if basic.Dev != full.Dev || basic.Inode != full.Inode || basic.Size != full.Size || basic.Mode != full.Mode ||
		basic.MtimeNs != full.MtimeNs || basic.CtimeNs != full.CtimeNs || basic.Kind != full.Kind || basic.Path != p {
		t.Fatalf("basic %+v full %+v", basic, full)
	}
	if basic.Xattrs != nil || basic.Flags != 0 {
		t.Fatalf("basic collected extras: %+v", basic)
	}
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		t.Fatal(err)
	}
	if uint64(st.Dev) != basic.Dev {
		t.Fatalf("dev %d vs stat %d", basic.Dev, st.Dev)
	}
}

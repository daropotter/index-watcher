//go:build linux

package fsmeta

import (
	"errors"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"

	"github.com/daropotter/index-watcher/internal/model"
)

// maxAttempts bounds retries when the path is replaced while it is being
// examined (statx and the flags fd disagree about the inode).
const maxAttempts = 3

// errRaced is used internally when the entry changed between statx and open.
var errRaced = errors.New("fsmeta: entry replaced during lstat")

// Lstat collects metadata of path without following a final symlink.
//
// Errors from statx are returned as *fs.PathError wrapping the errno, so
// errors.Is(err, fs.ErrNotExist) works. xattrs, the ACL and inode flags are
// best effort: "not supported", "no data" and permission errors yield none,
// but errors meaning the entry vanished or the filesystem is unreachable are
// returned.
func Lstat(path string) (*model.FileMeta, error) {
	var lastErr error
	for range maxAttempts {
		m, err := lstatOnce(path)
		if errors.Is(err, errRaced) {
			lastErr = err
			continue
		}
		return m, err
	}
	return nil, &fs.PathError{Op: "lstat", Path: path, Err: lastErr}
}

// LstatBasic returns only the statx fields of path (no symlink target, no
// xattrs, no flags). It is a cheap change detector: every change of the
// omitted data also changes the ctime.
func LstatBasic(path string) (*model.FileMeta, error) {
	return statxMeta(path)
}

func statxMeta(path string) (*model.FileMeta, error) {
	var stx unix.Statx_t
	err := retryEINTR(func() error {
		return unix.Statx(unix.AT_FDCWD, path,
			unix.AT_SYMLINK_NOFOLLOW|unix.AT_STATX_SYNC_AS_STAT,
			unix.STATX_BASIC_STATS|unix.STATX_BTIME, &stx)
	})
	if err != nil {
		return nil, &fs.PathError{Op: "statx", Path: path, Err: err}
	}
	return metaFromStatx(path, &stx), nil
}

// metaFromStatx converts the statx fields of path.
func metaFromStatx(path string, stx *unix.Statx_t) *model.FileMeta {
	parent, name := splitPath(path)
	m := &model.FileMeta{
		Path:       path,
		Name:       name,
		ParentPath: parent,
		Mode:       uint32(stx.Mode),
		Kind:       KindFromMode(uint32(stx.Mode)),
		Size:       int64(stx.Size),
		UID:        stx.Uid,
		GID:        stx.Gid,
		Nlink:      uint64(stx.Nlink),
		Dev:        unix.Mkdev(stx.Dev_major, stx.Dev_minor),
		Inode:      stx.Ino,
		MtimeNs:    tsNs(stx.Mtime),
		CtimeNs:    tsNs(stx.Ctime),
		AtimeNs:    tsNs(stx.Atime),
	}
	if stx.Mask&unix.STATX_BTIME != 0 {
		b := tsNs(stx.Btime)
		m.BtimeNs = &b
	}
	return m
}

func lstatOnce(path string) (*model.FileMeta, error) {
	m, err := statxMeta(path)
	if err != nil {
		return nil, err
	}

	if m.Kind == model.KindSymlink {
		target, err := os.Readlink(path)
		if err != nil {
			return nil, err // already a *fs.PathError
		}
		m.SymlinkTarget = target
	}

	if err := readXattrs(path, m); err != nil {
		return nil, err
	}

	if m.Kind == model.KindFile || m.Kind == model.KindDir {
		flags, err := readFlags(path, m)
		if err != nil {
			return nil, err
		}
		m.Flags = flags
	}
	return m, nil
}

func tsNs(t unix.StatxTimestamp) int64 { return t.Sec*1e9 + int64(t.Nsec) }

func retryEINTR(f func() error) error {
	for {
		err := f()
		if err != unix.EINTR {
			return err
		}
	}
}

// fatalErrno reports errors that must not be swallowed by the best-effort
// parts of Lstat: the entry vanished, the filesystem is unreachable, or the
// process ran out of resources (a retry later will succeed).
func fatalErrno(err error) bool {
	var errno unix.Errno
	if !errors.As(err, &errno) {
		return true
	}
	switch errno {
	case unix.ENOENT, unix.ENOTDIR, unix.ESTALE, unix.EIO, unix.ENOTCONN,
		unix.ETIMEDOUT, unix.EHOSTDOWN, unix.EHOSTUNREACH, unix.ENETUNREACH,
		unix.ENETDOWN, unix.ECONNREFUSED, unix.ECONNRESET, unix.ENOMEDIUM,
		unix.EMFILE, unix.ENFILE, unix.ENOMEM:
		return true
	}
	return false
}

// readXattrs fills m.Xattrs and m.ACL.
func readXattrs(path string, m *model.FileMeta) error {
	names, err := listXattr(path)
	if err != nil {
		if fatalErrno(err) {
			return &fs.PathError{Op: "llistxattr", Path: path, Err: err}
		}
		return nil // ENOTSUP, EACCES, EPERM, ...: no xattrs
	}
	for _, name := range names {
		val, err := getXattr(path, name)
		if err != nil {
			if fatalErrno(err) {
				return &fs.PathError{Op: "lgetxattr", Path: path, Err: err}
			}
			continue // ENODATA (removed meanwhile), EACCES, ...
		}
		if m.Xattrs == nil {
			m.Xattrs = make(map[string][]byte, len(names))
		}
		m.Xattrs[name] = val
		if name == XattrACLAccess {
			if acl, err := ParseACL(val); err == nil {
				m.ACL = acl
			}
		}
	}
	return nil
}

func listXattr(path string) ([]string, error) {
	size := 256
	for {
		buf := make([]byte, size)
		var n int
		err := retryEINTR(func() (err error) {
			n, err = unix.Llistxattr(path, buf)
			return err
		})
		if err == unix.ERANGE {
			// Ask the kernel for the current size and retry.
			var need int
			err = retryEINTR(func() (err error) {
				need, err = unix.Llistxattr(path, nil)
				return err
			})
			if err != nil {
				return nil, err
			}
			size = max(need, size*2)
			continue
		}
		if err != nil {
			return nil, err
		}
		return splitNames(buf[:n]), nil
	}
}

func splitNames(b []byte) []string {
	var names []string
	start := 0
	for i, c := range b {
		if c == 0 {
			if i > start {
				names = append(names, string(b[start:i]))
			}
			start = i + 1
		}
	}
	return names
}

func getXattr(path, name string) ([]byte, error) {
	size := 256
	for {
		buf := make([]byte, size)
		var n int
		err := retryEINTR(func() (err error) {
			n, err = unix.Lgetxattr(path, name, buf)
			return err
		})
		if err == unix.ERANGE {
			var need int
			err = retryEINTR(func() (err error) {
				need, err = unix.Lgetxattr(path, name, nil)
				return err
			})
			if err != nil {
				return nil, err
			}
			size = max(need, size*2)
			continue
		}
		if err != nil {
			return nil, err
		}
		return buf[:n:n], nil
	}
}

// readFlags returns the FS_IOC_GETFLAGS bits of a regular file or directory.
// It opens the path with O_NONBLOCK|O_NOFOLLOW and verifies via fstat that the
// opened inode is the one statx saw, so it never operates on a FIFO, device
// or symlink that replaced the entry meanwhile.
func readFlags(path string, m *model.FileMeta) (uint32, error) {
	const base = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC | unix.O_NOCTTY
	var fd int
	err := retryEINTR(func() (err error) {
		fd, err = unix.Open(path, base|unix.O_NOATIME, 0)
		return err
	})
	if err == unix.EPERM {
		// O_NOATIME requires owning the file (or CAP_FOWNER).
		err = retryEINTR(func() (err error) {
			fd, err = unix.Open(path, base, 0)
			return err
		})
	}
	if err != nil {
		if fatalErrno(err) {
			return 0, &fs.PathError{Op: "open", Path: path, Err: err}
		}
		if err == unix.ELOOP {
			return 0, errRaced // became a symlink
		}
		return 0, nil // EACCES, EPERM, ENXIO, ...: flags unknown
	}
	defer unix.Close(fd)

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return 0, &fs.PathError{Op: "fstat", Path: path, Err: err}
	}
	if st.Ino != m.Inode || st.Mode&unix.S_IFMT != m.Mode&unix.S_IFMT {
		return 0, errRaced
	}
	flags, err := unix.IoctlGetUint32(fd, unix.FS_IOC_GETFLAGS)
	if err != nil {
		// ENOTTY/EOPNOTSUPP/EINVAL/EACCES: the filesystem has no flags.
		if fatalErrno(err) {
			return 0, &fs.PathError{Op: "ioctl", Path: path, Err: err}
		}
		return 0, nil
	}
	return flags, nil
}

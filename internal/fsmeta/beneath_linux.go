//go:build linux

package fsmeta

import (
	"errors"
	"io/fs"
	"path"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/daropotter/index-watcher/internal/model"
)

// LstatAt is Lstat for a path inside the tree rooted at root, resolved
// without following symlinks in any directory component below root. The
// parent directory is opened with RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS (or a
// component walk with O_NOFOLLOW) and the entry is examined through that
// descriptor, so a directory inside the tree that a user swaps for a symlink
// cannot make the indexer (running with CAP_DAC_READ_SEARCH) record the
// metadata of a file outside the tree under the user's path. A symlink in a
// component yields ENOTDIR/ELOOP (the entry is then treated as vanished
// until the next event or rescan). For root itself, or a path outside root,
// it falls back to Lstat.
func LstatAt(root, p string) (*model.FileMeta, error) {
	return viaParent(root, p, Lstat)
}

// LstatBasicAt is LstatBasic with the resolution rules of LstatAt.
func LstatBasicAt(root, p string) (*model.FileMeta, error) {
	return viaParent(root, p, LstatBasic)
}

func viaParent(root, p string, stat func(string) (*model.FileMeta, error)) (*model.FileMeta, error) {
	if _, ok := relBeneath(root, p); !ok || p == root {
		return stat(p)
	}
	parent, name := path.Dir(p), path.Base(p)
	dirFd, err := openDirBeneath(root, parent)
	if err != nil {
		return nil, &fs.PathError{Op: "lstat", Path: p, Err: unwrapErrno(err)}
	}
	defer unix.Close(dirFd)
	// /proc/self/fd/N is a magic link to the opened directory itself; only
	// the final component is resolved by name (and never followed).
	m, err := stat("/proc/self/fd/" + strconv.Itoa(dirFd) + "/" + name)
	if err != nil {
		var pe *fs.PathError
		if errors.As(err, &pe) {
			return nil, &fs.PathError{Op: pe.Op, Path: p, Err: pe.Err}
		}
		return nil, err
	}
	m.Path, m.ParentPath, m.Name = p, parent, name
	return m, nil
}

// openDirBeneath opens dir (root or below it) as an O_PATH directory without
// following symlinks below root.
func openDirBeneath(root, dir string) (int, error) {
	var rootFd int
	err := retryEINTR(func() (err error) {
		rootFd, err = unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		return err
	})
	if err != nil {
		return -1, err
	}
	if dir == root {
		return rootFd, nil
	}
	defer unix.Close(rootFd)
	rel, _ := relBeneath(root, dir)
	how := unix.OpenHow{
		Flags:   uint64(unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC),
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	}
	var fd int
	for range maxBeneathRetries {
		err = retryEINTR(func() (err error) {
			fd, err = unix.Openat2(rootFd, rel, &how)
			return err
		})
		if err != unix.EAGAIN {
			break
		}
	}
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
		return walkDirBeneath(rootFd, rel)
	}
	return fd, err
}

// walkDirBeneath opens rel below dirfd one component at a time with
// O_PATH|O_DIRECTORY|O_NOFOLLOW.
func walkDirBeneath(dirfd int, rel string) (int, error) {
	cur, owned := dirfd, false
	for _, c := range strings.Split(rel, "/") {
		if c == "" || c == "." || c == ".." {
			if owned {
				unix.Close(cur)
			}
			return -1, unix.EINVAL
		}
		var fd int
		err := retryEINTR(func() (err error) {
			fd, err = unix.Openat(cur, c, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			return err
		})
		if owned {
			unix.Close(cur)
		}
		if err != nil {
			return -1, err
		}
		cur, owned = fd, true
	}
	if !owned {
		// rel was empty: duplicate so the caller can close it.
		return unix.Dup(dirfd)
	}
	return cur, nil
}

func unwrapErrno(err error) error {
	var errno unix.Errno
	if errors.As(err, &errno) {
		return errno
	}
	return err
}

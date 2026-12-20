//go:build linux

package fsmeta

import (
	"errors"
	"io/fs"
	"os"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/daropotter/index-watcher/internal/model"
)

// contentFlags are the flags of a file opened for reading its content: never
// block (FIFOs, device nodes), never follow a final symlink, never become
// the controlling terminal.
const contentFlags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC | unix.O_NOCTTY

// maxBeneathRetries bounds the retries of openat2 when the kernel detected
// a concurrent rename during the lookup (EAGAIN).
const maxBeneathRetries = 8

// OpenBeneath opens path for reading without following symlinks in any
// component below root: a directory inside the tree that is swapped for a
// symlink (by a user who owns it) cannot redirect the open to a file
// outside, which the indexer, running with CAP_DAC_READ_SEARCH, could
// otherwise read for that user. path must be root or lie below it (both
// clean and absolute); symlinks in root itself (configured by the
// administrator) are followed.
//
// openat2(RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS) is used where available;
// otherwise the path is walked one component at a time with
// O_NOFOLLOW|O_DIRECTORY. O_NOATIME is used when permitted. The caller must
// still verify (Fstat) that the file opened is the one it examined.
func OpenBeneath(root, path string) (*os.File, error) {
	rel, ok := relBeneath(root, path)
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: path, Err: unix.EXDEV}
	}
	var rootFd int
	err := retryEINTR(func() (err error) {
		rootFd, err = unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		return err
	})
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: root, Err: err}
	}
	defer unix.Close(rootFd)

	fd, err := openat2Beneath(rootFd, rel)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
		// No openat2 (kernel < 5.6, or filtered by a seccomp profile).
		fd, err = walkBeneath(rootFd, rel)
	}
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

func openat2Beneath(dirfd int, rel string) (int, error) {
	how := unix.OpenHow{
		Flags:   uint64(contentFlags | unix.O_NOATIME),
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	}
	var fd int
	var err error
	for range maxBeneathRetries {
		err = retryEINTR(func() (err error) {
			fd, err = unix.Openat2(dirfd, rel, &how)
			return err
		})
		if err == unix.EPERM && how.Flags&unix.O_NOATIME != 0 {
			// O_NOATIME requires owning the file (or CAP_FOWNER).
			how.Flags &^= unix.O_NOATIME
			continue
		}
		if err != unix.EAGAIN {
			break
		}
	}
	return fd, err
}

// walkBeneath opens rel below dirfd one component at a time; every
// directory is opened with O_NOFOLLOW|O_DIRECTORY, so a symlink anywhere
// fails the open (ENOTDIR or ELOOP).
func walkBeneath(dirfd int, rel string) (int, error) {
	comps := strings.Split(rel, "/")
	cur, owned := dirfd, false
	defer func() {
		if owned {
			unix.Close(cur)
		}
	}()
	for _, c := range comps[:len(comps)-1] {
		if c == "" || c == "." || c == ".." {
			return -1, unix.EINVAL
		}
		var fd int
		err := retryEINTR(func() (err error) {
			fd, err = unix.Openat(cur, c, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			return err
		})
		if err != nil {
			return -1, err
		}
		if owned {
			unix.Close(cur)
		}
		cur, owned = fd, true
	}
	last := comps[len(comps)-1]
	if last == ".." || last == "" {
		return -1, unix.EINVAL
	}
	var fd int
	err := retryEINTR(func() (err error) {
		fd, err = unix.Openat(cur, last, contentFlags|unix.O_NOATIME, 0)
		return err
	})
	if err == unix.EPERM {
		err = retryEINTR(func() (err error) {
			fd, err = unix.Openat(cur, last, contentFlags, 0)
			return err
		})
	}
	return fd, err
}

// Fstat returns the stat fields (as LstatBasic) of an open file. f.Name()
// is used for the path fields.
func Fstat(f *os.File) (*model.FileMeta, error) {
	var stx unix.Statx_t
	conn, err := f.SyscallConn()
	if err != nil {
		return nil, err
	}
	var serr error
	if err := conn.Control(func(fd uintptr) {
		serr = retryEINTR(func() error {
			return unix.Statx(int(fd), "", unix.AT_EMPTY_PATH|unix.AT_STATX_SYNC_AS_STAT,
				unix.STATX_BASIC_STATS|unix.STATX_BTIME, &stx)
		})
	}); err != nil {
		return nil, err
	}
	if serr != nil {
		return nil, &fs.PathError{Op: "fstat", Path: f.Name(), Err: serr}
	}
	return metaFromStatx(f.Name(), &stx), nil
}

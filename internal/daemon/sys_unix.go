//go:build unix

package daemon

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func monotonicUsec() int64 {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return 0
	}
	return ts.Nano() / 1000
}

// lockAttempts and lockRetryDelay bound how long acquiring a role lock
// retries. Status probes (ProbeLock) hold a shared lock for microseconds;
// retrying keeps them from making a starting daemon fail.
const (
	lockAttempts   = 5
	lockRetryDelay = 100 * time.Millisecond
)

// Lock is an exclusive flock(2) on a file, held until Release.
type Lock struct {
	f    *os.File
	path string
}

// ErrLocked is returned (wrapped) when another process holds the lock.
var ErrLocked = errors.New("another instance is running")

// AcquireLock takes an exclusive, non-blocking flock on path (created with
// mode 0600) and writes the current pid into it.
func AcquireLock(path string) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	for i := 0; ; i++ {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			f.Close()
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		if i+1 >= lockAttempts {
			pid := readLockPID(f)
			f.Close()
			if pid > 0 {
				return nil, fmt.Errorf("%w (%s is locked by pid %d)", ErrLocked, path, pid)
			}
			return nil, fmt.Errorf("%w (%s is locked)", ErrLocked, path)
		}
		time.Sleep(lockRetryDelay)
	}
	if err := f.Truncate(0); err == nil {
		f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	}
	return &Lock{f: f, path: path}, nil
}

// Release drops the lock.
func (l *Lock) Release() error {
	if l == nil || l.f == nil {
		return nil
	}
	unix.Flock(int(l.f.Fd()), unix.LOCK_UN)
	err := l.f.Close()
	l.f = nil
	return err
}

// ProbeLock reports whether some process holds the lock at path and, if
// known, its pid. It never blocks and holds a shared lock only momentarily.
func ProbeLock(path string) (held bool, pid int, err error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_CLOEXEC, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, err
	}
	defer f.Close()
	err = unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB)
	if err == nil {
		unix.Flock(int(f.Fd()), unix.LOCK_UN)
		return false, 0, nil
	}
	if errors.Is(err, unix.EWOULDBLOCK) {
		return true, readLockPID(f), nil
	}
	return false, 0, err
}

func readLockPID(f *os.File) int {
	buf := make([]byte, 32)
	n, _ := f.ReadAt(buf, 0)
	pid, err := strconv.Atoi(strings.TrimSpace(string(buf[:n])))
	if err != nil {
		return 0
	}
	return pid
}

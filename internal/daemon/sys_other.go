//go:build !unix

package daemon

import (
	"errors"
	"time"
)

func monotonicUsec() int64 { return time.Now().UnixMicro() }

// ErrLocked is returned (wrapped) when another process holds the lock.
var ErrLocked = errors.New("another instance is running")

// Lock is not supported on this platform.
type Lock struct{}

// AcquireLock is not supported on this platform.
func AcquireLock(string) (*Lock, error) { return nil, errors.ErrUnsupported }

// Release is a no-op.
func (l *Lock) Release() error { return nil }

// ProbeLock is not supported on this platform.
func ProbeLock(string) (bool, int, error) { return false, 0, errors.ErrUnsupported }

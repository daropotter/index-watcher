//go:build !linux

package watch

import (
	"errors"
	"fmt"
)

// newFanotify is not supported on this platform.
func newFanotify(BackendOptions) (Backend, error) {
	return nil, fmt.Errorf("fanotify: %w", errors.ErrUnsupported)
}

// newInotify is not supported on this platform.
func newInotify(BackendOptions) (Backend, error) {
	return nil, fmt.Errorf("inotify: %w", errors.ErrUnsupported)
}

//go:build !linux

package mounts

import (
	"context"
	"errors"
)

// Monitor is not supported on this platform; it returns
// errors.ErrUnsupported immediately.
func Monitor(ctx context.Context, onChange func()) error {
	return errors.ErrUnsupported
}

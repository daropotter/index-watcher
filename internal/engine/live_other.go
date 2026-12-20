//go:build !linux

package engine

import (
	"errors"
	"fmt"
)

// LiveStat is the default LiveStatFunc. Outside Linux it is unsupported,
// which denies non-root callers everything above the trees.
func LiveStat(path string) (*LiveInfo, error) {
	return nil, fmt.Errorf("lstat %s: %w", path, errors.ErrUnsupported)
}

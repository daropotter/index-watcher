//go:build !linux

package fsmeta

import (
	"io/fs"
	"os"
	"syscall"
)

// OpenBeneath opens path (root or below it) for reading. This portable
// version only refuses paths outside root and does not guard against
// symlinked components; the caller verifies the opened file with Fstat.
// The Linux version is the hardened one.
func OpenBeneath(root, path string) (*os.File, error) {
	if _, ok := relBeneath(root, path); !ok {
		return nil, &fs.PathError{Op: "open", Path: path, Err: syscall.EINVAL}
	}
	return os.Open(path)
}

//go:build unix

package thumbs

import (
	"errors"
	"os"
	"syscall"
)

func openNoFollow(path string) (*os.File, error) {
	const base = os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	f, err := os.OpenFile(path, base|oNoAtime, 0)
	if err != nil && oNoAtime != 0 && errors.Is(err, os.ErrPermission) {
		f, err = os.OpenFile(path, base, 0)
	}
	return f, err
}

//go:build unix && !linux

package hashing

import "syscall"

const (
	oNoFollow = syscall.O_NOFOLLOW
	oNonblock = syscall.O_NONBLOCK
	oNoAtime  = 0
)

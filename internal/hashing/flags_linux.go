//go:build linux

package hashing

import "syscall"

const (
	oNoFollow = syscall.O_NOFOLLOW
	oNonblock = syscall.O_NONBLOCK
	oNoAtime  = syscall.O_NOATIME
)

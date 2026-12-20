//go:build !linux

package mounts

import "syscall"

// Portable subset (ENOMEDIUM and EREMOTEIO are Linux-only).
var unavailableErrnos = []syscall.Errno{
	syscall.ENOTCONN, syscall.EHOSTDOWN, syscall.EHOSTUNREACH, syscall.ENETUNREACH,
	syscall.ENETDOWN, syscall.ESTALE, syscall.EIO, syscall.ETIMEDOUT, syscall.ECONNREFUSED,
	syscall.ECONNRESET, syscall.ECONNABORTED,
}

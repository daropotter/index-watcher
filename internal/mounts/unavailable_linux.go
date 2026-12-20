package mounts

import "golang.org/x/sys/unix"

var unavailableErrnos = []unix.Errno{
	unix.ENOTCONN, unix.EHOSTDOWN, unix.EHOSTUNREACH, unix.ENETUNREACH,
	unix.ENETDOWN, unix.ESTALE, unix.EIO, unix.ETIMEDOUT, unix.ECONNREFUSED,
	unix.ECONNRESET, unix.ECONNABORTED, unix.ENOMEDIUM, unix.EREMOTEIO,
}

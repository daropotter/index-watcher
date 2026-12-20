//go:build linux

package ipc

import (
	"fmt"
	"net"

	"golang.org/x/sys/unix"

	"github.com/daropotter/index-watcher/internal/access"
)

// PeerCreds returns the credentials of the process at the other end of c:
// uid, gid and pid from SO_PEERCRED (taken by the kernel at connect time)
// and the supplementary groups from /proc/<pid>/status, read now.
func PeerCreds(c *net.UnixConn) (access.Creds, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return access.Creds{}, fmt.Errorf("peer credentials: %w", err)
	}
	var (
		uc   *unix.Ucred
		serr error
	)
	if err := raw.Control(func(fd uintptr) {
		uc, serr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return access.Creds{}, fmt.Errorf("peer credentials: %w", err)
	}
	if serr != nil {
		return access.Creds{}, fmt.Errorf("peer credentials: getsockopt SO_PEERCRED: %w", serr)
	}
	return access.Creds{
		UID:    uc.Uid,
		GID:    uc.Gid,
		PID:    uc.Pid,
		Groups: supplementaryGroups(uc.Pid, uc.Uid, uc.Gid),
	}, nil
}

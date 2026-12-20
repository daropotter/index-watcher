//go:build linux

package engine

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"

	"github.com/daropotter/index-watcher/internal/access"
)

// LiveStat is the default LiveStatFunc: lstat(2) plus the POSIX access ACL
// (system.posix_acl_access). A missing or unsupported ACL means none; any
// other xattr error denies (returns an error).
func LiveStat(path string) (*LiveInfo, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return nil, fmt.Errorf("lstat %s: %w", path, err)
	}
	li := &LiveInfo{
		Perm:    access.Perm{Mode: st.Mode, UID: st.Uid, GID: st.Gid},
		Symlink: st.Mode&unix.S_IFMT == unix.S_IFLNK,
	}
	if li.Symlink {
		return li, nil
	}
	buf := make([]byte, 512)
	for {
		n, err := unix.Lgetxattr(path, aclXattr, buf)
		switch {
		case err == nil:
			acl, perr := parseACLXattr(buf[:n])
			if perr != nil {
				return nil, fmt.Errorf("%s: %w", path, perr)
			}
			li.Perm.ACL = acl
			return li, nil
		case errors.Is(err, unix.ERANGE):
			sz, serr := unix.Lgetxattr(path, aclXattr, nil)
			if serr != nil {
				return nil, fmt.Errorf("getxattr %s: %w", path, serr)
			}
			buf = make([]byte, sz+64)
		case errors.Is(err, unix.ENODATA), errors.Is(err, unix.EOPNOTSUPP):
			return li, nil
		default:
			return nil, fmt.Errorf("getxattr %s: %w", path, err)
		}
	}
}

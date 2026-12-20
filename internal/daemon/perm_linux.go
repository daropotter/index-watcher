//go:build linux

package daemon

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"

	"github.com/daropotter/index-watcher/internal/access"
	"github.com/daropotter/index-watcher/internal/fsmeta"
	"github.com/daropotter/index-watcher/internal/model"
)

// livePerm lstats path and reads its POSIX access ACL.
func livePerm(path string) (*access.Perm, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return nil, fmt.Errorf("lstat %s: %w", path, err)
	}
	p := &access.Perm{Mode: st.Mode, UID: st.Uid, GID: st.Gid}
	acl, err := readACL(path)
	if err != nil {
		return nil, err
	}
	p.ACL = acl
	return p, nil
}

func readACL(path string) (*model.ACL, error) {
	buf := make([]byte, 256)
	for {
		n, err := unix.Lgetxattr(path, "system.posix_acl_access", buf)
		switch {
		case err == nil:
			return fsmeta.ParseACL(buf[:n])
		case errors.Is(err, unix.ERANGE):
			buf = make([]byte, len(buf)*4)
			if len(buf) > 1<<20 {
				return nil, fmt.Errorf("acl of %s too large", path)
			}
		case errors.Is(err, unix.ENODATA), errors.Is(err, unix.ENOTSUP), errors.Is(err, unix.EOPNOTSUPP):
			return nil, nil
		default:
			return nil, fmt.Errorf("read acl of %s: %w", path, err)
		}
	}
}

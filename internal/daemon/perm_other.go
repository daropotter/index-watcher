//go:build !linux

package daemon

import (
	"fmt"
	"os"
	"syscall"

	"github.com/daropotter/index-watcher/internal/access"
)

// livePerm lstats path (no ACL support on this platform).
func livePerm(path string) (*access.Perm, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("lstat %s: %w", path, err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, fmt.Errorf("lstat %s: no unix metadata", path)
	}
	return &access.Perm{Mode: uint32(st.Mode), UID: st.Uid, GID: st.Gid}, nil
}

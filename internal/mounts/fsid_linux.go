//go:build linux

package mounts

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// errNoFSID is returned for filesystems that report no filesystem id.
var errNoFSID = errors.New("mounts: filesystem reports no id")

// statfsFSID returns statfs(2) f_fsid of the filesystem holding path. ext4
// and btrfs derive it from the filesystem UUID; xfs and vfat from the device
// number, so there it does not tell two filesystems on the same device node
// apart.
func statfsFSID(path string) (string, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return "", fmt.Errorf("statfs %s: %w", path, err)
	}
	if st.Fsid.Val[0] == 0 && st.Fsid.Val[1] == 0 {
		return "", errNoFSID
	}
	return fmt.Sprintf("%08x%08x", uint32(st.Fsid.Val[0]), uint32(st.Fsid.Val[1])), nil
}

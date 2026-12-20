// Package mounts reads the mount table, monitors it for changes and probes
// the availability of paths (see docs/DESIGN.md §6.4).
//
// The package never confuses "the path does not exist" with "the filesystem
// holding the path is not reachable": CheckTree only reports a tree root as
// deleted when the mount the root lives on is the one recorded earlier and
// the root itself is gone.
package mounts

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/daropotter/index-watcher/internal/model"
)

// MountInfoPath is the mount table of the calling process.
const MountInfoPath = "/proc/self/mountinfo"

// Mount is one line of /proc/self/mountinfo.
type Mount struct {
	ID, ParentID int
	Major, Minor int
	Root         string // root of the mount within the filesystem
	MountPoint   string // mount point relative to the process's root
	FSType       string // filesystem type, including the subtype ("fuse.sshfs")
	Source       string // filesystem-specific source ("/dev/sda1", "//srv/share", "tmpfs")
	Options      string // per-mount options
	SuperOptions string // per-superblock options
}

// Identity is what a tree remembers about the mount it lives on (DESIGN
// §6.4). It is the model type, so it can travel in job files unchanged.
type Identity = model.MountIdentity

// Identity returns the identity of the mount as far as the mount table
// tells it: mount point, filesystem type, source and the mounted directory
// of the filesystem (Root). CheckTree adds the filesystem id (FSID) for
// filesystems on block devices.
func (m *Mount) Identity() model.MountIdentity {
	return model.MountIdentity{MountPoint: m.MountPoint, FSType: m.FSType, Source: m.Source, Root: m.Root}
}

// AnonymousDev reports whether the filesystem has an anonymous device number
// (major 0: tmpfs, overlay, NFS, CIFS, FUSE, btrfs subvolumes, ...). Such
// device numbers, and the st_dev of every file on the filesystem, are
// allocated per mount and change when it is mounted again.
func (m *Mount) AnonymousDev() bool { return m.Major == 0 }

// Read parses /proc/self/mountinfo.
func Read() ([]Mount, error) {
	data, err := os.ReadFile(MountInfoPath)
	if err != nil {
		return nil, fmt.Errorf("mounts: %w", err)
	}
	return Parse(data)
}

// Parse parses mountinfo content (exported for tests). The format is
// described in proc(5):
//
//	36 35 98:0 /mnt1 /mnt/parent rw,noatime master:1 - ext3 /dev/root rw,errors=continue
//
// The optional fields between the mount options and the "-" separator are
// skipped. Octal escapes (\040 for a space etc.) are decoded.
func Parse(data []byte) ([]Mount, error) {
	var ms []Mount
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		m, err := parseLine(line)
		if err != nil {
			return nil, fmt.Errorf("mounts: mountinfo line %d: %w", lineNo, err)
		}
		ms = append(ms, m)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("mounts: reading mountinfo: %w", err)
	}
	return ms, nil
}

func parseLine(line string) (Mount, error) {
	f := strings.Fields(line)
	sep := -1
	for i := 6; i < len(f); i++ {
		if f[i] == "-" {
			sep = i
			break
		}
	}
	if len(f) < 6 || sep < 0 || len(f) < sep+3 {
		return Mount{}, fmt.Errorf("malformed line %q", line)
	}
	var m Mount
	var err error
	if m.ID, err = strconv.Atoi(f[0]); err != nil {
		return Mount{}, fmt.Errorf("bad mount id %q", f[0])
	}
	if m.ParentID, err = strconv.Atoi(f[1]); err != nil {
		return Mount{}, fmt.Errorf("bad parent id %q", f[1])
	}
	maj, min, ok := strings.Cut(f[2], ":")
	if !ok {
		return Mount{}, fmt.Errorf("bad device %q", f[2])
	}
	if m.Major, err = strconv.Atoi(maj); err != nil {
		return Mount{}, fmt.Errorf("bad device %q", f[2])
	}
	if m.Minor, err = strconv.Atoi(min); err != nil {
		return Mount{}, fmt.Errorf("bad device %q", f[2])
	}
	m.Root = unescape(f[3])
	m.MountPoint = unescape(f[4])
	m.Options = f[5]
	m.FSType = unescape(f[sep+1])
	m.Source = unescape(f[sep+2])
	if len(f) > sep+3 {
		m.SuperOptions = f[sep+3]
	}
	return m, nil
}

// unescape decodes the octal escapes the kernel uses for whitespace and
// backslashes in mountinfo fields (\040, \011, \012, \134).
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && isOctal(s, i+1) {
			v := (s[i+1]-'0')<<6 | (s[i+2]-'0')<<3 | (s[i+3] - '0')
			b.WriteByte(v)
			i += 3
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isOctal(s string, i int) bool {
	if i+3 > len(s) {
		return false
	}
	for j := i; j < i+3; j++ {
		if s[j] < '0' || s[j] > '7' {
			return false
		}
	}
	// The first digit of a byte value is at most 3.
	return s[i] <= '3'
}

// Find returns the mount containing path: the one with the longest mount
// point that is a path-aware prefix of path (/home/ab is not under
// /home/a). When several mounts share that mount point (stacked mounts),
// the last one in the table wins, because it is the one visible. Find
// returns nil if no mount contains path (only possible for a relative path
// or an empty table).
func Find(ms []Mount, path string) *Mount {
	if path == "" {
		return nil
	}
	path = filepath.Clean(path)
	var best *Mount
	for i := range ms {
		m := &ms[i]
		if !isUnder(path, m.MountPoint) {
			continue
		}
		if best == nil || len(m.MountPoint) >= len(best.MountPoint) {
			best = m
		}
	}
	return best
}

// isUnder reports whether path equals root or lies below it.
func isUnder(path, root string) bool {
	if root == "/" {
		return strings.HasPrefix(path, "/")
	}
	return path == root || strings.HasPrefix(path, root+"/")
}

// networkFS lists filesystem types whose content can change without this
// machine noticing (network, cluster and host-shared filesystems).
var networkFS = map[string]bool{
	// SMB / CIFS
	"cifs": true, "smb3": true, "smbfs": true, "smb": true, "smb2": true,
	// NFS and friends
	"nfs": true, "nfs4": true, "nfs3": true,
	// distributed / cluster filesystems
	"9p": true, "ceph": true, "glusterfs": true, "afs": true, "openafs": true,
	"coda": true, "lustre": true, "beegfs": true, "gpfs": true, "ocfs2": true,
	"gfs2": true, "orangefs": true, "pvfs2": true, "ncpfs": true, "ncp": true,
	"moosefs": true, "lizardfs": true, "cvmfs": true,
	// WebDAV
	"davfs": true, "davfs2": true,
	// host-shared filesystems in virtual machines
	"virtiofs": true, "vboxsf": true, "vmhgfs": true, "prl_fs": true,
	// FUSE-based remote filesystems
	"fuse.sshfs": true, "sshfs": true, "fuse.rclone": true, "rclone": true,
	"fuse.s3fs": true, "s3fs": true, "fuse.gcsfuse": true, "gcsfuse": true,
	"fuse.glusterfs": true, "fuse.ceph": true, "fuse.ceph-fuse": true,
	"fuse.cephfs": true, "fuse.davfs": true, "fuse.davfs2": true,
	"fuse.smbnetfs": true, "fuse.curlftpfs": true, "fuse.ftpfs": true,
	"fuse.juicefs": true, "juicefs": true, "fuse.goofys": true,
	"fuse.mfs": true, "fuse.lizardfs": true, "fuse.cvmfs2": true,
	"fuse.vmhgfs-fuse": true, "fuse.onedriver": true, "fuse.s3backer": true,
	"fuse.mountpoint-s3": true, "fuse.blobfuse": true, "fuse.blobfuse2": true,
	"fuse.seaweedfs": true, "fuse.weed": true,
	"fuse.kio-fuse": true, "fuse.gvfsd-fuse": true, "fuse.objectivefs": true,
}

// IsNetworkFS reports whether fstype is a network or remote filesystem:
// one whose content can change through other machines, so that kernel
// notifications are incomplete and interval rescans are needed.
func IsNetworkFS(fstype string) bool {
	return networkFS[strings.ToLower(fstype)]
}

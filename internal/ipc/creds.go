package ipc

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// procRoot is where the proc filesystem is mounted (a variable for tests).
var procRoot = "/proc"

// supplementaryGroups returns the supplementary groups of process pid from
// <procRoot>/<pid>/status. The status file must agree with the effective
// uid/gid reported by SO_PEERCRED (otherwise the pid may have been reused);
// when it cannot be read or does not agree, nil is returned (no
// supplementary groups).
func supplementaryGroups(pid int32, uid, gid uint32) []uint32 {
	if pid <= 0 {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(int(pid)), "status"))
	if err != nil {
		return nil
	}
	groups, ok := parseStatus(b, uid, gid)
	if !ok {
		return nil
	}
	return groups
}

// parseStatus extracts the "Groups:" line of a /proc/<pid>/status file and
// checks that the effective uid/gid (second field of "Uid:"/"Gid:") match.
func parseStatus(b []byte, uid, gid uint32) ([]uint32, bool) {
	var (
		groups         []uint32
		haveGroups     bool
		uidOK, gidOK   bool
		uidSeen, gidSn bool
	)
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		key, val, found := strings.Cut(sc.Text(), ":")
		if !found {
			continue
		}
		fields := strings.Fields(val)
		switch key {
		case "Uid":
			uidSeen = true
			uidOK = len(fields) >= 2 && fields[1] == strconv.FormatUint(uint64(uid), 10)
		case "Gid":
			gidSn = true
			gidOK = len(fields) >= 2 && fields[1] == strconv.FormatUint(uint64(gid), 10)
		case "Groups":
			haveGroups = true
			for _, f := range fields {
				g, err := strconv.ParseUint(f, 10, 32)
				if err != nil {
					return nil, false
				}
				groups = append(groups, uint32(g))
			}
		}
	}
	if sc.Err() != nil || !haveGroups || !uidSeen || !gidSn || !uidOK || !gidOK {
		return nil, false
	}
	return groups, true
}

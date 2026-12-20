package mounts

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/daropotter/index-watcher/internal/model"
)

// ErrProbeTimeout is the error of a probe that did not finish in time (a
// hung network filesystem).
var ErrProbeTimeout = errors.New("mounts: probe timed out")

// ProbeResult classifies the outcome of Probe. Exactly one of OK, NotExist
// and Unavailable is set, or none of them for other errors (Err set).
type ProbeResult struct {
	OK          bool
	NotExist    bool
	Unavailable bool
	IsDir       bool
	Err         error
}

// flight is a blocking filesystem call in progress. Concurrent callers
// with the same key share it, so a hung filesystem accumulates at most one
// blocked goroutine per key no matter how often it is consulted.
type flight struct {
	done chan struct{}
	val  any
	err  error
}

var (
	flightsMu sync.Mutex
	flights   = map[string]*flight{}

	// lstat is replaced in tests to simulate hanging filesystems.
	lstat = os.Lstat
)

// shared runs fn (or joins the call already running for key) and waits at
// most timeout for its result; ok is false on timeout. The call keeps
// running in the background after a timeout and later callers wait for it
// instead of starting another one.
func shared(key string, timeout time.Duration, fn func() (any, error)) (val any, err error, ok bool) {
	flightsMu.Lock()
	c := flights[key]
	if c == nil {
		c = &flight{done: make(chan struct{})}
		flights[key] = c
		go func() {
			c.val, c.err = fn()
			flightsMu.Lock()
			delete(flights, key)
			flightsMu.Unlock()
			close(c.done)
		}()
	}
	flightsMu.Unlock()

	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-c.done:
		return c.val, c.err, true
	case <-t.C:
		return nil, nil, false
	}
}

// Probe lstats path (without following a final symlink) with a timeout and
// classifies the outcome. A probe that does not finish within timeout is
// reported as Unavailable with ErrProbeTimeout; the underlying lstat keeps
// running in the background and later probes of the same path wait for it
// instead of starting another one.
func Probe(path string, timeout time.Duration) ProbeResult {
	v, _, ok := shared("probe\x00"+path, timeout, func() (any, error) {
		fi, err := lstat(path)
		return classify(fi, err), nil
	})
	if !ok {
		return ProbeResult{Unavailable: true, Err: fmt.Errorf("lstat %s: %w", path, ErrProbeTimeout)}
	}
	return v.(ProbeResult)
}

func classify(fi fs.FileInfo, err error) ProbeResult {
	switch {
	case err == nil:
		return ProbeResult{OK: true, IsDir: fi.IsDir()}
	case Unavailable(err):
		return ProbeResult{Unavailable: true, Err: err}
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		// ENOTDIR: a path component is no longer a directory, so the path
		// does not exist either.
		return ProbeResult{NotExist: true, Err: err}
	default:
		return ProbeResult{Err: err}
	}
}

// Unavailable reports whether err means "not reachable" (network down,
// server gone, stale handle, I/O error, timeout) rather than "does not
// exist".
func Unavailable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrProbeTimeout) {
		return true
	}
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	for _, e := range unavailableErrnos {
		if errno == e {
			return true
		}
	}
	return false
}

// TreeStatus is the availability of a tree root.
type TreeStatus struct {
	Online   bool
	Deleted  bool   // mount identity matches but the root does not exist
	Reason   string // for offline / deleted
	Identity *model.MountIdentity
}

// Replaced in tests.
var (
	readMounts   = Read
	evalSymlinks = filepath.EvalSymlinks
	statfsID     = fsID
)

// CheckTree evaluates the availability of root given the expected mount
// identity (nil = not yet recorded).
//
//   - The root is first resolved through symlinks (the deepest existing
//     ancestor is resolved and the rest appended), so that the mount found
//     is the one the tree really lives on, not the one holding a symlink
//     on its configured path. A path that cannot be resolved in time is
//     offline.
//   - expected == nil: the tree is online iff the probe succeeds; Identity is
//     the mount found for root.
//   - expected != nil: the mount found for root must match the expected
//     identity (model.MountIdentity.Matches: mount point, type, source,
//     mounted directory and, for block-device filesystems, the filesystem
//     id), otherwise the tree is offline ("mount changed: ..."). Then the
//     probe decides: OK => online; does not exist => Deleted (not online);
//     unreachable => offline.
//
// The mount table is read again after the probe; if the mount of root
// changed while probing (e.g. an unmount raced the probe, which would make
// the root look deleted), the check is repeated once and otherwise reported
// as offline. A root that exists but is not a directory is offline, never
// deleted.
func CheckTree(root string, expected *model.MountIdentity, timeout time.Duration) TreeStatus {
	var st TreeStatus
	for attempt := 0; attempt < 2; attempt++ {
		var stable bool
		st, stable = checkTreeOnce(root, expected, timeout)
		if stable {
			return st
		}
	}
	return TreeStatus{Reason: "mount table changed while probing", Identity: st.Identity}
}

func checkTreeOnce(root string, expected *model.MountIdentity, timeout time.Duration) (TreeStatus, bool) {
	real, err := ResolvePath(root, timeout)
	if err != nil {
		return TreeStatus{Reason: fmt.Sprintf("unavailable: resolving %s: %v", root, err)}, true
	}
	before, err := mountOf(real)
	if err != nil {
		return TreeStatus{Reason: err.Error()}, true
	}
	id := before.Identity()
	if expected != nil {
		// The filesystem id is only known after probing; compare the rest
		// first so that a wrong mount is never probed.
		exp := *expected
		exp.FSID = ""
		if !exp.Matches(id) {
			return mountChanged(*expected, id), true
		}
	}
	pr := Probe(root, timeout)
	after, err := mountOf(real)
	if err != nil {
		return TreeStatus{Reason: err.Error(), Identity: &id}, true
	}
	if after.Identity() != before.Identity() || after.ID != before.ID {
		return TreeStatus{Identity: &id}, false
	}
	if !before.AnonymousDev() && (pr.OK || pr.NotExist) {
		// A block-device filesystem: tell a different filesystem on the
		// same device node (another disk) from the recorded one. The mount
		// point is used because the root may not exist.
		fsid, err := statfsID(before.MountPoint, timeout)
		switch {
		case err != nil && expected != nil && expected.FSID != "":
			return TreeStatus{Reason: fmt.Sprintf("unavailable: cannot identify the filesystem of %s: %v", before.MountPoint, err),
				Identity: &id}, true
		case err == nil:
			id.FSID = fsid
		}
		if expected != nil && !expected.Matches(id) {
			return mountChanged(*expected, id), true
		}
	}
	switch {
	case pr.OK && pr.IsDir:
		return TreeStatus{Online: true, Identity: &id}, true
	case pr.OK:
		return TreeStatus{Reason: "tree root is not a directory", Identity: &id}, true
	case pr.NotExist && expected != nil:
		return TreeStatus{Deleted: true, Reason: "tree root does not exist", Identity: &id}, true
	case pr.NotExist:
		return TreeStatus{Reason: "tree root does not exist", Identity: &id}, true
	case pr.Unavailable:
		return TreeStatus{Reason: fmt.Sprintf("unavailable: %v", pr.Err), Identity: &id}, true
	default:
		return TreeStatus{Reason: fmt.Sprintf("probe failed: %v", pr.Err), Identity: &id}, true
	}
}

func mountChanged(expected, found model.MountIdentity) TreeStatus {
	return TreeStatus{
		Reason:   fmt.Sprintf("mount changed: expected %s, found %s", describe(expected), describe(found)),
		Identity: &found,
	}
}

// ResolvePath returns p with the symlinks in its existing part resolved:
// the deepest existing ancestor of p is resolved with EvalSymlinks and the
// missing rest is appended unchanged. Resolution can block on a hung
// network filesystem; it gives up after timeout (ErrProbeTimeout).
func ResolvePath(p string, timeout time.Duration) (string, error) {
	p = filepath.Clean(p)
	v, err, ok := shared("resolve\x00"+p, timeout, func() (any, error) { return resolveExisting(p) })
	if !ok {
		return "", fmt.Errorf("resolve %s: %w", p, ErrProbeTimeout)
	}
	if err != nil {
		return "", err
	}
	return v.(string), nil
}

func resolveExisting(p string) (string, error) {
	var rest []string
	for {
		r, err := evalSymlinks(p)
		if err == nil {
			for i := len(rest) - 1; i >= 0; i-- {
				r = filepath.Join(r, rest[i])
			}
			return r, nil
		}
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return "", err
		}
		parent := filepath.Dir(p)
		if parent == p {
			return "", err
		}
		rest = append(rest, filepath.Base(p))
		p = parent
	}
}

// fsID returns the filesystem id (statfs f_fsid) of the filesystem holding
// path as a hex string, giving up after timeout.
func fsID(path string, timeout time.Duration) (string, error) {
	v, err, ok := shared("statfs\x00"+path, timeout, func() (any, error) { return statfsFSID(path) })
	if !ok {
		return "", fmt.Errorf("statfs %s: %w", path, ErrProbeTimeout)
	}
	if err != nil {
		return "", err
	}
	return v.(string), nil
}

func mountOf(root string) (*Mount, error) {
	ms, err := readMounts()
	if err != nil {
		return nil, err
	}
	m := Find(ms, root)
	if m == nil {
		return nil, fmt.Errorf("no mount contains %s", root)
	}
	return m, nil
}

func describe(id model.MountIdentity) string {
	return fmt.Sprintf("%s on %s (%s)", id.Source, id.MountPoint, id.FSType)
}

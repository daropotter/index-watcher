//go:build linux

package watch

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/daropotter/index-watcher/internal/model"
)

const (
	// fanInitFlags: notification-only group, unlimited queue (overflow is
	// still handled), events identified by directory file handle + name.
	// FAN_REPORT_FID / FAN_REPORT_TARGET_FID are not requested: the child
	// handle of a non-directory cannot be turned into a unique path anyway,
	// and self events of tree roots are recognised by the directory handle
	// ("." record), so the extra records would only cost queue memory.
	fanInitFlags = unix.FAN_CLASS_NOTIF | unix.FAN_CLOEXEC | unix.FAN_NONBLOCK |
		unix.FAN_UNLIMITED_QUEUE | unix.FAN_REPORT_DFID_NAME

	fanMaskBase = unix.FAN_CREATE | unix.FAN_DELETE | unix.FAN_MODIFY | unix.FAN_CLOSE_WRITE |
		unix.FAN_ATTRIB | unix.FAN_DELETE_SELF | unix.FAN_MOVE_SELF | unix.FAN_ONDIR
	// With FAN_RENAME (Linux >= 5.17) a rename is one event carrying both
	// names; FAN_MOVED_FROM/FAN_MOVED_TO are then not requested (they would
	// duplicate it).
	fanMaskRename = fanMaskBase | unix.FAN_RENAME
	// Older kernels: pair FAN_MOVED_FROM with the following FAN_MOVED_TO.
	fanMaskMoved = fanMaskBase | unix.FAN_MOVED_FROM | unix.FAN_MOVED_TO

	fanSelfBits = unix.FAN_DELETE_SELF | unix.FAN_MOVE_SELF
	fanDirent   = unix.FAN_CREATE | unix.FAN_DELETE | unix.FAN_MOVED_FROM | unix.FAN_MOVED_TO
)

// Descriptors used as mount_fd for open_by_handle_at(2) and as dirfd for
// fanotify_mark(2) must not be O_PATH descriptors (the kernel looks them up
// with fdget(), which rejects O_PATH); directories are opened O_RDONLY.

// fanotifyBackend observes trees with one fanotify group and one
// FAN_MARK_FILESYSTEM mark per filesystem that hosts a tree (DESIGN §6.1).
//
// Directory file handles from the events are resolved to paths with
// open_by_handle_at(2) and readlink of /proc/self/fd/N, using a descriptor
// on a tree root of the same filesystem as mount_fd. Those descriptors are
// opened per read batch and closed right after: holding descriptors on a
// watched filesystem would make it impossible to unmount it. Resolutions
// are cached only within one batch and the cache is dropped after every
// event that renames or removes a directory.
type fanotifyBackend struct {
	opts BackendOptions
	fd   int
	efd  int

	// closeMu protects fd against use after Close; see inotifyBackend.
	closeMu sync.RWMutex
	closed  bool
	closing atomic.Bool

	mu    sync.Mutex
	roots map[string]*fanRoot
	fss   map[fanFsid]*fanFS
	mask  uint64 // mark mask; 0 until the first mark succeeded

	// Reader goroutine only.
	mv       *mover
	fromSeq  uint64
	lastFrom string // cookie of the last unpaired FAN_MOVED_FROM
	lastWarn time.Time

	wg   sync.WaitGroup
	once sync.Once
}

// fanRoot is an observed tree root.
type fanRoot struct {
	path       string // configured root
	real       string // the root as the kernel reports it (symlinks resolved)
	fsid       fanFsid
	mountID    int
	handleType int32
	handle     []byte
}

func (r *fanRoot) handleKey() string {
	rec := fanRecord{fsid: r.fsid, handleType: r.handleType, handle: r.handle}
	return rec.handleKey()
}

// fanFS is a marked filesystem.
type fanFS struct {
	op    sync.Mutex // serialises kernel mark changes for this filesystem
	roots map[string]struct{}
	pins  int      // goroutines using this entry; it is deleted only when 0
	paths []string // roots ever observed on it (candidates for unmarking)
}

func newFanotify(opts BackendOptions) (Backend, error) {
	opts.defaults()
	fd, err := unix.FanotifyInit(fanInitFlags, unix.O_RDONLY|unix.O_LARGEFILE|unix.O_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("fanotify_init: %w", err)
	}
	efd, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("eventfd: %w", err)
	}
	b := &fanotifyBackend{
		opts:  opts,
		fd:    fd,
		efd:   efd,
		roots: map[string]*fanRoot{},
		fss:   map[fanFsid]*fanFS{},
		mv:    newMover(opts.MoveWindow),
	}
	b.wg.Add(1)
	go b.loop()
	return b, nil
}

// Name returns "fanotify".
func (b *fanotifyBackend) Name() string { return BackendFanotify }

// Add marks the filesystem holding root (if not marked yet) and starts
// reporting events below root. Adding a root again re-marks its
// filesystem, which is a no-op for a live mark and creates a new one if the
// filesystem was unmounted and mounted again meanwhile.
func (b *fanotifyBackend) Add(root string) error {
	b.closeMu.RLock()
	defer b.closeMu.RUnlock()
	if b.closed || b.closing.Load() {
		return ErrBackendClosed
	}
	dfd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("fanotify: open %s: %w", root, err)
	}
	defer unix.Close(dfd)
	r, err := b.inspectRoot(root, dfd)
	if err != nil {
		return err
	}

	b.mu.Lock()
	fs := b.fss[r.fsid]
	if fs == nil {
		fs = &fanFS{roots: map[string]struct{}{}}
		b.fss[r.fsid] = fs
	}
	fs.pins++
	b.mu.Unlock()

	fs.op.Lock()
	err = b.markFd(unix.FAN_MARK_ADD|unix.FAN_MARK_FILESYSTEM, dfd)
	var unmarkOld *fanFS
	var old *fanRoot
	b.mu.Lock()
	fs.pins--
	if err == nil {
		if old = b.roots[root]; old != nil && old.fsid != r.fsid {
			// The root now lives on another filesystem.
			if ofs := b.fss[old.fsid]; ofs != nil {
				delete(ofs.roots, root)
				if len(ofs.roots) == 0 {
					ofs.pins++
					unmarkOld = ofs
				}
			}
		}
		fs.roots[root] = struct{}{}
		if !containsString(fs.paths, root) && len(fs.paths) < 16 {
			fs.paths = append(fs.paths, root)
		}
		b.roots[root] = r
	} else if len(fs.roots) == 0 && fs.pins == 0 && b.fss[r.fsid] == fs {
		delete(b.fss, r.fsid)
	}
	b.mu.Unlock()
	fs.op.Unlock()
	if unmarkOld != nil {
		go b.unmark(old.fsid, unmarkOld)
	}
	if err != nil {
		return fmt.Errorf("fanotify: mark filesystem of %s: %w", root, err)
	}
	return nil
}

// inspectRoot collects what the backend needs to know about a root and
// verifies that file handles of its filesystem can be decoded (this fails
// e.g. without CAP_DAC_READ_SEARCH or on overlayfs without nfs_export), so
// that "auto" falls back to inotify instead of silently dropping events.
func (b *fanotifyBackend) inspectRoot(root string, dfd int) (*fanRoot, error) {
	var sfs unix.Statfs_t
	if err := unix.Fstatfs(dfd, &sfs); err != nil {
		return nil, fmt.Errorf("fanotify: statfs %s: %w", root, err)
	}
	r := &fanRoot{path: root, fsid: fanFsid(sfs.Fsid.Val)}
	h, mountID, err := unix.NameToHandleAt(dfd, "", unix.AT_EMPTY_PATH)
	if err != nil {
		return nil, fmt.Errorf("fanotify: %s: file handles not supported: %w", root, err)
	}
	r.handleType, r.handle, r.mountID = h.Type(), bytes.Clone(h.Bytes()), mountID
	fd, err := unix.OpenByHandleAt(dfd, h, unix.O_PATH|unix.O_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("fanotify: %s: cannot decode file handles: %w", root, err)
	}
	real, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
	unix.Close(fd)
	if err != nil {
		return nil, fmt.Errorf("fanotify: %s: resolve handle: %w", root, err)
	}
	if !strings.HasPrefix(real, "/") {
		return nil, fmt.Errorf("fanotify: %s: handle resolves to %q", root, real)
	}
	r.real = real
	return r, nil
}

// markFd adds or removes the filesystem mark of the directory dfd. The
// first successful mark determines whether FAN_RENAME is supported.
func (b *fanotifyBackend) markFd(flags uint, dfd int) error {
	b.mu.Lock()
	mask := b.mask
	b.mu.Unlock()
	if mask != 0 {
		return fanotifyMarkFd(b.fd, flags, mask, dfd)
	}
	err := fanotifyMarkFd(b.fd, flags, fanMaskRename, dfd)
	if err == nil {
		mask = fanMaskRename
	} else if errors.Is(err, unix.EINVAL) {
		if err2 := fanotifyMarkFd(b.fd, flags, fanMaskMoved, dfd); err2 == nil {
			b.opts.Log.Info("fanotify: FAN_RENAME not supported by the kernel; pairing FAN_MOVED_FROM/FAN_MOVED_TO")
			mask, err = fanMaskMoved, nil
		}
	}
	if err == nil {
		b.mu.Lock()
		if b.mask == 0 {
			b.mask = mask
		}
		b.mu.Unlock()
	}
	return err
}

// fanotifyMarkFd calls fanotify_mark(2) on the object dfd refers to
// (pathname NULL), so no path lookup happens. x/sys/unix always passes a
// pathname; the raw call is used on 64-bit systems, where the mask is a
// single argument.
func fanotifyMarkFd(fd int, flags uint, mask uint64, dfd int) error {
	if strconv.IntSize == 64 {
		_, _, e := unix.Syscall6(unix.SYS_FANOTIFY_MARK, uintptr(fd), uintptr(flags), uintptr(mask), uintptr(dfd), 0, 0)
		if e != 0 {
			return e
		}
		return nil
	}
	return unix.FanotifyMark(fd, flags, mask, dfd, ".")
}

// Remove stops reporting events below root. When no other root lives on
// the same filesystem, its mark is removed in the background (finding the
// filesystem needs a path lookup, which can hang on a dead network
// filesystem). A mark that cannot be removed only costs CPU: its events are
// dropped as being outside every tree.
func (b *fanotifyBackend) Remove(root string) error {
	b.closeMu.RLock()
	defer b.closeMu.RUnlock()
	if b.closed {
		return ErrBackendClosed
	}
	b.mu.Lock()
	r := b.roots[root]
	if r == nil {
		b.mu.Unlock()
		return ErrNotAdded
	}
	delete(b.roots, root)
	fs := b.fss[r.fsid]
	empty := false
	if fs != nil {
		delete(fs.roots, root)
		if len(fs.roots) == 0 {
			fs.pins++
			empty = true
		}
	}
	b.mu.Unlock()
	if empty {
		go b.unmark(r.fsid, fs)
	}
	return nil
}

// unmark removes the mark of filesystem fsid unless a root was added to it
// meanwhile. The caller pinned fs.
func (b *fanotifyBackend) unmark(fsid fanFsid, fs *fanFS) {
	fs.op.Lock()
	defer func() {
		b.mu.Lock()
		fs.pins--
		if fs.pins == 0 && len(fs.roots) == 0 && b.fss[fsid] == fs {
			delete(b.fss, fsid)
		}
		b.mu.Unlock()
		fs.op.Unlock()
	}()
	b.mu.Lock()
	busy := len(fs.roots) > 0
	mask := b.mask
	paths := append([]string(nil), fs.paths...)
	b.mu.Unlock()
	if busy || mask == 0 {
		return
	}
	for _, p := range paths {
		if b.closing.Load() {
			return
		}
		dfd, err := unix.Open(p, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			continue
		}
		var sfs unix.Statfs_t
		if err := unix.Fstatfs(dfd, &sfs); err != nil || fanFsid(sfs.Fsid.Val) != fsid {
			unix.Close(dfd)
			continue
		}
		b.closeMu.RLock()
		if b.closed {
			b.closeMu.RUnlock()
			unix.Close(dfd)
			return
		}
		err = fanotifyMarkFd(b.fd, unix.FAN_MARK_REMOVE|unix.FAN_MARK_FILESYSTEM, mask, dfd)
		b.closeMu.RUnlock()
		unix.Close(dfd)
		if err == nil || errors.Is(err, unix.ENOENT) {
			return // removed, or the mark died with its superblock
		}
		b.opts.Log.Debug("fanotify: removing filesystem mark failed", "path", p, "err", err)
	}
	b.opts.Log.Debug("fanotify: filesystem mark left in place (no path to it found)", "fsid", fsid)
}

// Close stops the reader and closes the group, which removes all marks.
func (b *fanotifyBackend) Close() error {
	b.once.Do(func() {
		b.closing.Store(true)
		one := [8]byte{1}
		_, _ = unix.Write(b.efd, one[:])
		b.wg.Wait()
		b.closeMu.Lock()
		b.closed = true
		unix.Close(b.fd)
		unix.Close(b.efd)
		b.closeMu.Unlock()
	})
	return nil
}

func (b *fanotifyBackend) loop() {
	defer b.wg.Done()
	// Large enough for many events; a single event is at most a few KiB
	// (two handles of up to 128 bytes and two names of up to 255 bytes).
	buf := make([]byte, 256*1024)
	fds := []unix.PollFd{
		{Fd: int32(b.fd), Events: unix.POLLIN},
		{Fd: int32(b.efd), Events: unix.POLLIN},
	}
	for {
		fds[0].Revents, fds[1].Revents = 0, 0
		_, err := unix.Poll(fds, b.mv.pollTimeout(time.Now()))
		if err != nil && !errors.Is(err, unix.EINTR) {
			b.opts.Log.Error("fanotify: poll failed; backend stopped", "err", err)
			b.opts.Sink(RawEvent{Overflow: true, Source: BackendFanotify, Err: err})
			return
		}
		if fds[1].Revents != 0 {
			return
		}
		// Expire "moved from" events against the time before the read: a
		// "moved to" queued with its "moved from" is read before the
		// partner can expire, even if the process stalled (SIGSTOP, load)
		// between the read and the expiry. The descriptor is non-blocking,
		// so it is read whether or not poll reported it readable.
		now := time.Now()
		b.readAll(buf)
		for _, x := range b.mv.expire(now) {
			if x.cookie == b.lastFrom {
				b.lastFrom = ""
			}
		}
		for _, ev := range b.mv.drain() {
			b.opts.Sink(ev)
		}
	}
}

// fanMaxBatch bounds the number of events read ahead before their paths
// are resolved (see readAll). Parsed events are small (two handles and two
// names at most), so this is a few MiB at worst.
const fanMaxBatch = 16384

// readAll reads the queued events until the group has none left (or
// fanMaxBatch events were read) and only then resolves and processes them
// as one batch.
//
// Directory handles are resolved when the batch is processed, not when the
// events happened, so a path reflects every rename that happened before
// the resolution. Reading the whole backlog first puts every rename that
// preceded the resolution into the same batch (except for renames racing
// with the final read), where handleBatch can undo its effect on the
// earlier events (mover.unapplyDirRenames).
func (b *fanotifyBackend) readAll(buf []byte) {
	var evs []fanEvent
	var perr error
	for len(evs) < fanMaxBatch {
		n, err := unix.Read(b.fd, buf)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || n <= 0 {
			if err != nil && !errors.Is(err, unix.EAGAIN) {
				b.opts.Log.Error("fanotify: read failed", "err", err)
			}
			break
		}
		got, err := parseFanotify(buf[:n])
		evs = append(evs, got...)
		if err != nil {
			// Should never happen. Stop here: the unparsed rest is lost
			// and reported after the events parsed so far.
			perr = err
			break
		}
	}
	if len(evs) > 0 || perr != nil {
		b.process(evs, perr)
	}
}

// process resolves and handles one batch of events. perr reports events
// that could not be parsed (they are treated as lost).
func (b *fanotifyBackend) process(evs []fanEvent, perr error) {
	rs := b.newResolver()
	defer rs.close()
	b.handleBatch(evs, rs, time.Now())
	if perr != nil {
		b.opts.Log.Error("fanotify: malformed event buffer; rescanning", "err", perr)
		b.mv.add(RawEvent{Overflow: true, Source: BackendFanotify, Reason: "malformed fanotify events"})
	}
	if rs.err != nil && time.Since(b.lastWarn) > time.Minute {
		b.lastWarn = time.Now()
		b.opts.Log.Warn("fanotify: cannot resolve file handles; events dropped", "err", rs.err)
	}
}

// handleBatch handles the events of one read batch in order and then
// restores the paths that events had before the directory renames that
// follow them in the batch (see mover.unapplyDirRenames): their directory
// handles were resolved after those renames.
func (b *fanotifyBackend) handleBatch(evs []fanEvent, rs fanPaths, now time.Time) {
	start := b.mv.len()
	for i := range evs {
		b.handleEvent(&evs[i], rs, now)
	}
	b.mv.unapplyDirRenames(start)
}

func isSelfRecord(r *fanRecord) bool {
	return r.typ == fanInfoDFID || r.typ == fanInfoFID || (r.typ == fanInfoDFIDName && r.name == ".")
}

// fanPaths resolves the records of events (implemented by fanResolver;
// replaced in tests).
type fanPaths interface {
	// path returns the path of the object a record names and the root
	// containing it; ok is false outside every tree or if unresolvable.
	path(rec *fanRecord) (p, root string, ok bool)
	// selfRoot returns the root whose own directory handle rec carries.
	selfRoot(rec *fanRecord) string
	// invalidate drops cached resolutions (directory paths changed).
	invalidate()
}

// handleEvent turns one fanotify event into raw events (queued in the
// mover, which keeps them in order while a FAN_MOVED_FROM waits for its
// FAN_MOVED_TO). Runs on the reader goroutine.
func (b *fanotifyBackend) handleEvent(ev *fanEvent, rs fanPaths, now time.Time) {
	const src = BackendFanotify
	if ev.fd >= 0 {
		unix.Close(int(ev.fd))
	}
	mask := ev.mask
	if mask&unix.FAN_Q_OVERFLOW != 0 {
		rs.invalidate()
		b.opts.Log.Warn("fanotify: event queue overflow")
		b.mv.add(RawEvent{Overflow: true, Source: src, Reason: "fanotify queue overflow"})
		return
	}
	if b.opts.IgnorePID > 0 && int(ev.pid) == b.opts.IgnorePID {
		return
	}
	isDir := boolPtr(mask&unix.FAN_ONDIR != 0)
	if *isDir && mask&(unix.FAN_RENAME|fanDirent|fanSelfBits) != 0 {
		// Directory paths may change with this event: later events of
		// the batch must resolve their handles again.
		defer rs.invalidate()
	}

	if mask&unix.FAN_RENAME != 0 {
		oldP, oldRoot, okOld := rs.path(ev.record(fanInfoOldDFIDNam))
		newP, newRoot, okNew := rs.path(ev.record(fanInfoNewDFIDNam))
		rootHit := false
		if okOld && oldP == oldRoot {
			b.rootChanged(oldRoot)
			rootHit = true
		}
		if okNew && newP == newRoot {
			b.rootChanged(newRoot)
			rootHit = true
		}
		if rootHit || (!okOld && !okNew) {
			return
		}
		re := RawEvent{Type: model.JobMove, IsDir: isDir, Source: src}
		if !okOld {
			oldRoot = ""
		}
		if okOld {
			re.OldPath, re.Root = oldP, oldRoot
		}
		if okNew {
			re.Path, re.Root = newP, newRoot
		}
		b.mv.addMove(re, oldRoot)
		return
	}

	rec := ev.record(fanInfoDFIDName)
	if rec == nil {
		rec = ev.record(fanInfoDFID)
	}
	if rec == nil {
		return
	}
	if mask&fanSelfBits != 0 && isSelfRecord(rec) {
		if root := rs.selfRoot(rec); root != "" {
			b.rootChanged(root)
			return
		}
		mask &^= fanSelfBits
	}
	p, root, ok := rs.path(rec)

	if mask&unix.FAN_MOVED_TO != 0 {
		switch {
		case b.lastFrom != "":
			np := ""
			if ok && p != root {
				np = p
			}
			b.mv.to(b.lastFrom, np, root, isDir, src)
			b.lastFrom = ""
		case ok && p != root:
			b.mv.add(RawEvent{Type: model.JobMove, Path: p, Root: root, IsDir: isDir, Source: src})
		}
	}
	if !ok {
		return
	}
	if p == root && mask&fanDirent != 0 {
		// The tree root itself was created, deleted or renamed (reported
		// by its parent directory): let the watcher re-evaluate the tree.
		b.rootChanged(root)
		return
	}
	// A merged event carries several types for one (directory, name);
	// their order is lost. Emit them in an order the indexer (which
	// lstats every path) handles correctly for every possible history.
	if mask&unix.FAN_CREATE != 0 {
		b.mv.add(RawEvent{Type: model.JobCreate, Path: p, Root: root, IsDir: isDir, Source: src})
	}
	if mask&unix.FAN_MODIFY != 0 {
		b.mv.add(RawEvent{Type: model.JobModify, Path: p, Root: root, IsDir: isDir, Source: src})
	}
	if mask&unix.FAN_CLOSE_WRITE != 0 {
		b.mv.add(RawEvent{Type: model.JobCloseWrite, Path: p, Root: root, IsDir: isDir, Source: src})
	}
	if mask&unix.FAN_ATTRIB != 0 {
		b.mv.add(RawEvent{Type: model.JobAttrib, Path: p, Root: root, IsDir: isDir, Source: src})
	}
	if mask&unix.FAN_MOVED_FROM != 0 {
		b.fromSeq++
		ck := "f" + strconv.FormatUint(b.fromSeq, 10)
		b.mv.from(ck, p, root, isDir, src, now)
		b.lastFrom = ck
	}
	if mask&unix.FAN_DELETE != 0 {
		b.mv.add(RawEvent{Type: model.JobDelete, Path: p, Root: root, IsDir: isDir, Source: src})
	}
}

func (b *fanotifyBackend) rootChanged(root string) {
	b.mv.add(RawEvent{Root: root, Err: ErrRootChanged, Source: BackendFanotify})
}

// fanResolver turns file handles into paths for one read batch.
type fanResolver struct {
	byFsid   map[fanFsid][]*fanRoot // roots per filesystem
	mounts   map[fanFsid][]*fanRoot // one root per distinct mount, per filesystem
	selfKeys map[string]string      // root handle key -> root path
	fds      map[string]int         // root path -> directory descriptor (-1 = failed)
	cache    map[string]string      // handle key + mount id -> directory ("" = gone)
	err      error                  // last unexpected resolution error
}

func (b *fanotifyBackend) newResolver() *fanResolver {
	rs := &fanResolver{
		byFsid:   map[fanFsid][]*fanRoot{},
		mounts:   map[fanFsid][]*fanRoot{},
		selfKeys: map[string]string{},
		fds:      map[string]int{},
		cache:    map[string]string{},
	}
	b.mu.Lock()
	for _, r := range b.roots {
		rs.byFsid[r.fsid] = append(rs.byFsid[r.fsid], r)
		dup := false
		for _, m := range rs.mounts[r.fsid] {
			if m.mountID == r.mountID {
				dup = true
				break
			}
		}
		if !dup {
			rs.mounts[r.fsid] = append(rs.mounts[r.fsid], r)
		}
		rs.selfKeys[r.handleKey()] = r.path
	}
	b.mu.Unlock()
	return rs
}

func (rs *fanResolver) close() {
	for _, fd := range rs.fds {
		if fd >= 0 {
			unix.Close(fd)
		}
	}
}

func (rs *fanResolver) invalidate() { clear(rs.cache) }

// selfRoot returns the root whose own handle rec carries, or "".
func (rs *fanResolver) selfRoot(rec *fanRecord) string { return rs.selfKeys[rec.handleKey()] }

// path resolves a record to the configured-namespace path of the object
// and the root containing it. ok is false for objects outside every tree
// and for unresolvable handles (ESTALE: the directory is already gone; the
// parent's delete event covers it).
func (rs *fanResolver) path(rec *fanRecord) (p, root string, ok bool) {
	if rec == nil {
		return "", "", false
	}
	self := isSelfRecord(rec)
	for _, m := range rs.mounts[rec.fsid] {
		dir, ok := rs.dir(rec, m)
		if !ok {
			continue
		}
		full := dir
		if !self {
			full = joinPath(dir, rec.name)
		}
		for _, r := range rs.byFsid[rec.fsid] {
			if r.mountID != m.mountID {
				continue
			}
			if rel, ok := relUnder(full, r.real); ok {
				return joinPath(r.path, rel), r.path, true
			}
		}
	}
	return "", "", false
}

// relUnder returns p relative to root ("" for root itself).
func relUnder(p, root string) (string, bool) {
	switch {
	case p == root:
		return "", true
	case root == "/":
		if !strings.HasPrefix(p, "/") {
			return "", false
		}
		return p[1:], true
	case strings.HasPrefix(p, root+"/"):
		return p[len(root)+1:], true
	}
	return "", false
}

// dir resolves the directory handle of rec through the mount of root m.
func (rs *fanResolver) dir(rec *fanRecord, m *fanRoot) (string, bool) {
	key := rec.handleKey() + "\x00" + strconv.Itoa(m.mountID)
	if d, ok := rs.cache[key]; ok {
		return d, d != ""
	}
	d := rs.resolve(rec, m)
	rs.cache[key] = d
	return d, d != ""
}

func (rs *fanResolver) resolve(rec *fanRecord, m *fanRoot) string {
	mfd, ok := rs.fds[m.path]
	if !ok {
		var err error
		mfd, err = unix.Open(m.path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			mfd = -1
		}
		rs.fds[m.path] = mfd
	}
	if mfd < 0 {
		return ""
	}
	fd, err := unix.OpenByHandleAt(mfd, unix.NewFileHandle(rec.handleType, rec.handle), unix.O_PATH|unix.O_CLOEXEC)
	if err != nil {
		if !errors.Is(err, unix.ESTALE) && !errors.Is(err, unix.ENOENT) {
			rs.err = err
		}
		return ""
	}
	defer unix.Close(fd)
	// Read the path first, then check that the directory still exists: a
	// directory removed in between (rm -rf racing with this) would be
	// reported by readlink with a " (deleted)" suffix. Removal is final, so
	// if the directory exists after the readlink, the path read was its
	// real one.
	p, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
	if err != nil || !strings.HasPrefix(p, "/") {
		return ""
	}
	if testHookAfterReadlink != nil {
		testHookAfterReadlink()
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Nlink == 0 {
		return "" // removed directory (still cached by the kernel)
	}
	return p
}

// testHookAfterReadlink runs between the readlink and the existence check
// of resolve (tests only).
var testHookAfterReadlink func()

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

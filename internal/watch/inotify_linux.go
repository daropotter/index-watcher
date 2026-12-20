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
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/daropotter/index-watcher/internal/model"
)

// inotifyAddWatch is replaced in tests (e.g. to simulate the watch limit).
var inotifyAddWatch = unix.InotifyAddWatch

const inotifyDirMask = unix.IN_CREATE | unix.IN_DELETE | unix.IN_MOVED_FROM | unix.IN_MOVED_TO |
	unix.IN_MODIFY | unix.IN_CLOSE_WRITE | unix.IN_ATTRIB | unix.IN_DELETE_SELF | unix.IN_MOVE_SELF |
	unix.IN_DONT_FOLLOW | unix.IN_EXCL_UNLINK | unix.IN_ONLYDIR

// inotifyBackend watches trees with one inotify watch per directory
// (DESIGN §6.1). New directories get a watch and a rescan job (files created
// before the watch existed); renames are paired by cookie; directory moves
// inside the observed area rewrite the watch→path mapping of the whole moved
// subtree.
type inotifyBackend struct {
	opts BackendOptions
	fd   int
	efd  int

	// closeMu protects fd against use after Close (a closed descriptor
	// number may be reused by an unrelated file): Add and Remove hold it
	// for reading, Close for writing once the reader goroutine has stopped.
	closeMu sync.RWMutex
	closed  bool
	closing atomic.Bool // set first thing in Close; aborts long walks

	mu      sync.Mutex
	watches map[int32]*iwatch
	byPath  map[string]int32
	roots   map[string]*iroot

	mv        *mover               // reader goroutine only
	movedDirs map[string]*movedDir // by cookie; reader goroutine only

	wg   sync.WaitGroup
	once sync.Once
}

type iwatch struct {
	path string
	root string
}

// movedDir is a directory reported by IN_MOVED_FROM, waiting for its
// IN_MOVED_TO. Its watches are tracked by descriptor, so that a new
// directory created under the old name meanwhile is not confused with it.
type movedDir struct {
	old string
	wds []int32
}

type iroot struct {
	wds    map[int32]struct{}
	rootWd int32
	dev    uint64
}

func newInotify(opts BackendOptions) (Backend, error) {
	opts.defaults()
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, fmt.Errorf("inotify_init1: %w", err)
	}
	efd, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("eventfd: %w", err)
	}
	b := &inotifyBackend{
		opts:    opts,
		fd:      fd,
		efd:     efd,
		watches: map[int32]*iwatch{},
		byPath:  map[string]int32{},
		roots:   map[string]*iroot{},
		mv:      newMover(opts.MoveWindow),

		movedDirs: map[string]*movedDir{},
	}
	b.wg.Add(1)
	go b.loop()
	return b, nil
}

// Name returns "inotify".
func (b *inotifyBackend) Name() string { return BackendInotify }

// Add watches every directory of the tree (not crossing into other
// filesystems, not descending into skipped directories). A watch is added
// before its directory is listed, so directories created concurrently are
// seen either by the listing or by an IN_CREATE event.
func (b *inotifyBackend) Add(root string) error {
	b.closeMu.RLock()
	defer b.closeMu.RUnlock()
	if b.closed || b.closing.Load() {
		return ErrBackendClosed
	}
	var st unix.Stat_t
	if err := unix.Lstat(root, &st); err != nil {
		return fmt.Errorf("inotify: lstat %s: %w", root, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("inotify: %s is not a directory", root)
	}
	b.mu.Lock()
	if _, ok := b.roots[root]; ok {
		b.mu.Unlock()
		return nil
	}
	b.roots[root] = &iroot{wds: map[int32]struct{}{}, rootWd: -1, dev: uint64(st.Dev)}
	b.mu.Unlock()
	if _, err := b.walk(root, root, false); err != nil {
		b.removeRoot(root)
		return err
	}
	return nil
}

// Remove drops all watches of the tree.
func (b *inotifyBackend) Remove(root string) error {
	b.closeMu.RLock()
	defer b.closeMu.RUnlock()
	if b.closed {
		return ErrBackendClosed
	}
	if !b.removeRoot(root) {
		return ErrNotAdded
	}
	return nil
}

// removeRoot drops the watches of root. The caller guarantees that fd is
// open (it holds closeMu or runs on the reader goroutine).
func (b *inotifyBackend) removeRoot(root string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.roots[root]
	if r == nil {
		return false
	}
	delete(b.roots, root)
	for wd := range r.wds {
		if w := b.watches[wd]; w != nil && w.root == root {
			delete(b.watches, wd)
			if b.byPath[w.path] == wd {
				delete(b.byPath, w.path)
			}
		}
		_, _ = unix.InotifyRmWatch(b.fd, uint32(wd))
	}
	return true
}

// Close stops the reader and closes the inotify instance.
func (b *inotifyBackend) Close() error {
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

// walk adds watches for dir and all directories below it and returns the
// watch descriptors it visited.
//
// In rewalk mode (after an event queue overflow, when creations and moves
// may have been lost) directories that are already watched are descended
// into as well, and a watch found under a different path is re-attributed
// to the path where the walk found it.
func (b *inotifyBackend) walk(root, dir string, rewalk bool) (map[int32]struct{}, error) {
	b.mu.Lock()
	r := b.roots[root]
	b.mu.Unlock()
	if r == nil {
		return nil, ErrNotAdded
	}
	visited := map[int32]struct{}{}
	stack := []string{dir}
	for len(stack) > 0 {
		if b.closing.Load() {
			return visited, ErrBackendClosed
		}
		p := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		wd, descend, err := b.addWatch(root, p, rewalk)
		if err != nil {
			if errors.Is(err, unix.ENOSPC) {
				return visited, ErrWatchLimit
			}
			if p == dir {
				return visited, fmt.Errorf("inotify: watch %s: %w", p, err)
			}
			// Vanished or inaccessible meanwhile: the parent's events or a
			// later rescan cover it.
			b.opts.Log.Debug("inotify: cannot watch directory", "path", p, "err", err)
			continue
		}
		if _, seen := visited[wd]; seen {
			continue // the same directory reached twice (bind mount loop)
		}
		visited[wd] = struct{}{}
		if !descend {
			continue
		}
		ents, err := os.ReadDir(p)
		if err != nil {
			b.opts.Log.Debug("inotify: cannot list directory", "path", p, "err", err)
			continue
		}
		for _, e := range ents {
			if !e.IsDir() {
				continue
			}
			child := joinPath(p, e.Name())
			if b.opts.Skip(child, true) {
				continue
			}
			if fi, err := e.Info(); err == nil {
				if st, ok := fi.Sys().(*syscall.Stat_t); ok && uint64(st.Dev) != r.dev {
					continue // another filesystem mounted inside the tree
				}
			}
			stack = append(stack, child)
		}
	}
	return visited, nil
}

// addWatch watches directory p of tree root. descend is false if the
// directory was already watched under the same path (outside rewalk mode),
// is reachable through a second path (e.g. a bind mount loop), or the tree
// was removed meanwhile.
func (b *inotifyBackend) addWatch(root, p string, rewalk bool) (wd int32, descend bool, err error) {
	wdi, err := inotifyAddWatch(b.fd, p, inotifyDirMask)
	if err != nil {
		return -1, false, err
	}
	wd = int32(wdi)
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.roots[root]
	if r == nil {
		if b.watches[wd] == nil {
			_, _ = unix.InotifyRmWatch(b.fd, uint32(wd))
		}
		return wd, false, nil
	}
	if w := b.watches[wd]; w != nil {
		switch {
		case w.path == p && w.root == root:
			return wd, rewalk, nil
		case rewalk:
			// A move was lost in the overflow: the directory lives here now.
			if b.byPath[w.path] == wd {
				delete(b.byPath, w.path)
			}
			if w.root != root {
				if or := b.roots[w.root]; or != nil {
					delete(or.wds, wd)
					if or.rootWd == wd {
						or.rootWd = -1
					}
				}
				w.root = root
				r.wds[wd] = struct{}{}
			}
			w.path = p
			b.byPath[p] = wd
			if p == root {
				r.rootWd = wd
			}
			return wd, true, nil
		default:
			b.opts.Log.Debug("inotify: directory reachable through two paths; keeping the first",
				"path", p, "watched_as", w.path)
			return wd, false, nil
		}
	}
	b.watches[wd] = &iwatch{path: p, root: root}
	b.byPath[p] = wd
	r.wds[wd] = struct{}{}
	if p == root {
		r.rootWd = wd
	}
	return wd, true, nil
}

// rewalkAll re-synchronises the watches of every tree with the filesystem
// after an event queue overflow: missing watches are added, moved
// directories re-attributed and watches of directories that are no longer
// part of their tree dropped. Runs on the reader goroutine.
func (b *inotifyBackend) rewalkAll() {
	b.mu.Lock()
	roots := make([]string, 0, len(b.roots))
	for root := range b.roots {
		roots = append(roots, root)
	}
	b.mu.Unlock()
	for _, root := range roots {
		visited, err := b.walk(root, root, true)
		if err != nil {
			if errors.Is(err, ErrBackendClosed) {
				return
			}
			b.opts.Log.Warn("inotify: re-walking tree after overflow failed", "root", root, "err", err)
			b.mv.add(RawEvent{Root: root, Err: err, Source: BackendInotify})
			continue
		}
		b.mu.Lock()
		var stale []int32
		if r := b.roots[root]; r != nil {
			for wd := range r.wds {
				if _, ok := visited[wd]; !ok {
					stale = append(stale, wd)
				}
			}
		}
		b.mu.Unlock()
		b.dropWatches(stale)
	}
}

// detachSubtree unlinks the watches at or below dir from their paths (the
// directory was moved away) and returns them. The watches keep delivering
// events (attributed to the old paths) until reattached or dropped.
func (b *inotifyBackend) detachSubtree(dir string) *movedDir {
	b.mu.Lock()
	defer b.mu.Unlock()
	md := &movedDir{old: dir}
	for p, wd := range b.byPath {
		if p == dir || strings.HasPrefix(p, dir+"/") {
			md.wds = append(md.wds, wd)
			delete(b.byPath, p)
		}
	}
	return md
}

// reattach moves the watches of a moved directory to their new paths below
// newPath, in tree newRoot.
func (b *inotifyBackend) reattach(md *movedDir, newPath, newRoot string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, wd := range md.wds {
		w := b.watches[wd]
		if w == nil || (w.path != md.old && !strings.HasPrefix(w.path, md.old+"/")) {
			continue
		}
		if w.root != newRoot {
			if r := b.roots[w.root]; r != nil {
				delete(r.wds, wd)
			}
			if r := b.roots[newRoot]; r != nil {
				r.wds[wd] = struct{}{}
			} else {
				delete(b.watches, wd)
				_, _ = unix.InotifyRmWatch(b.fd, uint32(wd))
				continue
			}
			w.root = newRoot
		}
		w.path = newPath + w.path[len(md.old):]
		b.byPath[w.path] = wd
	}
}

// dropWatches removes watches (a directory moved out of the observed area or
// into an ignored directory).
func (b *inotifyBackend) dropWatches(wds []int32) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, wd := range wds {
		w := b.watches[wd]
		if w == nil {
			continue
		}
		if r := b.roots[w.root]; r != nil {
			delete(r.wds, wd)
			if r.rootWd == wd {
				r.rootWd = -1
			}
		}
		delete(b.watches, wd)
		if b.byPath[w.path] == wd {
			delete(b.byPath, w.path)
		}
		_, _ = unix.InotifyRmWatch(b.fd, uint32(wd))
	}
}

func (b *inotifyBackend) loop() {
	defer b.wg.Done()
	buf := make([]byte, 256*1024)
	fds := []unix.PollFd{
		{Fd: int32(b.fd), Events: unix.POLLIN},
		{Fd: int32(b.efd), Events: unix.POLLIN},
	}
	for {
		fds[0].Revents, fds[1].Revents = 0, 0
		_, err := unix.Poll(fds, b.mv.pollTimeout(time.Now()))
		if err != nil && !errors.Is(err, unix.EINTR) {
			b.opts.Log.Error("inotify: poll failed; backend stopped", "err", err)
			b.opts.Sink(RawEvent{Overflow: true, Source: BackendInotify, Err: err})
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
		for {
			n, err := unix.Read(b.fd, buf)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if err != nil || n <= 0 {
				if err != nil && !errors.Is(err, unix.EAGAIN) {
					b.opts.Log.Error("inotify: read failed", "err", err)
				}
				break
			}
			b.process(buf[:n])
		}
		for _, x := range b.mv.expire(now) {
			if md := b.movedDirs[x.cookie]; md != nil {
				delete(b.movedDirs, x.cookie)
				b.dropWatches(md.wds)
			}
		}
		for _, ev := range b.mv.drain() {
			b.opts.Sink(ev)
		}
	}
}

func (b *inotifyBackend) process(buf []byte) {
	now := time.Now()
	for off := 0; off+unix.SizeofInotifyEvent <= len(buf); {
		ev := (*unix.InotifyEvent)(unsafe.Pointer(&buf[off]))
		end := off + unix.SizeofInotifyEvent + int(ev.Len)
		if end > len(buf) {
			return
		}
		name := buf[off+unix.SizeofInotifyEvent : end]
		if i := bytes.IndexByte(name, 0); i >= 0 {
			name = name[:i]
		}
		b.handle(ev.Wd, ev.Mask, ev.Cookie, string(name), now)
		off = end
	}
}

func (b *inotifyBackend) handle(wd int32, mask, cookie uint32, name string, now time.Time) {
	const src = BackendInotify
	if mask&unix.IN_Q_OVERFLOW != 0 {
		b.opts.Log.Warn("inotify: event queue overflow; re-walking all trees")
		b.rewalkAll()
		b.mv.add(RawEvent{Overflow: true, Source: src, Reason: "inotify queue overflow"})
		return
	}
	b.mu.Lock()
	w := b.watches[wd]
	var dir, root string
	isRootWatch := false
	if w != nil {
		dir, root = w.path, w.root
		if r := b.roots[root]; r != nil && r.rootWd == wd {
			isRootWatch = true
		}
	}
	if mask&unix.IN_IGNORED != 0 && w != nil {
		delete(b.watches, wd)
		if b.byPath[dir] == wd {
			delete(b.byPath, dir)
		}
		if r := b.roots[root]; r != nil {
			delete(r.wds, wd)
			if r.rootWd == wd {
				r.rootWd = -1
			}
		}
	}
	b.mu.Unlock()
	if w == nil {
		return
	}
	if mask&(unix.IN_IGNORED|unix.IN_UNMOUNT) != 0 {
		if isRootWatch {
			b.mv.add(RawEvent{Root: root, Err: ErrRootChanged, Source: src})
		}
		return
	}
	isDir := boolPtr(mask&unix.IN_ISDIR != 0)
	if name == "" {
		// Event on the watched directory itself. Its parent's watch reports
		// the same change with a name, except for the tree root.
		switch {
		case !isRootWatch:
		case mask&(unix.IN_DELETE_SELF|unix.IN_MOVE_SELF) != 0:
			// The watches would keep reporting the moved directory under
			// the old paths; drop them. The watcher re-evaluates the tree
			// and adds it again if a root exists.
			b.removeRoot(root)
			b.mv.add(RawEvent{Root: root, Err: ErrRootChanged, Source: src})
		case mask&unix.IN_ATTRIB != 0:
			b.mv.add(RawEvent{Type: model.JobAttrib, Path: dir, Root: root, IsDir: boolPtr(true), Source: src})
		}
		return
	}
	p := joinPath(dir, name)
	switch {
	case mask&unix.IN_CREATE != 0:
		newDir := *isDir && !b.opts.Skip(p, true)
		if newDir {
			b.watchNewDir(root, p)
		}
		b.mv.add(RawEvent{Type: model.JobCreate, Path: p, Root: root, IsDir: isDir, Source: src})
		if newDir {
			b.mv.add(RawEvent{Type: model.JobRescan, Path: p, Root: root, IsDir: isDir, Source: src, Reason: "new directory"})
		}
	case mask&unix.IN_DELETE != 0:
		b.mv.add(RawEvent{Type: model.JobDelete, Path: p, Root: root, IsDir: isDir, Source: src})
	case mask&unix.IN_MODIFY != 0:
		b.mv.add(RawEvent{Type: model.JobModify, Path: p, Root: root, IsDir: isDir, Source: src})
	case mask&unix.IN_CLOSE_WRITE != 0:
		b.mv.add(RawEvent{Type: model.JobCloseWrite, Path: p, Root: root, IsDir: isDir, Source: src})
	case mask&unix.IN_ATTRIB != 0:
		b.mv.add(RawEvent{Type: model.JobAttrib, Path: p, Root: root, IsDir: isDir, Source: src})
	case mask&unix.IN_MOVED_FROM != 0:
		ck := strconv.FormatUint(uint64(cookie), 10)
		if *isDir {
			if old := b.movedDirs[ck]; old != nil {
				b.dropWatches(old.wds) // cookie reuse; should not happen
			}
			b.movedDirs[ck] = b.detachSubtree(p)
		}
		b.mv.from(ck, p, root, isDir, src, now)
	case mask&unix.IN_MOVED_TO != 0:
		ck := strconv.FormatUint(uint64(cookie), 10)
		_, _ = b.mv.to(ck, p, root, isDir, src)
		if !*isDir {
			return
		}
		md := b.movedDirs[ck]
		delete(b.movedDirs, ck)
		switch {
		case b.opts.Skip(p, true):
			if md != nil {
				b.dropWatches(md.wds)
			}
		case md != nil && len(md.wds) > 0:
			b.reattach(md, p, root)
		default:
			// Moved in from outside (or from an unwatched directory): watch
			// it; the indexer scans moved-in directories.
			b.watchNewDir(root, p)
		}
	}
}

func (b *inotifyBackend) watchNewDir(root, p string) {
	if _, err := b.walk(root, p, false); err != nil {
		if errors.Is(err, ErrWatchLimit) {
			b.mv.add(RawEvent{Root: root, Err: ErrWatchLimit, Source: BackendInotify})
			return
		}
		b.opts.Log.Debug("inotify: cannot watch new directory", "path", p, "err", err)
	}
}

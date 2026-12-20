//go:build linux

package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// errDirGone means the watched directory was removed or moved away.
var errDirGone = errors.New("config directory is gone")

func watch(ctx context.Context, path string, onChange func()) error {
	path = filepath.Clean(path)
	dir, base := filepath.Dir(path), filepath.Base(path)
	for {
		err := watchDir(ctx, dir, base, onChange)
		if ctx.Err() != nil {
			return nil
		}
		if !errors.Is(err, errDirGone) {
			return err
		}
		// The directory does not exist (any more): wait for it, then tell
		// the caller that the file may have changed.
		if !waitForDir(ctx, dir) {
			return nil
		}
		onChange()
	}
}

// waitForDir polls until dir exists as a directory. It returns false when
// ctx is done first.
func waitForDir(ctx context.Context, dir string) bool {
	t := time.NewTicker(watchPollInterval)
	defer t.Stop()
	for {
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
		}
	}
}

const configDirMask = unix.IN_CLOSE_WRITE | unix.IN_MOVED_TO | unix.IN_MOVED_FROM |
	unix.IN_CREATE | unix.IN_DELETE | unix.IN_DELETE_SELF | unix.IN_MOVE_SELF |
	unix.IN_ONLYDIR | unix.IN_EXCL_UNLINK

// inotifyNote is what the reader goroutine reports to the debounce loop.
type inotifyNote struct {
	relevant bool // the base name changed (or the queue overflowed)
	gone     bool // the directory itself disappeared
}

// watchDir watches one existing directory until ctx is done (returns nil),
// the directory disappears (errDirGone) or inotify fails.
func watchDir(ctx context.Context, dir, base string, onChange func()) error {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return fmt.Errorf("config watch: inotify_init1: %w", err)
	}
	if _, err := unix.InotifyAddWatch(fd, dir, configDirMask); err != nil {
		unix.Close(fd)
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
			return errDirGone
		}
		return fmt.Errorf("config watch: inotify_add_watch %s: %w", dir, err)
	}
	// A non-blocking fd handed to os.NewFile is registered with the runtime
	// poller, so Read blocks without a thread and Close unblocks it.
	f := os.NewFile(uintptr(fd), "inotify:"+dir)
	notes := make(chan inotifyNote, 16)
	readErr := make(chan error, 1)
	go func() {
		defer close(notes)
		readErr <- readInotify(f, base, notes)
	}()
	defer func() {
		f.Close()
		for range notes { // wait for the reader to exit
		}
	}()

	debounce := time.NewTimer(time.Hour)
	debounce.Stop()
	pending := false
	for {
		select {
		case <-ctx.Done():
			return nil
		case n, ok := <-notes:
			if !ok {
				if err := <-readErr; err != nil && ctx.Err() == nil {
					return fmt.Errorf("config watch: read inotify: %w", err)
				}
				return nil
			}
			if n.gone {
				if pending {
					debounce.Stop()
				}
				onChange()
				return errDirGone
			}
			if n.relevant {
				pending = true
				debounce.Reset(watchDebounce)
			}
		case <-debounce.C:
			pending = false
			onChange()
		}
	}
}

// readInotify reads events from f until it fails (e.g. because it was
// closed) and reports the relevant ones on notes.
func readInotify(f *os.File, base string, notes chan<- inotifyNote) error {
	buf := make([]byte, 64*1024)
	for {
		n, err := f.Read(buf)
		if err != nil {
			if errors.Is(err, os.ErrClosed) {
				return nil
			}
			return err
		}
		var note inotifyNote
		for off := 0; off+unix.SizeofInotifyEvent <= n; {
			ev := (*unix.InotifyEvent)(unsafe.Pointer(&buf[off]))
			nameStart := off + unix.SizeofInotifyEvent
			nameEnd := nameStart + int(ev.Len)
			if nameEnd > n {
				break
			}
			name := string(bytes.TrimRight(buf[nameStart:nameEnd], "\x00"))
			off = nameEnd
			switch {
			case ev.Mask&unix.IN_Q_OVERFLOW != 0:
				note.relevant = true
			case ev.Mask&(unix.IN_DELETE_SELF|unix.IN_MOVE_SELF|unix.IN_IGNORED) != 0:
				note.gone = true
			case name == base:
				note.relevant = true
			}
		}
		if note.relevant || note.gone {
			notes <- note
		}
		if note.gone {
			return nil
		}
	}
}

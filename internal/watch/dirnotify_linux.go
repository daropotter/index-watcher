//go:build linux

package watch

import (
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"golang.org/x/sys/unix"
)

// dirNotifier calls notify whenever a file is renamed into or closed after
// writing in one directory (inotify), and on queue overflow.
type dirNotifier struct {
	fd, efd int
	wg      sync.WaitGroup
	once    sync.Once
}

func newDirNotifier(dir string, log *slog.Logger, notify func()) (*dirNotifier, error) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, fmt.Errorf("inotify_init1: %w", err)
	}
	if _, err := unix.InotifyAddWatch(fd, dir, unix.IN_MOVED_TO|unix.IN_CLOSE_WRITE|unix.IN_ONLYDIR); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("inotify watch %s: %w", dir, err)
	}
	efd, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("eventfd: %w", err)
	}
	n := &dirNotifier{fd: fd, efd: efd}
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		buf := make([]byte, 16*1024)
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}, {Fd: int32(efd), Events: unix.POLLIN}}
		for {
			fds[0].Revents, fds[1].Revents = 0, 0
			if _, err := unix.Poll(fds, -1); err != nil {
				if errors.Is(err, unix.EINTR) {
					continue
				}
				log.Error("control directory: poll failed; requests are only read at the next start", "err", err)
				return
			}
			if fds[1].Revents != 0 {
				return
			}
			got := false
			for {
				nr, err := unix.Read(fd, buf)
				if errors.Is(err, unix.EINTR) {
					continue
				}
				if err != nil || nr <= 0 {
					break
				}
				got = true
			}
			if got {
				notify()
			}
		}
	}()
	return n, nil
}

// Close stops the notifier and releases its descriptors.
func (n *dirNotifier) Close() {
	n.once.Do(func() {
		one := [8]byte{1}
		_, _ = unix.Write(n.efd, one[:])
		n.wg.Wait()
		unix.Close(n.fd)
		unix.Close(n.efd)
	})
}

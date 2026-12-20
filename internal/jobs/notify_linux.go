package jobs

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"
)

// inotifyNotifier feeds the queue from inotify events on the directory
// (IN_MOVED_TO for renamed-in files, IN_CLOSE_WRITE for files written in
// place). On IN_Q_OVERFLOW the directory is listed again.
type inotifyNotifier struct {
	ifd, efd int
	wg       sync.WaitGroup
	once     sync.Once
}

func startNotifier(q *Queue) (*inotifyNotifier, error) {
	ifd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, fmt.Errorf("jobs: inotify_init1: %w", err)
	}
	if _, err := unix.InotifyAddWatch(ifd, q.dir, unix.IN_MOVED_TO|unix.IN_CLOSE_WRITE|unix.IN_ONLYDIR); err != nil {
		unix.Close(ifd)
		return nil, fmt.Errorf("jobs: watch %s: %w", q.dir, err)
	}
	efd, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		unix.Close(ifd)
		return nil, fmt.Errorf("jobs: eventfd: %w", err)
	}
	n := &inotifyNotifier{ifd: ifd, efd: efd}
	n.wg.Add(1)
	go n.loop(q)
	return n, nil
}

func (n *inotifyNotifier) loop(q *Queue) {
	defer n.wg.Done()
	buf := make([]byte, 64*1024)
	fds := []unix.PollFd{
		{Fd: int32(n.ifd), Events: unix.POLLIN},
		{Fd: int32(n.efd), Events: unix.POLLIN},
	}
	for {
		fds[0].Revents, fds[1].Revents = 0, 0
		if _, err := unix.Poll(fds, -1); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			q.log.Error("jobs: poll failed; falling back to listing the directory", "err", err)
			return
		}
		if fds[1].Revents != 0 {
			return
		}
		if fds[0].Revents&unix.POLLIN == 0 {
			continue
		}
		for {
			nr, err := unix.Read(n.ifd, buf)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if errors.Is(err, unix.EAGAIN) || nr <= 0 {
				break
			}
			if err != nil {
				q.log.Error("jobs: reading inotify events", "err", err)
				break
			}
			n.handle(q, buf[:nr])
		}
	}
}

func (n *inotifyNotifier) handle(q *Queue, buf []byte) {
	var names []string
	overflow := false
	for off := 0; off+unix.SizeofInotifyEvent <= len(buf); {
		ev := (*unix.InotifyEvent)(unsafe.Pointer(&buf[off]))
		end := off + unix.SizeofInotifyEvent + int(ev.Len)
		if end > len(buf) {
			break
		}
		if ev.Mask&unix.IN_Q_OVERFLOW != 0 {
			overflow = true
		}
		if ev.Mask&(unix.IN_DELETE_SELF|unix.IN_MOVE_SELF|unix.IN_IGNORED) != 0 && ev.Wd >= 0 {
			q.log.Error("jobs: queue directory was removed or moved; no further jobs will be noticed", "dir", q.dir)
		}
		if ev.Len > 0 {
			name := buf[off+unix.SizeofInotifyEvent : end]
			if i := bytes.IndexByte(name, 0); i >= 0 {
				name = name[:i]
			}
			names = append(names, string(name))
		}
		off = end
	}
	if overflow {
		if err := q.resync(); err != nil {
			q.log.Error("jobs: relisting after inotify overflow", "err", err)
		}
	}
	for _, name := range names {
		q.addName(name)
	}
}

func (n *inotifyNotifier) close() error {
	n.once.Do(func() {
		one := [8]byte{1}
		_, _ = unix.Write(n.efd, one[:])
		n.wg.Wait()
		unix.Close(n.ifd)
		unix.Close(n.efd)
	})
	return nil
}

package mounts

import (
	"context"
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// Monitor calls onChange whenever the mount table changes. It is
// event-driven: the kernel signals changes of /proc/self/mountinfo with
// POLLPRI|POLLERR, and an eventfd wakes the poll when ctx is done. Monitor
// blocks until ctx is done and then returns nil; it returns an error only if
// the mount table cannot be watched. onChange is called from Monitor's
// goroutine and should not block for long.
func Monitor(ctx context.Context, onChange func()) error {
	fd, err := unix.Open(MountInfoPath, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("mounts: open %s: %w", MountInfoPath, err)
	}
	defer unix.Close(fd)
	efd, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		return fmt.Errorf("mounts: eventfd: %w", err)
	}
	defer unix.Close(efd)

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-ctx.Done():
			one := [8]byte{1}
			_, _ = unix.Write(efd, one[:])
		case <-stop:
		}
	}()
	defer func() { close(stop); <-done }()

	buf := make([]byte, 64*1024)
	// Reading the file to its end arms the change notification.
	if err := drain(fd, buf); err != nil {
		return err
	}
	fds := []unix.PollFd{
		{Fd: int32(fd), Events: unix.POLLPRI | unix.POLLERR},
		{Fd: int32(efd), Events: unix.POLLIN},
	}
	for {
		fds[0].Revents, fds[1].Revents = 0, 0
		_, err := unix.Poll(fds, -1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("mounts: poll: %w", err)
		}
		if fds[1].Revents != 0 || ctx.Err() != nil {
			return nil
		}
		if fds[0].Revents&(unix.POLLPRI|unix.POLLERR) != 0 {
			if err := drain(fd, buf); err != nil {
				return err
			}
			onChange()
		}
		if fds[0].Revents&unix.POLLNVAL != 0 {
			return fmt.Errorf("mounts: poll: invalid descriptor")
		}
	}
}

// drain rereads the whole file from the start, which re-arms the
// notification.
func drain(fd int, buf []byte) error {
	if _, err := unix.Seek(fd, 0, 0); err != nil {
		return fmt.Errorf("mounts: seek %s: %w", MountInfoPath, err)
	}
	for {
		n, err := unix.Read(fd, buf)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("mounts: read %s: %w", MountInfoPath, err)
		}
		if n == 0 {
			return nil
		}
	}
}

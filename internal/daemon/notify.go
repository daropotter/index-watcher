package daemon

import (
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
)

// Notifier sends sd_notify(3) messages to the service manager: datagrams to
// the unix socket named by $NOTIFY_SOCKET (a path, or an abstract socket
// when it starts with '@'). Without $NOTIFY_SOCKET all calls are no-ops.
type Notifier struct {
	mu   sync.Mutex
	addr string
	conn *net.UnixConn
}

// NewNotifier reads $NOTIFY_SOCKET.
func NewNotifier() *Notifier { return &Notifier{addr: os.Getenv("NOTIFY_SOCKET")} }

// Enabled reports whether a service manager is listening.
func (n *Notifier) Enabled() bool { return n != nil && n.addr != "" }

// Notify sends one message consisting of newline-separated KEY=VALUE
// assignments, e.g. "READY=1\nSTATUS=running".
func (n *Notifier) Notify(lines ...string) error {
	if !n.Enabled() || len(lines) == 0 {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.conn == nil {
		addr := n.addr
		if !strings.HasPrefix(addr, "@") && !strings.HasPrefix(addr, "/") {
			return fmt.Errorf("sd_notify: unsupported NOTIFY_SOCKET %q", addr)
		}
		// Go maps a leading '@' to the Linux abstract namespace.
		c, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: addr, Net: "unixgram"})
		if err != nil {
			return fmt.Errorf("sd_notify: dial %s: %w", addr, err)
		}
		n.conn = c
	}
	if _, err := n.conn.Write([]byte(strings.Join(lines, "\n"))); err != nil {
		n.conn.Close()
		n.conn = nil
		return fmt.Errorf("sd_notify: %w", err)
	}
	return nil
}

// Close releases the socket.
func (n *Notifier) Close() error {
	if n == nil {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.conn == nil {
		return nil
	}
	err := n.conn.Close()
	n.conn = nil
	return err
}

// reloadingMessage returns the RELOADING=1 notification including the
// MONOTONIC_USEC timestamp required by Type=notify-reload.
func reloadingMessage() []string {
	return []string{"RELOADING=1", fmt.Sprintf("MONOTONIC_USEC=%d", monotonicUsec())}
}

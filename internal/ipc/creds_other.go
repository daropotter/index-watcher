//go:build !linux

package ipc

import (
	"errors"
	"fmt"
	"net"

	"github.com/daropotter/index-watcher/internal/access"
)

// PeerCreds is only implemented on Linux (SO_PEERCRED).
func PeerCreds(*net.UnixConn) (access.Creds, error) {
	return access.Creds{}, fmt.Errorf("peer credentials: %w", errors.ErrUnsupported)
}

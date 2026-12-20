//go:build !linux

package mounts

import "errors"

// statfsFSID is not implemented on this platform: identities carry no
// filesystem id there.
func statfsFSID(string) (string, error) { return "", errors.ErrUnsupported }

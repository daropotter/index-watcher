//go:build !linux && !darwin

package fsmeta

import (
	"errors"
	"io/fs"
	"os"

	"github.com/daropotter/index-watcher/internal/model"
)

// Lstat is not supported on this platform.
func Lstat(path string) (*model.FileMeta, error) {
	return nil, &fs.PathError{Op: "lstat", Path: path, Err: errors.ErrUnsupported}
}

// LstatBasic is not supported on this platform.
func LstatBasic(path string) (*model.FileMeta, error) {
	return nil, &fs.PathError{Op: "lstat", Path: path, Err: errors.ErrUnsupported}
}

// Fstat is not supported on this platform.
func Fstat(f *os.File) (*model.FileMeta, error) {
	return nil, &fs.PathError{Op: "fstat", Path: f.Name(), Err: errors.ErrUnsupported}
}

// LstatAt is Lstat; the beneath-root resolution is Linux-only.
func LstatAt(root, p string) (*model.FileMeta, error) { return Lstat(p) }

// LstatBasicAt is LstatBasic; the beneath-root resolution is Linux-only.
func LstatBasicAt(root, p string) (*model.FileMeta, error) { return LstatBasic(p) }

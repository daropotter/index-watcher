//go:build darwin

package fsmeta

import (
	"errors"
	"io/fs"
	"os"
	"syscall"

	"github.com/daropotter/index-watcher/internal/model"
)

// Lstat collects metadata of path without following a final symlink.
//
// This is the reduced portable implementation (used for development on
// macOS): basic stat fields, birth time and the symlink target. xattrs, the
// ACL and Linux inode flags are not collected.
func Lstat(path string) (*model.FileMeta, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	m, err := metaFromFileInfo(path, fi)
	if err != nil {
		return nil, err
	}
	if m.Kind == model.KindSymlink {
		if m.SymlinkTarget, err = os.Readlink(path); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// Fstat returns the stat fields of an open file (f.Name() is used for the
// path fields).
func Fstat(f *os.File) (*model.FileMeta, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	return metaFromFileInfo(f.Name(), fi)
}

func metaFromFileInfo(path string, fi fs.FileInfo) (*model.FileMeta, error) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, &fs.PathError{Op: "lstat", Path: path, Err: errors.ErrUnsupported}
	}
	parent, name := splitPath(path)
	bt := st.Birthtimespec.Nano()
	m := &model.FileMeta{
		Path:       path,
		Name:       name,
		ParentPath: parent,
		Mode:       uint32(st.Mode),
		Kind:       KindFromMode(uint32(st.Mode)),
		Size:       st.Size,
		UID:        st.Uid,
		GID:        st.Gid,
		Nlink:      uint64(st.Nlink),
		Dev:        uint64(uint32(st.Dev)),
		Inode:      st.Ino,
		MtimeNs:    st.Mtimespec.Nano(),
		CtimeNs:    st.Ctimespec.Nano(),
		AtimeNs:    st.Atimespec.Nano(),
		BtimeNs:    &bt,
	}
	return m, nil
}

// LstatBasic returns the stat fields of path; on this platform it is the
// same as Lstat.
func LstatBasic(path string) (*model.FileMeta, error) { return Lstat(path) }

// LstatAt is Lstat; the beneath-root resolution is Linux-only.
func LstatAt(root, p string) (*model.FileMeta, error) { return Lstat(p) }

// LstatBasicAt is LstatBasic; the beneath-root resolution is Linux-only.
func LstatBasicAt(root, p string) (*model.FileMeta, error) { return LstatBasic(p) }

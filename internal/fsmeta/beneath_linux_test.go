//go:build linux

package fsmeta

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/daropotter/index-watcher/internal/model"
)

func TestLstatAtResolvesBeneathRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "tree")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{filepath.Join(root, "a", "b"), outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p, s string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "a", "b", "f.txt"), "hello")
	write(filepath.Join(outside, "secret.txt"), "outside-secret")
	if err := os.Symlink(outside, filepath.Join(root, "a", "link")); err != nil {
		t.Fatal(err)
	}

	for _, stat := range []struct {
		name string
		f    func(string, string) (*model.FileMeta, error)
	}{{"LstatAt", LstatAt}, {"LstatBasicAt", LstatBasicAt}} {
		t.Run(stat.name, func(t *testing.T) {
			p := filepath.Join(root, "a", "b", "f.txt")
			m, err := stat.f(root, p)
			if err != nil {
				t.Fatal(err)
			}
			if m.Path != p || m.Name != "f.txt" || m.ParentPath != filepath.Join(root, "a", "b") || m.Size != 5 || m.Kind != model.KindFile {
				t.Fatalf("meta %+v", m)
			}

			// A symlinked directory component is not followed.
			p = filepath.Join(root, "a", "link", "secret.txt")
			if _, err := stat.f(root, p); err == nil {
				t.Fatal("stat through a symlinked component succeeded")
			} else {
				var pe *fs.PathError
				if !errors.As(err, &pe) || pe.Path != p {
					t.Fatalf("error %v does not name %s", err, p)
				}
				if !errors.Is(err, unix.ELOOP) && !errors.Is(err, unix.ENOTDIR) && !errors.Is(err, unix.EXDEV) {
					t.Fatalf("unexpected errno: %v", err)
				}
			}

			// A final symlink is the symlink itself.
			p = filepath.Join(root, "a", "link")
			m, err = stat.f(root, p)
			if err != nil {
				t.Fatal(err)
			}
			if m.Kind != model.KindSymlink || m.Path != p || m.Name != "link" {
				t.Fatalf("symlink meta %+v", m)
			}
			if stat.name == "LstatAt" && m.SymlinkTarget != outside {
				t.Fatalf("symlink target %q", m.SymlinkTarget)
			}

			// Missing entries report ENOENT under the logical path.
			p = filepath.Join(root, "a", "nope")
			if _, err := stat.f(root, p); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("missing entry: %v", err)
			}

			// The root itself and paths outside it fall back to a plain lstat.
			if m, err := stat.f(root, root); err != nil || m.Kind != model.KindDir || m.Path != root {
				t.Fatalf("root: %+v %v", m, err)
			}
			if m, err := stat.f(root, filepath.Join(outside, "secret.txt")); err != nil || m.Size != int64(len("outside-secret")) {
				t.Fatalf("outside: %+v %v", m, err)
			}
		})
	}
}

// The component walk (used without openat2) has the same rules.
func TestWalkDirBeneath(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "x", "y"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "x"), filepath.Join(base, "sl")); err != nil {
		t.Fatal(err)
	}
	rootFd, err := unix.Open(base, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(rootFd)
	fd, err := walkDirBeneath(rootFd, "x/y")
	if err != nil {
		t.Fatal(err)
	}
	unix.Close(fd)
	if _, err := walkDirBeneath(rootFd, "sl/y"); !errors.Is(err, unix.ELOOP) && !errors.Is(err, unix.ENOTDIR) {
		t.Fatalf("walk through a symlink: %v", err)
	}
	if _, err := walkDirBeneath(rootFd, "x/../x"); !errors.Is(err, unix.EINVAL) {
		t.Fatalf("dot-dot: %v", err)
	}
}

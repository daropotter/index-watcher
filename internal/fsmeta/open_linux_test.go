//go:build linux

package fsmeta

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// openBeneathFixture: root/dir/f (readable), root/link -> outside dir,
// root/flink -> root/dir/f, outside/secret.
func openBeneathFixture(t *testing.T) (root, outside string) {
	t.Helper()
	base := t.TempDir()
	root = filepath.Join(base, "root")
	outside = filepath.Join(base, "outside")
	for _, d := range []string{filepath.Join(root, "dir"), outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "dir", "f"), []byte("inside"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "f"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "dir", "f"), filepath.Join(root, "flink")); err != nil {
		t.Fatal(err)
	}
	return root, outside
}

func TestOpenBeneath(t *testing.T) {
	root, outside := openBeneathFixture(t)
	type opener func(root, path string) (*os.File, error)
	walk := func(root, p string) (*os.File, error) {
		// The fallback used without openat2.
		rel, _ := relBeneath(root, p)
		rfd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, err
		}
		defer unix.Close(rfd)
		fd, err := walkBeneath(rfd, rel)
		if err != nil {
			return nil, err
		}
		return os.NewFile(uintptr(fd), p), nil
	}
	for name, open := range map[string]opener{"openat2": OpenBeneath, "walk": walk} {
		t.Run(name, func(t *testing.T) {
			f, err := open(root, filepath.Join(root, "dir", "f"))
			if err != nil {
				if name == "openat2" && errors.Is(err, unix.ENOSYS) {
					t.Skip("no openat2")
				}
				t.Fatal(err)
			}
			data, _ := io.ReadAll(f)
			f.Close()
			if string(data) != "inside" {
				t.Fatalf("read %q", data)
			}
			// A symlinked directory component is never followed.
			if f, err := open(root, filepath.Join(root, "link", "f")); err == nil {
				f.Close()
				t.Fatal("opened a file through a symlinked directory")
			}
			// Nor a final symlink.
			if f, err := open(root, filepath.Join(root, "flink")); err == nil {
				f.Close()
				t.Fatal("opened a symlink")
			}
		})
	}
	if _, err := OpenBeneath(root, filepath.Join(outside, "f")); err == nil {
		t.Fatal("opened a path outside root")
	}
	if _, err := OpenBeneath(root, filepath.Join(root, "dir", "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: %v", err)
	}
}

func TestFstatMatchesLstatBasic(t *testing.T) {
	root, _ := openBeneathFixture(t)
	p := filepath.Join(root, "dir", "f")
	f, err := OpenBeneath(root, p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, err := Fstat(f)
	if err != nil {
		t.Fatal(err)
	}
	want, err := LstatBasic(p)
	if err != nil {
		t.Fatal(err)
	}
	if got.Dev != want.Dev || got.Inode != want.Inode || got.Size != want.Size || got.MtimeNs != want.MtimeNs ||
		got.CtimeNs != want.CtimeNs || got.Kind != want.Kind || got.Path != p {
		t.Fatalf("Fstat %+v\nLstatBasic %+v", got, want)
	}
}

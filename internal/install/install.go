// Package install sets up (and removes) the systemd services of
// index-watcher (docs/DESIGN.md §14).
package install

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/daropotter/index-watcher/internal/config"
)

// Defaults.
const (
	DefaultBinPath = "/usr/local/bin/index-watcher"
	UnitDir        = "/etc/systemd/system"
	IndexerUnit    = "index-watcher-indexer.service"
	WatcherUnit    = "index-watcher-watcher.service"
)

// Units lists the unit names in start order.
var Units = []string{IndexerUnit, WatcherUnit}

// Options configure Install and Uninstall.
type Options struct {
	// Root is a staging root prefixed to every path that is written or
	// removed (tests, image builds). When non-empty, systemctl is never
	// called and the caller does not need to be root.
	Root string
	// BinPath is where the binary is installed (default DefaultBinPath).
	// Unit files reference this path.
	BinPath string
	// Source is the binary to copy (default: the running executable).
	Source string
	// ConfigPath is the configuration file (default config.DefaultPath).
	ConfigPath string
	// Enable enables the units; Start starts them (Install only).
	Enable, Start bool
	// Purge also removes the configuration and the data directory
	// (Uninstall only).
	Purge bool
	// Out receives progress messages (default io.Discard).
	Out io.Writer
	// Systemctl runs systemctl with the given arguments. Default: exec
	// "systemctl". Ignored when Root is non-empty.
	Systemctl func(args ...string) error
}

func (o *Options) setDefaults() error {
	if o.BinPath == "" {
		o.BinPath = DefaultBinPath
	}
	if !filepath.IsAbs(o.BinPath) {
		return fmt.Errorf("binary path %q must be absolute", o.BinPath)
	}
	o.BinPath = filepath.Clean(o.BinPath)
	if o.ConfigPath == "" {
		o.ConfigPath = config.DefaultPath
	}
	if !filepath.IsAbs(o.ConfigPath) {
		return fmt.Errorf("configuration path %q must be absolute", o.ConfigPath)
	}
	if o.Root != "" {
		abs, err := filepath.Abs(o.Root)
		if err != nil {
			return fmt.Errorf("staging root: %w", err)
		}
		o.Root = abs
	}
	if o.Out == nil {
		o.Out = io.Discard
	}
	if o.Systemctl == nil {
		o.Systemctl = runSystemctl
	}
	return nil
}

// path maps an absolute system path into the staging root.
func (o *Options) path(p string) string {
	if o.Root == "" {
		return p
	}
	return filepath.Join(o.Root, p)
}

func (o *Options) systemctl(args ...string) error {
	if o.Root != "" {
		return nil
	}
	fmt.Fprintf(o.Out, "systemctl %s\n", strings.Join(args, " "))
	return o.Systemctl(args...)
}

func runSystemctl(args ...string) error {
	cmd := exec.Command("systemctl", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, msg)
		}
		return fmt.Errorf("systemctl %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

// ErrNotRoot is returned when Install or Uninstall run without root
// privileges (and without a staging root).
var ErrNotRoot = errors.New("this command must be run as root (try sudo)")

func requireRoot(o *Options) error {
	if o.Root == "" && os.Geteuid() != 0 {
		return ErrNotRoot
	}
	return nil
}

// Install copies the binary, writes the default configuration if there is
// none, creates the data directory, writes both unit files and (unless
// staging) reloads systemd and enables/starts the units.
func Install(opts Options) error {
	if err := opts.setDefaults(); err != nil {
		return err
	}
	if err := requireRoot(&opts); err != nil {
		return err
	}
	if err := installBinary(&opts); err != nil {
		return err
	}
	cfg, err := ensureConfig(&opts)
	if err != nil {
		return err
	}
	dataDir := opts.path(cfg.DataDir)
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return fmt.Errorf("create data directory: %w", err)
	}
	if fi, err := os.Stat(dataDir); err != nil {
		return fmt.Errorf("data directory: %w", err)
	} else if !fi.IsDir() {
		return fmt.Errorf("data directory %s is not a directory", dataDir)
	}
	unitDir := opts.path(UnitDir)
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		return fmt.Errorf("create unit directory: %w", err)
	}
	units := map[string]string{
		IndexerUnit: IndexerUnitFile(opts.BinPath, opts.ConfigPath, cfg),
		WatcherUnit: WatcherUnitFile(opts.BinPath, opts.ConfigPath, cfg),
	}
	for _, name := range Units {
		p := filepath.Join(unitDir, name)
		if err := writeFileAtomic(p, []byte(units[name]), 0o644); err != nil {
			return fmt.Errorf("write unit %s: %w", name, err)
		}
		fmt.Fprintf(opts.Out, "wrote %s\n", p)
	}
	if err := opts.systemctl("daemon-reload"); err != nil {
		return err
	}
	switch {
	case opts.Enable && opts.Start:
		return opts.systemctl(append([]string{"enable", "--now"}, Units...)...)
	case opts.Enable:
		return opts.systemctl(append([]string{"enable"}, Units...)...)
	case opts.Start:
		return opts.systemctl(append([]string{"start"}, Units...)...)
	}
	return nil
}

// installBinary copies the source binary to BinPath unless it is already
// there with identical content.
func installBinary(o *Options) error {
	src := o.Source
	if src == "" {
		exe, err := os.Executable()
		if err != nil {
			return fmt.Errorf("locate the running executable: %w", err)
		}
		if r, err := filepath.EvalSymlinks(exe); err == nil {
			exe = r
		}
		src = exe
	}
	dst := o.path(o.BinPath)
	same, err := sameContent(src, dst)
	if err != nil {
		return err
	}
	if same {
		fmt.Fprintf(o.Out, "%s is up to date\n", dst)
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open binary: %w", err)
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(dst), err)
	}
	if err := writeAtomic(dst, in, 0o755); err != nil {
		return fmt.Errorf("install binary: %w", err)
	}
	fmt.Fprintf(o.Out, "installed %s\n", dst)
	return nil
}

// sameContent reports whether a and b are the same file or have identical
// content. A missing b is "not the same".
func sameContent(a, b string) (bool, error) {
	fa, err := os.Stat(a)
	if err != nil {
		return false, fmt.Errorf("binary: %w", err)
	}
	fb, err := os.Stat(b)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat %s: %w", b, err)
	}
	if os.SameFile(fa, fb) {
		return true, nil
	}
	if !fb.Mode().IsRegular() || fa.Size() != fb.Size() {
		return false, nil
	}
	ra, err := os.Open(a)
	if err != nil {
		return false, err
	}
	defer ra.Close()
	rb, err := os.Open(b)
	if err != nil {
		return false, err
	}
	defer rb.Close()
	bufA, bufB := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		na, ea := io.ReadFull(ra, bufA)
		nb, eb := io.ReadFull(rb, bufB)
		if na != nb || !bytes.Equal(bufA[:na], bufB[:nb]) {
			return false, nil
		}
		aDone := ea == io.EOF || ea == io.ErrUnexpectedEOF
		bDone := eb == io.EOF || eb == io.ErrUnexpectedEOF
		if ea != nil && !aDone {
			return false, ea
		}
		if eb != nil && !bDone {
			return false, eb
		}
		if aDone || bDone {
			return aDone && bDone, nil
		}
	}
}

// ensureConfig loads the configuration, writing the default one first when
// the file does not exist. An existing invalid configuration is an error
// (it is never overwritten).
func ensureConfig(o *Options) (*config.Config, error) {
	p := o.path(o.ConfigPath)
	if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
		if err := config.Default().Save(p); err != nil {
			return nil, fmt.Errorf("write default configuration: %w", err)
		}
		fmt.Fprintf(o.Out, "wrote default configuration %s\n", p)
	} else if err != nil {
		return nil, fmt.Errorf("configuration: %w", err)
	} else {
		fmt.Fprintf(o.Out, "keeping existing configuration %s\n", p)
	}
	cfg, err := config.Load(p)
	if err != nil {
		return nil, fmt.Errorf("existing configuration is invalid (fix it or remove it): %w", err)
	}
	return cfg, nil
}

// Uninstall stops and disables the units, removes the unit files and the
// installed binary, and with Purge also the configuration file and the data
// directory.
func Uninstall(opts Options) error {
	if err := opts.setDefaults(); err != nil {
		return err
	}
	if err := requireRoot(&opts); err != nil {
		return err
	}
	// Read the configuration before it may be purged: it names the data
	// directory.
	var dataDir string
	if opts.Purge {
		cfg, err := config.Load(opts.path(opts.ConfigPath))
		if err != nil {
			return fmt.Errorf("read configuration (needed to find the data directory): %w", err)
		}
		dataDir = cfg.DataDir
	}

	var errs []error
	unitDir := opts.path(UnitDir)
	present := false
	for _, name := range Units {
		if _, err := os.Stat(filepath.Join(unitDir, name)); err == nil {
			present = true
		}
	}
	if present {
		// Stop the watcher first so no jobs are left half-processed.
		if err := opts.systemctl("disable", "--now", WatcherUnit, IndexerUnit); err != nil {
			errs = append(errs, err)
		}
	}
	for _, name := range Units {
		if err := removeFile(filepath.Join(unitDir, name), opts.Out); err != nil {
			errs = append(errs, err)
		}
	}
	if present {
		if err := opts.systemctl("daemon-reload"); err != nil {
			errs = append(errs, err)
		}
	}
	if err := removeFile(opts.path(opts.BinPath), opts.Out); err != nil {
		errs = append(errs, err)
	}
	if opts.Purge {
		cfgPath := opts.path(opts.ConfigPath)
		if err := removeFile(cfgPath, opts.Out); err != nil {
			errs = append(errs, err)
		}
		// Remove the configuration directory only when it is empty.
		if err := os.Remove(filepath.Dir(cfgPath)); err == nil {
			fmt.Fprintf(opts.Out, "removed %s\n", filepath.Dir(cfgPath))
		}
		if err := purgeDataDir(opts.path(dataDir), opts.Out); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func purgeDataDir(dir string, out io.Writer) error {
	clean := filepath.Clean(dir)
	if clean == "/" || clean == "." || !filepath.IsAbs(clean) {
		return fmt.Errorf("refusing to remove data directory %q", dir)
	}
	if _, err := os.Lstat(clean); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := os.RemoveAll(clean); err != nil {
		return fmt.Errorf("remove data directory: %w", err)
	}
	fmt.Fprintf(out, "removed %s\n", clean)
	return nil
}

func removeFile(p string, out io.Writer) error {
	err := os.Remove(p)
	switch {
	case err == nil:
		fmt.Fprintf(out, "removed %s\n", p)
		return nil
	case errors.Is(err, os.ErrNotExist):
		return nil
	}
	return fmt.Errorf("remove %s: %w", p, err)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	return writeAtomic(path, bytes.NewReader(data), mode)
}

// writeAtomic writes r into a temporary file next to path and renames it
// into place (so a running binary or a unit being read is never seen
// half-written).
func writeAtomic(path string, r io.Reader, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

package install

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daropotter/index-watcher/internal/config"
)

func stage(t *testing.T) (root, src string) {
	t.Helper()
	root = t.TempDir()
	src = filepath.Join(t.TempDir(), "index-watcher-build")
	if err := os.WriteFile(src, []byte("#!binary v1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return root, src
}

func TestInstallStaging(t *testing.T) {
	root, src := stage(t)
	called := false
	var out bytes.Buffer
	opts := Options{Root: root, Source: src, Enable: true, Start: true, Out: &out,
		Systemctl: func(...string) error { called = true; return nil }}
	if err := Install(opts); err != nil {
		t.Fatal(err)
	}
	if called {
		t.Error("systemctl must not be called with a staging root")
	}
	bin := filepath.Join(root, DefaultBinPath)
	b, err := os.ReadFile(bin)
	if err != nil || string(b) != "#!binary v1\n" {
		t.Fatalf("binary: %q %v", b, err)
	}
	if fi, _ := os.Stat(bin); fi.Mode().Perm() != 0o755 {
		t.Errorf("binary mode %v", fi.Mode())
	}
	cfgPath := filepath.Join(root, config.DefaultPath)
	fi, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("config mode %v", fi.Mode())
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	dd, err := os.Stat(filepath.Join(root, cfg.DataDir))
	if err != nil || !dd.IsDir() || dd.Mode().Perm() != 0o700 {
		t.Fatalf("data dir: %v %v", dd, err)
	}
	for _, u := range Units {
		b, err := os.ReadFile(filepath.Join(root, UnitDir, u))
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		for _, want := range []string{"Type=notify", "ExecReload=/bin/kill -HUP $MAINPID",
			"RuntimeDirectory=index-watcher", "ProtectSystem=strict",
			"ReadWritePaths=/var/lib/index-watcher /etc/index-watcher\n", "WantedBy=multi-user.target"} {
			if !strings.Contains(s, want) {
				t.Errorf("%s lacks %q:\n%s", u, want, s)
			}
		}
	}
	idx, _ := os.ReadFile(filepath.Join(root, UnitDir, IndexerUnit))
	if !strings.Contains(string(idx), "ExecStart=/usr/local/bin/index-watcher index\n") ||
		!strings.Contains(string(idx), "CapabilityBoundingSet=CAP_DAC_READ_SEARCH CAP_DAC_OVERRIDE CAP_FOWNER\n") {
		t.Errorf("indexer unit:\n%s", idx)
	}
	wat, _ := os.ReadFile(filepath.Join(root, UnitDir, WatcherUnit))
	if !strings.Contains(string(wat), "ExecStart=/usr/local/bin/index-watcher watch\n") ||
		!strings.Contains(string(wat), "CapabilityBoundingSet=CAP_SYS_ADMIN CAP_DAC_READ_SEARCH CAP_DAC_OVERRIDE\n") {
		t.Errorf("watcher unit:\n%s", wat)
	}

	// A second install keeps the configuration and recognizes the binary.
	cfg.Hash.Algorithm = "sha256"
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := Install(opts); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "up to date") || !strings.Contains(out.String(), "keeping existing configuration") {
		t.Errorf("second install output:\n%s", out.String())
	}
	if c, _ := config.Load(cfgPath); c.Hash.Algorithm != "sha256" {
		t.Error("existing configuration was overwritten")
	}
	// A changed binary is replaced.
	os.WriteFile(src, []byte("#!binary v2 longer\n"), 0o755)
	if err := Install(opts); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(bin); string(b) != "#!binary v2 longer\n" {
		t.Errorf("binary not updated: %q", b)
	}
}

func TestInstallCustomPaths(t *testing.T) {
	root, src := stage(t)
	cfgPath := "/opt/iw conf/config.toml"
	cfg := config.Default()
	cfg.DataDir = "/srv/iw-data"
	cfg.Socket = "/srv/iw-run/s.sock"
	if err := cfg.Save(filepath.Join(root, cfgPath)); err != nil {
		t.Fatal(err)
	}
	if err := Install(Options{Root: root, Source: src, BinPath: "/opt/bin/iw", ConfigPath: cfgPath}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "/opt/bin/iw")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "/srv/iw-data")); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(root, UnitDir, IndexerUnit))
	s := string(b)
	for _, want := range []string{
		`ExecStart=/opt/bin/iw index --config "/opt/iw conf/config.toml"`,
		`ReadWritePaths=/srv/iw-data "/opt/iw conf" -/srv/iw-run`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("unit lacks %q:\n%s", want, s)
		}
	}
}

func TestInstallRejectsInvalidExistingConfig(t *testing.T) {
	root, src := stage(t)
	p := filepath.Join(root, config.DefaultPath)
	os.MkdirAll(filepath.Dir(p), 0o755)
	os.WriteFile(p, []byte("bogus_key = 1\n"), 0o600)
	err := Install(Options{Root: root, Source: src})
	if err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("err = %v", err)
	}
	if b, _ := os.ReadFile(p); string(b) != "bogus_key = 1\n" {
		t.Error("invalid configuration was overwritten")
	}
}

func TestInstallRelativePaths(t *testing.T) {
	root, src := stage(t)
	if err := Install(Options{Root: root, Source: src, BinPath: "bin/iw"}); err == nil {
		t.Error("relative BinPath accepted")
	}
	if err := Install(Options{Root: root, Source: src, ConfigPath: "c.toml"}); err == nil {
		t.Error("relative ConfigPath accepted")
	}
}

func TestInstallMissingSource(t *testing.T) {
	root, _ := stage(t)
	if err := Install(Options{Root: root, Source: filepath.Join(root, "nope")}); err == nil {
		t.Error("missing source accepted")
	}
}

func TestRequireRootWithoutStaging(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root")
	}
	if err := Install(Options{}); !errors.Is(err, ErrNotRoot) {
		t.Errorf("Install err = %v", err)
	}
	if err := Uninstall(Options{}); !errors.Is(err, ErrNotRoot) {
		t.Errorf("Uninstall err = %v", err)
	}
}

func TestSystemctlSequence(t *testing.T) {
	// Exercise the systemctl calls without a staging root by pointing all
	// paths at a temp dir is not possible (absolute system paths), so test
	// the helper directly.
	var calls []string
	o := Options{Systemctl: func(a ...string) error { calls = append(calls, strings.Join(a, " ")); return nil }}
	if err := o.setDefaults(); err != nil {
		t.Fatal(err)
	}
	o.systemctl("daemon-reload")
	o.Root = "/x"
	o.systemctl("start")
	if len(calls) != 1 || calls[0] != "daemon-reload" {
		t.Errorf("calls = %q", calls)
	}
}

func TestUninstall(t *testing.T) {
	root, src := stage(t)
	if err := Install(Options{Root: root, Source: src}); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(root, "/var/lib/index-watcher")
	os.WriteFile(filepath.Join(dataDir, "index.db"), []byte("db"), 0o600)

	if err := Uninstall(Options{Root: root}); err != nil {
		t.Fatal(err)
	}
	for _, u := range Units {
		if _, err := os.Stat(filepath.Join(root, UnitDir, u)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("unit %s still present", u)
		}
	}
	if _, err := os.Stat(filepath.Join(root, DefaultBinPath)); !errors.Is(err, os.ErrNotExist) {
		t.Error("binary still present")
	}
	if _, err := os.Stat(filepath.Join(root, config.DefaultPath)); err != nil {
		t.Error("configuration removed without purge")
	}
	if _, err := os.Stat(filepath.Join(dataDir, "index.db")); err != nil {
		t.Error("data removed without purge")
	}
	// Idempotent.
	if err := Uninstall(Options{Root: root}); err != nil {
		t.Fatal(err)
	}
	if err := Uninstall(Options{Root: root, Purge: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, config.DefaultPath)); !errors.Is(err, os.ErrNotExist) {
		t.Error("configuration still present after purge")
	}
	if _, err := os.Stat(filepath.Join(root, "/etc/index-watcher")); !errors.Is(err, os.ErrNotExist) {
		t.Error("empty configuration directory still present after purge")
	}
	if _, err := os.Stat(dataDir); !errors.Is(err, os.ErrNotExist) {
		t.Error("data directory still present after purge")
	}
}

func TestSameContent(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a")
	b := filepath.Join(dir, "b")
	big := bytes.Repeat([]byte("x"), 200<<10)
	os.WriteFile(a, big, 0o644)
	if same, err := sameContent(a, b); err != nil || same {
		t.Errorf("missing b: %v %v", same, err)
	}
	os.WriteFile(b, big, 0o644)
	if same, err := sameContent(a, b); err != nil || !same {
		t.Errorf("equal: %v %v", same, err)
	}
	big2 := bytes.Clone(big)
	big2[len(big2)-1] = 'y'
	os.WriteFile(b, big2, 0o644)
	if same, err := sameContent(a, b); err != nil || same {
		t.Errorf("differ: %v %v", same, err)
	}
	if same, err := sameContent(a, a); err != nil || !same {
		t.Errorf("same file: %v %v", same, err)
	}
	if _, err := sameContent(filepath.Join(dir, "nope"), a); err == nil {
		t.Error("missing a accepted")
	}
}

func TestSystemdQuote(t *testing.T) {
	for in, want := range map[string]string{
		"/usr/bin/x":  "/usr/bin/x",
		"/a b/c":      `"/a b/c"`,
		`/a"b`:        `"/a\"b"`,
		"/a$b%c":      `"/a$$b%%c"`,
		`/back\slash`: `"/back\\slash"`,
	} {
		if got := systemdQuote(in); got != want {
			t.Errorf("systemdQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

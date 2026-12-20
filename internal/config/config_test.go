package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDefaultIsValid(t *testing.T) {
	c := Default()
	if err := c.Validate(); err != nil {
		t.Fatalf("Default().Validate() = %v", err)
	}
	if c.DataDir != "/var/lib/index-watcher" || c.Socket != "/run/index-watcher/index-watcher.sock" {
		t.Errorf("unexpected default paths: %q %q", c.DataDir, c.Socket)
	}
	if c.Hash.Algorithm != "xxh3-128" || c.Thumbnails.Enabled || c.Thumbnails.MaxSourceSize != 100<<20 {
		t.Errorf("unexpected defaults: %+v %+v", c.Hash, c.Thumbnails)
	}
	if !c.Scan.OnStartup || c.Scan.NetworkInterval.D() != 15*time.Minute || c.Scan.LocalInterval != 0 {
		t.Errorf("unexpected scan defaults: %+v", c.Scan)
	}
	if len(c.Trees) != 0 || c.Trees == nil || c.Ignore == nil {
		t.Errorf("trees/ignore must be empty non-nil: %#v %#v", c.Trees, c.Ignore)
	}
	// Default must return independent copies.
	c.Events[0] = "x"
	if Default().Events[0] == "x" {
		t.Error("Default shares the Events slice")
	}
}

func TestLoadMissingFileYieldsDefault(t *testing.T) {
	c, err := Load(filepath.Join(t.TempDir(), "nope.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c, Default()) {
		t.Errorf("Load(missing) = %+v, want Default()", c)
	}
}

func TestLoadUnreadableIsError(t *testing.T) {
	dir := t.TempDir()
	// A directory cannot be read as a file.
	if _, err := Load(dir); err == nil {
		t.Fatal("Load(directory) succeeded")
	}
}

func TestLoadPartialKeepsDefaults(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.toml")
	writeFile(t, p, `
data_dir = "/srv/iw"
events = ["create", "delete"]

[hash]
algorithm = "blake3"
max_size = 1048576

[thumbnails]
enabled = true
max_source_size = "2MB"

[scan]
network_interval = "1h30m"

[[tree]]
path = "/data/a"
backend = "inotify"
scan_interval = "7d"
ignore = ["*.tmp", "cache/"]

[[tree]]
path = "/data/b"
`)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.DataDir != "/srv/iw" || c.Socket != Default().Socket {
		t.Errorf("paths: %q %q", c.DataDir, c.Socket)
	}
	if !slices.Equal(c.Events, []string{"create", "delete"}) {
		t.Errorf("events: %v", c.Events)
	}
	if c.Hash.Algorithm != "blake3" || c.Hash.MaxSize != 1<<20 {
		t.Errorf("hash: %+v", c.Hash)
	}
	if !c.Thumbnails.Enabled || c.Thumbnails.MaxSourceSize != 2_000_000 || c.Thumbnails.Size != 256 || c.Thumbnails.Format != "jpeg" {
		t.Errorf("thumbnails: %+v", c.Thumbnails)
	}
	if c.Scan.NetworkInterval.D() != 90*time.Minute || !c.Scan.OnStartup {
		t.Errorf("scan: %+v", c.Scan)
	}
	if len(c.Trees) != 2 {
		t.Fatalf("trees: %+v", c.Trees)
	}
	a := c.Trees[0]
	if a.Path != "/data/a" || a.BackendFor() != "inotify" || a.ScanInterval == nil || a.ScanInterval.D() != 7*24*time.Hour ||
		!slices.Equal(a.Ignore, []string{"*.tmp", "cache/"}) {
		t.Errorf("tree a: %+v", a)
	}
	b := c.Trees[1]
	if b.BackendFor() != "auto" || b.ScanInterval != nil {
		t.Errorf("tree b: %+v", b)
	}
	if !c.EventEnabled("create") || c.EventEnabled("modify") || c.EventEnabled("close_write") {
		t.Error("EventEnabled mismatch")
	}
}

func TestLoadErrors(t *testing.T) {
	cases := map[string]string{
		"unknown top key":   "foo = 1\n",
		"unknown table key": "[hash]\nalgo = \"x\"\n",
		"unknown tree key":  "[[tree]]\npath = \"/a\"\nrecursive = true\n",
		"bad syntax":        "data_dir = \n",
		"bad size":          "[hash]\nmax_size = \"12XB\"\n",
		"negative size":     "[hash]\nmax_size = -1\n",
		"bad duration":      "[scan]\nnetwork_interval = \"5 minutes\"\n",
		"invalid value":     "[hash]\nalgorithm = \"md5\"\n",
		"relative tree":     "[[tree]]\npath = \"data\"\n",
		"wrong type":        "node_id = \"one\"\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "c.toml")
			writeFile(t, p, content)
			_, err := Load(p)
			if err == nil {
				t.Fatalf("Load succeeded for %q", content)
			}
			if !strings.Contains(err.Error(), p) {
				t.Errorf("error %q does not mention the file", err)
			}
		})
	}
}

func TestLoadUnknownKeysListed(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.toml")
	writeFile(t, p, "foo = 1\n[scan]\nbar = 2\n")
	_, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "unknown keys") || !strings.Contains(err.Error(), "foo") || !strings.Contains(err.Error(), "scan.bar") {
		t.Fatalf("err = %v", err)
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	c := Default()
	c.DataDir = "/srv/iw"
	c.NodeID = 7
	c.Events = []string{"create", "move"}
	c.Ignore = []string{"*.swp", "/build/"}
	c.Hash = HashConfig{Algorithm: "sha256", MaxSize: 3 << 30}
	c.Thumbnails = ThumbConfig{Enabled: true, Size: 128, Format: "png", Quality: 50, MaxSourceSize: 5_000_000}
	c.Scan = ScanConfig{OnStartup: false, NetworkInterval: Duration(2 * time.Hour), LocalInterval: Duration(36 * time.Hour)}
	si := Duration(45 * time.Minute)
	c.Trees = []Tree{
		{Path: "/data/a", Backend: "scan", ScanInterval: &si, Ignore: []string{"x"}},
		{Path: "/data/b"},
	}
	p := filepath.Join(t.TempDir(), "sub", "c.toml")
	if err := c.Save(p); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", fi.Mode().Perm())
	}
	got, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	// Ignore nil-vs-empty differences in tree ignore lists.
	if !reflect.DeepEqual(got, c) {
		t.Errorf("round trip mismatch:\n got %+v\nwant %+v", got, c)
	}
	// No temp files left behind.
	ents, _ := os.ReadDir(filepath.Dir(p))
	if len(ents) != 1 {
		t.Errorf("leftover files: %v", ents)
	}
}

func TestSaveDefaultRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.toml")
	if err := Default().Save(p); err != nil {
		t.Fatal(err)
	}
	got, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, Default()) {
		t.Errorf("got %+v", got)
	}
}

func TestSaveRejectsInvalid(t *testing.T) {
	c := Default()
	c.Hash.Algorithm = "md5"
	p := filepath.Join(t.TempDir(), "c.toml")
	if err := c.Save(p); err == nil {
		t.Fatal("Save of invalid config succeeded")
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Error("invalid config was written")
	}
}

func TestSaveReplacesAtomically(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.toml")
	writeFile(t, p, "garbage")
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Default().Save(p); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(p)
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", fi.Mode().Perm())
	}
	if _, err := Load(p); err != nil {
		t.Fatal(err)
	}
}

func TestValidate(t *testing.T) {
	ok := func(c *Config) {}
	cases := []struct {
		name    string
		mut     func(c *Config)
		wantErr string
	}{
		{"default", ok, ""},
		{"relative data_dir", func(c *Config) { c.DataDir = "var/lib" }, "data_dir"},
		{"empty socket", func(c *Config) { c.Socket = "" }, "socket"},
		{"relative socket", func(c *Config) { c.Socket = "x.sock" }, "socket"},
		{"node too big", func(c *Config) { c.NodeID = 1024 }, "node_id"},
		{"node negative", func(c *Config) { c.NodeID = -1 }, "node_id"},
		{"node max", func(c *Config) { c.NodeID = 1023 }, ""},
		{"unknown event", func(c *Config) { c.Events = []string{"create", "open"} }, "unknown event"},
		{"close_write not a user event", func(c *Config) { c.Events = []string{"close_write"} }, "unknown event"},
		{"no events", func(c *Config) { c.Events = []string{} }, ""},
		{"bad hash", func(c *Config) { c.Hash.Algorithm = "md5" }, "hash.algorithm"},
		{"hash none", func(c *Config) { c.Hash.Algorithm = "none" }, ""},
		{"bad thumb format", func(c *Config) { c.Thumbnails.Format = "gif" }, "thumbnails.format"},
		{"thumb too small", func(c *Config) { c.Thumbnails.Size = 15 }, "thumbnails.size"},
		{"thumb too big", func(c *Config) { c.Thumbnails.Size = 4097 }, "thumbnails.size"},
		{"quality 0", func(c *Config) { c.Thumbnails.Quality = 0 }, "quality"},
		{"quality 101", func(c *Config) { c.Thumbnails.Quality = 101 }, "quality"},
		{"negative interval", func(c *Config) { c.Scan.LocalInterval = -1 }, "negative"},
		{"blank ignore", func(c *Config) { c.Ignore = []string{" "} }, "ignore"},
		{"relative tree", func(c *Config) { c.Trees = []Tree{{Path: "data"}} }, "absolute"},
		{"unclean tree", func(c *Config) { c.Trees = []Tree{{Path: "/data/"}} }, "clean"},
		{"unclean tree dots", func(c *Config) { c.Trees = []Tree{{Path: "/data/../x"}} }, "clean"},
		{"bad backend", func(c *Config) { c.Trees = []Tree{{Path: "/data", Backend: "poll"}} }, "backend"},
		{"negative tree interval", func(c *Config) { d := Duration(-1); c.Trees = []Tree{{Path: "/data", ScanInterval: &d}} }, "scan_interval"},
		{"duplicate trees", func(c *Config) { c.Trees = []Tree{{Path: "/data"}, {Path: "/data"}} }, "duplicate"},
		{"nested trees", func(c *Config) { c.Trees = []Tree{{Path: "/data"}, {Path: "/data/sub"}} }, "nested"},
		{"nested trees reversed", func(c *Config) { c.Trees = []Tree{{Path: "/data/sub"}, {Path: "/data"}} }, "nested"},
		{"sibling prefix not nested", func(c *Config) { c.Trees = []Tree{{Path: "/data"}, {Path: "/database"}} }, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := Default()
			tc.mut(c)
			err := c.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestIsUnder(t *testing.T) {
	cases := []struct {
		path, root string
		want       bool
	}{
		{"/home/a", "/home/a", true},
		{"/home/a/b", "/home/a", true},
		{"/home/ab", "/home/a", false},
		{"/home", "/home/a", false},
		{"/anything", "/", true},
		{"/", "/", true},
		{"relative", "/", false},
		{"/home/a/", "/home/a", true},
	}
	for _, tc := range cases {
		if got := IsUnder(tc.path, tc.root); got != tc.want {
			t.Errorf("IsUnder(%q, %q) = %v, want %v", tc.path, tc.root, got, tc.want)
		}
	}
}

func TestTreeLookups(t *testing.T) {
	c := Default()
	if err := c.AddTree(Tree{Path: "/data/a"}); err != nil {
		t.Fatal(err)
	}
	if err := c.AddTree(Tree{Path: "/data/b/"}); err != nil { // cleaned
		t.Fatal(err)
	}
	if c.Trees[1].Path != "/data/b" {
		t.Errorf("AddTree did not clean: %q", c.Trees[1].Path)
	}
	if tr := c.TreeFor("/data/a/x/y"); tr == nil || tr.Path != "/data/a" {
		t.Errorf("TreeFor = %+v", tr)
	}
	if tr := c.TreeFor("/data/ab"); tr != nil {
		t.Errorf("TreeFor(/data/ab) = %+v", tr)
	}
	if c.FindTree("/data/a/x") != nil || c.FindTree("/data/b") == nil {
		t.Error("FindTree mismatch")
	}
}

func TestAddTreeRejectsAndKeepsState(t *testing.T) {
	c := Default()
	if err := c.AddTree(Tree{Path: "/data"}); err != nil {
		t.Fatal(err)
	}
	for _, tr := range []Tree{{Path: "/data"}, {Path: "/data/x"}, {Path: "/"}, {Path: "rel"}, {Path: "/other", Backend: "nope"}} {
		if err := c.AddTree(tr); err == nil {
			t.Errorf("AddTree(%+v) succeeded", tr)
		}
	}
	if len(c.Trees) != 1 {
		t.Errorf("failed AddTree modified config: %+v", c.Trees)
	}
}

func TestRemoveTree(t *testing.T) {
	c := Default()
	for _, p := range []string{"/a", "/b", "/c"} {
		if err := c.AddTree(Tree{Path: p}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.RemoveTree("/b/"); err != nil {
		t.Fatal(err)
	}
	if len(c.Trees) != 2 || c.Trees[0].Path != "/a" || c.Trees[1].Path != "/c" {
		t.Errorf("trees = %+v", c.Trees)
	}
	if err := c.RemoveTree("/b"); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Errorf("RemoveTree(missing) = %v", err)
	}
}

func TestScanIntervalFor(t *testing.T) {
	c := Default()
	c.Scan.LocalInterval = Duration(time.Hour)
	if got := c.ScanIntervalFor(nil, true); got != 15*time.Minute {
		t.Errorf("network = %v", got)
	}
	if got := c.ScanIntervalFor(&Tree{}, false); got != time.Hour {
		t.Errorf("local = %v", got)
	}
	zero := Duration(0)
	if got := c.ScanIntervalFor(&Tree{ScanInterval: &zero}, true); got != 0 {
		t.Errorf("override = %v", got)
	}
}

func TestPaths(t *testing.T) {
	c := Default()
	c.DataDir = "/srv/iw"
	if c.JobsDir() != "/srv/iw/jobs" || c.DBPath() != "/srv/iw/index.db" {
		t.Errorf("%q %q", c.JobsDir(), c.DBPath())
	}
}

func TestEventEnabled(t *testing.T) {
	c := Default()
	c.Events = []string{"modify"}
	for ev, want := range map[string]bool{
		"modify": true, "close_write": true, "create": false, "delete": false,
		"tree_offline": true, "tree_online": true, "rescan": true,
	} {
		if got := c.EventEnabled(ev); got != want {
			t.Errorf("EventEnabled(%q) = %v, want %v", ev, got, want)
		}
	}
}

func TestKeys(t *testing.T) {
	keys := Keys()
	for _, k := range []string{"data_dir", "socket", "node_id", "events", "ignore", "hash.algorithm", "hash.max_size",
		"thumbnails.enabled", "thumbnails.size", "thumbnails.format", "thumbnails.quality", "thumbnails.max_source_size",
		"scan.on_startup", "scan.network_interval", "scan.local_interval"} {
		if !slices.Contains(keys, k) {
			t.Errorf("Keys() lacks %q", k)
		}
	}
	for _, k := range keys {
		if strings.HasPrefix(k, "tree") {
			t.Errorf("Keys() contains %q", k)
		}
		if _, err := Default().Get(k); err != nil {
			t.Errorf("Get(%q): %v", k, err)
		}
	}
}

func TestGet(t *testing.T) {
	c := Default()
	want := map[string]string{
		"data_dir":                   "/var/lib/index-watcher",
		"node_id":                    "0",
		"events":                     "create,modify,attrib,delete,move",
		"ignore":                     "",
		"hash.algorithm":             "xxh3-128",
		"hash.max_size":              "0",
		"thumbnails.enabled":         "false",
		"thumbnails.max_source_size": "100MiB",
		"scan.network_interval":      "15m",
		"scan.local_interval":        "0",
		"scan.on_startup":            "true",
	}
	for k, w := range want {
		got, err := c.Get(k)
		if err != nil || got != w {
			t.Errorf("Get(%q) = %q, %v; want %q", k, got, err, w)
		}
	}
	for _, k := range []string{"nope", "hash", "hash.algorithm.x", "tree", "tree.path", "", "hash.", ".hash"} {
		if _, err := c.Get(k); err == nil {
			t.Errorf("Get(%q) succeeded", k)
		}
	}
}

func TestSet(t *testing.T) {
	c := Default()
	sets := []struct{ key, value, get string }{
		{"hash.algorithm", "blake3", "blake3"},
		{"hash.max_size", "1.5GiB", "1536MiB"},
		{"thumbnails.enabled", "true", "true"},
		{"thumbnails.size", "512", "512"},
		{"scan.network_interval", "2h", "2h"},
		{"scan.local_interval", "1d", "1d"},
		{"events", " create , delete ,", "create,delete"},
		{"events", "", ""},
		{"ignore", "*.tmp,*.swp", "*.tmp,*.swp"},
		{"node_id", "12", "12"},
		{"socket", "/tmp/x.sock", "/tmp/x.sock"},
	}
	for _, s := range sets {
		if err := c.Set(s.key, s.value); err != nil {
			t.Fatalf("Set(%q, %q): %v", s.key, s.value, err)
		}
		got, _ := c.Get(s.key)
		if got != s.get {
			t.Errorf("after Set(%q, %q): Get = %q, want %q", s.key, s.value, got, s.get)
		}
	}
	if c.Events == nil {
		t.Error("Set(events, \"\") left nil slice")
	}
}

func TestSetErrorsLeaveConfigUnchanged(t *testing.T) {
	c := Default()
	before := Default()
	bad := []struct{ key, value string }{
		{"hash.algorithm", "md5"},
		{"hash.max_size", "big"},
		{"thumbnails.enabled", "yes please"},
		{"thumbnails.size", "abc"},
		{"thumbnails.size", "8"},
		{"scan.network_interval", "-5m"},
		{"events", "create,bogus"},
		{"node_id", "2000"},
		{"data_dir", "relative"},
		{"unknown", "1"},
		{"tree.path", "/x"},
		{"hash", "x"},
	}
	for _, b := range bad {
		if err := c.Set(b.key, b.value); err == nil {
			t.Errorf("Set(%q, %q) succeeded", b.key, b.value)
		}
	}
	if !reflect.DeepEqual(c, before) {
		t.Errorf("failed Set calls modified the config: %+v", c)
	}
}

func TestSetDoesNotAliasEvents(t *testing.T) {
	c := Default()
	events := c.Events
	if err := c.Set("events", "create"); err != nil {
		t.Fatal(err)
	}
	if events[0] != "create" || len(events) != 5 {
		t.Errorf("Set mutated the old slice: %v", events)
	}
}

// DESIGN §3: the data dir is excluded from observation even if a tree
// contains it, so such a tree is valid; a tree inside the data dir is not.
func TestValidateDataDirOverlap(t *testing.T) {
	c := Default()
	c.Trees = []Tree{{Path: "/var"}}
	if err := c.Validate(); err != nil {
		t.Fatalf("tree containing data_dir: %v", err)
	}
	c.Trees = []Tree{{Path: "/var/lib/index-watcher/jobs"}}
	if err := c.Validate(); err == nil {
		t.Fatal("tree inside data_dir accepted")
	}
}

// DESIGN §4: scan_interval = "" means "inherit from [scan] by fs type".
func TestTreeEmptyScanIntervalInherits(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.toml")
	writeFile(t, p, "[[tree]]\npath = \"/data\"\nscan_interval = \"\"\n")
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Trees[0].ScanInterval != nil {
		t.Fatalf("scan_interval = \"\" decoded to %v, want nil (inherit)", *c.Trees[0].ScanInterval)
	}
	if got := c.ScanIntervalFor(&c.Trees[0], true); got != 15*time.Minute {
		t.Errorf("ScanIntervalFor = %v, want the network default", got)
	}
}

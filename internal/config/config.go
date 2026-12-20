// Package config loads, validates and edits the index-watcher configuration.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BurntSushi/toml"

	"github.com/daropotter/index-watcher/internal/ignore"
	"github.com/daropotter/index-watcher/internal/model"
)

// DefaultPath is the system-wide configuration file.
const DefaultPath = "/etc/index-watcher/config.toml"

// Config is the whole configuration file.
type Config struct {
	DataDir    string      `toml:"data_dir"`
	Socket     string      `toml:"socket"`
	NodeID     int         `toml:"node_id"`
	Events     []string    `toml:"events"`
	Ignore     []string    `toml:"ignore"`
	Hash       HashConfig  `toml:"hash"`
	Thumbnails ThumbConfig `toml:"thumbnails"`
	Scan       ScanConfig  `toml:"scan"`
	Trees      []Tree      `toml:"tree"`
}

// HashConfig selects the content hash.
type HashConfig struct {
	Algorithm string `toml:"algorithm"`
	MaxSize   Size   `toml:"max_size"`
}

// ThumbConfig controls thumbnail generation.
type ThumbConfig struct {
	Enabled       bool   `toml:"enabled"`
	Size          int    `toml:"size"`
	Format        string `toml:"format"`
	Quality       int    `toml:"quality"`
	MaxSourceSize Size   `toml:"max_source_size"`
}

// ScanConfig controls reconciliation scans.
type ScanConfig struct {
	OnStartup       bool     `toml:"on_startup"`
	NetworkInterval Duration `toml:"network_interval"`
	LocalInterval   Duration `toml:"local_interval"`
}

// Tree is one observed directory tree.
type Tree struct {
	Path         string    `toml:"path"`
	Backend      string    `toml:"backend,omitempty"`
	ScanInterval *Duration `toml:"scan_interval,omitempty"`
	Ignore       []string  `toml:"ignore,omitempty"`
}

// Known option values.
var (
	HashAlgorithms = []string{"none", "xxh3-64", "xxh3-128", "blake3", "sha256"}
	ThumbFormats   = []string{"jpeg", "png"}
	Backends       = []string{"auto", "fanotify", "inotify", "scan"}
)

// Default returns the default configuration (no trees).
func Default() *Config {
	return &Config{
		DataDir: "/var/lib/index-watcher",
		Socket:  "/run/index-watcher/index-watcher.sock",
		NodeID:  0,
		Events:  slices.Clone(model.UserEventTypes),
		Ignore:  []string{},
		Hash:    HashConfig{Algorithm: "xxh3-128"},
		Thumbnails: ThumbConfig{
			Enabled: false, Size: 256, Format: "jpeg", Quality: 80,
			MaxSourceSize: 100 << 20,
		},
		Scan: ScanConfig{
			OnStartup:       true,
			NetworkInterval: Duration(15 * time.Minute),
			LocalInterval:   0,
		},
		Trees: []Tree{},
	}
}

// Load reads the configuration file. A missing file yields Default().
// Fields missing from the file keep their default values.
func Load(path string) (*Config, error) {
	c := Default()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	md, err := toml.Decode(string(b), c)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if und := md.Undecoded(); len(und) > 0 {
		keys := make([]string, len(und))
		for i, k := range und {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("%s: unknown keys: %s", path, strings.Join(keys, ", "))
	}
	// scan_interval = "" means "inherit"; the TOML decoder yields a pointer
	// to 0 for it, so detect the empty string on a shadow decode.
	var raw struct {
		Tree []struct {
			ScanInterval *string `toml:"scan_interval"`
		} `toml:"tree"`
	}
	if _, err := toml.Decode(string(b), &raw); err == nil {
		for i := range raw.Tree {
			if i < len(c.Trees) && raw.Tree[i].ScanInterval != nil && strings.TrimSpace(*raw.Tree[i].ScanInterval) == "" {
				c.Trees[i].ScanInterval = nil
			}
		}
	}
	if c.Events == nil {
		c.Events = []string{}
	}
	if c.Ignore == nil {
		c.Ignore = []string{}
	}
	if c.Trees == nil {
		c.Trees = []Tree{}
	}
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Validate checks values and tree paths.
func (c *Config) Validate() error {
	// The file is TOML, which can only hold UTF-8: a value that is not
	// valid UTF-8 would be saved but make the file unloadable.
	if err := c.checkUTF8(); err != nil {
		return err
	}
	if !filepath.IsAbs(c.DataDir) {
		return fmt.Errorf("data_dir must be an absolute path")
	}
	if c.Socket == "" || !filepath.IsAbs(c.Socket) {
		return fmt.Errorf("socket must be an absolute path")
	}
	if c.NodeID < 0 || c.NodeID > 1023 {
		return fmt.Errorf("node_id must be in 0..1023")
	}
	for _, e := range c.Events {
		if !slices.Contains(model.UserEventTypes, e) {
			return fmt.Errorf("unknown event type %q (known: %s)", e, strings.Join(model.UserEventTypes, ", "))
		}
	}
	if !slices.Contains(HashAlgorithms, c.Hash.Algorithm) {
		return fmt.Errorf("unknown hash.algorithm %q (known: %s)", c.Hash.Algorithm, strings.Join(HashAlgorithms, ", "))
	}
	if !slices.Contains(ThumbFormats, c.Thumbnails.Format) {
		return fmt.Errorf("unknown thumbnails.format %q (known: %s)", c.Thumbnails.Format, strings.Join(ThumbFormats, ", "))
	}
	if c.Thumbnails.Size < 16 || c.Thumbnails.Size > 4096 {
		return fmt.Errorf("thumbnails.size must be in 16..4096")
	}
	if c.Thumbnails.Quality < 1 || c.Thumbnails.Quality > 100 {
		return fmt.Errorf("thumbnails.quality must be in 1..100")
	}
	if c.Scan.NetworkInterval < 0 || c.Scan.LocalInterval < 0 {
		return fmt.Errorf("scan intervals must not be negative")
	}
	for _, p := range c.Ignore {
		if strings.TrimSpace(p) == "" {
			return fmt.Errorf("empty ignore pattern")
		}
	}
	// Compile the patterns exactly as the daemons do, so a pattern they
	// would reject (and refuse to start with) is never saved.
	if _, err := ignore.New(c.Ignore); err != nil {
		return err
	}
	for i := range c.Trees {
		t := &c.Trees[i]
		if !filepath.IsAbs(t.Path) {
			return fmt.Errorf("tree path %q must be absolute", t.Path)
		}
		if filepath.Clean(t.Path) != t.Path {
			return fmt.Errorf("tree path %q must be clean (use %q)", t.Path, filepath.Clean(t.Path))
		}
		if t.Backend != "" && !slices.Contains(Backends, t.Backend) {
			return fmt.Errorf("tree %s: unknown backend %q (known: %s)", t.Path, t.Backend, strings.Join(Backends, ", "))
		}
		if t.ScanInterval != nil && *t.ScanInterval < 0 {
			return fmt.Errorf("tree %s: negative scan_interval", t.Path)
		}
		if _, err := ignore.New(t.Ignore); err != nil {
			return fmt.Errorf("tree %s: %w", t.Path, err)
		}
		if IsUnder(t.Path, c.DataDir) {
			return fmt.Errorf("tree %s is inside data_dir %s", t.Path, c.DataDir)
		}
		for j := range c.Trees {
			if i == j {
				continue
			}
			o := c.Trees[j].Path
			if o == t.Path {
				return fmt.Errorf("duplicate tree %s", t.Path)
			}
			if IsUnder(t.Path, o) {
				return fmt.Errorf("tree %s is nested in tree %s", t.Path, o)
			}
		}
	}
	return nil
}

// checkUTF8 rejects string values that TOML cannot represent.
func (c *Config) checkUTF8() error {
	bad := func(what, v string) error {
		return fmt.Errorf("%s %q is not valid UTF-8 (the configuration file cannot hold it)", what, v)
	}
	if !utf8.ValidString(c.DataDir) {
		return bad("data_dir", c.DataDir)
	}
	if !utf8.ValidString(c.Socket) {
		return bad("socket", c.Socket)
	}
	for _, p := range c.Ignore {
		if !utf8.ValidString(p) {
			return bad("ignore pattern", p)
		}
	}
	for _, t := range c.Trees {
		if !utf8.ValidString(t.Path) {
			return bad("tree path", t.Path)
		}
		for _, p := range t.Ignore {
			if !utf8.ValidString(p) {
				return bad("tree "+t.Path+": ignore pattern", p)
			}
		}
	}
	return nil
}

// IsUnder reports whether path equals root or lies below it (path-aware:
// /home/ab is not under /home/a).
func IsUnder(path, root string) bool {
	if root == "/" {
		return strings.HasPrefix(path, "/")
	}
	return path == root || strings.HasPrefix(path, root+"/")
}

// TreeFor returns the configured tree containing path, or nil.
func (c *Config) TreeFor(path string) *Tree {
	for i := range c.Trees {
		if IsUnder(path, c.Trees[i].Path) {
			return &c.Trees[i]
		}
	}
	return nil
}

// FindTree returns the tree with exactly this root, or nil.
func (c *Config) FindTree(root string) *Tree {
	for i := range c.Trees {
		if c.Trees[i].Path == root {
			return &c.Trees[i]
		}
	}
	return nil
}

// ScanIntervalFor returns the rescan interval for a tree on a network or a
// local filesystem (0 = events only).
func (c *Config) ScanIntervalFor(t *Tree, network bool) time.Duration {
	if t != nil && t.ScanInterval != nil {
		return t.ScanInterval.D()
	}
	if network {
		return c.Scan.NetworkInterval.D()
	}
	return c.Scan.LocalInterval.D()
}

// BackendFor returns the configured backend of a tree ("auto" by default).
func (t *Tree) BackendFor() string {
	if t.Backend == "" {
		return "auto"
	}
	return t.Backend
}

// JobsDir is the job queue directory.
func (c *Config) JobsDir() string { return filepath.Join(c.DataDir, "jobs") }

// DBPath is the database file.
func (c *Config) DBPath() string { return filepath.Join(c.DataDir, "index.db") }

// EventEnabled reports whether a user event type is recorded.
// close_write counts as modify.
func (c *Config) EventEnabled(t string) bool {
	if t == string(model.JobCloseWrite) {
		t = model.EventModify
	}
	switch t {
	case model.EventTreeOffline, model.EventTreeOnline, string(model.JobRescan):
		return true
	}
	return slices.Contains(c.Events, t)
}

// Save writes the configuration atomically with mode 0600.
func (c *Config) Save(path string) error {
	if err := c.Validate(); err != nil {
		return err
	}
	var buf bytes.Buffer
	buf.WriteString("# index-watcher configuration. See docs/DESIGN.md §4.\n\n")
	if err := toml.NewEncoder(&buf).Encode(c); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".config-*.toml")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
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

// AddTree appends a tree after validation.
func (c *Config) AddTree(t Tree) error {
	t.Path = filepath.Clean(t.Path)
	n := c.clone()
	n.Trees = append(n.Trees, t)
	if err := n.Validate(); err != nil {
		return err
	}
	c.Trees = n.Trees
	return nil
}

// RemoveTree removes the tree with this root.
func (c *Config) RemoveTree(path string) error {
	path = filepath.Clean(path)
	for i := range c.Trees {
		if c.Trees[i].Path == path {
			c.Trees = slices.Delete(c.Trees, i, i+1)
			return nil
		}
	}
	return fmt.Errorf("tree %s is not configured", path)
}

// SplitList splits a comma-separated list value into trimmed, non-empty
// items (never nil). Commas that are part of a glob do not separate items:
// one inside a character class ("[a,b]*") or escaped with a backslash
// ("a\,b", kept as written: the glob matches a literal comma).
func SplitList(value string) []string {
	list := []string{}
	add := func(s string) {
		if s = strings.TrimSpace(s); s != "" {
			list = append(list, s)
		}
	}
	start, inClass := 0, false
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '\\':
			i++ // the escaped byte never ends an item or a class
		case '[':
			inClass = true
		case ']':
			inClass = false
		case ',':
			if !inClass {
				add(value[start:i])
				start = i + 1
			}
		}
	}
	add(value[start:])
	return list
}

func (c *Config) clone() *Config {
	n := *c
	n.Events = slices.Clone(c.Events)
	n.Ignore = slices.Clone(c.Ignore)
	n.Trees = slices.Clone(c.Trees)
	return &n
}

// Keys lists the dotted keys accepted by Get and Set.
func Keys() []string {
	var keys []string
	walkKeys(reflect.TypeOf(Config{}), "", &keys)
	return keys
}

func walkKeys(t reflect.Type, prefix string, out *[]string) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name := strings.Split(f.Tag.Get("toml"), ",")[0]
		if name == "" || name == "tree" {
			continue
		}
		if f.Type.Kind() == reflect.Struct {
			walkKeys(f.Type, prefix+name+".", out)
			continue
		}
		*out = append(*out, prefix+name)
	}
}

func (c *Config) field(key string) (reflect.Value, error) {
	v := reflect.ValueOf(c).Elem()
	parts := strings.Split(key, ".")
	for i, p := range parts {
		if p == "tree" {
			return reflect.Value{}, fmt.Errorf("use 'tree add/remove' to edit trees")
		}
		t := v.Type()
		found := false
		for j := 0; j < t.NumField(); j++ {
			if strings.Split(t.Field(j).Tag.Get("toml"), ",")[0] == p {
				v = v.Field(j)
				found = true
				break
			}
		}
		if !found || (i < len(parts)-1 && v.Kind() != reflect.Struct) || (i == len(parts)-1 && v.Kind() == reflect.Struct) {
			return reflect.Value{}, fmt.Errorf("unknown key %q (known: %s)", key, strings.Join(Keys(), ", "))
		}
	}
	return v, nil
}

// Get returns the value of a dotted key as a string.
func (c *Config) Get(key string) (string, error) {
	v, err := c.field(key)
	if err != nil {
		return "", err
	}
	switch x := v.Interface().(type) {
	case []string:
		return strings.Join(x, ","), nil
	case fmt.Stringer:
		return x.String(), nil
	}
	return fmt.Sprint(v.Interface()), nil
}

// Set assigns a dotted key from a string and validates the result.
// Lists are comma-separated (see SplitList: a comma inside a glob character
// class such as [a,b] or escaped as \, does not separate items).
func (c *Config) Set(key, value string) error {
	n := c.clone()
	v, err := n.field(key)
	if err != nil {
		return err
	}
	switch v.Addr().Interface().(type) {
	case *Size:
		s, err := ParseSize(value)
		if err != nil {
			return err
		}
		v.SetInt(int64(s))
	case *Duration:
		d, err := ParseDuration(value)
		if err != nil {
			return err
		}
		v.SetInt(int64(d))
	case *[]string:
		v.Set(reflect.ValueOf(SplitList(value)))
	case *string:
		v.SetString(value)
	case *bool:
		b, err := strconv.ParseBool(value)
		if err != nil {
			return fmt.Errorf("%s: expected true or false", key)
		}
		v.SetBool(b)
	case *int:
		i, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("%s: expected an integer", key)
		}
		v.SetInt(int64(i))
	default:
		return fmt.Errorf("%s: unsupported type", key)
	}
	if err := n.Validate(); err != nil {
		return err
	}
	*c = *n
	return nil
}

package config

import (
	"path/filepath"
	"strings"
	"testing"
)

// TOML can only hold UTF-8. A tree path (or other string value) that is
// not valid UTF-8 used to be accepted by AddTree/Set and written by Save,
// after which Load failed and the daemons could not start.
func TestNonUTF8ValuesRejected(t *testing.T) {
	bad := "/srv/caf\xe9"

	c := Default()
	if err := c.AddTree(Tree{Path: bad}); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Errorf("AddTree(non-UTF-8 path) = %v, want a UTF-8 error", err)
	}
	if len(c.Trees) != 0 {
		t.Errorf("rejected tree was added: %+v", c.Trees)
	}
	if err := c.AddTree(Tree{Path: "/srv/x", Ignore: []string{"a\xff*"}}); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Errorf("AddTree(non-UTF-8 ignore pattern) = %v, want a UTF-8 error", err)
	}
	for _, kv := range [][2]string{{"ignore", "x\xff"}, {"data_dir", "/var/lib/\xff"}, {"socket", "/run/\xff.sock"}} {
		if err := c.Set(kv[0], kv[1]); err == nil || !strings.Contains(err.Error(), "UTF-8") {
			t.Errorf("Set(%s, non-UTF-8) = %v, want a UTF-8 error", kv[0], err)
		}
	}

	// Save refuses it too, so nothing unloadable is written.
	c.Trees = append(c.Trees, Tree{Path: bad})
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := c.Save(path); err == nil {
		t.Fatal("Save wrote a non-UTF-8 tree path")
	}

	// Valid non-ASCII UTF-8 still works and round-trips.
	ok := Default()
	if err := ok.AddTree(Tree{Path: "/srv/café"}); err != nil {
		t.Fatalf("AddTree(UTF-8 path): %v", err)
	}
	if err := ok.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(got.Trees) != 1 || got.Trees[0].Path != "/srv/café" {
		t.Fatalf("trees = %+v", got.Trees)
	}
}

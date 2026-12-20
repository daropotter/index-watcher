package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/daropotter/index-watcher/internal/ignore"
)

// Patterns the daemons cannot compile must be rejected when the
// configuration is edited: a saved invalid pattern made the daemon refuse
// to start.
func TestInvalidIgnorePatternRejected(t *testing.T) {
	c := Default()
	if err := c.Set("ignore", "[a"); err == nil || !strings.Contains(err.Error(), `"[a"`) {
		t.Errorf("Set(ignore, [a) = %v, want an error naming the pattern", err)
	}
	if len(c.Ignore) != 0 {
		t.Errorf("rejected value was applied: %q", c.Ignore)
	}
	err := c.AddTree(Tree{Path: "/srv/x", Ignore: []string{"*.tmp", "foo[bar"}})
	if err == nil || !strings.Contains(err.Error(), "tree /srv/x") || !strings.Contains(err.Error(), "foo[bar") {
		t.Errorf("AddTree with an invalid ignore pattern = %v", err)
	}
	if len(c.Trees) != 0 {
		t.Errorf("rejected tree was added: %+v", c.Trees)
	}
}

// A comma inside a character class is part of the glob, not a separator.
func TestSetIgnoreKeepsCommaInClass(t *testing.T) {
	c := Default()
	if err := c.Set("ignore", "*.tmp, [a,b]*,x\\,y"); err != nil {
		t.Fatalf("set: %v", err)
	}
	if want := []string{"*.tmp", "[a,b]*", `x\,y`}; !slices.Equal(c.Ignore, want) {
		t.Fatalf("ignore = %q, want %q", c.Ignore, want)
	}
	m, err := ignore.New(c.Ignore)
	if err != nil {
		t.Fatalf("stored patterns do not compile: %v", err)
	}
	for name, want := range map[string]bool{"a1": true, ",z": true, "c": false, "x,y": true, "f.tmp": true} {
		if got := m.Match(name, false); got != want {
			t.Errorf("Match(%q) = %v, want %v", name, got, want)
		}
	}
}

// A configuration file with an invalid pattern (e.g. written by hand) fails
// to load with an error that names the pattern, instead of the daemon
// failing later while starting the indexer.
func TestLoadRejectsInvalidIgnorePattern(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	data := "ignore = [\"*.tmp\"]\n\n[[tree]]\npath = \"/srv/data\"\nignore = [\"[a\"]\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "tree /srv/data") || !strings.Contains(err.Error(), `"[a"`) {
		t.Errorf("Load = %v, want an error naming the tree and the pattern", err)
	}
}

func TestSplitList(t *testing.T) {
	for in, want := range map[string][]string{
		"":                 {},
		" , ,":             {},
		"a,b":              {"a", "b"},
		" create , move ":  {"create", "move"},
		"[a,b]*,c":         {"[a,b]*", "c"},
		"[,],x":            {"[,]", "x"},
		`a\,b,c`:           {`a\,b`, "c"},
		`[\],]x,y`:         {`[\],]x`, "y"},
		"unclosed[a,b":     {"unclosed[a,b"},
		"*.swp,/build/,.c": {"*.swp", "/build/", ".c"},
	} {
		if got := SplitList(in); !slices.Equal(got, want) || got == nil {
			t.Errorf("SplitList(%q) = %#v, want %q", in, got, want)
		}
	}
}

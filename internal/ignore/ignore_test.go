package ignore

import "testing"

func TestMatch(t *testing.T) {
	m, err := New([]string{"*.swp", "/build/", "node_modules/", "docs/**/*.tmp", "!keep.swp", "a/*/c"})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		rel   string
		dir   bool
		want  bool
		whole bool // use MatchPath
	}{
		{"x.swp", false, true, false},
		{"deep/dir/x.swp", false, true, false},
		{"keep.swp", false, false, false},
		{"build", true, true, false},
		{"build", false, false, false},
		{"src/build", true, false, false},
		{"node_modules", true, true, false},
		{"a/node_modules", true, true, false},
		{"a/node_modules/x.js", false, true, true},
		{"docs/x.tmp", false, true, false},
		{"docs/a/b/x.tmp", false, true, false},
		{"docs2/x.tmp", false, false, false},
		{"a/b/c", false, true, false},
		{"a/b/d/c", false, false, false},
		{"src/main.go", false, false, true},
	}
	for _, c := range cases {
		var got bool
		if c.whole {
			got = m.MatchPath(c.rel, c.dir)
		} else {
			got = m.Match(c.rel, c.dir)
		}
		if got != c.want {
			t.Errorf("%q dir=%v: got %v want %v", c.rel, c.dir, got, c.want)
		}
	}
}

func TestRel(t *testing.T) {
	for _, c := range []struct {
		root, p, rel string
		ok           bool
	}{
		{"/a", "/a", "", true},
		{"/a", "/a/b/c", "b/c", true},
		{"/a", "/ab", "", false},
		{"/", "/x/y", "x/y", true},
	} {
		rel, ok := Rel(c.root, c.p)
		if rel != c.rel || ok != c.ok {
			t.Errorf("Rel(%q,%q)=%q,%v", c.root, c.p, rel, ok)
		}
	}
}

func TestInvalid(t *testing.T) {
	if _, err := New([]string{"[abc"}); err == nil {
		t.Fatal("expected error")
	}
	var nilM *Matcher
	if nilM.Match("x", false) || !nilM.Empty() {
		t.Fatal("nil matcher")
	}
}

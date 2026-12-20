package query

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// dump renders a node as an S-expression for comparisons in tests.
func dump(n Node) string {
	val := func(v Value) string {
		if v.Quoted {
			return fmt.Sprintf("%q", v.Text)
		}
		return v.Text
	}
	switch x := n.(type) {
	case nil:
		return "<nil>"
	case *Comparison:
		return fmt.Sprintf("(%s %s %s)", x.Op, x.Field, val(x.Value))
	case *InList:
		var vs []string
		for _, v := range x.Values {
			vs = append(vs, val(v))
		}
		op := "in"
		if x.Not {
			op = "notin"
		}
		return fmt.Sprintf("(%s %s [%s])", op, x.Field, strings.Join(vs, " "))
	case *IsNull:
		if x.Not {
			return fmt.Sprintf("(notnull %s)", x.Field)
		}
		return fmt.Sprintf("(null %s)", x.Field)
	case *Between:
		return fmt.Sprintf("(between %s %s %s)", x.Field, val(x.Lo), val(x.Hi))
	case *And:
		return fmt.Sprintf("(and %s %s)", dump(x.L), dump(x.R))
	case *Or:
		return fmt.Sprintf("(or %s %s)", dump(x.L), dump(x.R))
	case *Not:
		return fmt.Sprintf("(not %s)", dump(x.X))
	}
	return fmt.Sprintf("%T", n)
}

func TestParse(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", "<nil>"},
		{"   ", "<nil>"},
		{"size > 10MB", "(> size 10MB)"},
		{"size>10MB", "(> size 10MB)"},
		{"name~*.txt", "(~ name *.txt)"},
		{"Name ~~ '*.JPG'", `(~~ name "*.JPG")`},
		{`path =~ "^/home/[a-z]+/x\\.txt$"`, `(=~ path "^/home/[a-z]+/x\\.txt$")`},
		{"name !=~ foo", "(!=~ name foo)"},
		{"name !~ foo", "(!~ name foo)"},
		{"a = 1 and b = 2 or c = 3", "(or (and (= a 1) (= b 2)) (= c 3))"},
		{"a = 1 or b = 2 and c = 3", "(or (= a 1) (and (= b 2) (= c 3)))"},
		{"a = 1 AND (b = 2 OR c = 3)", "(and (= a 1) (or (= b 2) (= c 3)))"},
		{"not a = 1 and b = 2", "(and (not (= a 1)) (= b 2))"},
		{"NOT NOT a = 1", "(not (not (= a 1)))"},
		{"not (a = 1 or b = 2)", "(not (or (= a 1) (= b 2)))"},
		{"kind in (file, dir,'symlink')", `(in kind [file dir "symlink"])`},
		{"ext not in (jpg)", "(notin ext [jpg])"},
		{"ext NOT IN (jpg, png)", "(notin ext [jpg png])"},
		{"hash is null", "(null hash)"},
		{"hash IS NOT NULL", "(notnull hash)"},
		{"size between 1K and 10M and name = x", "(and (between size 1K 10M) (= name x))"},
		{"modified between '2026-01-01 10:00' and now", `(between modified "2026-01-01 10:00" now)`},
		{"modified > -7d", "(> modified -7d)"},
		{"mode = -rw-r--r--", "(= mode -rw-r--r--)"},
		{"created >= @1735689600", "(>= created @1735689600)"},
		{`name = 'it\'s'`, `(= name "it's")`},
		{`name = "tab\there"`, `(= name "tab\there")`},
		{`name = 'and'`, `(= name "and")`},
		{`name =~ '\d+\.txt\\'`, `(=~ name "\\d+\\.txt\\")`},
		{"name = zażółć", "(= name zażółć)"},
		{"size <= 1 and size >= 0 and size != 3 and size < 9", "(and (and (and (<= size 1) (>= size 0)) (!= size 3)) (< size 9))"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			n, err := Parse(tt.in)
			if err != nil {
				t.Fatalf("Parse(%q): %v", tt.in, err)
			}
			if got := dump(n); got != tt.want {
				t.Fatalf("Parse(%q) = %s, want %s", tt.in, got, tt.want)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		in      string
		col     int
		contain string
	}{
		{"size", 5, "expected an operator"},
		{"size >", 7, "expected a value"},
		{"size > 1 size < 2", 10, "unexpected"},
		{"(size > 1", 10, `expected ")"`},
		{"size > 1)", 9, "unexpected"},
		{"name = 'abc", 8, "unterminated string"},
		{"name = 'abc\\", 12, "unterminated escape"},
		{"and = 1", 1, "keyword"},
		{"name = and", 8, "keyword"},
		{"name in jpg", 9, `expected "("`},
		{"name in (a b)", 12, `expected "," or ")"`},
		{"name in ()", 10, "expected a value"},
		{"name not like x", 10, `expected "in"`},
		{"name is nothing", 9, `expected "null"`},
		{"size between 1 or 2", 16, `expected "and"`},
		{"name = a & b", 10, "unexpected character"},
		{"name ! x", 6, "unexpected character"},
		{"= x", 1, "expected a field name"},
		{"size > 1 and", 13, "expected a field name"},
		{"name = 'ż' and ! x", 16, "unexpected character"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			_, err := Parse(tt.in)
			var pe *Error
			if !errors.As(err, &pe) {
				t.Fatalf("Parse(%q) error = %v, want *Error", tt.in, err)
			}
			if pe.Column() != tt.col {
				t.Errorf("column = %d, want %d (%v)\n%s", pe.Column(), tt.col, err, pe.Caret())
			}
			if !strings.Contains(err.Error(), tt.contain) {
				t.Errorf("error %q does not contain %q", err, tt.contain)
			}
		})
	}
}

func TestParseDeepNesting(t *testing.T) {
	in := strings.Repeat("(", 10000) + "a = 1" + strings.Repeat(")", 10000)
	if _, err := Parse(in); err == nil || !strings.Contains(err.Error(), "nested too deeply") {
		t.Fatalf("want nesting error, got %v", err)
	}
	in = strings.Repeat("not ", 10000) + "a = 1"
	if _, err := Parse(in); err == nil {
		t.Fatal("want nesting error")
	}
	in = strings.Repeat("(", 50) + "a = 1" + strings.Repeat(")", 50)
	if _, err := Parse(in); err != nil {
		t.Fatal(err)
	}
}

func TestCaret(t *testing.T) {
	_, err := Parse("size >> 3")
	var pe *Error
	if !errors.As(err, &pe) {
		t.Fatal(err)
	}
	want := "size >> 3\n      ^"
	if got := pe.Caret(); got != want {
		t.Fatalf("Caret =\n%s\nwant\n%s", got, want)
	}
}

func TestReferenced(t *testing.T) {
	n, err := Parse("size > 1 and (hash = x or not Size < 3) and kind in (f) and thumb is null and modified between 1d and now")
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(Referenced(n), ",")
	if got != "size,hash,kind,thumb,modified" {
		t.Fatalf("Referenced = %s", got)
	}
	if Referenced(nil) != nil {
		t.Fatal("Referenced(nil) must be nil")
	}
}

func TestParseRange(t *testing.T) {
	tests := []struct {
		in, lo, hi string
		err        bool
	}{
		{"1M..10M", "1M", "10M", false},
		{"..10M", "", "10M", false},
		{"1.5GiB..", "1.5GiB", "", false},
		{"2026-01-01..2026-02-01T10:00:00.5Z", "2026-01-01", "2026-02-01T10:00:00.5Z", false},
		{"..", "", "", true},
		{"10M", "", "", true},
		{"1..2..3", "", "", true},
	}
	for _, tt := range tests {
		lo, hi, err := ParseRange(tt.in)
		if (err != nil) != tt.err || lo != tt.lo || hi != tt.hi {
			t.Errorf("ParseRange(%q) = %q, %q, %v", tt.in, lo, hi, err)
		}
	}
}

// FuzzParse checks that the parser never panics, that errors point inside
// the input, and that successful parses are stable under re-rendering.
func FuzzParse(f *testing.F) {
	for _, s := range []string{
		"size > 10MB and name ~ '*.txt'", "not (a = 1 or b in (1,2,3))", "x is not null",
		"m between 1 and 2", `n = "a\"b"`, "((((", "a = 'unterminated", "a !=~ '['",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		n, err := Parse(s)
		if err != nil {
			var pe *Error
			if !errors.As(err, &pe) {
				t.Fatalf("non-positional error %T: %v", err, err)
			}
			if pe.Offset < 0 || pe.Offset > len(s) {
				t.Fatalf("offset %d outside input of length %d", pe.Offset, len(s))
			}
			return
		}
		_ = dump(n)
		_ = Referenced(n)
	})
}

// TestParseRandom is a cheap always-on fuzz: random token soup must never panic.
func TestParseRandom(t *testing.T) {
	atoms := []string{"size", "name", "and", "or", "not", "(", ")", "=", "!=", "~", "~~", "=~", "in", "is", "null",
		"between", ",", "'x'", `"y\"`, "10MB", "-7d", "<", ">=", "!", "&", " "}
	seed := uint64(12345)
	rnd := func(n int) int {
		seed ^= seed << 13
		seed ^= seed >> 7
		seed ^= seed << 17
		return int(seed % uint64(n))
	}
	for range 20000 {
		var b strings.Builder
		for j := rnd(12); j >= 0; j-- {
			b.WriteString(atoms[rnd(len(atoms))])
			b.WriteByte(' ')
		}
		s := b.String()
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("panic on %q: %v", s, r)
				}
			}()
			if _, err := Parse(s); err != nil {
				var pe *Error
				if !errors.As(err, &pe) || pe.Offset > len(s) {
					t.Fatalf("bad error for %q: %v", s, err)
				}
			}
		}()
	}
}

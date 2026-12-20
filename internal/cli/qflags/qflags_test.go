package qflags

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestQuote(t *testing.T) {
	for in, want := range map[string]string{
		"":              `''`,
		"plain.txt":     `'plain.txt'`,
		"it's":          `'it\'s'`,
		`back\slash`:    `'back\\slash'`,
		`\'`:            `'\\\''`,
		"tab\there":     `'tab\there'`,
		"nl\nx\r\x00":   `'nl\nx\r\0'`,
		`a "dq" b`:      `'a "dq" b'`,
		"zażółć *?[x]":  `'zażółć *?[x]'`,
		"and or not in": `'and or not in'`,
	} {
		if got := Quote(in); got != want {
			t.Errorf("Quote(%q) = %s, want %s", in, got, want)
		}
	}
}

// unquote is a reference decoder of the expression language's string
// escapes (docs/DESIGN.md §11.1) to check that Quote round-trips.
func unquote(s string) (string, error) {
	if len(s) < 2 || s[0] != '\'' || s[len(s)-1] != '\'' {
		return "", errors.New("not quoted")
	}
	s = s[1 : len(s)-1]
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\'' {
			return "", errors.New("unescaped quote")
		}
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		i++
		if i >= len(s) {
			return "", errors.New("dangling backslash")
		}
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case '0':
			b.WriteByte(0)
		case '\\', '\'', '"':
			b.WriteByte(s[i])
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
	return b.String(), nil
}

func FuzzQuoteRoundTrip(f *testing.F) {
	for _, s := range []string{"", "a'b", `a\b`, "\x00\n\t\r", `\n`, `'\'`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		got, err := unquote(Quote(s))
		if err != nil || got != s {
			t.Fatalf("round trip of %q: %q, %v", s, got, err)
		}
	})
}

func TestParseRange(t *testing.T) {
	tests := []struct {
		in             string
		lo, hi         string
		single, hasErr bool
	}{
		{in: "1M..10M", lo: "1M", hi: "10M"},
		{in: "1M..", lo: "1M"},
		{in: "..10M", hi: "10M"},
		{in: " 2026-01-01 .. 2026-02-01 ", lo: "2026-01-01", hi: "2026-02-01"},
		{in: "5K", lo: "5K", hi: "5K", single: true},
		{in: "..", hasErr: true},
		{in: "", hasErr: true},
		{in: "1..2..3", hasErr: true},
	}
	for _, tt := range tests {
		lo, hi, single, err := ParseRange(tt.in)
		if (err != nil) != tt.hasErr {
			t.Errorf("ParseRange(%q) err = %v", tt.in, err)
			continue
		}
		if err == nil && (lo != tt.lo || hi != tt.hi || single != tt.single) {
			t.Errorf("ParseRange(%q) = %q %q %v", tt.in, lo, hi, single)
		}
	}
}

func TestExpr(t *testing.T) {
	find := Context{TimeField: "modified"}
	changes := Context{TimeField: "time", AllowEvents: true}
	tests := []struct {
		name string
		f    Filters
		ctx  Context
		want string
	}{
		{"empty", Filters{}, find, ""},
		// A lone --where is sent exactly as typed (daemon error columns match).
		{"where only", Filters{Where: []string{" size > 1M or name ~ '*.go' "}}, find, "size > 1M or name ~ '*.go'"},
		// Repeated --where values are ANDed, none is dropped.
		{"where twice", Filters{Where: []string{"name = a.txt", "size > 1 or kind = dir", " "}}, find,
			"(name = a.txt) and (size > 1 or kind = dir)"},
		{"name", Filters{Names: []string{"*.jpg"}}, find, "name ~ '*.jpg'"},
		{"names ored", Filters{Names: []string{"*.jpg", "a,b"}}, find, "(name ~ '*.jpg' or name ~ 'a,b')"},
		{"iname", Filters{INames: []string{"IMG_*"}}, find, "name ~~ 'IMG_*'"},
		{"ext", Filters{Exts: []string{".JPG,png", "gif"}}, find, "ext in ('jpg', 'png', 'gif')"},
		{"single ext", Filters{Exts: []string{"txt"}}, find, "ext = 'txt'"},
		{"type", Filters{Types: []string{"file"}}, find, "kind = 'file'"},
		{"types", Filters{Types: []string{"file,symlink"}}, find, "kind in ('file', 'symlink')"},
		{"size range", Filters{Size: "1M..10M"}, find, "size >= '1M' and size <= '10M'"},
		{"size from", Filters{Size: "1M.."}, find, "size >= '1M'"},
		{"size to", Filters{Size: "..1GiB"}, find, "size <= '1GiB'"},
		{"size exact", Filters{Size: "4096"}, find, "size = '4096'"},
		{"min max", Filters{MinSize: "1K", MaxSize: "2K"}, find, "size >= '1K' and size <= '2K'"},
		{"modified range", Filters{Modified: "2026-01-01..2026-02-01"}, find,
			"modified >= '2026-01-01' and modified <= '2026-02-01'"},
		{"modified single", Filters{Modified: "yesterday"}, find, "modified between 'yesterday' and 'yesterday'"},
		{"modified single date", Filters{Modified: "2026-01-01"}, find, "modified between '2026-01-01' and '2026-01-01'"},
		// A single exact instant (relative value, now) means "since then".
		{"modified single relative", Filters{Modified: "7d"}, find, "modified >= '7d'"},
		{"created single relative", Filters{Created: "2h"}, find, "created >= '2h'"},
		{"modified single now", Filters{Modified: "now"}, find, "modified >= 'now'"},
		{"created to", Filters{Created: "..2026-01-01 12:00"}, find, "created <= '2026-01-01 12:00'"},
		{"since find", Filters{Since: "7d"}, find, "modified >= '7d'"},
		{"since until changes", Filters{Since: "2026-01-01", Until: "today"}, changes,
			"time >= '2026-01-01' and time <= 'today'"},
		{"default time field", Filters{Until: "now"}, Context{}, "modified <= 'now'"},
		{"events", Filters{Events: []string{"create,MOVE", "close_write", "modify"}}, changes,
			"event in ('create', 'move', 'modify')"},
		{"one event", Filters{Events: []string{"delete"}}, changes, "event = 'delete'"},
		{"hash lowercased", Filters{Hash: "ABCDEF"}, find, "hash = 'abcdef'"},
		{"user name", Filters{User: "alice"}, find, "user = 'alice'"},
		{"user id", Filters{User: "1001"}, find, "uid = 1001"},
		{"group name", Filters{Group: "staff"}, find, "group = 'staff'"},
		{"group id", Filters{Group: "50"}, find, "gid = 50"},
		{"group resolved", Filters{Group: "staff"},
			Context{NoGroupField: true, ResolveGroup: func(string) (string, error) { return "20", nil }}, "gid = 20"},
		{"everything", Filters{Where: []string{"a = 1 or b = 2"}, Names: []string{"x'y"}, Types: []string{"file"},
			MinSize: "1", Since: "1d"}, find,
			`(a = 1 or b = 2) and name ~ 'x\'y' and kind = 'file' and size >= '1' and modified >= '1d'`},
	}
	for _, tt := range tests {
		got, err := tt.f.Expr(tt.ctx)
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		if got != tt.want {
			t.Errorf("%s:\n got %s\nwant %s", tt.name, got, tt.want)
		}
	}
}

func TestExprErrors(t *testing.T) {
	find := Context{TimeField: "modified"}
	tests := []struct {
		name string
		f    Filters
		ctx  Context
		want string
	}{
		{"bad size", Filters{Size: "1X..2M"}, find, "invalid size"},
		{"bad min size", Filters{MinSize: "lots"}, find, "--min-size"},
		{"bad max size", Filters{MaxSize: "-"}, find, "--max-size"},
		{"empty range", Filters{Modified: ".."}, find, "both sides"},
		{"bad modified", Filters{Modified: "lastweek"}, find, "--modified: invalid time"},
		{"bad modified bound", Filters{Modified: "2026-01-01..soon"}, find, "--modified: invalid time \"soon\""},
		{"bad created", Filters{Created: "x.."}, find, "--created: invalid time"},
		{"bad since", Filters{Since: "lastweek"}, find, "--since: invalid time \"lastweek\""},
		{"bad until", Filters{Until: "2026-13-01"}, find, "--until: invalid time"},
		{"event not allowed", Filters{Events: []string{"create"}}, find, "only supported"},
		{"unknown event", Filters{Events: []string{"explode"}}, Context{AllowEvents: true}, "unknown event"},
		{"group without resolver", Filters{Group: "staff"}, Context{NoGroupField: true}, "numeric gid"},
		{"group resolve fails", Filters{Group: "nope"}, Context{NoGroupField: true,
			ResolveGroup: func(string) (string, error) { return "", errors.New("unknown group") }}, "unknown group"},
	}
	for _, tt := range tests {
		_, err := tt.f.Expr(tt.ctx)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want %q", tt.name, err, tt.want)
		}
	}
}

func TestPartsCarryTheirFlag(t *testing.T) {
	f := Filters{Where: []string{"a = 1", "b = 2"}, Names: []string{"*.go"}, Since: "1d", Size: "1K.."}
	parts, err := f.Parts(Context{TimeField: "time"})
	if err != nil {
		t.Fatal(err)
	}
	want := []Part{{"where", "a = 1"}, {"where", "b = 2"}, {"name", "name ~ '*.go'"},
		{"size", "size >= '1K'"}, {"since", "time >= '1d'"}}
	if !slices.Equal(parts, want) {
		t.Errorf("parts = %q\nwant    %q", parts, want)
	}
	if got := Join(parts); got != "(a = 1) and (b = 2) and name ~ '*.go' and size >= '1K' and time >= '1d'" {
		t.Errorf("Join = %s", got)
	}
}

func TestDeletedMode(t *testing.T) {
	for _, tt := range []struct {
		inc, only bool
		want      string
		err       bool
	}{
		{false, false, "exclude", false},
		{true, false, "include", false},
		{false, true, "only", false},
		{true, true, "", true},
	} {
		got, err := DeletedMode(tt.inc, tt.only)
		if (err != nil) != tt.err || got != tt.want {
			t.Errorf("DeletedMode(%v,%v) = %q, %v", tt.inc, tt.only, got, err)
		}
	}
}

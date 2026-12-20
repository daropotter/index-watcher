// Package qflags translates the CLI's filter shortcut flags (--name,
// --size 1M..10M, --since, ...) into snippets of the query expression
// language (docs/DESIGN.md §11.1, §13). It does not depend on the query
// engine (only on the literal parsers of the expression language, to
// validate flag values), so the translation can be tested in isolation.
package qflags

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/query"
)

// Quote renders s as a single-quoted string literal of the expression
// language. Backslashes and single quotes are backslash-escaped, and control
// characters the lexer knows (\n, \t, \r, NUL) are written as escapes, so
// any file name round-trips exactly.
func Quote(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			b.WriteString(`\'`)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		case 0:
			b.WriteString(`\0`)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

// ParseRange splits "A..B" into its bounds; either side may be empty, not
// both. A value without ".." is returned as single (lo = hi = value,
// single = true).
func ParseRange(s string) (lo, hi string, single bool, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "", false, fmt.Errorf("empty range")
	}
	i := strings.Index(s, "..")
	if i < 0 {
		return s, s, true, nil
	}
	lo, hi = strings.TrimSpace(s[:i]), strings.TrimSpace(s[i+2:])
	if strings.Contains(hi, "..") {
		return "", "", false, fmt.Errorf("invalid range %q: more than one \"..\"", s)
	}
	if lo == "" && hi == "" {
		return "", "", false, fmt.Errorf("invalid range %q: both sides are empty", s)
	}
	return lo, hi, false, nil
}

// EventTypes are the values accepted by --event.
var EventTypes = append(slices.Clone(model.UserEventTypes), model.EventTreeOffline, model.EventTreeOnline)

// Filters holds the values of the shortcut flags. Empty fields are unset.
type Filters struct {
	Where    []string // --where EXPR (repeatable; each ANDed as a whole)
	Names    []string // --name GLOB (repeatable, ORed)
	INames   []string // --iname GLOB (repeatable, ORed)
	Exts     []string // --ext E[,E]
	Types    []string // --type file|dir|symlink|... [,...]
	Size     string   // --size A..B or exact
	MinSize  string   // --min-size S
	MaxSize  string   // --max-size S
	Modified string   // --modified A..B
	Created  string   // --created A..B
	Since    string   // --since T
	Until    string   // --until T
	Events   []string // --event E[,E]
	Hash     string   // --hash H
	User     string   // --user NAME|UID
	Group    string   // --group NAME|GID
}

// Context says how the shortcuts map onto fields for one command.
type Context struct {
	// TimeField is the field --since/--until apply to: "time" for
	// changes/history, "modified" for find/ls.
	TimeField string
	// AllowEvents permits --event (event-based commands only).
	AllowEvents bool
	// NoGroupField is set where "group" is not a filter field (dupes,
	// where it is the duplicate group number); a --group name is then
	// turned into a gid with ResolveGroup.
	NoGroupField bool
	// ResolveGroup maps a group name to its gid (used with NoGroupField).
	ResolveGroup func(name string) (string, error)
}

// splitList splits comma-separated values of repeatable flags.
func splitList(vals []string) []string {
	var out []string
	for _, v := range vals {
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func inList(field string, vals []string) string {
	if len(vals) == 1 {
		return field + " = " + Quote(vals[0])
	}
	q := make([]string, len(vals))
	for i, v := range vals {
		q[i] = Quote(v)
	}
	return field + " in (" + strings.Join(q, ", ") + ")"
}

func orGroup(field, op string, vals []string) string {
	parts := make([]string, len(vals))
	for i, v := range vals {
		parts[i] = field + " " + op + " " + Quote(v)
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return "(" + strings.Join(parts, " or ") + ")"
}

func checkSize(flag, s string) error {
	if _, err := config.ParseSize(s); err != nil {
		return fmt.Errorf("--%s: invalid size %q (examples: 4096, 10K, 1.5MiB, 2GB)", flag, s)
	}
	return nil
}

// checkTime validates a time literal of flag and reports whether it covers
// a period (a date, a minute, ...) rather than an exact instant (now,
// relative values like 7d).
func checkTime(flag, s string) (period bool, err error) {
	start, end, err := query.TimeRange(s, time.Time{}, nil)
	if err != nil {
		return false, fmt.Errorf("--%s: %w", flag, err)
	}
	return end.After(start), nil
}

// rangeExpr renders a range flag for field. For a single value: sizes are
// compared exactly; a time literal covering a period matches that period
// (a date matches that whole day), and an exact instant (now, relative
// values such as 7d or 2h) means "at or after that time", like --since.
func rangeExpr(flag, field, val string, isSize bool) (string, error) {
	lo, hi, single, err := ParseRange(val)
	if err != nil {
		return "", fmt.Errorf("--%s: %w", flag, err)
	}
	period := false
	for _, s := range []string{lo, hi} {
		if s == "" {
			continue
		}
		if isSize {
			err = checkSize(flag, s)
		} else {
			period, err = checkTime(flag, s)
		}
		if err != nil {
			return "", err
		}
	}
	switch {
	case single && isSize:
		return field + " = " + Quote(lo), nil
	case single && period:
		return field + " between " + Quote(lo) + " and " + Quote(lo), nil
	case single:
		return field + " >= " + Quote(lo), nil
	case lo == "":
		return field + " <= " + Quote(hi), nil
	case hi == "":
		return field + " >= " + Quote(lo), nil
	}
	return field + " >= " + Quote(lo) + " and " + field + " <= " + Quote(hi), nil
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// Part is one condition of the filter expression with the flag it came
// from (without dashes: "where", "name", "since", ...). Each part is a
// complete expression by itself, so it can be validated on its own and
// errors point into the text the user typed.
type Part struct {
	Flag string
	Expr string
}

// Join ANDs parts into one expression. --where parts are parenthesized
// (their own "or" must not bind across the "and"), except when a single
// part makes up the whole expression: then the text the daemon parses is
// exactly what the user typed, so error columns it reports match.
func Join(parts []Part) string {
	if len(parts) == 1 {
		return parts[0].Expr
	}
	s := make([]string, len(parts))
	for i, p := range parts {
		s[i] = p.Expr
		if p.Flag == "where" {
			s[i] = "(" + p.Expr + ")"
		}
	}
	return strings.Join(s, " and ")
}

// Expr builds the expression: every --where (parenthesized) ANDed with
// every shortcut. An empty result means "no filter".
func (f *Filters) Expr(ctx Context) (string, error) {
	parts, err := f.Parts(ctx)
	if err != nil {
		return "", err
	}
	return Join(parts), nil
}

// Parts translates the flags into expression parts, in a fixed order:
// --where values first, then the shortcuts. Flag values that can be
// checked without the engine (sizes, times, event types) are validated.
func (f *Filters) Parts(ctx Context) ([]Part, error) {
	var parts []Part
	add := func(flag, s string) { parts = append(parts, Part{Flag: flag, Expr: s}) }

	for _, w := range f.Where {
		if w = strings.TrimSpace(w); w != "" {
			add("where", w)
		}
	}
	if names := splitNonEmpty(f.Names); len(names) > 0 {
		add("name", orGroup("name", "~", names))
	}
	if names := splitNonEmpty(f.INames); len(names) > 0 {
		add("iname", orGroup("name", "~~", names))
	}
	if exts := splitList(f.Exts); len(exts) > 0 {
		for i, e := range exts {
			exts[i] = strings.ToLower(strings.TrimPrefix(e, "."))
		}
		add("ext", inList("ext", exts))
	}
	if types := splitList(f.Types); len(types) > 0 {
		add("type", inList("kind", types))
	}
	if f.Size != "" {
		s, err := rangeExpr("size", "size", f.Size, true)
		if err != nil {
			return nil, err
		}
		add("size", s)
	}
	if f.MinSize != "" {
		if err := checkSize("min-size", f.MinSize); err != nil {
			return nil, err
		}
		add("min-size", "size >= "+Quote(f.MinSize))
	}
	if f.MaxSize != "" {
		if err := checkSize("max-size", f.MaxSize); err != nil {
			return nil, err
		}
		add("max-size", "size <= "+Quote(f.MaxSize))
	}
	if f.Modified != "" {
		s, err := rangeExpr("modified", "modified", f.Modified, false)
		if err != nil {
			return nil, err
		}
		add("modified", s)
	}
	if f.Created != "" {
		s, err := rangeExpr("created", "created", f.Created, false)
		if err != nil {
			return nil, err
		}
		add("created", s)
	}
	tf := ctx.TimeField
	if tf == "" {
		tf = "modified"
	}
	for _, b := range []struct{ flag, val, op string }{{"since", f.Since, " >= "}, {"until", f.Until, " <= "}} {
		if v := strings.TrimSpace(b.val); v != "" {
			if _, err := checkTime(b.flag, v); err != nil {
				return nil, err
			}
			add(b.flag, tf+b.op+Quote(v))
		}
	}
	if evs := splitList(f.Events); len(evs) > 0 {
		if !ctx.AllowEvents {
			return nil, fmt.Errorf("--event is only supported by 'changes' and 'history'")
		}
		for i, e := range evs {
			e = strings.ToLower(e)
			if e == "close_write" {
				e = model.EventModify
			}
			if !slices.Contains(EventTypes, e) {
				return nil, fmt.Errorf("--event: unknown event type %q (known: %s)", e, strings.Join(EventTypes, ", "))
			}
			evs[i] = e
		}
		add("event", inList("event", dedupe(evs)))
	}
	if h := strings.TrimSpace(f.Hash); h != "" {
		add("hash", "hash = "+Quote(strings.ToLower(h)))
	}
	if u := strings.TrimSpace(f.User); u != "" {
		if isDigits(u) {
			add("user", "uid = "+u)
		} else {
			add("user", "user = "+Quote(u))
		}
	}
	if g := strings.TrimSpace(f.Group); g != "" {
		switch {
		case isDigits(g):
			add("group", "gid = "+g)
		case ctx.NoGroupField:
			if ctx.ResolveGroup == nil {
				return nil, fmt.Errorf("--group: use a numeric gid here")
			}
			gid, err := ctx.ResolveGroup(g)
			if err != nil {
				return nil, fmt.Errorf("--group: %w", err)
			}
			if !isDigits(gid) {
				return nil, fmt.Errorf("--group: group %q resolved to a non-numeric id %q", g, gid)
			}
			add("group", "gid = "+gid)
		default:
			add("group", "group = "+Quote(g))
		}
	}
	return parts, nil
}

// splitNonEmpty drops blank values (globs may contain commas, so they are
// not split).
func splitNonEmpty(vals []string) []string {
	var out []string
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			out = append(out, v)
		}
	}
	return out
}

func dedupe(vals []string) []string {
	var out []string
	for _, v := range vals {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// DeletedMode maps --deleted / --only-deleted to engine.Request.Deleted.
func DeletedMode(include, only bool) (string, error) {
	switch {
	case include && only:
		return "", fmt.Errorf("--deleted and --only-deleted are mutually exclusive")
	case only:
		return "only", nil
	case include:
		return "include", nil
	}
	return "exclude", nil
}

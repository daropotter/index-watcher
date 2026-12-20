package query

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/daropotter/index-watcher/internal/config"
)

// Options control compilation.
type Options struct {
	Now       time.Time        // reference for relative times; zero = time.Now()
	Loc       *time.Location   // zone of absolute times without offset; nil = time.Local
	Fields    map[string]Field // available fields for this op, by lowercase name
	LookupUID func(name string) (uint32, bool)
	LookupGID func(name string) (uint32, bool)
	// Input is the original expression text, used for error positions. When
	// empty, errors carry only the offset.
	Input string
}

// Compile turns an expression into an SQL boolean expression with ? args.
// A nil node compiles to "1" (true).
//
// The result uses two-valued logic: comparisons against NULL are false, and
// "not X" is true whenever X is not true (so "not deleted > 7d" matches live
// entries, whose deleted time is NULL).
func Compile(n Node, o Options) (sql string, args []any, err error) {
	if n == nil {
		return "1", nil, nil
	}
	if o.Now.IsZero() {
		o.Now = time.Now()
	}
	if o.Loc == nil {
		o.Loc = time.Local
	}
	c := &compiler{o: o}
	var b strings.Builder
	if err := c.node(&b, n); err != nil {
		return "", nil, err
	}
	return b.String(), c.args, nil
}

type compiler struct {
	o    Options
	args []any
}

func (c *compiler) errAt(off int, format string, args ...any) error {
	return errAt(c.o.Input, off, format, args...)
}

func (c *compiler) arg(v any) string {
	c.args = append(c.args, v)
	return "?"
}

func (c *compiler) field(name string, off int) (Field, error) {
	f, ok := c.o.Fields[name]
	if !ok {
		names := make([]string, 0, len(c.o.Fields))
		for k := range c.o.Fields {
			names = append(names, k)
		}
		slices.Sort(names)
		return Field{}, c.errAt(off, "unknown field %q (available: %s)", name, strings.Join(names, ", "))
	}
	return f, nil
}

func (c *compiler) node(b *strings.Builder, n Node) error {
	switch x := n.(type) {
	case *And:
		b.WriteByte('(')
		if err := c.node(b, x.L); err != nil {
			return err
		}
		b.WriteString(" AND ")
		if err := c.node(b, x.R); err != nil {
			return err
		}
		b.WriteByte(')')
	case *Or:
		b.WriteByte('(')
		if err := c.node(b, x.L); err != nil {
			return err
		}
		b.WriteString(" OR ")
		if err := c.node(b, x.R); err != nil {
			return err
		}
		b.WriteByte(')')
	case *Not:
		b.WriteString("(NOT coalesce(")
		if err := c.node(b, x.X); err != nil {
			return err
		}
		b.WriteString(", 0))")
	case *IsNull:
		f, err := c.field(x.Field, x.Offset)
		if err != nil {
			return err
		}
		if x.Not {
			fmt.Fprintf(b, "(%s IS NOT NULL)", f.Column)
		} else {
			fmt.Fprintf(b, "(%s IS NULL)", f.Column)
		}
	case *Comparison:
		f, err := c.field(x.Field, x.Offset)
		if err != nil {
			return err
		}
		return c.comparison(b, f, x.Op, x.Value)
	case *InList:
		f, err := c.field(x.Field, x.Offset)
		if err != nil {
			return err
		}
		if x.Not {
			b.WriteString("(NOT coalesce(")
		}
		b.WriteByte('(')
		for i, v := range x.Values {
			if i > 0 {
				b.WriteString(" OR ")
			}
			if err := c.comparison(b, f, "=", v); err != nil {
				return err
			}
		}
		b.WriteByte(')')
		if x.Not {
			b.WriteString(", 0))")
		}
	case *Between:
		f, err := c.field(x.Field, x.Offset)
		if err != nil {
			return err
		}
		b.WriteByte('(')
		if err := c.comparison(b, f, ">=", x.Lo); err != nil {
			return err
		}
		b.WriteString(" AND ")
		if err := c.comparison(b, f, "<=", x.Hi); err != nil {
			return err
		}
		b.WriteByte(')')
	default:
		return fmt.Errorf("expression: unsupported node %T", n)
	}
	return nil
}

var orderingOps = map[string]string{"<": "<", "<=": "<=", ">": ">", ">=": ">="}

func isPatternOp(op string) bool {
	switch op {
	case "~", "!~", "~~", "=~", "!=~":
		return true
	}
	return false
}

// comparison writes "column op value" for one literal.
func (c *compiler) comparison(b *strings.Builder, f Field, op string, v Value) error {
	if isPatternOp(op) {
		if f.Type != String && f.Type != Enum {
			return c.errAt(v.Offset, "operator %s works on text fields only; %q is a %s field", op, f.Name, f.Type)
		}
		return c.pattern(b, f.Column, op, v)
	}
	switch f.Type {
	case String:
		if f.Name == "user" || f.Name == "group" {
			if ok := c.principal(b, f, op, v); ok {
				return nil
			}
		}
		return c.simple(b, f.Column, op, v.Text)
	case Enum:
		val, err := c.enum(f, v)
		if err != nil {
			return err
		}
		return c.simple(b, f.Column, op, val)
	case Int:
		n, err := strconv.ParseInt(strings.ReplaceAll(v.Text, "_", ""), 10, 64)
		if err != nil {
			return c.errAt(v.Offset, "invalid integer %q for field %q", v.Text, f.Name)
		}
		return c.simple(b, f.Column, op, n)
	case SizeT:
		n, err := config.ParseSize(v.Text)
		if err != nil {
			return c.errAt(v.Offset, "invalid size %q for field %q (examples: 4096, 10MB, 1.5GiB)", v.Text, f.Name)
		}
		return c.simple(b, f.Column, op, int64(n))
	case Bool:
		val, err := parseBool(v.Text)
		if err != nil {
			return c.errAt(v.Offset, "invalid boolean %q for field %q (true/false, yes/no, 1/0)", v.Text, f.Name)
		}
		if op != "=" && op != "!=" {
			return c.errAt(v.Offset, "operator %s is not supported for boolean field %q", op, f.Name)
		}
		if op == "!=" {
			val = !val
		}
		if val {
			fmt.Fprintf(b, "coalesce(%s, 0)", f.Column)
		} else {
			fmt.Fprintf(b, "(NOT coalesce(%s, 0))", f.Column)
		}
		return nil
	case Mode:
		return c.mode(b, f, op, v)
	case Time:
		return c.time(b, f, op, v)
	}
	return c.errAt(v.Offset, "field %q has an unsupported type", f.Name)
}

// simple writes a scalar comparison. "!=" is NULL-safe (NULL != x is true).
func (c *compiler) simple(b *strings.Builder, col, op string, val any) error {
	switch op {
	case "=":
		fmt.Fprintf(b, "(%s = %s)", col, c.arg(val))
	case "!=":
		fmt.Fprintf(b, "(%s IS NOT %s)", col, c.arg(val))
	default:
		sqlOp, ok := orderingOps[op]
		if !ok {
			return fmt.Errorf("expression: unsupported operator %s", op)
		}
		fmt.Fprintf(b, "(%s %s %s)", col, sqlOp, c.arg(val))
	}
	return nil
}

func (c *compiler) pattern(b *strings.Builder, col, op string, v Value) error {
	switch op {
	case "~":
		fmt.Fprintf(b, "(%s GLOB %s)", col, c.arg(v.Text))
	case "!~":
		fmt.Fprintf(b, "(NOT coalesce(%s GLOB %s, 0))", col, c.arg(v.Text))
	case "~~":
		// SQLite's lower() folds ASCII only; iw_lower folds every Unicode
		// letter, and both sides are folded the same way.
		fmt.Fprintf(b, "(iw_lower(%s) GLOB iw_lower(%s))", col, c.arg(v.Text))
	case "=~", "!=~":
		if _, err := regexp.Compile(v.Text); err != nil {
			return c.errAt(v.Offset, "invalid regular expression %q: %v", v.Text, err)
		}
		if op == "=~" {
			fmt.Fprintf(b, "coalesce(regexp(%s, %s), 0)", c.arg(v.Text), col)
		} else {
			fmt.Fprintf(b, "(NOT coalesce(regexp(%s, %s), 0))", c.arg(v.Text), col)
		}
	}
	return nil
}

func parseBool(s string) (bool, error) {
	switch strings.ToLower(s) {
	case "true", "yes", "y", "1", "on":
		return true, nil
	case "false", "no", "n", "0", "off":
		return false, nil
	}
	return false, fmt.Errorf("invalid boolean %q", s)
}

func (c *compiler) enum(f Field, v Value) (string, error) {
	val := strings.ToLower(v.Text)
	if a, ok := f.Aliases[val]; ok {
		val = a
	}
	if len(f.Values) > 0 && !slices.Contains(f.Values, val) {
		return "", c.errAt(v.Offset, "invalid value %q for field %q (allowed: %s)", v.Text, f.Name, strings.Join(f.Values, ", "))
	}
	return val, nil
}

// principal compiles user/group comparisons by id when the name resolves
// (index friendly). It reports false when the generic string comparison
// against iw_user()/iw_group() should be used instead.
func (c *compiler) principal(b *strings.Builder, f Field, op string, v Value) bool {
	if op != "=" && op != "!=" {
		return false
	}
	idField, lookup := "uid", c.o.LookupUID
	if f.Name == "group" {
		idField, lookup = "gid", c.o.LookupGID
	}
	idf, ok := c.o.Fields[idField]
	if !ok {
		return false
	}
	var id uint32
	if n, err := strconv.ParseUint(v.Text, 10, 32); err == nil {
		id = uint32(n)
	} else if lookup != nil {
		if id, ok = lookup(v.Text); !ok {
			return false
		}
	} else {
		return false
	}
	_ = c.simple(b, idf.Column, op, int64(id))
	return true
}

func (c *compiler) mode(b *strings.Builder, f Field, op string, v Value) error {
	s := v.Text
	if len(s) == 10 && !isOctal(s) {
		m, err := parseSymbolicMode(s)
		if err != nil {
			return c.errAt(v.Offset, "invalid mode %q: %v", v.Text, err)
		}
		// Symbolic modes include the file type: compare type + permission bits.
		return c.simple(b, "("+f.Column+" & 65535)", op, int64(m))
	}
	if !isOctal(s) || len(s) > 6 {
		return c.errAt(v.Offset, "invalid mode %q (octal like 0644 or symbolic like -rw-r--r--)", v.Text)
	}
	m, err := strconv.ParseUint(s, 8, 32)
	if err != nil || m > 0o7777 {
		return c.errAt(v.Offset, "invalid mode %q (octal permission bits up to 7777)", v.Text)
	}
	return c.simple(b, "("+f.Column+" & 4095)", op, int64(m))
}

func isOctal(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '7' {
			return false
		}
	}
	return true
}

// parseSymbolicMode parses "drwxr-sr-t"-style modes (the inverse of FormatPerms).
func parseSymbolicMode(s string) (uint32, error) {
	if len(s) != 10 {
		return 0, fmt.Errorf("expected 10 characters")
	}
	var m uint32
	switch s[0] {
	case '-':
		m = sIFREG
	case 'd':
		m = sIFDIR
	case 'l':
		m = sIFLNK
	case 'p':
		m = sIFIFO
	case 's':
		m = sIFSOCK
	case 'c':
		m = sIFCHR
	case 'b':
		m = sIFBLK
	default:
		return 0, fmt.Errorf("unknown file type %q", s[0])
	}
	type slot struct {
		set     byte
		bit     uint32
		special byte   // letter when special bit and x are set
		upper   byte   // letter when special bit is set without x
		sbit    uint32 // special bit
	}
	slots := []slot{
		{'r', 0o400, 0, 0, 0}, {'w', 0o200, 0, 0, 0}, {'x', 0o100, 's', 'S', 0o4000},
		{'r', 0o040, 0, 0, 0}, {'w', 0o020, 0, 0, 0}, {'x', 0o010, 's', 'S', 0o2000},
		{'r', 0o004, 0, 0, 0}, {'w', 0o002, 0, 0, 0}, {'x', 0o001, 't', 'T', 0o1000},
	}
	for i, sl := range slots {
		ch := s[i+1]
		switch {
		case ch == '-':
		case ch == sl.set:
			m |= sl.bit
		case sl.sbit != 0 && ch == sl.special:
			m |= sl.bit | sl.sbit
		case sl.sbit != 0 && ch == sl.upper:
			m |= sl.sbit
		default:
			return 0, fmt.Errorf("unexpected %q at position %d", ch, i+2)
		}
	}
	return m, nil
}

func (c *compiler) time(b *strings.Builder, f Field, op string, v Value) error {
	sp, err := parseTimeSpan(v.Text, c.o.Now, c.o.Loc)
	if err != nil {
		return c.errAt(v.Offset, "field %q: %v", f.Name, err)
	}
	start := sp.Start.UnixNano()
	end := sp.End.UnixNano()
	if !sp.isPeriod() {
		return c.simple(b, f.Column, op, start)
	}
	// A literal with limited precision covers [start, end).
	switch op {
	case "=":
		fmt.Fprintf(b, "(%s >= %s AND %s < %s)", f.Column, c.arg(start), f.Column, c.arg(end))
	case "!=":
		fmt.Fprintf(b, "(NOT coalesce(%s >= %s AND %s < %s, 0))", f.Column, c.arg(start), f.Column, c.arg(end))
	case "<":
		fmt.Fprintf(b, "(%s < %s)", f.Column, c.arg(start))
	case ">=":
		fmt.Fprintf(b, "(%s >= %s)", f.Column, c.arg(start))
	case "<=":
		fmt.Fprintf(b, "(%s < %s)", f.Column, c.arg(end))
	case ">":
		fmt.Fprintf(b, "(%s >= %s)", f.Column, c.arg(end))
	default:
		return c.errAt(v.Offset, "operator %s is not supported for time field %q", op, f.Name)
	}
	return nil
}

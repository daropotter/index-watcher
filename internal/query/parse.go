// Package query implements the filter expression language of the query
// engine (docs/DESIGN.md §11.1): a lexer, a recursive-descent parser, a
// compiler to SQL and the SQLite helper functions the compiled SQL uses.
package query

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// FieldType is the type of a queryable field.
type FieldType int

// Field types.
const (
	String FieldType = iota
	Int
	SizeT
	Time
	Bool
	Enum
	Mode
)

// String returns the type name used by the output layer.
func (t FieldType) String() string {
	switch t {
	case String:
		return "string"
	case Int:
		return "int"
	case SizeT:
		return "size"
	case Time:
		return "time"
	case Bool:
		return "bool"
	case Enum:
		return "enum"
	case Mode:
		return "mode"
	}
	return fmt.Sprintf("FieldType(%d)", int(t))
}

// Field describes a queryable field.
type Field struct {
	Name    string
	Type    FieldType
	Column  string            // SQL expression over the view (current / all_versions / events join)
	Content bool              // content-derived (hash, thumb)
	Event   bool              // only available in event-based ops
	Values  []string          // Enum: allowed values
	Aliases map[string]string // Enum: accepted abbreviations (e.g. "f" -> "file")
}

// Node is a parsed expression.
type Node interface {
	node()
	// Pos is the byte offset of the node in the input.
	Pos() int
}

// Value is a literal in an expression.
type Value struct {
	Text   string // unquoted, unescaped text
	Quoted bool
	Offset int // byte offset in the input
}

// Comparison is "field op value".
type Comparison struct {
	Field  string // lowercase
	Op     string
	Value  Value
	Offset int
}

// InList is "field [not] in (v, ...)".
type InList struct {
	Field  string
	Not    bool
	Values []Value
	Offset int
}

// IsNull is "field is [not] null".
type IsNull struct {
	Field  string
	Not    bool
	Offset int
}

// Between is "field between lo and hi".
type Between struct {
	Field  string
	Lo, Hi Value
	Offset int
}

// And is a conjunction.
type And struct{ L, R Node }

// Or is a disjunction.
type Or struct{ L, R Node }

// Not is a negation.
type Not struct {
	X      Node
	Offset int
}

func (*Comparison) node() {}
func (*InList) node()     {}
func (*IsNull) node()     {}
func (*Between) node()    {}
func (*And) node()        {}
func (*Or) node()         {}
func (*Not) node()        {}

// Pos implements Node.
func (n *Comparison) Pos() int { return n.Offset }

// Pos implements Node.
func (n *InList) Pos() int { return n.Offset }

// Pos implements Node.
func (n *IsNull) Pos() int { return n.Offset }

// Pos implements Node.
func (n *Between) Pos() int { return n.Offset }

// Pos implements Node.
func (n *And) Pos() int { return n.L.Pos() }

// Pos implements Node.
func (n *Or) Pos() int { return n.L.Pos() }

// Pos implements Node.
func (n *Not) Pos() int { return n.Offset }

// Error is a parse or compile error pointing at a position of the input.
type Error struct {
	Input  string
	Offset int // byte offset
	Msg    string
}

// ErrorPrefix starts the message of every *Error. Errors that crossed the
// socket are plain text; the prefix lets the CLI recognize them as
// problems of the expression it sent (usage errors).
const ErrorPrefix = "expression: "

// Error implements error. Positions are 1-based characters.
func (e *Error) Error() string {
	if e.Input == "" && e.Offset > 0 {
		return fmt.Sprintf(ErrorPrefix+"offset %d: %s", e.Offset, e.Msg)
	}
	return fmt.Sprintf(ErrorPrefix+"column %d: %s", e.Column(), e.Msg)
}

// Column returns the 1-based character position of the error.
func (e *Error) Column() int {
	off := min(max(e.Offset, 0), len(e.Input))
	return utf8.RuneCountInString(e.Input[:off]) + 1
}

// Caret renders the input with a caret under the offending position, for
// display under the error message.
func (e *Error) Caret() string {
	in := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || r == '\r' {
			return ' '
		}
		return r
	}, e.Input)
	return in + "\n" + strings.Repeat(" ", e.Column()-1) + "^"
}

func errAt(input string, off int, format string, args ...any) *Error {
	return &Error{Input: input, Offset: off, Msg: fmt.Sprintf(format, args...)}
}

// ---- lexer ----

type tokKind int

const (
	tEOF tokKind = iota
	tWord
	tString
	tOp
	tLParen
	tRParen
	tComma
)

type token struct {
	kind tokKind
	text string // word/op text, or unescaped string
	off  int
}

func (t token) describe() string {
	switch t.kind {
	case tEOF:
		return "end of expression"
	case tString:
		return fmt.Sprintf("string %q", t.text)
	case tLParen:
		return `"("`
	case tRParen:
		return `")"`
	case tComma:
		return `","`
	}
	return fmt.Sprintf("%q", t.text)
}

// isWordByte reports bytes allowed in bare words: [A-Za-z0-9_./*?\-+:@%].
// Non-ASCII bytes are allowed too so that unquoted UTF-8 names work.
func isWordByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	case c >= 0x80:
		return true
	}
	return strings.IndexByte("_./*?-+:@%", c) >= 0
}

var operators = []string{"!=~", "!=", "!~", "=~", "~~", "<=", ">=", "<", ">", "=", "~"}

func lex(input string) ([]token, error) {
	var toks []token
	i := 0
	for i < len(input) {
		c := input[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '(':
			toks = append(toks, token{tLParen, "(", i})
			i++
		case c == ')':
			toks = append(toks, token{tRParen, ")", i})
			i++
		case c == ',':
			toks = append(toks, token{tComma, ",", i})
			i++
		case c == '\'' || c == '"':
			s, n, err := lexString(input, i)
			if err != nil {
				return nil, err
			}
			toks = append(toks, token{tString, s, i})
			i += n
		case strings.IndexByte("!=<>~", c) >= 0:
			op := ""
			for _, o := range operators {
				if strings.HasPrefix(input[i:], o) {
					op = o
					break
				}
			}
			if op == "" {
				return nil, errAt(input, i, "unexpected character %q", c)
			}
			toks = append(toks, token{tOp, op, i})
			i += len(op)
		case isWordByte(c):
			j := i
			for j < len(input) && isWordByte(input[j]) {
				j++
			}
			if !utf8.ValidString(input[i:j]) {
				return nil, errAt(input, i, "invalid UTF-8 in word")
			}
			toks = append(toks, token{tWord, input[i:j], i})
			i = j
		default:
			return nil, errAt(input, i, "unexpected character %q (quote values containing it)", c)
		}
	}
	toks = append(toks, token{tEOF, "", len(input)})
	return toks, nil
}

// lexString scans a quoted string starting at input[start] (the quote) and
// returns the unescaped text and the number of bytes consumed.
func lexString(input string, start int) (string, int, error) {
	q := input[start]
	var b strings.Builder
	i := start + 1
	for i < len(input) {
		c := input[i]
		switch c {
		case q:
			return b.String(), i + 1 - start, nil
		case '\\':
			if i+1 >= len(input) {
				return "", 0, errAt(input, i, "unterminated escape sequence")
			}
			i++
			switch e := input[i]; e {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case '0':
				b.WriteByte(0)
			case '\\', '\'', '"':
				b.WriteByte(e)
			default:
				// Unknown escapes are kept verbatim so that regular
				// expressions like '\.' or '\d' need no doubling.
				b.WriteByte('\\')
				b.WriteByte(e)
			}
			i++
		default:
			b.WriteByte(c)
			i++
		}
	}
	return "", 0, errAt(input, start, "unterminated string")
}

// ---- parser ----

type parser struct {
	input string
	toks  []token
	pos   int
	depth int
}

const maxDepth = 200

// Parse parses an expression; an empty (or blank) string yields nil.
func Parse(s string) (Node, error) {
	toks, err := lex(s)
	if err != nil {
		return nil, err
	}
	if len(toks) == 1 {
		return nil, nil
	}
	p := &parser{input: s, toks: toks}
	n, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind != tEOF {
		return nil, p.errTok(t, "unexpected %s (use 'and'/'or' to combine conditions)", t.describe())
	}
	return n, nil
}

func (p *parser) peek() token { return p.toks[p.pos] }

func (p *parser) next() token {
	t := p.toks[p.pos]
	if t.kind != tEOF {
		p.pos++
	}
	return t
}

func (p *parser) errTok(t token, format string, args ...any) error {
	return errAt(p.input, t.off, format, args...)
}

// isKeyword reports whether t is the bare (unquoted) keyword kw.
func isKeyword(t token, kw string) bool {
	return t.kind == tWord && strings.EqualFold(t.text, kw)
}

var keywords = []string{"and", "or", "not", "in", "is", "null", "between"}

func (p *parser) parseOr() (Node, error) {
	l, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for isKeyword(p.peek(), "or") {
		p.next()
		r, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		l = &Or{L: l, R: r}
	}
	return l, nil
}

func (p *parser) parseAnd() (Node, error) {
	l, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	for isKeyword(p.peek(), "and") {
		p.next()
		r, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		l = &And{L: l, R: r}
	}
	return l, nil
}

func (p *parser) parseNot() (Node, error) {
	p.depth++
	defer func() { p.depth-- }()
	t := p.peek()
	if p.depth > maxDepth {
		return nil, p.errTok(t, "expression nested too deeply")
	}
	switch {
	case isKeyword(t, "not"):
		p.next()
		x, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		return &Not{X: x, Offset: t.off}, nil
	case t.kind == tLParen:
		p.next()
		x, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if c := p.next(); c.kind != tRParen {
			return nil, p.errTok(c, "expected \")\" to close \"(\" at column %d, got %s", t.off+1, c.describe())
		}
		return x, nil
	}
	return p.parseCmp()
}

func (p *parser) parseCmp() (Node, error) {
	ft := p.next()
	if ft.kind != tWord {
		return nil, p.errTok(ft, "expected a field name, got %s", ft.describe())
	}
	for _, kw := range keywords {
		if strings.EqualFold(ft.text, kw) {
			return nil, p.errTok(ft, "expected a field name, got keyword %q", ft.text)
		}
	}
	field := strings.ToLower(ft.text)
	t := p.next()
	switch {
	case t.kind == tOp:
		v, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		return &Comparison{Field: field, Op: t.text, Value: v, Offset: ft.off}, nil
	case isKeyword(t, "in"):
		vals, err := p.parseList()
		if err != nil {
			return nil, err
		}
		return &InList{Field: field, Values: vals, Offset: ft.off}, nil
	case isKeyword(t, "not"):
		if n := p.next(); !isKeyword(n, "in") {
			return nil, p.errTok(n, "expected \"in\" after \"not\", got %s", n.describe())
		}
		vals, err := p.parseList()
		if err != nil {
			return nil, err
		}
		return &InList{Field: field, Not: true, Values: vals, Offset: ft.off}, nil
	case isKeyword(t, "is"):
		not := false
		n := p.next()
		if isKeyword(n, "not") {
			not = true
			n = p.next()
		}
		if !isKeyword(n, "null") {
			return nil, p.errTok(n, "expected \"null\", got %s", n.describe())
		}
		return &IsNull{Field: field, Not: not, Offset: ft.off}, nil
	case isKeyword(t, "between"):
		lo, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		if a := p.next(); !isKeyword(a, "and") {
			return nil, p.errTok(a, "expected \"and\" in \"between ... and ...\", got %s", a.describe())
		}
		hi, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		return &Between{Field: field, Lo: lo, Hi: hi, Offset: ft.off}, nil
	}
	return nil, p.errTok(t, "expected an operator (=, !=, <, <=, >, >=, ~, !~, ~~, =~, !=~, in, not in, is, between) after field %q, got %s", ft.text, t.describe())
}

func (p *parser) parseValue() (Value, error) {
	t := p.next()
	switch t.kind {
	case tString:
		return Value{Text: t.text, Quoted: true, Offset: t.off}, nil
	case tWord:
		for _, kw := range keywords {
			if strings.EqualFold(t.text, kw) {
				return Value{}, p.errTok(t, "expected a value, got keyword %q (quote it to use it as a value)", t.text)
			}
		}
		return Value{Text: t.text, Offset: t.off}, nil
	}
	return Value{}, p.errTok(t, "expected a value, got %s", t.describe())
}

func (p *parser) parseList() ([]Value, error) {
	if t := p.next(); t.kind != tLParen {
		return nil, p.errTok(t, "expected \"(\" to start a list, got %s", t.describe())
	}
	var vals []Value
	for {
		v, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		vals = append(vals, v)
		t := p.next()
		if t.kind == tRParen {
			return vals, nil
		}
		if t.kind != tComma {
			return nil, p.errTok(t, "expected \",\" or \")\" in list, got %s", t.describe())
		}
	}
}

// Referenced returns the distinct field names (lowercase) referenced by the
// expression, in order of first appearance.
func Referenced(n Node) []string {
	var out []string
	seen := map[string]bool{}
	add := func(f string) {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	var walk func(Node)
	walk = func(n Node) {
		switch x := n.(type) {
		case *Comparison:
			add(x.Field)
		case *InList:
			add(x.Field)
		case *IsNull:
			add(x.Field)
		case *Between:
			add(x.Field)
		case *And:
			walk(x.L)
			walk(x.R)
		case *Or:
			walk(x.L)
			walk(x.R)
		case *Not:
			walk(x.X)
		}
	}
	if n != nil {
		walk(n)
	}
	return out
}

// ParseRange parses "A..B" (either side optional, not both) for sizes or
// times; used by CLI shortcuts like --size 1M..10M. A value without ".."
// is an error.
func ParseRange(s string) (lo, hi string, err error) {
	i := strings.Index(s, "..")
	if i < 0 {
		return "", "", fmt.Errorf("invalid range %q: expected A..B (either side may be empty)", s)
	}
	lo, hi = strings.TrimSpace(s[:i]), strings.TrimSpace(s[i+2:])
	if lo == "" && hi == "" {
		return "", "", fmt.Errorf("invalid range %q: both sides empty", s)
	}
	if strings.Contains(hi, "..") {
		return "", "", fmt.Errorf("invalid range %q: more than one \"..\"", s)
	}
	return lo, hi, nil
}

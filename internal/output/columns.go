package output

import (
	"bufio"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/daropotter/index-watcher/internal/engine"
)

// blockSize is the number of rows aligned together by the default format.
const blockSize = 200

// columnSep separates columns in default and table output.
const columnSep = "  "

// columnsWriter implements the default format (aligned columns without a
// header, flushed in blocks of blockSize rows) and the table format (header,
// separator line, all rows aligned together).
type columnsWriter struct {
	w      *bufio.Writer
	f      *formatter
	table  bool
	color  bool
	rows   []engine.Row
	cols   []string // fixed after the first block (default format)
	header bool     // table: print the header

	// Options.GroupBy: the value of the group field in the last printed
	// row (kept across blocks), to separate groups with a blank line.
	lastGroup string
	anyRow    bool
}

func newColumns(w io.Writer, f *formatter, table, color bool) *columnsWriter {
	return &columnsWriter{w: bufio.NewWriter(w), f: f, table: table, color: color, header: !f.o.NoHeader}
}

func (c *columnsWriter) Write(r engine.Row) error {
	c.rows = append(c.rows, cloneRow(r))
	if !c.table && len(c.rows) >= blockSize {
		return c.flush()
	}
	return nil
}

func (c *columnsWriter) Close(engine.Summary) error {
	if len(c.rows) > 0 || (c.table && c.header && c.f.fields != nil) {
		if err := c.flush(); err != nil {
			return err
		}
	}
	return c.w.Flush()
}

// flush renders the buffered rows.
func (c *columnsWriter) flush() error {
	if c.cols == nil {
		c.cols = c.f.columnsFor(c.rows)
	}
	cols := c.cols
	cells := make([][]string, len(c.rows))
	widths := make([]int, len(cols))
	numeric := make([]bool, len(cols))
	for j, col := range cols {
		numeric[j] = c.f.isNumeric(col, c.rows)
	}
	var head []string
	if c.table && c.header {
		head = make([]string, len(cols))
		for j, col := range cols {
			head[j] = strings.ToUpper(col)
			widths[j] = utf8.RuneCountInString(head[j])
		}
	}
	for i, r := range c.rows {
		cells[i] = make([]string, len(cols))
		for j, col := range cols {
			s := sanitize(c.f.text(col, r[col], "-"))
			cells[i][j] = s
			widths[j] = max(widths[j], utf8.RuneCountInString(s))
		}
	}
	if head != nil {
		c.line(head, widths, numeric, nil)
		sep := make([]string, len(cols))
		for j := range cols {
			sep[j] = strings.Repeat("-", widths[j])
		}
		c.line(sep, widths, nil, nil)
		c.header = false
	}
	for i := range cells {
		if g := c.f.o.GroupBy; g != "" {
			v := plain(c.rows[i][g])
			if c.anyRow && v != c.lastGroup {
				c.w.WriteByte('\n')
			}
			c.lastGroup = v
		}
		c.anyRow = true
		c.line(cells[i], widths, numeric, c.rows[i])
	}
	c.rows = c.rows[:0]
	return c.w.Flush()
}

// line writes one aligned line. Numeric columns are right-aligned; the last
// column is not padded.
func (c *columnsWriter) line(cells []string, widths []int, numeric []bool, row engine.Row) {
	for j, s := range cells {
		if j > 0 {
			c.w.WriteString(columnSep)
		}
		pad := widths[j] - utf8.RuneCountInString(s)
		right := numeric != nil && numeric[j]
		if right {
			c.w.WriteString(strings.Repeat(" ", pad))
		}
		if c.color && row != nil {
			s = colorize(c.cols[j], row[c.cols[j]], s)
		}
		c.w.WriteString(s)
		if !right && j < len(cells)-1 {
			c.w.WriteString(strings.Repeat(" ", pad))
		}
	}
	c.w.WriteByte('\n')
}

// sanitize replaces control characters (newlines in file names, escape
// sequences) so that one row stays one line and cannot drive the terminal.
func sanitize(s string) string {
	clean := true
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			clean = false
			break
		}
	}
	if clean && utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			b.WriteString(`\x`)
			b.WriteString(hex2(s[i]))
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || r == 0x7f:
			b.WriteString(`\x`)
			b.WriteString(hex2(byte(r)))
		case r >= 0x80 && r < 0xa0:
			b.WriteString(`\u00`)
			b.WriteString(hex2(byte(r)))
		default:
			b.WriteRune(r)
		}
		i += size
	}
	return b.String()
}

func hex2(c byte) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[c>>4], digits[c&15]})
}

// ANSI colors for kind, status and event columns.
const (
	ansiReset   = "\x1b[0m"
	ansiRed     = "\x1b[31m"
	ansiGreen   = "\x1b[32m"
	ansiYellow  = "\x1b[33m"
	ansiBlue    = "\x1b[1;34m"
	ansiMagenta = "\x1b[35m"
	ansiCyan    = "\x1b[36m"
	ansiBoldRed = "\x1b[1;31m"
	ansiBoldGrn = "\x1b[1;32m"
)

var colors = map[string]map[string]string{
	"kind": {
		"dir": ansiBlue, "symlink": ansiCyan, "fifo": ansiYellow, "socket": ansiMagenta,
		"chardev": ansiYellow, "blockdev": ansiYellow,
	},
	"status": {"live": ansiGreen, "deleted": ansiRed},
	"event": {
		"create": ansiGreen, "modify": ansiYellow, "attrib": ansiCyan, "delete": ansiRed,
		"move": ansiMagenta, "tree_offline": ansiBoldRed, "tree_online": ansiBoldGrn,
	},
}

func init() { colors["type"] = colors["kind"] }

// colorize wraps s in the color for the column's value, if any.
func colorize(col string, v any, s string) string {
	m, ok := colors[col]
	if !ok {
		return s
	}
	val, _ := v.(string)
	code, ok := m[val]
	if !ok {
		return s
	}
	return code + s + ansiReset
}

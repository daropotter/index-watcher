// Package output renders query result rows (docs/DESIGN.md §12).
//
// A Writer is created per response with New and receives the rows in order;
// Close flushes buffered output. Field values are formatted according to
// their type as reported by engine.FieldTypes (time, size, mode, bool, …),
// falling back to the Go type of the value for unknown fields.
package output

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/daropotter/index-watcher/internal/engine"
)

// Options control rendering.
type Options struct {
	Format     string   // default | table | json | ndjson | csv | tsv | tree | template ("" = default)
	Fields     []string // columns in order; empty = the keys of the rows
	Template   string   // text/template for Format "template"
	DateFormat string   // iso (default) | rfc3339 | rfc3339nano | unix | unixms | unixns | relative | date | strftime (contains '%') | Go layout
	SizeFormat string   // human (default) | iec | si | bytes
	ModeFormat string   // symbolic (default) | octal
	TZ         *time.Location
	NoHeader   bool      // csv/tsv/table: omit the header line
	Color      string    // auto (default) | always | never; default format only
	Now        time.Time // for relative dates; zero = time.Now()
	// GroupBy names a field whose value changes between groups of
	// consecutive rows (dupes: "group"). The default and table formats
	// print a blank line between groups; the field need not be one of
	// Fields (it is read from the rows). Other formats ignore it.
	GroupBy string
}

// Writer renders rows.
type Writer interface {
	Write(engine.Row) error
	Close(engine.Summary) error
}

// Formats lists supported formats.
var Formats = []string{"default", "table", "json", "ndjson", "csv", "tsv", "tree", "template"}

// Date, size and mode format names.
var (
	DateFormats = []string{"iso", "rfc3339", "rfc3339nano", "unix", "unixms", "unixns", "relative", "date"}
	SizeFormats = []string{"human", "iec", "si", "bytes"}
	ModeFormats = []string{"symbolic", "octal"}
	ColorModes  = []string{"auto", "always", "never"}
)

// Field type names (engine.FieldTypes).
const (
	typeString = "string"
	typeInt    = "int"
	typeSize   = "size"
	typeTime   = "time"
	typeBool   = "bool"
	typeEnum   = "enum"
	typeMode   = "mode"
	typeBase64 = "base64"
)

// New creates a writer for o.Format on w.
func New(w io.Writer, o Options) (Writer, error) {
	f, err := newFormatter(o)
	if err != nil {
		return nil, err
	}
	switch strings.ToLower(o.Format) {
	case "", "default":
		return newColumns(w, f, false, colorEnabled(o.Color, w)), nil
	case "table":
		return newColumns(w, f, true, false), nil
	case "json":
		return &jsonWriter{w: w, f: f, array: true}, nil
	case "ndjson":
		return &jsonWriter{w: w, f: f}, nil
	case "csv":
		return newCSV(w, f, o.NoHeader), nil
	case "tsv":
		return &tsvWriter{w: w, f: f, noHeader: o.NoHeader}, nil
	case "tree":
		if len(o.Fields) > 0 && !slices.Contains(f.fields, "path") {
			return nil, fmt.Errorf("output format tree needs the path field")
		}
		return &treeWriter{w: w, f: f}, nil
	case "template":
		return newTemplate(w, f, o.Template)
	}
	return nil, fmt.Errorf("unknown output format %q (known: %s)", o.Format, strings.Join(Formats, ", "))
}

// formatter turns raw row values into strings and JSON values.
type formatter struct {
	o      Options
	fields []string // configured fields (lowercase); nil = derive from rows
	types  map[string]string
	loc    *time.Location
	now    time.Time

	dateSet, sizeSet, modeSet bool
	dateFmt, sizeFmt, modeFmt string
}

func newFormatter(o Options) (*formatter, error) {
	f := &formatter{o: o, types: engine.FieldTypes(), loc: o.TZ, now: o.Now}
	if f.loc == nil {
		f.loc = time.Local
	}
	if f.now.IsZero() {
		f.now = time.Now()
	}
	for _, name := range o.Fields {
		name = strings.ToLower(strings.TrimSpace(name))
		if name != "" && !slices.Contains(f.fields, name) {
			f.fields = append(f.fields, name)
		}
	}

	f.dateSet = o.DateFormat != ""
	f.dateFmt = o.DateFormat
	if !f.dateSet {
		f.dateFmt = "iso"
	}
	if l := strings.ToLower(f.dateFmt); slices.Contains(DateFormats, l) {
		f.dateFmt = l
	} else if !strings.Contains(f.dateFmt, "%") && !looksLikeLayout(f.dateFmt) {
		return nil, fmt.Errorf("unknown date format %q (known: %s, a strftime pattern with %%, or a Go layout)",
			o.DateFormat, strings.Join(DateFormats, ", "))
	}

	f.sizeSet = o.SizeFormat != ""
	f.sizeFmt = strings.ToLower(o.SizeFormat)
	if !f.sizeSet {
		f.sizeFmt = "human"
	}
	if !slices.Contains(SizeFormats, f.sizeFmt) {
		return nil, fmt.Errorf("unknown size format %q (known: %s)", o.SizeFormat, strings.Join(SizeFormats, ", "))
	}

	f.modeSet = o.ModeFormat != ""
	f.modeFmt = strings.ToLower(o.ModeFormat)
	if !f.modeSet {
		f.modeFmt = "symbolic"
	}
	if !slices.Contains(ModeFormats, f.modeFmt) {
		return nil, fmt.Errorf("unknown mode format %q (known: %s)", o.ModeFormat, strings.Join(ModeFormats, ", "))
	}

	if c := strings.ToLower(o.Color); c != "" && !slices.Contains(ColorModes, c) {
		return nil, fmt.Errorf("unknown color mode %q (known: %s)", o.Color, strings.Join(ColorModes, ", "))
	}
	return f, nil
}

// looksLikeLayout reports whether s contains a Go reference-time element.
func looksLikeLayout(s string) bool {
	for _, el := range []string{"2006", "06", "01", "Jan", "02", "_2", "15", "03", "04", "05", "Mon", "MST", "-07", "Z07"} {
		if strings.Contains(s, el) {
			return true
		}
	}
	return false
}

// columnsFor returns the configured fields, or else the union of the keys
// of the given rows: "key" and "value" first (status rows), then the others
// alphabetically, with "path" last.
func (f *formatter) columnsFor(rows []engine.Row) []string {
	if f.fields != nil {
		return f.fields
	}
	seen := map[string]bool{}
	var keys []string
	for _, r := range rows {
		for k := range r {
			if !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
	}
	slices.SortFunc(keys, func(a, b string) int {
		ra, rb := keyRank(a), keyRank(b)
		if ra != rb {
			return ra - rb
		}
		return strings.Compare(a, b)
	})
	return keys
}

func keyRank(k string) int {
	switch k {
	case "key":
		return 0
	case "value":
		return 1
	case "path":
		return 3
	}
	return 2
}

// typeOf returns the type name of a field, inferring it from v if unknown.
func (f *formatter) typeOf(field string, v any) string {
	if t, ok := f.types[field]; ok {
		return t
	}
	switch v.(type) {
	case bool:
		return typeBool
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, json.Number:
		return typeInt
	}
	return typeString
}

// toInt64 converts numeric values (including JSON-decoded ones) to int64.
func toInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case int32:
		return int64(x), true
	case int16:
		return int64(x), true
	case int8:
		return int64(x), true
	case uint:
		return int64(x), true
	case uint8:
		return int64(x), true
	case uint16:
		return int64(x), true
	case uint32:
		return int64(x), true
	case uint64:
		if x > math.MaxInt64 {
			return 0, false
		}
		return int64(x), true
	case float64:
		if x != math.Trunc(x) || math.IsInf(x, 0) || math.IsNaN(x) {
			return 0, false
		}
		return int64(x), true
	case float32:
		return toInt64(float64(x))
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	case string:
		n, err := strconv.ParseInt(x, 10, 64)
		return n, err == nil
	}
	return 0, false
}

// plain renders a value without type-specific formatting.
func plain(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(x), 'f', -1, 32)
	case []byte:
		return string(x)
	}
	if n, ok := toInt64(v); ok {
		return strconv.FormatInt(n, 10)
	}
	return fmt.Sprint(v)
}

// text formats one value for the text formats; nilText is used for nil.
func (f *formatter) text(field string, v any, nilText string) string {
	if v == nil {
		return nilText
	}
	switch f.typeOf(field, v) {
	case typeTime:
		if ns, ok := toInt64(v); ok {
			return f.formatTime(ns)
		}
	case typeSize:
		if n, ok := toInt64(v); ok {
			return f.formatSize(n)
		}
	case typeMode:
		if n, ok := toInt64(v); ok {
			return f.formatMode(n)
		}
	case typeBase64:
		if s, ok := v.(string); ok {
			return fmt.Sprintf("<%d bytes>", base64Len(s))
		}
	case typeBool:
		if b, ok := v.(bool); ok {
			return strconv.FormatBool(b)
		}
		if n, ok := toInt64(v); ok {
			return strconv.FormatBool(n != 0)
		}
	}
	return plain(v)
}

// base64Len returns the decoded length of standard base64 text.
func base64Len(s string) int {
	n := len(s) / 4 * 3
	switch {
	case strings.HasSuffix(s, "=="):
		n -= 2
	case strings.HasSuffix(s, "="):
		n--
	}
	return n
}

// jsonValue returns the machine value of a field for json/ndjson: numbers
// for sizes, modes and integers, RFC 3339 strings (UTC) for times, unless a
// format was requested explicitly.
func (f *formatter) jsonValue(field string, v any) any {
	if v == nil {
		return nil
	}
	switch f.typeOf(field, v) {
	case typeTime:
		ns, ok := toInt64(v)
		if !ok {
			return plain(v)
		}
		if !f.dateSet {
			return time.Unix(0, ns).UTC().Format(time.RFC3339Nano)
		}
		switch f.dateFmt {
		case "unix", "unixms", "unixns":
			n, _ := strconv.ParseInt(f.formatTime(ns), 10, 64)
			return n
		}
		return f.formatTime(ns)
	case typeSize:
		n, ok := toInt64(v)
		if !ok {
			return plain(v)
		}
		if !f.sizeSet || f.sizeFmt == "bytes" {
			return n
		}
		return f.formatSize(n)
	case typeMode:
		n, ok := toInt64(v)
		if !ok {
			return plain(v)
		}
		if !f.modeSet {
			return n
		}
		return f.formatMode(n)
	case typeInt:
		if n, ok := toInt64(v); ok {
			return n
		}
	case typeBool:
		if b, ok := v.(bool); ok {
			return b
		}
		if n, ok := toInt64(v); ok {
			return n != 0
		}
	}
	return v
}

// rowColumns returns the columns to render for one row in formats that do
// not need a fixed column set (json, ndjson, template).
func (f *formatter) rowColumns(r engine.Row) []string {
	if f.fields != nil {
		return f.fields
	}
	return f.columnsFor([]engine.Row{r})
}

// isNumeric reports whether a column is right-aligned in column output.
func (f *formatter) isNumeric(field string, rows []engine.Row) bool {
	t, ok := f.types[field]
	if !ok {
		for _, r := range rows {
			if v := r[field]; v != nil {
				t = f.typeOf(field, v)
				break
			}
		}
	}
	return t == typeSize || t == typeInt
}

// colorEnabled resolves the color mode for w.
func colorEnabled(mode string, w io.Writer) bool {
	switch strings.ToLower(mode) {
	case "always":
		return true
	case "never":
		return false
	}
	if _, ok := os.LookupEnv("NO_COLOR"); ok {
		return false
	}
	if os.Getenv("TERM") == "dumb" {
		return false
	}
	file, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := file.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// cloneRow copies a row (buffered writers must not keep caller maps that
// may be reused).
func cloneRow(r engine.Row) engine.Row { return maps.Clone(r) }

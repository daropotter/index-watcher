package output

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strings"
	"text/template"

	"github.com/daropotter/index-watcher/internal/engine"
)

// templateWriter executes a text/template per row. The data is a map with
// every field as its formatted string (nil = "") plus "raw", the map of raw
// values (times as unix nanoseconds). Functions: size, date, json, upper,
// lower. A newline is appended after each row unless the template ends
// with one.
type templateWriter struct {
	w       *bufio.Writer
	f       *formatter
	t       *template.Template
	newline bool
	buf     bytes.Buffer
}

func newTemplate(w io.Writer, f *formatter, text string) (*templateWriter, error) {
	if text == "" {
		return nil, fmt.Errorf("output format template needs a template")
	}
	funcs := template.FuncMap{
		"size": func(v any) string {
			if n, ok := toInt64(v); ok {
				return f.formatSize(n)
			}
			return plain(v)
		},
		"date": func(v any) string {
			if n, ok := toInt64(v); ok {
				return f.formatTime(n)
			}
			return plain(v)
		},
		"json": func(v any) (string, error) {
			var b bytes.Buffer
			if err := encodeJSON(&b, v); err != nil {
				return "", err
			}
			return b.String(), nil
		},
		"upper": strings.ToUpper,
		"lower": strings.ToLower,
	}
	t, err := template.New("row").Option("missingkey=error").Funcs(funcs).Parse(text)
	if err != nil {
		return nil, fmt.Errorf("invalid template: %w", err)
	}
	return &templateWriter{w: bufio.NewWriter(w), f: f, t: t, newline: !strings.HasSuffix(text, "\n")}, nil
}

func (t *templateWriter) Write(r engine.Row) error {
	data := make(map[string]any, len(r)+1)
	raw := make(map[string]any, len(r))
	// Every field of the row is available, plus configured fields the row
	// lacks (as empty values).
	for col, v := range r {
		data[col] = t.f.text(col, v, "")
		raw[col] = v
	}
	for _, col := range t.f.fields {
		if _, ok := r[col]; !ok {
			data[col] = ""
			raw[col] = nil
		}
	}
	data["raw"] = raw
	t.buf.Reset()
	if err := t.t.Execute(&t.buf, data); err != nil {
		return fmt.Errorf("template: %w", err)
	}
	if t.newline {
		t.buf.WriteByte('\n')
	}
	if _, err := t.w.Write(t.buf.Bytes()); err != nil {
		return err
	}
	if t.w.Buffered() > 32<<10 {
		return t.w.Flush()
	}
	return nil
}

func (t *templateWriter) Close(engine.Summary) error { return t.w.Flush() }

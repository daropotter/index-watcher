package output

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/daropotter/index-watcher/internal/engine"
)

// jsonWriter implements json (one array) and ndjson (one object per line).
// Object keys keep the column order.
type jsonWriter struct {
	w     io.Writer
	f     *formatter
	array bool
	n     int
	buf   bytes.Buffer
}

func (j *jsonWriter) Write(r engine.Row) error {
	j.buf.Reset()
	switch {
	case !j.array:
	case j.n == 0:
		j.buf.WriteString("[\n")
	default:
		j.buf.WriteString(",\n")
	}
	if err := j.f.writeObject(&j.buf, r); err != nil {
		return err
	}
	if !j.array {
		j.buf.WriteByte('\n')
	}
	j.n++
	_, err := j.w.Write(j.buf.Bytes())
	return err
}

func (j *jsonWriter) Close(engine.Summary) error {
	if !j.array {
		return nil
	}
	s := "\n]\n"
	if j.n == 0 {
		s = "[]\n"
	}
	_, err := io.WriteString(j.w, s)
	return err
}

// writeObject encodes a row as a JSON object in column order.
func (f *formatter) writeObject(b *bytes.Buffer, r engine.Row) error {
	b.WriteByte('{')
	for i, col := range f.rowColumns(r) {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(col)
		b.Write(k)
		b.WriteByte(':')
		if err := encodeJSON(b, f.jsonValue(col, r[col])); err != nil {
			return fmt.Errorf("field %s: %w", col, err)
		}
	}
	b.WriteByte('}')
	return nil
}

// encodeJSON writes v without HTML escaping and without a trailing newline.
func encodeJSON(b *bytes.Buffer, v any) error {
	var tmp bytes.Buffer
	enc := json.NewEncoder(&tmp)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	b.Write(bytes.TrimRight(tmp.Bytes(), "\n"))
	return nil
}

// csvWriter implements RFC 4180 CSV with an optional header.
type csvWriter struct {
	cw       *csv.Writer
	f        *formatter
	noHeader bool
	cols     []string
}

func newCSV(w io.Writer, f *formatter, noHeader bool) *csvWriter {
	cw := csv.NewWriter(w)
	cw.UseCRLF = false
	return &csvWriter{cw: cw, f: f, noHeader: noHeader}
}

func (c *csvWriter) start(r engine.Row) error {
	if c.cols != nil {
		return nil
	}
	if r == nil {
		c.cols = c.f.columnsFor(nil)
	} else {
		c.cols = c.f.columnsFor([]engine.Row{r})
	}
	if c.noHeader || len(c.cols) == 0 {
		return nil
	}
	return c.cw.Write(c.cols)
}

func (c *csvWriter) Write(r engine.Row) error {
	if err := c.start(r); err != nil {
		return err
	}
	rec := make([]string, len(c.cols))
	for i, col := range c.cols {
		rec[i] = c.f.text(col, r[col], "")
	}
	if err := c.cw.Write(rec); err != nil {
		return err
	}
	return nil
}

func (c *csvWriter) Close(engine.Summary) error {
	if c.cols == nil && c.f.fields != nil {
		if err := c.start(nil); err != nil {
			return err
		}
	}
	c.cw.Flush()
	return c.cw.Error()
}

// tsvWriter writes tab-separated values; tabs, newlines, carriage returns
// and backslashes inside values are escaped as \t, \n, \r and \\.
type tsvWriter struct {
	w        io.Writer
	bw       *bufio.Writer
	f        *formatter
	noHeader bool
	cols     []string
}

var tsvEscaper = strings.NewReplacer("\\", `\\`, "\t", `\t`, "\n", `\n`, "\r", `\r`)

func (t *tsvWriter) start(r engine.Row) {
	if t.bw == nil {
		t.bw = bufio.NewWriter(t.w)
	}
	if t.cols != nil {
		return
	}
	if r == nil {
		t.cols = t.f.columnsFor(nil)
	} else {
		t.cols = t.f.columnsFor([]engine.Row{r})
	}
	if !t.noHeader && len(t.cols) > 0 {
		t.line(t.cols)
	}
}

func (t *tsvWriter) line(vals []string) {
	for i, v := range vals {
		if i > 0 {
			t.bw.WriteByte('\t')
		}
		t.bw.WriteString(tsvEscaper.Replace(v))
	}
	t.bw.WriteByte('\n')
}

func (t *tsvWriter) Write(r engine.Row) error {
	t.start(r)
	rec := make([]string, len(t.cols))
	for i, col := range t.cols {
		rec[i] = t.f.text(col, r[col], "")
	}
	t.line(rec)
	if t.bw.Buffered() > 32<<10 {
		return t.bw.Flush()
	}
	return nil
}

func (t *tsvWriter) Close(engine.Summary) error {
	if t.cols == nil && t.f.fields != nil {
		t.start(nil)
	}
	if t.bw == nil {
		return nil
	}
	return t.bw.Flush()
}

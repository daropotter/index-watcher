package output

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/daropotter/index-watcher/internal/engine"
)

var (
	base = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	now  = base.Add(3 * time.Hour)
)

func ts(d time.Duration) int64 { return base.Add(d).UnixNano() }

func sampleRows() []engine.Row {
	return []engine.Row{
		{"path": "/data/a.txt", "size": int64(512), "modified": ts(0), "mode": int64(0o100644), "kind": "file", "hash": "abc"},
		{"path": "/data/sub", "size": int64(1258291), "modified": ts(time.Hour), "mode": int64(0o40755), "kind": "dir", "hash": nil},
		{"path": "/data/sub/b, c.txt", "size": int64(0), "modified": ts(12 * time.Hour), "mode": int64(0o104755), "kind": "file", "hash": "def"},
	}
}

var sampleFields = []string{"kind", "mode", "size", "modified", "hash", "path"}

func render(t *testing.T, o Options, rows []engine.Row) string {
	t.Helper()
	if o.TZ == nil {
		o.TZ = time.UTC
	}
	if o.Now.IsZero() {
		o.Now = now
	}
	var b bytes.Buffer
	w, err := New(&b, o)
	if err != nil {
		t.Fatalf("New(%+v): %v", o, err)
	}
	for _, r := range rows {
		if err := w.Write(r); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	if err := w.Close(engine.Summary{Count: len(rows)}); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return b.String()
}

func golden(t *testing.T, name, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s mismatch\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

func TestDefault(t *testing.T) {
	got := render(t, Options{Fields: sampleFields}, sampleRows())
	golden(t, "default", got, ""+
		"file  -rw-r--r--    512 B  2026-06-01 12:00:00  abc  /data/a.txt\n"+
		"dir   drwxr-xr-x  1.2 MiB  2026-06-01 13:00:00  -    /data/sub\n"+
		"file  -rwsr-xr-x      0 B  2026-06-02 00:00:00  def  /data/sub/b, c.txt\n")
	if got := render(t, Options{Fields: sampleFields}, nil); got != "" {
		t.Errorf("empty default output %q", got)
	}
}

func TestDefaultBlocks(t *testing.T) {
	var rows []engine.Row
	for i := range blockSize + 50 {
		name := "f"
		if i >= blockSize {
			name = "a-much-longer-name"
		}
		rows = append(rows, engine.Row{"name": name, "size": int64(i)})
	}
	out := render(t, Options{Fields: []string{"name", "size"}, SizeFormat: "bytes"}, rows)
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != blockSize+50 {
		t.Fatalf("%d lines", len(lines))
	}
	// The first block is aligned on its own: the wider names of the second
	// block do not pad it.
	if lines[0] != "f    0" || lines[blockSize-1] != "f  199" {
		t.Errorf("first block: %q / %q", lines[0], lines[blockSize-1])
	}
	if lines[blockSize] != "a-much-longer-name  200" {
		t.Errorf("second block: %q", lines[blockSize])
	}
}

func TestTable(t *testing.T) {
	got := render(t, Options{Format: "table", Fields: []string{"kind", "size", "path"}}, sampleRows())
	golden(t, "table", got, ""+
		"KIND     SIZE  PATH\n"+
		"----  -------  ------------------\n"+
		"file    512 B  /data/a.txt\n"+
		"dir   1.2 MiB  /data/sub\n"+
		"file      0 B  /data/sub/b, c.txt\n")
	got = render(t, Options{Format: "table", Fields: []string{"kind", "path"}}, nil)
	golden(t, "empty table", got, "KIND  PATH\n----  ----\n")
	got = render(t, Options{Format: "table", Fields: []string{"kind"}, NoHeader: true}, sampleRows()[:1])
	golden(t, "table without header", got, "file\n")
}

func TestJSON(t *testing.T) {
	got := render(t, Options{Format: "json", Fields: sampleFields}, sampleRows()[:2])
	golden(t, "json", got, ""+
		"[\n"+
		`{"kind":"file","mode":33188,"size":512,"modified":"2026-06-01T12:00:00Z","hash":"abc","path":"/data/a.txt"}`+",\n"+
		`{"kind":"dir","mode":16877,"size":1258291,"modified":"2026-06-01T13:00:00Z","hash":null,"path":"/data/sub"}`+"\n"+
		"]\n")
	var decoded []map[string]any
	if err := json.Unmarshal([]byte(got), &decoded); err != nil || len(decoded) != 2 {
		t.Errorf("invalid JSON: %v", err)
	}

	got = render(t, Options{Format: "json", Fields: []string{"size", "modified", "mode"}, DateFormat: "unix", SizeFormat: "human", ModeFormat: "octal"}, sampleRows()[:1])
	golden(t, "json formats", got, "[\n"+`{"size":"512 B","modified":1780315200,"mode":"0644"}`+"\n]\n")

	got = render(t, Options{Format: "json", Fields: []string{"modified"}, DateFormat: "iso", TZ: time.FixedZone("X", 3600)}, sampleRows()[:1])
	golden(t, "json iso", got, "[\n"+`{"modified":"2026-06-01 13:00:00"}`+"\n]\n")

	golden(t, "empty json", render(t, Options{Format: "json"}, nil), "[]\n")

	got = render(t, Options{Format: "json"}, []engine.Row{{"key": "hash_algo", "value": "a<b>"}})
	golden(t, "json without fields", got, "[\n"+`{"key":"hash_algo","value":"a<b>"}`+"\n]\n")
}

func TestNDJSON(t *testing.T) {
	got := render(t, Options{Format: "ndjson", Fields: []string{"path", "size"}}, sampleRows())
	golden(t, "ndjson", got, ""+
		`{"path":"/data/a.txt","size":512}`+"\n"+
		`{"path":"/data/sub","size":1258291}`+"\n"+
		`{"path":"/data/sub/b, c.txt","size":0}`+"\n")
	golden(t, "empty ndjson", render(t, Options{Format: "ndjson"}, nil), "")
}

func TestCSV(t *testing.T) {
	got := render(t, Options{Format: "csv", Fields: []string{"path", "size", "hash", "modified"}, SizeFormat: "bytes"}, sampleRows())
	golden(t, "csv", got, ""+
		"path,size,hash,modified\n"+
		"/data/a.txt,512,abc,2026-06-01 12:00:00\n"+
		"/data/sub,1258291,,2026-06-01 13:00:00\n"+
		"\"/data/sub/b, c.txt\",0,def,2026-06-02 00:00:00\n")
	got = render(t, Options{Format: "csv", Fields: []string{"path"}, NoHeader: true}, []engine.Row{{"path": "say \"hi\"\nthere"}})
	golden(t, "csv quoting", got, "\"say \"\"hi\"\"\nthere\"\n")
	golden(t, "empty csv", render(t, Options{Format: "csv", Fields: []string{"a", "b"}}, nil), "a,b\n")
}

func TestTSV(t *testing.T) {
	rows := []engine.Row{{"path": "/x/tab\there", "size": int64(2048), "hash": nil}, {"path": "/x/nl\nback\\slash", "size": int64(1), "hash": "h"}}
	got := render(t, Options{Format: "tsv", Fields: []string{"path", "size", "hash"}}, rows)
	golden(t, "tsv", got, ""+
		"path\tsize\thash\n"+
		"/x/tab\\there\t2.0 KiB\t\n"+
		"/x/nl\\nback\\\\slash\t1 B\th\n")
	got = render(t, Options{Format: "tsv", Fields: []string{"path"}, NoHeader: true}, rows[:1])
	golden(t, "tsv no header", got, "/x/tab\\there\n")
}

func TestTree(t *testing.T) {
	rows := []engine.Row{
		{"path": "/data", "size": int64(4096)},
		{"path": "/data/b.txt", "size": int64(10)},
		{"path": "/data/sub/deep/x.txt", "size": int64(1)},
		{"path": "/data/sub/deep/y.txt", "size": int64(2)},
		{"path": "/data/a.txt", "size": int64(20)},
		{"path": "/other/tree/z", "size": nil},
	}
	got := render(t, Options{Format: "tree", Fields: []string{"path", "size"}}, rows)
	golden(t, "tree", got, ""+
		"/data  4.0 KiB\n"+
		"├── b.txt  10 B\n"+
		"├── sub/deep\n"+
		"│   ├── x.txt  1 B\n"+
		"│   └── y.txt  2 B\n"+
		"└── a.txt  20 B\n"+
		"/other/tree/z  -\n")

	// A common directory without its own row becomes the root.
	got = render(t, Options{Format: "tree", Fields: []string{"path"}}, []engine.Row{{"path": "/a/b/c"}, {"path": "/a/b/d/e"}})
	golden(t, "common root", got, "/a/b\n├── c\n└── d/e\n")

	if _, err := New(&bytes.Buffer{}, Options{Format: "tree", Fields: []string{"size"}}); err == nil {
		t.Error("tree without path field accepted")
	}
	golden(t, "empty tree", render(t, Options{Format: "tree"}, nil), "")
}

// Rows with a null path (a move out of the observed trees, DESIGN §7.4)
// are listed under "(no path)" after the tree instead of failing the whole
// output.
func TestTreeRowsWithoutPath(t *testing.T) {
	rows := []engine.Row{
		{"event": "create", "path": "/srv/data/a.bin", "old_path": nil},
		{"event": "move", "path": nil, "old_path": "/srv/data/a.bin"},
		{"event": "delete", "path": "", "old_path": nil},
	}
	got := render(t, Options{Format: "tree", Fields: []string{"event", "path", "old_path"}}, rows)
	golden(t, "tree with null paths", got, ""+
		"/srv/data/a.bin  create  -\n"+
		"(no path)  move  /srv/data/a.bin\n"+
		"(no path)  delete  -\n")
}

// GroupBy separates groups of rows with a blank line in the default and
// table formats, also across the default format's blocks and when the
// group field is not a column; other formats ignore it.
func TestGroupBySeparatesGroups(t *testing.T) {
	var rows []engine.Row
	for i := range blockSize + 2 {
		// Groups of 1, then blockSize-1, then 2: one boundary falls on the
		// block border.
		g := int64(1)
		switch {
		case i >= blockSize:
			g = 3
		case i >= 1:
			g = 2
		}
		rows = append(rows, engine.Row{"group": g, "path": fmt.Sprintf("/p%d", i)})
	}
	got := render(t, Options{Fields: []string{"path"}, GroupBy: "group"}, rows)
	var want strings.Builder
	for i := range blockSize + 2 {
		if i == 1 || i == blockSize {
			want.WriteString("\n")
		}
		fmt.Fprintf(&want, "/p%d\n", i)
	}
	golden(t, "default grouped", got, want.String())

	small := []engine.Row{{"group": int64(1), "path": "/a"}, {"group": int64(1), "path": "/b"}, {"group": int64(2), "path": "/c"}}
	golden(t, "table grouped", render(t, Options{Format: "table", Fields: []string{"group", "path"}, GroupBy: "group"}, small), ""+
		"GROUP  PATH\n"+
		"-----  ----\n"+
		"1      /a\n"+
		"1      /b\n"+
		"\n"+
		"2      /c\n")
	golden(t, "csv ignores GroupBy", render(t, Options{Format: "csv", Fields: []string{"path"}, GroupBy: "group", NoHeader: true}, small),
		"/a\n/b\n/c\n")
}

func TestTemplate(t *testing.T) {
	got := render(t, Options{Format: "template", Fields: []string{"path", "size"},
		Template: `{{.path}} {{.size}} {{size .raw.size}} {{upper .kind}} {{json .raw.hash}} {{date .raw.modified}} {{.hash}}`}, sampleRows()[:2])
	golden(t, "template", got, ""+
		"/data/a.txt 512 B 512 B FILE \"abc\" 2026-06-01 12:00:00 abc\n"+
		"/data/sub 1.2 MiB 1.2 MiB DIR null 2026-06-01 13:00:00 \n")
	got = render(t, Options{Format: "template", Template: "{{.path}}\n"}, sampleRows()[:1])
	golden(t, "template newline", got, "/data/a.txt\n")

	if _, err := New(&bytes.Buffer{}, Options{Format: "template"}); err == nil {
		t.Error("empty template accepted")
	}
	if _, err := New(&bytes.Buffer{}, Options{Format: "template", Template: "{{.path"}); err == nil {
		t.Error("invalid template accepted")
	}
	w, _ := New(&bytes.Buffer{}, Options{Format: "template", Template: "{{.nosuchfield}}"})
	if err := w.Write(engine.Row{"path": "/x"}); err == nil {
		t.Error("missing field not reported")
	}
}

func TestDateFormats(t *testing.T) {
	v := ts(90*time.Minute + 1234567*time.Nanosecond) // 2026-06-01 13:30:00.001234567 UTC
	for _, tc := range []struct{ format, want string }{
		{"", "2026-06-01 13:30:00"},
		{"iso", "2026-06-01 13:30:00"},
		{"rfc3339", "2026-06-01T13:30:00Z"},
		{"RFC3339Nano", "2026-06-01T13:30:00.001234567Z"},
		{"unix", "1780320600"},
		{"unixms", "1780320600001"},
		{"unixns", "1780320600001234567"},
		{"relative", "1h ago"},
		{"date", "2026-06-01"},
		{"%Y/%m/%d %H:%M:%S.%L %a %A %b %B %j %y %e %I%p %u %w %Z %z %s %F %T %R %%", "2026/06/01 13:30:00.001 Mon Monday Jun June 152 26  1 01PM 1 1 UTC +0000 1780320600 2026-06-01 13:30:00 13:30 %"},
		{"%N %k %l %P %q", "001234567 13  1 pm %q"},
		{"Jan 2 15:04", "Jun 1 13:30"},
	} {
		got := render(t, Options{Fields: []string{"modified"}, DateFormat: tc.format}, []engine.Row{{"modified": v}})
		if got != tc.want+"\n" {
			t.Errorf("%q: got %q, want %q", tc.format, got, tc.want)
		}
	}
	got := render(t, Options{Fields: []string{"modified"}, TZ: time.FixedZone("CEST", 2*3600)}, []engine.Row{{"modified": v}})
	golden(t, "tz", got, "2026-06-01 15:30:00\n")
	if _, err := New(&bytes.Buffer{}, Options{DateFormat: "bogus"}); err == nil {
		t.Error("unknown date format accepted")
	}
}

func TestRelative(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{0, "just now"}, {30 * time.Second, "30s ago"}, {5 * time.Minute, "5m ago"}, {3 * time.Hour, "3h ago"},
		{50 * time.Hour, "2d ago"}, {-48 * time.Hour, "in 2d"}, {800 * 24 * time.Hour, "2y ago"}, {-90 * time.Second, "in 1m"},
	} {
		if got := Relative(now.Add(-tc.d), now); got != tc.want {
			t.Errorf("%v: %q, want %q", tc.d, got, tc.want)
		}
	}
}

func TestSizeFormats(t *testing.T) {
	for _, tc := range []struct {
		n                    int64
		human, si, bytesForm string
	}{
		{0, "0 B", "0 B", "0"},
		{512, "512 B", "512 B", "512"},
		{1023, "1023 B", "1.0 kB", "1023"},
		{1024, "1.0 KiB", "1.0 kB", "1024"},
		{1536, "1.5 KiB", "1.5 kB", "1536"},
		{10*1024*1024 - 1, "10 MiB", "10 MB", "10485759"},
		{1024*1024 - 1, "1.0 MiB", "1.0 MB", "1048575"},
		{1_000_000_000_000, "931 GiB", "1.0 TB", "1000000000000"},
		{-2048, "-2.0 KiB", "-2.0 kB", "-2048"},
	} {
		for format, want := range map[string]string{"human": tc.human, "iec": tc.human, "si": tc.si, "bytes": tc.bytesForm} {
			got := render(t, Options{Fields: []string{"size"}, SizeFormat: format}, []engine.Row{{"size": tc.n}})
			if got != want+"\n" {
				t.Errorf("%d %s: got %q, want %q", tc.n, format, got, want)
			}
		}
	}
	if _, err := New(&bytes.Buffer{}, Options{SizeFormat: "huge"}); err == nil {
		t.Error("unknown size format accepted")
	}
}

func TestModeFormats(t *testing.T) {
	rows := []engine.Row{{"mode": int64(0o41777)}, {"mode": int64(0o120777)}, {"mode": int64(0o102644)}}
	golden(t, "symbolic", render(t, Options{Fields: []string{"mode"}}, rows), "drwxrwxrwt\nlrwxrwxrwx\n-rw-r-Sr--\n")
	golden(t, "octal", render(t, Options{Fields: []string{"mode"}, ModeFormat: "octal"}, rows), "1777\n0777\n2644\n")
	if _, err := New(&bytes.Buffer{}, Options{ModeFormat: "hex"}); err == nil {
		t.Error("unknown mode format accepted")
	}
}

func TestColor(t *testing.T) {
	rows := []engine.Row{{"kind": "dir", "event": "delete", "status": "live", "path": "/x"}, {"kind": "file", "event": "bogus", "status": "deleted", "path": "/y"}}
	fields := []string{"kind", "event", "status", "path"}
	got := render(t, Options{Fields: fields, Color: "always"}, rows)
	golden(t, "color", got, ""+
		ansiBlue+"dir"+ansiReset+"   "+ansiRed+"delete"+ansiReset+"  "+ansiGreen+"live"+ansiReset+"     /x\n"+
		"file  bogus   "+ansiRed+"deleted"+ansiReset+"  /y\n")
	for _, mode := range []string{"never", "auto", ""} {
		if got := render(t, Options{Fields: fields, Color: mode}, rows); strings.Contains(got, "\x1b") {
			t.Errorf("color %q: %q", mode, got)
		}
	}
	if got := render(t, Options{Format: "table", Fields: fields, Color: "always"}, rows); strings.Contains(got, "\x1b") {
		t.Errorf("table output colored: %q", got)
	}
	if _, err := New(&bytes.Buffer{}, Options{Color: "rainbow"}); err == nil {
		t.Error("unknown color mode accepted")
	}
}

func TestThumbnailDataNotPrinted(t *testing.T) {
	rows := []engine.Row{{"path": "/p.jpg", "mime": "image/jpeg", "width": int64(4), "height": int64(3), "data": "/9j/2Q=="}}
	fields := []string{"path", "mime", "width", "height", "data"}
	for _, format := range []string{"default", "table", "csv", "tsv", "tree"} {
		got := render(t, Options{Format: format, Fields: fields}, rows)
		if strings.Contains(got, "/9j/") || !strings.Contains(got, "<4 bytes>") {
			t.Errorf("%s: %q", format, got)
		}
	}
	got := render(t, Options{Format: "ndjson", Fields: fields}, rows)
	golden(t, "ndjson thumb", got, `{"path":"/p.jpg","mime":"image/jpeg","width":4,"height":3,"data":"/9j/2Q=="}`+"\n")
}

func TestDecodedNumbers(t *testing.T) {
	// Rows decoded from JSON may carry float64 or json.Number values.
	rows := []engine.Row{{"size": float64(2048), "modified": json.Number(fmt.Sprint(ts(0))), "uid": float64(1000), "thumb": true}}
	got := render(t, Options{Fields: []string{"size", "modified", "uid", "thumb"}}, rows)
	golden(t, "decoded text", got, "2.0 KiB  2026-06-01 12:00:00  1000  true\n")
	got = render(t, Options{Format: "ndjson", Fields: []string{"size", "modified", "uid", "thumb"}}, rows)
	golden(t, "decoded json", got, `{"size":2048,"modified":"2026-06-01T12:00:00Z","uid":1000,"thumb":true}`+"\n")
}

func TestUnknownFieldsInferred(t *testing.T) {
	rows := []engine.Row{{"key": "uptime", "value": "1h", "extra": int64(5), "path": "/p"}}
	got := render(t, Options{Format: "table"}, rows)
	golden(t, "inferred columns", got, "KEY     VALUE  EXTRA  PATH\n------  -----  -----  ----\nuptime  1h         5  /p\n")
	golden(t, "missing field", render(t, Options{Fields: []string{"key", "nope"}}, rows), "uptime  -\n")
}

func TestSanitize(t *testing.T) {
	rows := []engine.Row{{"path": "/evil\n\x1b[31mname\x7f\xff"}}
	got := render(t, Options{Fields: []string{"path"}}, rows)
	golden(t, "sanitized", got, "/evil\\n\\x1b[31mname\\x7f\\xff\n")
}

func TestUnknownFormat(t *testing.T) {
	if _, err := New(&bytes.Buffer{}, Options{Format: "xml"}); err == nil || !strings.Contains(err.Error(), "ndjson") {
		t.Errorf("err = %v", err)
	}
	for _, f := range Formats {
		o := Options{Format: f, Template: "{{.path}}"}
		if _, err := New(&bytes.Buffer{}, o); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

package query

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/daropotter/index-watcher/internal/model"
)

var testFields = map[string]Field{
	"name":     {Name: "name", Type: String, Column: "name"},
	"ext":      {Name: "ext", Type: String, Column: "iw_ext(name)"},
	"size":     {Name: "size", Type: SizeT, Column: "size"},
	"mode":     {Name: "mode", Type: Mode, Column: "mode"},
	"perms":    {Name: "perms", Type: String, Column: "iw_perms(mode)"},
	"uid":      {Name: "uid", Type: Int, Column: "uid"},
	"gid":      {Name: "gid", Type: Int, Column: "gid"},
	"user":     {Name: "user", Type: String, Column: "iw_user(uid)"},
	"group":    {Name: "group", Type: String, Column: "iw_group(gid)"},
	"modified": {Name: "modified", Type: Time, Column: "mtime"},
	"deleted":  {Name: "deleted", Type: Time, Column: "deleted"},
	"kind": {Name: "kind", Type: Enum, Column: "kind",
		Values:  []string{"file", "dir", "symlink"},
		Aliases: map[string]string{"f": "file", "d": "dir", "l": "symlink"}},
	"thumb":  {Name: "thumb", Type: Bool, Column: "(thumb_id IS NOT NULL)", Content: true},
	"change": {Name: "change", Type: String, Column: "iw_change(mask)"},
}

var testNow = time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

func ns(s string) int64 {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return t.UnixNano()
}

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	if err := Register(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec(`CREATE TABLE t (name TEXT, size INTEGER, mode INTEGER, uid INTEGER, gid INTEGER,
		mtime INTEGER, deleted INTEGER, kind TEXT, thumb_id INTEGER, mask INTEGER)`)
	if err != nil {
		t.Fatal(err)
	}
	rows := []struct {
		name     string
		size     int64
		mode     int64
		uid, gid int64
		mtime    int64
		deleted  any
		kind     string
		thumb    any
		mask     int64
	}{
		{"a.txt", 100, 0o100644, 1000, 1000, ns("2026-06-15T08:00:00Z"), nil, "file", nil, 1},
		{"B.TXT", 10 << 20, 0o100600, 1001, 100, ns("2026-06-14T23:59:59.999999999Z"), nil, "file", 1, 2 | 4},
		{".bashrc", 0, 0o100644, 1000, 1000, ns("2026-01-01T00:00:00Z"), ns("2026-06-10T00:00:00Z"), "file", nil, 0},
		{"dir", 4096, 0o42755, 0, 0, ns("2025-12-31T23:59:59Z"), nil, "dir", nil, 0},
		{"link", 6, 0o120777, 1000, 1000, ns("2026-06-15T11:30:00Z"), nil, "symlink", nil, 0},
		{"photo.JpG", 1536, 0o104755, 1000, 1000, ns("2026-06-08T12:00:00Z"), nil, "file", 2, 0},
	}
	for _, r := range rows {
		if _, err := db.Exec(`INSERT INTO t VALUES (?,?,?,?,?,?,?,?,?,?)`,
			r.name, r.size, r.mode, r.uid, r.gid, r.mtime, r.deleted, r.kind, r.thumb, r.mask); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func run(t *testing.T, db *sql.DB, expr string) ([]string, error) {
	t.Helper()
	n, err := Parse(expr)
	if err != nil {
		return nil, err
	}
	where, args, err := Compile(n, Options{
		Now: testNow, Loc: time.UTC, Fields: testFields, Input: expr,
		LookupUID: func(name string) (uint32, bool) {
			if name == "alice" {
				return 1000, true
			}
			return 0, false
		},
		LookupGID: func(name string) (uint32, bool) {
			if name == "staff" {
				return 100, true
			}
			return 0, false
		},
	})
	if err != nil {
		return nil, err
	}
	rows, err := db.Query("SELECT name FROM t WHERE "+where+" ORDER BY name", args...)
	if err != nil {
		t.Fatalf("query %q (%s): %v", expr, where, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("query %q: %v", expr, err)
	}
	return out, nil
}

func TestCompileExecute(t *testing.T) {
	db := openTestDB(t)
	tests := []struct {
		expr string
		want string // comma-separated names in SQLite ORDER BY name order
	}{
		{"", ".bashrc,B.TXT,a.txt,dir,link,photo.JpG"},
		{"name = a.txt", "a.txt"},
		{"name != a.txt", ".bashrc,B.TXT,dir,link,photo.JpG"},
		{"name ~ '*.txt'", "a.txt"},
		{"name !~ '*.txt'", ".bashrc,B.TXT,dir,link,photo.JpG"},
		{"name ~~ '*.txt'", "B.TXT,a.txt"},
		{"name =~ '^[a-z]+\\.'", "a.txt,photo.JpG"},
		{"name !=~ '^[a-z]+\\.'", ".bashrc,B.TXT,dir,link"},
		{"ext = jpg", "photo.JpG"},
		{"ext = ''", ".bashrc,dir,link"},
		{"ext in (txt, jpg)", "B.TXT,a.txt,photo.JpG"},
		{"size > 1KiB", "B.TXT,dir,photo.JpG"},
		{"size >= 10MiB", "B.TXT"},
		{"size between 1K and 2K", "photo.JpG"},
		{"size < 1.5K and size > 0", "a.txt,link"},
		{"size = 0", ".bashrc"},
		{"mode = 0644", ".bashrc,a.txt"},
		{"mode = 644", ".bashrc,a.txt"},
		{"mode = 4755", "photo.JpG"},
		{"mode = -rwsr-xr-x", "photo.JpG"},
		{"mode = drwxr-sr-x", "dir"},
		{"mode = -rwxr-sr-x", ""},
		{"perms ~ '-rw-*'", ".bashrc,B.TXT,a.txt"},
		{"perms ~ 'l*'", "link"},
		{"uid = 1000", ".bashrc,a.txt,link,photo.JpG"},
		{"uid in (0, 1001)", "B.TXT,dir"},
		{"user = alice", ".bashrc,a.txt,link,photo.JpG"},
		{"user != alice", "B.TXT,dir"},
		{"user = 1001", "B.TXT"},
		{"user in (alice, 0)", ".bashrc,a.txt,dir,link,photo.JpG"},
		{"group = staff", "B.TXT"},
		{"user = nosuchuser_xyz", ""},
		{"kind = f", ".bashrc,B.TXT,a.txt,photo.JpG"},
		{"kind = D", "dir"},
		{"type = l", ""}, // type is not in testFields: see error test
		{"kind in (d, l)", "dir,link"},
		{"kind not in (file)", "dir,link"},
		{"thumb = true", "B.TXT,photo.JpG"},
		{"thumb = no", ".bashrc,a.txt,dir,link"},
		{"thumb != 1", ".bashrc,a.txt,dir,link"},
		{"deleted is null", "B.TXT,a.txt,dir,link,photo.JpG"},
		{"deleted is not null", ".bashrc"},
		{"not deleted > 2026-01-01", "B.TXT,a.txt,dir,link,photo.JpG"},
		{"deleted != 2026-06-10", "B.TXT,a.txt,dir,link,photo.JpG"},
		{"modified = 2026-06-15", "a.txt,link"},
		{"modified = today", "a.txt,link"},
		{"modified = yesterday", "B.TXT"},
		{"modified < 2026-06-15", ".bashrc,B.TXT,dir,photo.JpG"},
		{"modified <= 2026-06-14", ".bashrc,B.TXT,dir,photo.JpG"},
		{"modified > 2026-06-14", "a.txt,link"},
		{"modified >= 2026-06-14", "B.TXT,a.txt,link"},
		{"modified > 1h", "link"},
		{"modified > -7d", "B.TXT,a.txt,link"},
		{"modified > 7d", "B.TXT,a.txt,link"},
		{"modified between 2026-06-01 and 2026-06-14", "B.TXT,photo.JpG"},
		{"modified = '2026-06-15 11:30'", "link"},
		{"modified = 2026-06-15T11:30:00", "link"},
		{"modified = 2026-06-15T11:30:00Z", "link"},
		{"modified = 2026-06-15T11:30:00.000000001Z", ""},
		{"modified < @1767225600", "dir"},
		{"modified = @1767225600", ".bashrc"},
		{"modified >= 2026-01-01T00:00:00+00:00 and modified < 2026-01-02", ".bashrc"},
		{"change ~ '*mode*'", "B.TXT"},
		{"change = created", "a.txt"},
		{"not (size > 1K or kind = dir)", ".bashrc,a.txt,link"},
		{"NOT kind = file AND NOT kind = dir", "link"},
		{"name = 'B.TXT' or name = \"a.txt\"", "B.TXT,a.txt"},
	}
	for _, tt := range tests {
		t.Run(tt.expr, func(t *testing.T) {
			got, err := run(t, db, tt.expr)
			if tt.expr == "type = l" {
				if err == nil {
					t.Fatal("unknown field must fail")
				}
				return
			}
			if err != nil {
				t.Fatalf("%v", err)
			}
			if g := strings.Join(got, ","); g != tt.want {
				t.Fatalf("got %q, want %q", g, tt.want)
			}
		})
	}
}

func TestCompileErrors(t *testing.T) {
	db := openTestDB(t)
	tests := []struct {
		expr    string
		col     int
		contain string
	}{
		{"nosuch = 1", 1, "unknown field \"nosuch\""},
		{"size > lots", 8, "invalid size"},
		{"uid = abc", 7, "invalid integer"},
		{"modified > someday", 12, "invalid time"},
		{"kind = bogus", 8, "allowed: file, dir, symlink"},
		{"thumb = maybe", 9, "invalid boolean"},
		{"thumb > 1", 9, "not supported"},
		{"mode = 999", 8, "invalid mode"},
		{"mode = -rwxrwxrwz", 8, "invalid mode"},
		{"mode = 77777", 8, "invalid mode"},
		{"size ~ '1*'", 8, "text fields only"},
		{"name =~ '['", 9, "invalid regular expression"},
		{"modified ~~ x", 13, "text fields only"},
		{"modified = 1", 12, "invalid time"},
		{"size between 1 and x", 20, "invalid size"},
		{"name = a and kind in (file, nope)", 29, "invalid value"},
	}
	for _, tt := range tests {
		t.Run(tt.expr, func(t *testing.T) {
			_, err := run(t, db, tt.expr)
			var pe *Error
			if !errors.As(err, &pe) {
				t.Fatalf("error = %v, want *Error", err)
			}
			if pe.Column() != tt.col {
				t.Errorf("column = %d, want %d: %v\n%s", pe.Column(), tt.col, err, pe.Caret())
			}
			if !strings.Contains(err.Error(), tt.contain) {
				t.Errorf("error %q does not contain %q", err, tt.contain)
			}
		})
	}
}

func TestCompileNil(t *testing.T) {
	s, args, err := Compile(nil, Options{})
	if err != nil || s != "1" || args != nil {
		t.Fatalf("Compile(nil) = %q, %v, %v", s, args, err)
	}
}

func TestSQLFunctions(t *testing.T) {
	db := openTestDB(t)
	q := func(expr string, args ...any) any {
		t.Helper()
		var v any
		if err := db.QueryRow("SELECT "+expr, args...).Scan(&v); err != nil {
			t.Fatalf("%s: %v", expr, err)
		}
		if b, ok := v.([]byte); ok {
			return string(b)
		}
		return v
	}
	checks := []struct {
		expr string
		args []any
		want any
	}{
		{"iw_ext(?)", []any{"Archive.TAR.GZ"}, "gz"},
		{"iw_ext(?)", []any{".bashrc"}, ""},
		{"iw_ext(?)", []any{".config.json"}, "json"},
		{"iw_ext(?)", []any{"noext"}, ""},
		{"iw_ext(?)", []any{"trailing."}, ""},
		{"iw_ext(NULL)", nil, nil},
		{"iw_perms(?)", []any{0o100644}, "-rw-r--r--"},
		{"iw_perms(?)", []any{0o41777}, "drwxrwxrwt"},
		{"iw_perms(?)", []any{0o106640}, "-rwSr-S---"},
		{"iw_perms(?)", []any{0o120777}, "lrwxrwxrwx"},
		{"iw_perms(?)", []any{0o140755}, "srwxr-xr-x"},
		{"iw_perms(?)", []any{0o010600}, "prw-------"},
		{"iw_perms(?)", []any{0o020620}, "crw--w----"},
		{"iw_perms(?)", []any{0o060660}, "brw-rw----"},
		{"iw_perms(?)", []any{0o001000}, "?--------T"},
		{"iw_perms(?)", []any{0o001001}, "?--------t"},
		{"iw_change(?)", []any{model.ChangeContent | model.ChangeMode | model.ChangeKind}, "content,mode,kind"},
		{"iw_change(0)", nil, ""},
		{"iw_flags(?)", []any{0x10 | 0x80000}, "ie"},
		{"iw_flags(?)", []any{0x20 | 0x10}, "ia"},
		{"iw_flags(0)", nil, ""},
		{"iw_xattr_names(?)", []any{`{"user.b":"eA==","security.selinux":"eA=="}`}, "security.selinux,user.b"},
		{"iw_xattr_names('')", nil, ""},
		{"iw_xattr_names('garbage')", nil, ""},
		{"regexp('^a.c$', 'abc')", nil, int64(1)},
		{"regexp('^a.c$', 'abcd')", nil, int64(0)},
		{"regexp('x', NULL)", nil, nil},
		{"iw_user(4294967000)", nil, "4294967000"},
		{"iw_group(4294967000)", nil, "4294967000"},
	}
	for _, c := range checks {
		if got := q(c.expr, c.args...); got != c.want {
			t.Errorf("%s %v = %#v, want %#v", c.expr, c.args, got, c.want)
		}
	}
	if q("iw_user(0)") != "root" && q("iw_user(0)") != "0" {
		t.Errorf("iw_user(0) = %v", q("iw_user(0)"))
	}
	var v any
	if err := db.QueryRow("SELECT regexp('[', 'x')").Scan(&v); err == nil {
		t.Error("invalid regexp must fail at runtime")
	}
}

func TestParseSymbolicModeRoundTrip(t *testing.T) {
	for _, m := range []uint32{0o100644, 0o40755, 0o41777, 0o107777, 0o100000, 0o120777, 0o106000, 0o141000} {
		s := FormatPerms(m)
		got, err := parseSymbolicMode(s)
		if err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		if got != m {
			t.Errorf("round trip %o -> %s -> %o", m, s, got)
		}
	}
}

func TestParseTime(t *testing.T) {
	loc := time.FixedZone("X", 2*3600)
	now := time.Date(2026, 6, 15, 12, 30, 0, 0, time.UTC) // 14:30 in X
	tests := []struct {
		in    string
		want  time.Time
		end   time.Time // zero = exact instant
		isErr bool
	}{
		{in: "2026-01-01", want: time.Date(2026, 1, 1, 0, 0, 0, 0, loc), end: time.Date(2026, 1, 2, 0, 0, 0, 0, loc)},
		{in: "2026-01-01T12:00", want: time.Date(2026, 1, 1, 12, 0, 0, 0, loc), end: time.Date(2026, 1, 1, 12, 1, 0, 0, loc)},
		{in: "2026-01-01 12:00:05", want: time.Date(2026, 1, 1, 12, 0, 5, 0, loc), end: time.Date(2026, 1, 1, 12, 0, 6, 0, loc)},
		{in: "2026-01-01T12:00:05.25", want: time.Date(2026, 1, 1, 12, 0, 5, 250000000, loc)},
		{in: "2026-01-01T12:00:05Z", want: time.Date(2026, 1, 1, 12, 0, 5, 0, time.UTC), end: time.Date(2026, 1, 1, 12, 0, 6, 0, time.UTC)},
		{in: "2026-01-01T12:00:05.5-03:00", want: time.Date(2026, 1, 1, 15, 0, 5, 500000000, time.UTC)},
		{in: "now", want: now},
		{in: "NOW", want: now},
		{in: "today", want: time.Date(2026, 6, 15, 0, 0, 0, 0, loc), end: time.Date(2026, 6, 16, 0, 0, 0, 0, loc)},
		{in: "yesterday", want: time.Date(2026, 6, 14, 0, 0, 0, 0, loc), end: time.Date(2026, 6, 15, 0, 0, 0, 0, loc)},
		{in: "7d", want: now.Add(-7 * 24 * time.Hour)},
		{in: "-7d", want: now.Add(-7 * 24 * time.Hour)},
		{in: "2h30m", want: now.Add(-150 * time.Minute)},
		{in: "30m", want: now.Add(-30 * time.Minute)},
		{in: "1w", want: now.Add(-7 * 24 * time.Hour)},
		{in: "@1735689600", want: time.Unix(1735689600, 0), end: time.Unix(1735689601, 0)},
		{in: "@1735689600.5", want: time.Unix(1735689600, 500000000)},
		{in: "", isErr: true},
		{in: "2026", isErr: true},
		{in: "@abc", isErr: true},
		{in: "@1e30", isErr: true},
		{in: "7x", isErr: true},
		{in: "2026-13-01", isErr: true},
		{in: "soon", isErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			sp, err := parseTimeSpan(tt.in, now, loc)
			if tt.isErr {
				if err == nil {
					t.Fatalf("want error, got %v", sp.Start)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !sp.Start.Equal(tt.want) {
				t.Errorf("start = %v, want %v", sp.Start, tt.want)
			}
			end := tt.end
			if end.IsZero() {
				end = tt.want
			}
			if !sp.End.Equal(end) {
				t.Errorf("end = %v, want %v", sp.End, end)
			}
			pt, err := ParseTime(tt.in, now, loc)
			if err != nil || !pt.Equal(tt.want) {
				t.Errorf("ParseTime = %v, %v", pt, err)
			}
		})
	}
}

func TestFieldTypeString(t *testing.T) {
	var got []string
	for _, ft := range []FieldType{String, Int, SizeT, Time, Bool, Enum, Mode} {
		got = append(got, ft.String())
	}
	if !slices.Equal(got, []string{"string", "int", "size", "time", "bool", "enum", "mode"}) {
		t.Fatal(got)
	}
}

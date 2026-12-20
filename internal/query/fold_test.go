package query

import (
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"
)

func TestFoldLower(t *testing.T) {
	for in, want := range map[string]string{
		"abc.txt":        "abc.txt",
		"ABC.TXT":        "abc.txt",
		"ÄRGER.PDF":      "ärger.pdf",
		"ФАЙЛ":           "файл",
		"bad\xffBYTE":    "bad\xffbyte", // invalid UTF-8 is kept as is
		"\xc3":           "\xc3",
		"ÉTÉ\xc3(É)":     "été\xc3(é)",
		"":               "",
		"[A-Z]*.JPG":     "[a-z]*.jpg",
		"mixed Ünïcödé ": "mixed ünïcödé ",
	} {
		if got := FoldLower(in); got != want {
			t.Errorf("FoldLower(%q) = %q, want %q", in, got, want)
		}
	}
}

// "~~" (and the CLI's --iname) is a case-insensitive glob for every Unicode
// letter, not only ASCII (SQLite's lower() folds ASCII only).
func TestCaseInsensitiveGlobUnicode(t *testing.T) {
	if err := Register(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE t (name TEXT)`); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"файл.txt", "Ärger.PDF", "ÉTÉ.jpg", "plain.TXT"} {
		if _, err := db.Exec(`INSERT INTO t VALUES (?)`, n); err != nil {
			t.Fatal(err)
		}
	}
	fields := map[string]Field{"name": {Name: "name", Type: String, Column: "name"}}
	for expr, want := range map[string]string{
		`name ~~ 'ФАЙЛ*'`:     "файл.txt",
		`name ~~ 'ärger.pdf'`: "Ärger.PDF",
		`name ~~ 'été.*'`:     "ÉTÉ.jpg",
		`name ~~ 'PLAIN.txt'`: "plain.TXT",
	} {
		n, err := Parse(expr)
		if err != nil {
			t.Fatal(err)
		}
		where, args, err := Compile(n, Options{Fields: fields, Input: expr})
		if err != nil {
			t.Fatal(err)
		}
		rows, err := db.Query("SELECT name FROM t WHERE "+where, args...)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			got = append(got, s)
		}
		rows.Close()
		if len(got) != 1 || got[0] != want {
			t.Errorf("%s matched %q, want [%q]", expr, got, want)
		}
	}
}

package engine

import (
	"fmt"
	"slices"
	"testing"
)

// Clients send the default fields they display. A field list equal to the
// op's defaults must not count as an explicit reference of the content
// fields in it: unreadable rows are shown with hash nulled, not dropped.
func TestDefaultFieldsAreNotContentReferences(t *testing.T) {
	v := newEnv(t)

	// history: doc.txt is visible to bob, but only its first version is
	// readable. AllEvents includes the attrib event that created no version.
	defaults := DefaultFields(OpHistory)
	if !slices.Contains(defaults, "time") {
		t.Fatalf("history defaults %v lack the event time", defaults)
	}
	reordered := slices.Clone(defaults)
	slices.Reverse(reordered)
	for _, fields := range [][]string{nil, defaults, reordered} {
		rows, _ := v.must(t, bob, Request{Op: OpHistory, Path: "/data/pub/doc.txt", Fields: fields, AllEvents: true})
		if got := fmt.Sprint(col(rows, "hash")); got != fmt.Sprintf("[%s <nil> <nil> <nil>]", h2) {
			t.Errorf("fields %v: bob hashes %s", fields, got)
		}
	}
	// The defaults plus a non-content field (the CLI's `-f +valid_from`)
	// still treat the default content fields as defaults.
	rows, _ := v.must(t, bob, Request{Op: OpHistory, Path: "/data/pub/doc.txt", Fields: append(slices.Clone(defaults), "valid_from"), AllEvents: true})
	if got := fmt.Sprint(col(rows, "hash")); got != fmt.Sprintf("[%s <nil> <nil> <nil>]", h2) {
		t.Errorf("defaults plus valid_from: bob hashes %s", got)
	}
	// A subset of the defaults naming a content field is explicit.
	rows, _ = v.must(t, bob, Request{Op: OpHistory, Path: "/data/pub/doc.txt", Fields: []string{"version", "hash"}})
	if len(rows) != 1 {
		t.Errorf("explicit hash without the other defaults: %v", rows)
	}
	// An explicit content field still drops unreadable rows.
	rows, _ = v.must(t, bob, Request{Op: OpHistory, Path: "/data/pub/doc.txt", Fields: append(slices.Clone(defaults), "hash_algo")})
	if len(rows) != 1 {
		t.Errorf("explicit content field: %v", rows)
	}

	// dupes --by size: grouping by size needs no content permission.
	// hidden.txt and acl.txt (200 bytes) are visible to bob but unreadable.
	for _, fields := range [][]string{nil, DefaultFields(OpDupes)} {
		rows, _ := v.must(t, bob, Request{Op: OpDupes, DupesBy: []string{"size"}, Path: "/data/pub", Fields: fields})
		var got []string
		for _, r := range rows {
			if r["size"] == int64(200) {
				got = append(got, r["path"].(string))
				if r["hash"] != nil {
					t.Errorf("hash of an unreadable file: %v", r)
				}
			}
		}
		if fmt.Sprint(got) != "[/data/pub/acl.txt /data/pub/hidden.txt]" {
			t.Errorf("fields %v: size group 200 = %v (rows %v)", fields, got, rows)
		}
	}
}

// The default history output shows the event time, so a deletion is shown
// when it happened rather than at the start of the previous version.
func TestHistoryDefaultShowsEventTime(t *testing.T) {
	v := newEnv(t)
	rows, _ := v.must(t, root, Request{Op: OpHistory, Path: "/data/pub/old.txt"})
	if len(rows) != 2 || rows[1]["event"] != "delete" || rows[1]["time"] != at(5) || rows[0]["time"] != t0 {
		t.Errorf("history rows %v", rows)
	}
}

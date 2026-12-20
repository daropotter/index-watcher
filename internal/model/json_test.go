package model

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestJobJSONRoundTripsArbitraryBytes(t *testing.T) {
	isDir := true
	cases := []Job{
		{V: 1, ID: "00000000000000000001", Time: time.Unix(1, 2).UTC(), Type: JobMove,
			Tree: "/t", Path: "/t/new.txt", OldPath: "/t/old.txt", IsDir: &isDir, Source: "fanotify"},
		{V: 1, ID: "00000000000000000002", Type: JobDelete, Tree: "/t", Path: "/t/caf\xe9.txt"},
		{V: 1, ID: "00000000000000000003", Type: JobMove, Tree: "/t\xff", Path: "/t\xff/\x80b", OldPath: "/t\xff/a\xc3"},
		{V: 1, ID: "00000000000000000004", Type: JobTreeOnline, Tree: "/t", Path: "/t",
			Identity: &MountIdentity{MountPoint: "/mnt/\xfe", FSType: "cifs", Source: "//srv/caf\xe9"}},
	}
	for _, in := range cases {
		b, err := json.Marshal(&in)
		if err != nil {
			t.Fatal(err)
		}
		var out Job
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		if !reflect.DeepEqual(in, out) {
			t.Errorf("round trip changed the job:\n in  %#v\n out %#v\n json %s", in, out, b)
		}
	}
}

func TestJobJSONPlainFieldsForUTF8(t *testing.T) {
	b, err := json.Marshal(Job{V: 1, ID: "00000000000000000001", Type: JobCreate, Tree: "/t", Path: "/t/café"})
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.Contains(s, `"path":"/t/café"`) || strings.Contains(s, "_b64") {
		t.Errorf("valid UTF-8 must use the plain field only: %s", s)
	}

	b, err = json.Marshal(Job{V: 1, ID: "00000000000000000001", Type: JobCreate, Tree: "/t", Path: "/t/caf\xe9"})
	if err != nil {
		t.Fatal(err)
	}
	s = string(b)
	if strings.Contains(s, `"path":`) || !strings.Contains(s, `"path_b64":"L3QvY2Fm6Q=="`) || !strings.Contains(s, `"tree":"/t"`) {
		t.Errorf("invalid UTF-8 must be written as path_b64 only: %s", s)
	}
}

func TestJobJSONReadsLegacyFormat(t *testing.T) {
	const legacy = `{"v":1,"id":"00000000000000000123","time":"2026-12-03T10:15:30.123456789Z",
		"type":"move","tree":"/home/u","path":"/home/u/new.txt","old_path":"/home/u/old.txt",
		"is_dir":false,"source":"fanotify","reason":"",
		"identity":{"mount_point":"/","fs_type":"ext4","source":"/dev/sda1"}}`
	var j Job
	if err := json.Unmarshal([]byte(legacy), &j); err != nil {
		t.Fatal(err)
	}
	if j.Path != "/home/u/new.txt" || j.OldPath != "/home/u/old.txt" || j.Tree != "/home/u" ||
		j.Type != JobMove || j.IsDir == nil || *j.IsDir || j.Identity == nil || j.Identity.Source != "/dev/sda1" {
		t.Errorf("legacy job decoded wrongly: %+v", j)
	}
}

func TestJobJSONRejectsBadBase64(t *testing.T) {
	var j Job
	err := json.Unmarshal([]byte(`{"v":1,"id":"1","type":"delete","path_b64":"!!"}`), &j)
	if err == nil {
		t.Fatalf("invalid path_b64 accepted: %+v", j)
	}
}

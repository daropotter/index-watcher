package model

import (
	"encoding/json"
	"testing"
)

func TestMountIdentityMatches(t *testing.T) {
	rec := MountIdentity{MountPoint: "/mnt", FSType: "ext4", Source: "/dev/sdb1", Root: "/data", FSID: "aa"}
	cases := []struct {
		name  string
		rec   MountIdentity
		found MountIdentity
		want  bool
	}{
		{"same", rec, rec, true},
		{"other root (bind mount of another directory)", rec, MountIdentity{MountPoint: "/mnt", FSType: "ext4", Source: "/dev/sdb1", Root: "/empty", FSID: "aa"}, false},
		{"other filesystem id (another disk)", rec, MountIdentity{MountPoint: "/mnt", FSType: "ext4", Source: "/dev/sdb1", Root: "/data", FSID: "bb"}, false},
		{"other source", rec, MountIdentity{MountPoint: "/mnt", FSType: "ext4", Source: "/dev/sdc1", Root: "/data", FSID: "aa"}, false},
		{"old record without root and id", MountIdentity{MountPoint: "/mnt", FSType: "ext4", Source: "/dev/sdb1"}, rec, true},
	}
	for _, c := range cases {
		if got := c.rec.Matches(c.found); got != c.want {
			t.Errorf("%s: Matches = %v", c.name, got)
		}
	}
}

func TestMountIdentityMerge(t *testing.T) {
	old := MountIdentity{MountPoint: "/mnt", FSType: "ext4", Source: "/dev/sdb1"}
	found := MountIdentity{MountPoint: "/mnt", FSType: "ext4", Source: "/dev/sdb1", Root: "/", FSID: "aa"}
	got, changed := old.Merge(found)
	if !changed || got != found {
		t.Fatalf("Merge = %+v, %v", got, changed)
	}
	if again, changed := got.Merge(found); changed || again != found {
		t.Fatalf("second Merge = %+v, %v", again, changed)
	}
}

// Identities recorded by older versions (no root, no fsid) decode, and the
// new fields round-trip, including roots that are not valid UTF-8.
func TestMountIdentityJSON(t *testing.T) {
	var old MountIdentity
	if err := json.Unmarshal([]byte(`{"mount_point":"/mnt","fs_type":"ext4","source":"/dev/sdb1"}`), &old); err != nil {
		t.Fatal(err)
	}
	if old != (MountIdentity{MountPoint: "/mnt", FSType: "ext4", Source: "/dev/sdb1"}) {
		t.Fatalf("old identity %+v", old)
	}
	id := MountIdentity{MountPoint: "/mnt", FSType: "ext4", Source: "/dev/sdb1", Root: "/d\xe9j\xe0", FSID: "0011"}
	b, err := json.Marshal(id)
	if err != nil {
		t.Fatal(err)
	}
	var back MountIdentity
	if err := json.Unmarshal(b, &back); err != nil || back != id {
		t.Fatalf("round trip %s -> %+v %v", b, back, err)
	}
}

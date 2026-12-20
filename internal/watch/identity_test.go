package watch

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/mounts"
)

// An identity recorded in trees.json by an older version (without the
// mount root and filesystem id) still matches, and is completed with the
// fields found, so that a different mount at the same place is told apart
// from then on (DESIGN §6.4).
func TestUnitOldIdentityCompleted(t *testing.T) {
	cfg := unitConfig(t, config.Tree{Path: "/t"})
	cfg.Scan.OnStartup = false
	old := model.MountIdentity{MountPoint: "/", FSType: "ext4", Source: "/dev/x"}
	path := filepath.Join(cfg.DataDir, TreesFileName)
	if err := saveIdentities(path, map[string]model.MountIdentity{"/t": old}); err != nil {
		t.Fatal(err)
	}
	full := old
	full.Root, full.FSID = "/", "00aa00bb00cc00dd"
	e := newFakeEnv(t, cfg)
	e.setStatus("/t", mounts.TreeStatus{Online: true, Identity: &full})
	e.start()
	e.expect(0, want{typ: model.JobTreeOnline, path: "/t"})
	e.waitState("/t", stateIs(model.TreeOnline))

	deadline := time.Now().Add(5 * time.Second)
	for {
		ids, err := loadIdentities(path)
		if err != nil {
			t.Fatal(err)
		}
		if ids["/t"] == full {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("trees.json identity %+v, want %+v", ids["/t"], full)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

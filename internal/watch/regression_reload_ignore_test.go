//go:build linux

package watch

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/model"
)

// TestReloadUnignoreRewatchesAndRescans: ignore changes take effect
// immediately on Reload. Removing an ignore pattern for a directory must
// rebuild the inotify watches (the formerly ignored directory had no watch,
// so changes inside it produced no events at all) and rescan the tree
// (files that already exist there were never indexed).
func TestReloadUnignoreRewatchesAndRescans(t *testing.T) {
	requireRoot(t)
	base := mountTmpfs(t, "iwig")
	root := filepath.Join(base, "tree")
	must(t, os.MkdirAll(filepath.Join(root, "skip"), 0o755))
	writeFile(t, filepath.Join(root, "skip", "existing.txt"), "x")
	cfg := newConfig(t, config.Tree{Path: root, Backend: BackendInotify, Ignore: []string{"skip/"}})
	h := startHarness(t, cfg, nil)
	h.waitTreeState(root, model.TreeOnline)
	h.settle(h.mark(), 300*time.Millisecond)

	c2 := *cfg
	c2.Trees = []config.Tree{{Path: root, Backend: BackendInotify}}
	m := h.mark()
	must(t, h.w.Reload(&c2))
	js := h.settle(m, 500*time.Millisecond)
	if !isSubsequence(js, []want{{typ: model.JobRescan, path: root, reason: "configuration changed"}}) {
		t.Errorf("no rescan after un-ignoring skip/: skip/existing.txt is never indexed; jobs:%s", fmtJobs(js))
	}

	m = h.mark()
	writeFile(t, filepath.Join(root, "skip", "new.txt"), "y")
	js = h.settle(m, 500*time.Millisecond)
	if !isSubsequence(js, []want{{typ: model.JobCreate, path: filepath.Join(root, "skip", "new.txt")}}) {
		t.Errorf("file created in the no-longer-ignored directory produced no job (no inotify watch); jobs:%s", fmtJobs(js))
	}
}

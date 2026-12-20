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

// TestMoveDisabledStillReportsRenames: with "move" removed from config
// `events`, a rename must still reach the indexer, which records it as
// deletion + creation (DESIGN §7.4, §7.7). Dropping it in the watcher would
// leave the old name live and never index the new one (local trees have no
// interval rescans by default).
func TestMoveDisabledStillReportsRenames(t *testing.T) {
	requireRoot(t)
	for _, backend := range []string{BackendFanotify, BackendInotify} {
		t.Run(backend, func(t *testing.T) {
			base := mountTmpfs(t, "iwmv")
			root := filepath.Join(base, "tree")
			must(t, os.Mkdir(root, 0o755))
			cfg := newConfig(t, config.Tree{Path: root, Backend: backend})
			cfg.Events = []string{model.EventCreate, model.EventModify, model.EventAttrib, model.EventDelete}
			h := startHarness(t, cfg, nil)
			h.waitTreeState(root, model.TreeOnline)
			writeFile(t, filepath.Join(root, "a.txt"), "x")
			h.settle(h.mark(), 300*time.Millisecond)

			m := h.mark()
			must(t, os.Rename(filepath.Join(root, "a.txt"), filepath.Join(root, "b.txt")))
			js := h.settle(m, 500*time.Millisecond)
			if !isSubsequence(js, []want{{typ: model.JobMove, path: filepath.Join(root, "b.txt"), oldPath: filepath.Join(root, "a.txt")}}) {
				t.Errorf("rename a.txt -> b.txt not reported as a move job; jobs:%s", fmtJobs(js))
			}
		})
	}
}

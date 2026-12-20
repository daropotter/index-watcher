package indexer

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/model"
)

// cloneConfig copies cfg deeply enough for a reload (lists and trees).
func cloneConfig(cfg *config.Config) *config.Config {
	c := *cfg
	c.Events = slices.Clone(cfg.Events)
	c.Ignore = slices.Clone(cfg.Ignore)
	c.Trees = slices.Clone(cfg.Trees)
	for i := range c.Trees {
		c.Trees[i].Ignore = slices.Clone(cfg.Trees[i].Ignore)
	}
	return &c
}

// rescansWritten returns the rescan jobs the indexer wrote, in order.
func (e *env) rescansWritten() []*model.Job {
	var out []*model.Job
	for _, j := range e.w.written() {
		if j.Type == model.JobRescan {
			out = append(out, j)
		}
	}
	return out
}

// With separate watcher and indexer units, the watcher's "configuration
// changed" rescan may be processed before the indexer has reloaded, i.e.
// with the old ignore patterns. The indexer therefore writes its own rescan
// after it reloaded a change of a tree's effective ignore patterns or newly
// enabled event types, so that un-ignored files get indexed.
func TestReloadWritesRescanForChangedIgnorePatterns(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Trees[0].Ignore = []string{"*.log"} })
	e.write("a.log", "1")
	e.write("b.txt", "2")
	e.rescan("")
	if e.entry("a.log") != nil {
		t.Fatal("ignored file indexed (test premise)")
	}

	// The watcher's rescan, processed before the indexer reloads.
	e.rescan("")

	next := cloneConfig(e.cfg)
	next.Trees[0].Ignore = nil
	if err := e.ix.Reload(next); err != nil {
		t.Fatal(err)
	}
	rs := e.rescansWritten()
	if len(rs) != 1 || rs[0].Path != e.root || rs[0].Tree != e.root || rs[0].Reason != "configuration changed" {
		t.Fatalf("rescans written after reload: %+v", rs)
	}
	// Process the written job like the queue would.
	j := *rs[0]
	e.seq++
	j.ID, j.V, j.Time = fmt.Sprintf("%020d", e.seq), 1, time.Now()
	e.run(&j)
	if e.entry("a.log") == nil {
		t.Fatal("un-ignored file not indexed by the indexer's own rescan")
	}
}

func TestReloadRescanTriggers(t *testing.T) {
	cases := []struct {
		name   string
		edit   func(c *config.Config)
		rescan bool
	}{
		{"global pattern added", func(c *config.Config) { c.Ignore = append(c.Ignore, "*.bak") }, true},
		{"tree pattern removed", func(c *config.Config) { c.Trees[0].Ignore = nil }, true},
		{"event type enabled", func(c *config.Config) { c.Events = append(c.Events, model.EventDelete) }, true},
		{"event type disabled", func(c *config.Config) {
			c.Events = slices.DeleteFunc(c.Events, func(s string) bool { return s == model.EventModify })
		}, false},
		{"unrelated change", func(c *config.Config) { c.Thumbnails.Quality = 42 }, false},
		{"new tree", func(c *config.Config) { c.Trees = append(c.Trees, config.Tree{Path: "/nonexistent-iw-tree"}) }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, func(c *config.Config) {
				c.Trees[0].Ignore = []string{"*.log"}
				c.Events = slices.DeleteFunc(slices.Clone(c.Events), func(s string) bool { return s == model.EventDelete })
			})
			next := cloneConfig(e.cfg)
			tc.edit(next)
			if err := e.ix.Reload(next); err != nil {
				t.Fatal(err)
			}
			rs := e.rescansWritten()
			if tc.rescan && (len(rs) != 1 || rs[0].Path != e.root) {
				t.Fatalf("want one rescan of %s, got %+v", e.root, rs)
			}
			if !tc.rescan && len(rs) != 0 {
				t.Fatalf("want no rescan, got %+v", rs)
			}
		})
	}
}

// In daemon mode the in-process watcher writes the rescan after the
// indexer reloaded; the indexer does not duplicate it.
func TestReloadRescansDisabledInDaemonMode(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Trees[0].Ignore = []string{"*.log"} })
	e.ix = e.newIndexer(Options{NoReloadRescans: true})
	next := cloneConfig(e.cfg)
	next.Trees[0].Ignore = nil
	if err := e.ix.Reload(next); err != nil {
		t.Fatal(err)
	}
	if rs := e.rescansWritten(); len(rs) != 0 {
		t.Fatalf("rescans written with NoReloadRescans: %+v", rs)
	}
}

package indexer

import (
	"fmt"
	"path"
	"path/filepath"
	"sort"

	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/hashing"
	"github.com/daropotter/index-watcher/internal/ignore"
	"github.com/daropotter/index-watcher/internal/thumbs"
)

// snapshot is the immutable part of the configuration used while applying
// jobs. Reload swaps it atomically; a job uses one snapshot throughout.
type snapshot struct {
	cfg     *config.Config
	trees   []*treeConf // longest root first
	dataDir string
	hasher  hashing.Hasher // nil: hashing disabled
	hashMax int64          // 0: unlimited
	thumbs  *thumbs.Generator
}

// treeConf is a configured tree.
type treeConf struct {
	root string
	ign  *ignore.Matcher
}

func newSnapshot(cfg *config.Config) (*snapshot, error) {
	if cfg == nil {
		return nil, fmt.Errorf("indexer: nil config")
	}
	s := &snapshot{cfg: cfg, hashMax: int64(cfg.Hash.MaxSize)}
	if cfg.DataDir != "" {
		s.dataDir = filepath.Clean(cfg.DataDir)
	}
	for _, t := range cfg.Trees {
		m, err := ignore.New(cfg.Ignore, t.Ignore)
		if err != nil {
			return nil, fmt.Errorf("indexer: tree %s: %w", t.Path, err)
		}
		s.trees = append(s.trees, &treeConf{root: path.Clean(t.Path), ign: m})
	}
	sort.SliceStable(s.trees, func(i, j int) bool { return len(s.trees[i].root) > len(s.trees[j].root) })
	h, err := hashing.New(cfg.Hash.Algorithm)
	if err != nil {
		return nil, fmt.Errorf("indexer: %w", err)
	}
	s.hasher = h
	if cfg.Thumbnails.Enabled {
		s.thumbs = thumbs.New(cfg.Thumbnails)
	}
	return s, nil
}

// treeFor returns the tree containing p (longest root), or nil when p is
// empty, not absolute and clean, outside every tree, or in the data dir.
func (s *snapshot) treeFor(p string) *treeConf {
	if p == "" || p[0] != '/' || path.Clean(p) != p || s.inDataDir(p) {
		return nil
	}
	for _, t := range s.trees {
		if config.IsUnder(p, t.root) {
			return t
		}
	}
	return nil
}

// inDataDir reports whether p is the data dir or inside it (never observed:
// feedback loop guard).
func (s *snapshot) inDataDir(p string) bool {
	return s.dataDir != "" && config.IsUnder(p, s.dataDir)
}

// ignored reports whether p (inside t) or one of its ancestors below the
// tree root matches the ignore patterns. The tree root is never ignored.
func (t *treeConf) ignored(p string, isDir bool) bool {
	rel, ok := ignore.Rel(t.root, p)
	if !ok {
		return true
	}
	if rel == "" {
		return false
	}
	return t.ign.MatchPath(rel, isDir)
}

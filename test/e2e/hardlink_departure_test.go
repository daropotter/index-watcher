//go:build e2e && linux

package e2e

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func hlKeep(keep bool) string {
	if keep {
		return "nlink2"
	}
	return "nlink1"
}

// ln a b; mv a <outside every tree, same filesystem>.
func TestHLDepartureLinkThenMoveOut(t *testing.T) {
	e := theEnv
	for _, tree := range hlTrees(t, e) {
		t.Run(filepath.Base(tree), func(t *testing.T) {
			for _, keep := range []bool{false, true} {
				t.Run(hlKeep(keep), func(t *testing.T) {
					modes(t, e, func(t *testing.T, ops func(func())) {
						base := freshBase(t, e, tree, "ip2-out")
						outside := filepath.Join(filepath.Dir(tree), "ip2-outside-"+filepath.Base(tree))
						os.RemoveAll(outside)
						mkdir(t, outside, 0o755, 0, 0)
						defer os.RemoveAll(outside)
						a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
						writeFile(t, a, []byte("aaa\n"), 0o644, 0, 0)
						if keep {
							link(t, a, filepath.Join(base, "keep"))
						}
						e.waitIdle(t)
						ida := liveEntry(t, e, a)
						n0 := len(e.events(t, base))
						var exdev bool
						ops(func() {
							link(t, a, b)
							if err := os.Rename(a, filepath.Join(outside, "a")); err != nil {
								if errors.Is(err, syscall.EXDEV) {
									exdev = true
									remove(t, b)
									return
								}
								t.Fatal(err)
							}
						})
						if exdev {
							t.Skip("outside is on another filesystem")
						}
						checkIndexMatchesFS(t, e, base)
						if idb := liveEntry(t, e, b); idb == ida {
							t.Errorf("ln a b; mv a %s: b continues a (entry %s)", outside, ida)
							dumpEvents(t, e.events(t, base)[n0:])
						}
					})
				})
			}
		})
	}
}

// mkdir n; mv d/f n/f; rmdir d: a reorganisation inside the tree.
func TestHLDepartureMoveIntoNewDirRemoveOld(t *testing.T) {
	e := theEnv
	for _, tree := range hlTrees(t, e) {
		t.Run(filepath.Base(tree), func(t *testing.T) {
			for _, keep := range []bool{false, true} {
				t.Run(hlKeep(keep), func(t *testing.T) {
					modes(t, e, func(t *testing.T, ops func(func())) {
						base := freshBase(t, e, tree, "ip2-reorg")
						d, f := filepath.Join(base, "d"), filepath.Join(base, "d", "f")
						writeFile(t, f, []byte("ffff\n"), 0o644, 0, 0)
						if keep {
							link(t, f, filepath.Join(base, "keep"))
						}
						e.waitIdle(t)
						idf := liveEntry(t, e, f)
						n0 := len(e.events(t, base))
						nf := filepath.Join(base, "n", "f")
						ops(func() {
							mkdir(t, filepath.Join(base, "n"), 0o755, 0, 0)
							rename(t, f, nf)
							if err := os.Remove(d); err != nil {
								t.Fatal(err)
							}
						})
						checkIndexMatchesFS(t, e, base)
						if got := liveEntry(t, e, nf); got != idf {
							t.Errorf("mkdir n; mv d/f n/f; rmdir d: n/f entry %s, want d/f's %s", got, idf)
							dumpEvents(t, e.events(t, base)[n0:])
						}
					})
				})
			}
		})
	}
}

// chmod p/d/x; mv p/d q/d; rmdir p (fanotify backlog: the child event is
// resolved through d's handle to q/d/x; the rename's old directory is gone).
func TestHLDepartureDirMoveThenRemoveOldParent(t *testing.T) {
	e := theEnv
	for _, tree := range hlTrees(t, e) {
		t.Run(filepath.Base(tree), func(t *testing.T) {
			for _, keep := range []bool{false, true} {
				t.Run(hlKeep(keep), func(t *testing.T) {
					modes(t, e, func(t *testing.T, ops func(func())) {
						base := freshBase(t, e, tree, "ip2-dirmv")
						x := filepath.Join(base, "p", "d", "x")
						writeFile(t, x, []byte("xxxx\n"), 0o644, 0, 0)
						mkdir(t, filepath.Join(base, "q"), 0o755, 0, 0)
						if keep {
							link(t, x, filepath.Join(base, "keep"))
						}
						e.waitIdle(t)
						idx := liveEntry(t, e, x)
						n0 := len(e.events(t, base))
						nx := filepath.Join(base, "q", "d", "x")
						ops(func() {
							if err := os.Chmod(x, 0o600); err != nil {
								t.Fatal(err)
							}
							rename(t, filepath.Join(base, "p", "d"), filepath.Join(base, "q", "d"))
							if err := os.Remove(filepath.Join(base, "p")); err != nil {
								t.Fatal(err)
							}
						})
						checkIndexMatchesFS(t, e, base)
						evs := e.events(t, base)[n0:]
						bad := liveEntry(t, e, nx) != idx
						for _, ev := range evs {
							if (ev.event == "create" || ev.event == "delete") && ev.path == nx {
								bad = true
							}
						}
						if bad {
							t.Errorf("q/d/x: want d/x's entry %s and no create/delete of it", idx)
							dumpEvents(t, evs)
						}
					})
				})
			}
		})
	}
}

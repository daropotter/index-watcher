//go:build e2e && linux

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// ---- helpers for the hard-link scenarios ----

// hlTrees are the trees the hard-link scenarios run in: the two event trees
// of the harness plus a dedicated inotify tree (added on first use).
func hlTrees(t *testing.T, e *env) []string {
	t.Helper()
	ino := filepath.Join(e.base, "hl-inotify")
	rows, err := e.statusRows(nil)
	if err != nil {
		t.Fatal(err)
	}
	if treeRow(rows, ino) == nil || treeRow(rows, ino)["state"] != "online" {
		mkdir(t, ino, 0o755, 0, 0)
		e.ok(t, nil, "tree", "add", ino, "--backend", "inotify")
		e.waitTreeState(t, ino, "online")
		e.waitIdle(t)
	}
	rows, _ = e.statusRows(nil)
	for _, p := range []string{e.plain, e.tmpfs, ino} {
		t.Logf("tree %s backend=%s fs=%s", p, str(treeRow(rows, p)["backend"]), str(treeRow(rows, p)["fs_type"]))
	}
	return []string{e.plain, e.tmpfs, ino}
}

// pause stops the whole daemon (watcher and indexer): the kernel queues the
// events, and after resume the watcher resolves them against the final disk
// state and the indexer applies them as a backlog.
func (e *env) pause(t *testing.T) {
	t.Helper()
	if err := syscall.Kill(e.daemon.Process.Pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(e.daemon.Process.Pid, syscall.SIGCONT) })
}

func (e *env) resume(t *testing.T) {
	t.Helper()
	if err := syscall.Kill(e.daemon.Process.Pid, syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
}

// modes runs f in "prompt" (operations back to back, daemon running) and
// "backlog" (daemon stopped during the operations) mode.
func modes(t *testing.T, e *env, f func(t *testing.T, ops func(func()))) {
	t.Run("prompt", func(t *testing.T) { f(t, func(do func()) { do() }) })
	t.Run("backlog", func(t *testing.T) {
		f(t, func(do func()) {
			e.pause(t)
			do()
			time.Sleep(50 * time.Millisecond)
			e.resume(t)
		})
	})
}

// liveIDs returns path -> entry id of the live entries below dir.
func (e *env) liveIDs(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, r := range e.rows(t, nil, "ls", "-R", dir, "-f", "path,entry") {
		out[str(r["path"])] = str(r["entry"])
	}
	return out
}

func liveEntry(t *testing.T, e *env, p string) string {
	t.Helper()
	rows := e.rows(t, nil, "find", filepath.Dir(p), "--name", filepath.Base(p), "-f", "path,entry")
	for _, r := range rows {
		if str(r["path"]) == p {
			return str(r["entry"])
		}
	}
	return ""
}

type hlEvent struct{ event, path, old, source, entry string }

func (ev hlEvent) String() string {
	if ev.old != "" {
		return fmt.Sprintf("%s %s <- %s (%s, entry %s)", ev.event, ev.path, ev.old, ev.source, ev.entry)
	}
	return fmt.Sprintf("%s %s (%s, entry %s)", ev.event, ev.path, ev.source, ev.entry)
}

// eventsSince lists the events below dir after the first n.
func (e *env) events(t *testing.T, dir string) []hlEvent {
	t.Helper()
	var out []hlEvent
	for _, r := range e.rows(t, nil, "changes", dir, "-f", "event,path,old_path,source,entry") {
		out = append(out, hlEvent{str(r["event"]), str(r["path"]), str(r["old_path"]), str(r["source"]), str(r["entry"])})
	}
	return out
}

func countType(evs []hlEvent, typ string) int {
	n := 0
	for _, ev := range evs {
		if ev.event == typ {
			n++
		}
	}
	return n
}

func dumpEvents(t *testing.T, evs []hlEvent) {
	t.Helper()
	var b strings.Builder
	for _, ev := range evs {
		b.WriteString("  " + ev.String() + "\n")
	}
	t.Logf("events:\n%s", b.String())
}

func link(t *testing.T, a, b string) {
	t.Helper()
	if err := os.Link(a, b); err != nil {
		t.Fatal(err)
	}
}

func rename(t *testing.T, a, b string) {
	t.Helper()
	if err := os.Rename(a, b); err != nil {
		t.Fatal(err)
	}
}

func remove(t *testing.T, p string) {
	t.Helper()
	if err := os.RemoveAll(p); err != nil {
		t.Fatal(err)
	}
}

func freshBase(t *testing.T, e *env, tree, name string) string {
	t.Helper()
	base := filepath.Join(tree, name)
	if _, err := os.Stat(base); err == nil {
		remove(t, base)
		e.waitIdle(t)
	}
	mkdir(t, base, 0o755, 0, 0)
	return base
}

// ---- scenarios ----

// ln a b: two entries; a keeps its own; nothing is moved or deleted.
func TestHLNewLink(t *testing.T) {
	e := theEnv
	for _, tree := range hlTrees(t, e) {
		t.Run(filepath.Base(tree), func(t *testing.T) {
			modes(t, e, func(t *testing.T, ops func(func())) {
				base := freshBase(t, e, tree, "hl-new")
				a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
				writeFile(t, a, []byte("aaa\n"), 0o644, 0, 0)
				e.waitIdle(t)
				ida := liveEntry(t, e, a)
				n0 := len(e.events(t, base))
				ops(func() { link(t, a, b) })
				checkIndexMatchesFS(t, e, base)
				idb := liveEntry(t, e, b)
				if got := liveEntry(t, e, a); got != ida || idb == "" || idb == ida {
					t.Errorf("entries: a %s (was %s), b %s", got, ida, idb)
				}
				evs := e.events(t, base)[n0:]
				if countType(evs, "move") != 0 || countType(evs, "delete") != 0 {
					t.Errorf("unexpected move/delete")
				}
				if t.Failed() {
					dumpEvents(t, e.events(t, base))
				}
			})
		})
	}
}

// ln a b; rm a back to back: a link and an unlink, not a move.
func TestHLLinkThenUnlink(t *testing.T) {
	e := theEnv
	for _, tree := range hlTrees(t, e) {
		t.Run(filepath.Base(tree), func(t *testing.T) {
			for _, keep := range []bool{false, true} {
				t.Run(fmt.Sprintf("keep=%v", keep), func(t *testing.T) {
					modes(t, e, func(t *testing.T, ops func(func())) {
						base := freshBase(t, e, tree, "hl-lu")
						a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
						writeFile(t, a, []byte("aaa\n"), 0o644, 0, 0)
						if keep {
							link(t, a, filepath.Join(base, "keep"))
						}
						e.waitIdle(t)
						ida := liveEntry(t, e, a)
						n0 := len(e.events(t, base))
						ops(func() {
							link(t, a, b)
							remove(t, a)
						})
						checkIndexMatchesFS(t, e, base)
						idb := liveEntry(t, e, b)
						evs := e.events(t, base)[n0:]
						if idb == ida || countType(evs, "move") != 0 || countType(evs, "delete") != 1 {
							t.Errorf("ln a b; rm a: b entry %s, old a entry %s (want a new entry, 1 delete, 0 moves)", idb, ida)
							dumpEvents(t, evs)
						}
					})
				})
			}
		})
	}
}

// Links a and b; mv a c (reported): c continues a, b untouched.
func TestHLRenameOneLink(t *testing.T) {
	e := theEnv
	for _, tree := range hlTrees(t, e) {
		t.Run(filepath.Base(tree), func(t *testing.T) {
			for _, cross := range []bool{false, true} {
				t.Run(fmt.Sprintf("crossdir=%v", cross), func(t *testing.T) {
					modes(t, e, func(t *testing.T, ops func(func())) {
						base := freshBase(t, e, tree, "hl-mv")
						a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
						c := filepath.Join(base, "c")
						if cross {
							c = filepath.Join(base, "sub", "c")
							mkdir(t, filepath.Dir(c), 0o755, 0, 0)
						}
						writeFile(t, a, []byte("aaa\n"), 0o644, 0, 0)
						link(t, a, b)
						e.waitIdle(t)
						ida, idb := liveEntry(t, e, a), liveEntry(t, e, b)
						n0 := len(e.events(t, base))
						ops(func() { rename(t, a, c) })
						checkIndexMatchesFS(t, e, base)
						evs := e.events(t, base)[n0:]
						if liveEntry(t, e, c) != ida || liveEntry(t, e, b) != idb || countType(evs, "delete") != 0 || countType(evs, "move") != 1 {
							t.Errorf("mv a c: c %s want %s; b %s want %s", liveEntry(t, e, c), ida, liveEntry(t, e, b), idb)
							dumpEvents(t, evs)
						}
					})
				})
			}
		})
	}
}

// A new link, then a reported rename of the old name (backlog too):
// ln a b; mv a c / ln d/a b; mv d e.
func TestHLLinkThenRename(t *testing.T) {
	e := theEnv
	for _, tree := range hlTrees(t, e) {
		t.Run(filepath.Base(tree), func(t *testing.T) {
			modes(t, e, func(t *testing.T, ops func(func())) {
				base := freshBase(t, e, tree, "hl-lr")
				a := filepath.Join(base, "a")
				da := filepath.Join(base, "d", "a")
				writeFile(t, a, []byte("aaa\n"), 0o644, 0, 0)
				writeFile(t, da, []byte("dda\n"), 0o644, 0, 0)
				e.waitIdle(t)
				ida, idda := liveEntry(t, e, a), liveEntry(t, e, da)
				n0 := len(e.events(t, base))
				ops(func() {
					link(t, a, filepath.Join(base, "b"))
					rename(t, a, filepath.Join(base, "c"))
					link(t, da, filepath.Join(base, "b2"))
					rename(t, filepath.Join(base, "d"), filepath.Join(base, "e"))
				})
				checkIndexMatchesFS(t, e, base)
				evs := e.events(t, base)[n0:]
				idb, idb2 := liveEntry(t, e, filepath.Join(base, "b")), liveEntry(t, e, filepath.Join(base, "b2"))
				if liveEntry(t, e, filepath.Join(base, "c")) != ida || liveEntry(t, e, filepath.Join(base, "e", "a")) != idda ||
					idb == ida || idb2 == idda || countType(evs, "delete") != 0 {
					t.Errorf("c=%s (a %s) e/a=%s (d/a %s) b=%s b2=%s", liveEntry(t, e, filepath.Join(base, "c")), ida,
						liveEntry(t, e, filepath.Join(base, "e", "a")), idda, idb, idb2)
					dumpEvents(t, evs)
				}
			})
		})
	}
}

// cp -al of a small tree, then changes in the copy and the original.
func TestHLCopyAL(t *testing.T) {
	e := theEnv
	for _, tree := range hlTrees(t, e) {
		t.Run(filepath.Base(tree), func(t *testing.T) {
			modes(t, e, func(t *testing.T, ops func(func())) {
				base := freshBase(t, e, tree, "hl-cpal")
				src, dst := filepath.Join(base, "src"), filepath.Join(base, "dst")
				for _, p := range []string{"f1", "f2", "f3", "f4", "sub/g1", "sub/g2", "sub/deep/h"} {
					writeFile(t, filepath.Join(src, p), []byte("content of "+p+"\n"), 0o644, 0, 0)
				}
				e.waitIdle(t)
				srcIDs := e.liveIDs(t, src)
				n0 := len(e.events(t, base))
				ops(func() {
					if out, err := exec.Command("cp", "-al", src, dst).CombinedOutput(); err != nil {
						t.Fatalf("cp -al: %v %s", err, out)
					}
				})
				checkIndexMatchesFS(t, e, base)
				evs := e.events(t, base)[n0:]
				if countType(evs, "move") != 0 || countType(evs, "delete") != 0 {
					t.Errorf("cp -al: moves or deletes")
					dumpEvents(t, evs)
				}
				ids := e.liveIDs(t, base)
				for p, id := range srcIDs {
					if ids[p] != id {
						t.Errorf("src entry %s changed: %s -> %s", p, id, ids[p])
					}
					q := dst + strings.TrimPrefix(p, src)
					if ids[q] == "" || ids[q] == id {
						t.Errorf("copy %s entry %s (src %s)", q, ids[q], id)
					}
				}
				// Changes: rename links in the copy and the original, delete,
				// re-link, rename a directory of the copy.
				n1 := len(e.events(t, base))
				ops(func() {
					rename(t, filepath.Join(dst, "f1"), filepath.Join(dst, "f1b"))
					rename(t, filepath.Join(src, "f2"), filepath.Join(src, "sub", "f2"))
					remove(t, filepath.Join(dst, "f3"))
					link(t, filepath.Join(src, "f4"), filepath.Join(dst, "f4b"))
					remove(t, filepath.Join(src, "f4"))
					rename(t, filepath.Join(dst, "sub"), filepath.Join(dst, "sub2"))
					rename(t, filepath.Join(src, "sub", "g1"), filepath.Join(src, "sub", "g1b"))
				})
				checkIndexMatchesFS(t, e, base)
				evs = e.events(t, base)[n1:]
				want := map[string]string{
					filepath.Join(dst, "f1b"):               ids[filepath.Join(dst, "f1")],
					filepath.Join(src, "sub", "f2"):         ids[filepath.Join(src, "f2")],
					filepath.Join(dst, "sub2", "g1"):        ids[filepath.Join(dst, "sub", "g1")],
					filepath.Join(dst, "sub2", "deep", "h"): ids[filepath.Join(dst, "sub", "deep", "h")],
					filepath.Join(src, "sub", "g1b"):        ids[filepath.Join(src, "sub", "g1")],
					filepath.Join(dst, "f2"):                ids[filepath.Join(dst, "f2")],
					filepath.Join(src, "f1"):                ids[filepath.Join(src, "f1")],
					filepath.Join(src, "f3"):                ids[filepath.Join(src, "f3")],
					filepath.Join(dst, "f4"):                ids[filepath.Join(dst, "f4")],
				}
				for p, id := range want {
					if got := liveEntry(t, e, p); got != id {
						t.Errorf("%s: entry %s, want %s", p, got, id)
					}
				}
				if got := liveEntry(t, e, filepath.Join(dst, "f4b")); got == ids[filepath.Join(src, "f4")] || got == ids[filepath.Join(dst, "f4")] {
					t.Errorf("dst/f4b continues an old entry %s", got)
				}
				if countType(evs, "delete") != 2 {
					t.Errorf("want 2 deletes (dst/f3, src/f4)")
				}
				if t.Failed() {
					dumpEvents(t, evs)
				}
			})
		})
	}
}

// rm -rf of a directory whose files have links outside it.
func TestHLRemoveDirWithOutsideLinks(t *testing.T) {
	e := theEnv
	for _, tree := range hlTrees(t, e) {
		t.Run(filepath.Base(tree), func(t *testing.T) {
			modes(t, e, func(t *testing.T, ops func(func())) {
				base := freshBase(t, e, tree, "hl-rmrf")
				d, out := filepath.Join(base, "d"), filepath.Join(base, "out")
				mkdir(t, out, 0o755, 0, 0)
				for i, p := range []string{"f1", "f2", "s/f3", "s/t/f4"} {
					writeFile(t, filepath.Join(d, p), []byte(strings.Repeat("x", i+1)), 0o644, 0, 0)
					link(t, filepath.Join(d, p), filepath.Join(out, fmt.Sprintf("g%d", i+1)))
				}
				e.waitIdle(t)
				before := e.liveIDs(t, base)
				n0 := len(e.events(t, base))
				ops(func() {
					link(t, filepath.Join(d, "f1"), filepath.Join(out, "new1"))
					rename(t, filepath.Join(d, "s", "f3"), filepath.Join(out, "moved3"))
					remove(t, d)
				})
				checkIndexMatchesFS(t, e, base)
				evs := e.events(t, base)[n0:]
				for i := 1; i <= 4; i++ {
					p := filepath.Join(out, fmt.Sprintf("g%d", i))
					if got := liveEntry(t, e, p); got != before[p] {
						t.Errorf("%s: entry %s want %s", p, got, before[p])
					}
				}
				if got := liveEntry(t, e, filepath.Join(out, "moved3")); got != before[filepath.Join(d, "s", "f3")] {
					t.Errorf("out/moved3 entry %s, want d/s/f3's %s", got, before[filepath.Join(d, "s", "f3")])
				}
				if got := liveEntry(t, e, filepath.Join(out, "new1")); got == before[filepath.Join(d, "f1")] {
					t.Errorf("out/new1 continues d/f1")
				}
				if countType(evs, "move") != 1 {
					t.Errorf("want exactly 1 move")
				}
				if t.Failed() {
					dumpEvents(t, evs)
				}
			})
		})
	}
}

// Overflow of the inotify queue: the tree is rescanned. Renamed links
// continue their entries, new links are new.
func TestHLOverflowRescan(t *testing.T) {
	e := theEnv
	const knob = "/proc/sys/fs/inotify/max_queued_events"
	old, err := os.ReadFile(knob)
	if err != nil {
		t.Skip(err)
	}
	if err := os.WriteFile(knob, []byte("32\n"), 0); err != nil {
		t.Skip("cannot lower max_queued_events:", err)
	}
	defer os.WriteFile(knob, old, 0)
	// A new inotify instance is created for a tree added now only if no
	// inotify tree exists yet: use a separate, scan-free daemon config? The
	// watcher shares one instance; so add the tree before any other inotify
	// tree is used in this run (run this test alone or first).
	ino := filepath.Join(e.base, "hl-ovf")
	os.RemoveAll(ino)
	mkdir(t, ino, 0o755, 0, 0)
	e.ok(t, nil, "tree", "add", ino, "--backend", "inotify")
	t.Cleanup(func() { e.run(nil, "tree", "remove", ino) })
	e.waitTreeState(t, ino, "online")
	e.waitIdle(t)
	p, q := filepath.Join(ino, "p"), filepath.Join(ino, "q")
	writeFile(t, filepath.Join(p, "a"), []byte("A\n"), 0o644, 0, 0)
	mkdir(t, q, 0o755, 0, 0)
	link(t, filepath.Join(p, "a"), filepath.Join(q, "b"))
	writeFile(t, filepath.Join(p, "c"), []byte("CC\n"), 0o644, 0, 0)
	link(t, filepath.Join(p, "c"), filepath.Join(q, "d"))
	writeFile(t, filepath.Join(p, "h1"), []byte("H\n"), 0o644, 0, 0)
	link(t, filepath.Join(p, "h1"), filepath.Join(p, "h2"))
	e.waitIdle(t)
	ids := map[string]string{}
	for _, n := range []string{"p/a", "q/b", "p/c", "q/d", "p/h1", "p/h2"} {
		ids[n] = liveEntry(t, e, filepath.Join(ino, n))
	}
	e.pause(t)
	rename(t, filepath.Join(p, "h1"), filepath.Join(p, "h3")) // S1: rename within the dir
	rename(t, filepath.Join(p, "a"), filepath.Join(q, "a2"))  // renamed link to another dir
	link(t, filepath.Join(q, "d"), filepath.Join(p, "c2"))    // new link
	remove(t, filepath.Join(p, "c"))                          // ... and unlink: indistinguishable from a rename (§7.5), a move
	for i := range 200 {                                      // overflow
		writeFile(t, filepath.Join(ino, fmt.Sprintf("noise%03d", i)), []byte("n"), 0o644, 0, 0)
	}
	e.resume(t)
	time.Sleep(2 * time.Second)
	checkIndexMatchesFS(t, e, ino)
	evs := e.events(t, ino)
	overflowed := false
	for _, ev := range evs {
		if strings.Contains(ev.source, "rescan") || ev.source == "indexer" {
			overflowed = true
		}
	}
	b, _ := os.ReadFile(e.logPath)
	if !strings.Contains(string(b), "overflow") {
		t.Logf("no overflow in the daemon log (sources: %v)", overflowed)
	}
	check := func(n, want string) {
		if got := liveEntry(t, e, filepath.Join(ino, n)); got != want {
			t.Errorf("%s: entry %s, want %s", n, got, want)
		}
	}
	check("p/h3", ids["p/h1"])
	check("p/h2", ids["p/h2"])
	check("q/b", ids["q/b"])
	check("q/d", ids["q/d"])
	check("q/a2", ids["p/a"])
	if t.Failed() {
		var nonNoise []hlEvent
		for _, ev := range evs {
			if !strings.Contains(ev.path, "/noise") {
				nonNoise = append(nonNoise, ev)
			}
		}
		dumpEvents(t, nonNoise)
	}
}

// Missed events by construction: a scan-only tree on its own tmpfs,
// rescanned on demand (S1, S5, S9 by rescan).
func TestHLRescanOnly(t *testing.T) {
	e := theEnv
	for _, fs := range []string{"tmpfs", "plain"} {
		t.Run(fs, func(t *testing.T) {
			root := filepath.Join(e.base, "hl-scan-"+fs)
			os.RemoveAll(root)
			mkdir(t, root, 0o755, 0, 0)
			if fs == "tmpfs" {
				if err := unix.Mount("tmpfs", root, "tmpfs", 0, "size=8m,mode=0755"); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { unix.Unmount(root, unix.MNT_DETACH) })
			}
			e.ok(t, nil, "tree", "add", root, "--backend", "scan", "--scan-interval", "24h")
			t.Cleanup(func() { e.run(nil, "tree", "remove", root) })
			e.waitTreeState(t, root, "online")
			e.waitIdle(t)
			rescan := func() {
				e.ok(t, nil, "rescan", root)
				e.waitIdle(t)
			}
			at := func(n string) string { return filepath.Join(root, n) }
			for _, d := range []string{"p", "q", "r", "x", "y"} {
				mkdir(t, at(d), 0o755, 0, 0)
			}
			writeFile(t, at("p/h1"), []byte("h\n"), 0o644, 0, 0)
			link(t, at("p/h1"), at("p/h2"))
			link(t, at("p/h1"), at("q/h3"))
			writeFile(t, at("p/a"), []byte("aa\n"), 0o644, 0, 0)
			link(t, at("p/a"), at("q/b"))
			writeFile(t, at("p/c"), []byte("ccc\n"), 0o644, 0, 0)
			link(t, at("p/c"), at("q/d"))
			writeFile(t, at("x/f"), []byte("ffff\n"), 0o644, 0, 0)
			link(t, at("x/f"), at("y/f"))
			rescan()
			ids := map[string]string{}
			for _, n := range []string{"p/h1", "p/h2", "q/h3", "p/a", "q/b", "p/c", "q/d", "x/f", "y/f"} {
				ids[n] = liveEntry(t, e, at(n))
				if ids[n] == "" {
					t.Fatalf("%s not indexed", n)
				}
			}
			rename(t, at("p/h1"), at("p/h4")) // S5 rename within the dir
			rename(t, at("p/a"), at("r/a2"))  // renamed link to another dir
			link(t, at("q/d"), at("p/c2"))    // new link
			remove(t, at("p/c"))              // + unlink: indistinguishable from a rename (§7.5)
			rename(t, at("x/f"), at("x/g"))   // two links renamed in their dirs
			rename(t, at("y/f"), at("y/h"))
			rescan()
			checkIndexMatchesFS(t, e, root)
			check := func(n, want string) {
				t.Helper()
				if got := liveEntry(t, e, at(n)); got != want {
					t.Errorf("%s: entry %s, want %s", n, got, want)
				}
			}
			check("p/h4", ids["p/h1"])
			check("p/h2", ids["p/h2"])
			check("q/h3", ids["q/h3"])
			check("r/a2", ids["p/a"])
			check("q/b", ids["q/b"])
			check("q/d", ids["q/d"])
			check("p/c2", ids["p/c"])
			check("x/g", ids["x/f"])
			check("y/h", ids["y/f"])
			if t.Failed() {
				dumpEvents(t, e.events(t, root))
			}
		})
	}
}

// ln d/f out/n; rm -rf d (a link out of a directory that is then removed)
// against mv d/f out/n; rm -rf d (a move out of it). fanotify drops the
// children's delete events (their directory handle no longer resolves):
// only "delete d" is queued.
func TestHLLinkOutThenRemoveDir(t *testing.T) {
	e := theEnv
	for _, tree := range hlTrees(t, e) {
		t.Run(filepath.Base(tree), func(t *testing.T) {
			for _, op := range []string{"link-keep", "link", "move-keep"} {
				t.Run(op, func(t *testing.T) {
					modes(t, e, func(t *testing.T, ops func(func())) {
						base := freshBase(t, e, tree, "hl-lord")
						d, f, n := filepath.Join(base, "d"), filepath.Join(base, "d", "f"), filepath.Join(base, "out", "n")
						writeFile(t, f, []byte("ffff\n"), 0o644, 0, 0)
						writeFile(t, filepath.Join(d, "other"), []byte("o\n"), 0o644, 0, 0)
						mkdir(t, filepath.Dir(n), 0o755, 0, 0)
						if strings.HasSuffix(op, "keep") {
							link(t, f, filepath.Join(base, "out", "keep"))
						}
						e.waitIdle(t)
						idf := liveEntry(t, e, f)
						n0 := len(e.events(t, base))
						ops(func() {
							if strings.HasPrefix(op, "link") {
								link(t, f, n)
							} else {
								rename(t, f, n)
							}
							remove(t, d)
						})
						checkIndexMatchesFS(t, e, base)
						evs := e.events(t, base)[n0:]
						got := liveEntry(t, e, n)
						if strings.HasPrefix(op, "link") && got == idf {
							t.Errorf("ln d/f out/n; rm -rf d: out/n continues d/f's entry %s (want a new entry)", idf)
						}
						if op == "move-keep" && got != idf {
							t.Errorf("mv d/f out/n; rm -rf d: out/n entry %s, want %s", got, idf)
						}
						if t.Failed() {
							dumpEvents(t, evs)
						}
					})
				})
			}
		})
	}
}

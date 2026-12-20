//go:build e2e && linux

package e2e

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// liveSnapshot maps a path to "kind:size" (size only for files).
type liveSnapshot map[string]string

func fsSnapshot(t *testing.T, dir string) liveSnapshot {
	t.Helper()
	out := liveSnapshot{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir {
			return nil
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		switch {
		case fi.IsDir():
			out[p] = "dir"
		case fi.Mode().IsRegular():
			out[p] = fmt.Sprintf("file:%d", fi.Size())
		default:
			out[p] = "other"
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func dbSnapshot(t *testing.T, e *env, dir string) liveSnapshot {
	t.Helper()
	out := liveSnapshot{}
	for _, r := range e.rows(t, nil, "ls", "-R", dir, "-f", "path,kind,size") {
		p := str(r["path"])
		if p == dir {
			continue
		}
		switch str(r["kind"]) {
		case "dir":
			out[p] = "dir"
		case "file":
			out[p] = fmt.Sprintf("file:%d", num(r["size"]))
		default:
			out[p] = "other"
		}
	}
	return out
}

func snapshotDiff(fsSnap, dbSnap liveSnapshot) []string {
	var d []string
	for p, v := range fsSnap {
		if w, ok := dbSnap[p]; !ok {
			d = append(d, "missing in DB: "+p+" ("+v+")")
		} else if w != v {
			d = append(d, "stale in DB: "+p+" fs="+v+" db="+w)
		}
	}
	for p, w := range dbSnap {
		if _, ok := fsSnap[p]; !ok {
			d = append(d, "extra in DB: "+p+" ("+w+")")
		}
	}
	sort.Strings(d)
	return d
}

func checkIndexMatchesFS(t *testing.T, e *env, dir string) {
	t.Helper()
	e.waitIdle(t)
	if d := snapshotDiff(fsSnapshot(t, dir), dbSnapshot(t, e, dir)); len(d) > 0 {
		if len(d) > 40 {
			d = append(d[:40], fmt.Sprintf("... and %d more", len(d)-40))
		}
		t.Errorf("DB live entries differ from the filesystem under %s:\n%s", dir, strings.Join(d, "\n"))
	}
}

// A file created (and another appended to) inside an already indexed
// directory, immediately followed by a rename of that directory: the live
// entries under the new name must match the disk (DESIGN §6.1, §7.4: the
// destination of a directory move is rescanned).
func TestCreateThenRenameParentIndexesChildren(t *testing.T) {
	e := theEnv
	for _, tree := range []string{e.plain, e.tmpfs} {
		t.Run(filepath.Base(tree), func(t *testing.T) {
			base := filepath.Join(tree, "reg-ev-crp")
			os.RemoveAll(base)
			d := filepath.Join(base, "d")
			mkdir(t, d, 0o755, 0, 0)
			writeFile(t, filepath.Join(d, "old.txt"), []byte("old\n"), 0o644, 0, 0)
			e.waitIdle(t)
			// Now, back to back: new file in d, append to an indexed file, rename d.
			if err := os.WriteFile(filepath.Join(d, "new.txt"), []byte("brand new\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			appendFile(t, filepath.Join(d, "old.txt"), []byte("appended\n"))
			if err := os.Rename(d, filepath.Join(base, "e")); err != nil {
				t.Fatal(err)
			}
			checkIndexMatchesFS(t, e, base)
			if t.Failed() {
				for _, r := range e.rows(t, nil, "changes", base, "-f", "time,event,path,old_path,source") {
					t.Logf("change: %v %v <- %v (%v)", r["event"], r["path"], r["old_path"], r["source"])
				}
			}
		})
	}
}

// Log rotation: append to a.log, rename it to b.log, create a new a.log,
// back to back (the indexer processes the jobs afterwards). Both files must
// be live with their current sizes (DESIGN §7.2: replacement deferred while
// a pending job names the path).
func TestLogRotationIndexesBothFiles(t *testing.T) {
	e := theEnv
	for _, tree := range []string{e.plain, e.tmpfs} {
		t.Run(filepath.Base(tree), func(t *testing.T) {
			base := filepath.Join(tree, "reg-ev-rot")
			os.RemoveAll(base)
			mkdir(t, base, 0o755, 0, 0)
			a, b := filepath.Join(base, "a.log"), filepath.Join(base, "b.log")
			writeFile(t, a, []byte("line1\n"), 0o644, 0, 0)
			e.waitIdle(t)
			appendFile(t, a, []byte("line2\n"))
			if err := os.Rename(a, b); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(a, []byte("new\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			checkIndexMatchesFS(t, e, base)
		})
	}
}

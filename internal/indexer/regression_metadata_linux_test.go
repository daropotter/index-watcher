//go:build linux

package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/daropotter/index-watcher/internal/model"
)

// A user who owns a directory inside a tree swaps it for a symlink to a
// directory they cannot read. Jobs naming paths below it must not make the
// indexer record the metadata (name, size, owner, mode) of the files behind
// the symlink under the user's path (DESIGN §7.2 step 2); the paths resolve
// beneath the tree root without following symlinks, so they count as gone.
func TestMetadataNotReadThroughSwappedParent(t *testing.T) {
	e := newEnv(t)
	secretDir := filepath.Join(filepath.Dir(e.root), "rootonly-meta")
	if err := os.Mkdir(secretDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const secret = "0123456789-secret-size"
	if err := os.WriteFile(filepath.Join(secretDir, "payroll.xlsx"), []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	e.write("bobdir/notes.txt", "mine")
	e.run(e.job(model.JobCreate, "bobdir"), e.job(model.JobCreate, "bobdir/notes.txt"))

	// Swap bobdir for a symlink to the secret directory.
	if err := os.Rename(e.p("bobdir"), e.p(".parked")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretDir, e.p("bobdir")); err != nil {
		t.Fatal(err)
	}
	e.run(e.job(model.JobCreate, "bobdir/payroll.xlsx"), e.job(model.JobAttrib, "bobdir/notes.txt"))

	if n := e.count(`SELECT COUNT(*) FROM entries WHERE path = ?`, e.p("bobdir/payroll.xlsx")); n != 0 {
		t.Fatalf("metadata of a file behind a swapped-in symlink was recorded (%d entries)", n)
	}
	if n := e.count(`SELECT COUNT(*) FROM versions WHERE size = ?`, len(secret)); n != 0 {
		t.Fatalf("the secret file's size leaked into %d versions", n)
	}

	// The symlink itself is indexed as a symlink when its job arrives.
	e.run(e.job(model.JobCreate, "bobdir"))
	if got := e.live("bobdir"); got == nil || got.kind != model.KindSymlink {
		t.Fatalf("bobdir after the swap: %+v", got)
	}
}

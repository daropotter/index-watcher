package indexer

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/daropotter/index-watcher/internal/fsmeta"
	"github.com/daropotter/index-watcher/internal/model"
)

// The indexer (root, CAP_DAC_READ_SEARCH) reads file content for hashes
// and thumbnails. A user who owns a directory inside a tree can swap it for
// a symlink to a directory they cannot read between the indexer's lstat and
// its open, and swap it back before any later check. The content of the
// file behind the symlink must never be recorded for the user's file
// (DESIGN §7.2 step 4). The swaps are done inside the stat hooks, i.e.
// exactly where a racing attacker would do them.
func TestContentNotReadThroughSwappedParent(t *testing.T) {
	e := newEnv(t)
	secretDir := filepath.Join(filepath.Dir(e.root), "rootonly")
	if err := os.Mkdir(secretDir, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := "root's private key material\n"
	if err := os.WriteFile(filepath.Join(secretDir, "img.txt"), []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	e.write("bobdir/img.txt", "decoy v1")
	e.run(e.job(model.JobCreate, "bobdir"), e.job(model.JobCreate, "bobdir/img.txt"))

	target := e.p("bobdir/img.txt")
	userDir, parked := e.p("bobdir"), e.p(".bobdir-parked")
	var (
		mu      sync.Mutex
		armed   = true
		swapped bool
	)
	swapBack := func() {
		if swapped {
			os.Remove(userDir)
			if err := os.Rename(parked, userDir); err != nil {
				t.Error(err)
			}
			swapped = false
		}
	}
	full := func(p string) (*model.FileMeta, error) {
		m, err := fsmeta.Lstat(p)
		mu.Lock()
		defer mu.Unlock()
		if armed && p == target && err == nil {
			armed = false
			// bobdir -> symlink to the unreadable directory
			if err := os.Rename(userDir, parked); err != nil {
				t.Error(err)
			}
			if err := os.Symlink(secretDir, userDir); err != nil {
				t.Error(err)
			}
			swapped = true
		}
		return m, err
	}
	basic := func(p string) (*model.FileMeta, error) {
		mu.Lock()
		if p == target {
			swapBack() // before the verification
		}
		mu.Unlock()
		return fsmeta.LstatBasic(p)
	}
	e.ix = e.newIndexer(Options{Lstat: full, LstatBasic: basic, Fstat: func(f *os.File) (*model.FileMeta, error) {
		mu.Lock()
		swapBack() // before the verification of the opened file, too
		mu.Unlock()
		return fsmeta.Fstat(f)
	}})

	e.write("bobdir/img.txt", "decoy v2")
	e.run(e.job(model.JobCloseWrite, "bobdir/img.txt"))

	sum := sha256.Sum256([]byte(secret))
	if got := e.live("bobdir/img.txt"); got.hash == hex.EncodeToString(sum[:]) {
		t.Fatalf("the hash of a file in %s was recorded for %s", secretDir, target)
	}
	// Without the race the hash is recorded.
	mu.Lock()
	swapBack()
	mu.Unlock()
	e.write("bobdir/img.txt", "decoy v3")
	e.run(e.job(model.JobCloseWrite, "bobdir/img.txt"))
	if got := e.live("bobdir/img.txt"); got.hash != sha("decoy v3") {
		t.Fatalf("hash %q after a normal write", got.hash)
	}
}

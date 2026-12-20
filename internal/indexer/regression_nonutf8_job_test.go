package indexer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/daropotter/index-watcher/internal/jobs"
	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/snowflake"
)

// Linux file names are byte strings; names that are not valid UTF-8 (Latin-1
// names from old systems, SMB/NFS shares, archives) are common. Rescans read
// them byte-exact from readdir, and live jobs must carry them byte-exact
// through the job files too (plain encoding/json would replace invalid bytes
// by U+FFFD): otherwise the delete job finds no entry and the deleted file
// stays live in the index.
func TestNonUTF8PathSurvivesJobQueue(t *testing.T) {
	e := newEnv(t)
	name := "caf\xe9.txt" // Latin-1 "café.txt"
	if err := os.WriteFile(filepath.Join(e.root, name), []byte("x"), 0o644); errors.Is(err, syscall.EILSEQ) {
		t.Skip("the filesystem rejects names that are not valid UTF-8 (APFS)")
	}
	e.write(name, "x")
	e.rescan("")
	e.live(name)

	e.remove(name)

	// Pass the delete job through the real on-disk queue, as the watcher
	// and the indexer do.
	dir := t.TempDir()
	gen, err := snowflake.New(1)
	if err != nil {
		t.Fatal(err)
	}
	w, err := jobs.NewWriter(dir, gen)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Write(&model.Job{Type: model.JobDelete, Tree: e.root, Path: filepath.Join(e.root, name), Source: "fanotify"}); err != nil {
		t.Fatal(err)
	}
	q, err := jobs.OpenQueue(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	j, err := q.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if j.Path != filepath.Join(e.root, name) {
		t.Fatalf("job path changed in transit: %q -> %q", filepath.Join(e.root, name), j.Path)
	}
	e.run(j)
	if r := e.entry(name); r != nil && !r.deleted {
		t.Fatalf("%q was deleted but is still live in the index", name)
	}
}

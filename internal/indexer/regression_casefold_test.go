package indexer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daropotter/index-watcher/internal/fsmeta"
	"github.com/daropotter/index-watcher/internal/model"
)

// caseInsensitive wraps a stat function so that the final path component
// is looked up case-insensitively, as on vfat, exfat, CIFS or a casefold
// ext4/tmpfs directory: lstat of any spelling succeeds and reports the same
// inode.
func caseInsensitive(f StatFunc) StatFunc {
	return func(p string) (*model.FileMeta, error) {
		m, err := f(p)
		if err == nil || !os.IsNotExist(err) {
			return m, err
		}
		dir, name := filepath.Split(p)
		ents, rerr := os.ReadDir(dir)
		if rerr != nil {
			return nil, err
		}
		for _, de := range ents {
			if strings.EqualFold(de.Name(), name) {
				m, ferr := f(filepath.Join(dir, de.Name()))
				if ferr != nil {
					return nil, ferr
				}
				m.Path, m.Name = p, name
				return m, nil
			}
		}
		return nil, err
	}
}

func caseInsensitiveIndexer(e *env) *Indexer {
	return e.newIndexer(Options{
		Lstat:      e.wrapStat(caseInsensitive(fsmeta.Lstat)),
		LstatBasic: e.wrapStat(caseInsensitive(fsmeta.LstatBasic)),
	})
}

// A case-only rename missed by the indexer (daemon stopped, share changed
// by another client) is found by the rescan as a move: the old spelling
// still "exists" for lstat but is not in the directory listing.
func TestCaseOnlyRenameOnCaseInsensitiveFS(t *testing.T) {
	e := newEnv(t)
	e.ix = caseInsensitiveIndexer(e)
	e.write("Photo.JPG", "img")
	e.rescan("")
	id := e.live("Photo.JPG").id
	e.rename("Photo.JPG", "photo.jpg")
	e.rescan("")
	e.rescan("")
	if got := e.livePaths(); len(got) != 2 || got[1] != "photo.jpg" {
		t.Fatalf("live entries %q, want the root and photo.jpg", got)
	}
	if e.live("photo.jpg").id != id {
		t.Errorf("photo.jpg is not the renamed entry; events %v", e.eventsOf())
	}
}

// Duplicates left by earlier versions (an entry for a spelling that only
// resolves case-insensitively) are removed by a rescan.
func TestRescanRemovesCaseAliasEntry(t *testing.T) {
	e := newEnv(t)
	e.write("Photo.JPG", "one")
	e.write("photo.jpg", "two")
	if ents, _ := os.ReadDir(e.root); len(ents) != 2 {
		t.Skip("the test directory is case-insensitive itself")
	}
	e.rescan("") // case-sensitive here: two files, two entries
	e.remove("Photo.JPG")
	e.ix = caseInsensitiveIndexer(e)
	e.rescan("")
	e.gone("Photo.JPG")
	e.live("photo.jpg")
}

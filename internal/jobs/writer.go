// Package jobs implements the on-disk job queue between the watcher and the
// indexer (see docs/DESIGN.md §5).
//
// A job is a small JSON file named after its snowflake id
// (<20 digits>.json). Writers stage the file in <dir>/.tmp and rename it
// into <dir>, so readers never see partial files. The reader (Queue) returns
// jobs in ascending id order and deletes each file once the job is done.
package jobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/snowflake"
)

const (
	tmpDirName = ".tmp"
	badDirName = ".bad"
	fileSuffix = ".json"
	dirMode    = 0o700
	fileMode   = 0o600
)

// Writer writes job files atomically (watcher side). It is safe for
// concurrent use.
type Writer struct {
	dir string
	tmp string
	gen *snowflake.Generator

	// mu serializes id assignment and publication, so that the order in
	// which job files appear in dir equals their id order for all jobs of
	// this writer. The queue relies on it to return one writer's jobs in id
	// order (see Queue); jobs of different writers may still arrive out of
	// order, since several writers share the directory.
	mu sync.Mutex
}

// NewWriter creates dir and dir/.tmp if needed.
func NewWriter(dir string, gen *snowflake.Generator) (*Writer, error) {
	if gen == nil {
		return nil, errors.New("jobs: nil id generator")
	}
	tmp := filepath.Join(dir, tmpDirName)
	if err := os.MkdirAll(tmp, dirMode); err != nil {
		return nil, fmt.Errorf("jobs: create %s: %w", tmp, err)
	}
	return &Writer{dir: dir, tmp: tmp, gen: gen}, nil
}

// Dir returns the queue directory.
func (w *Writer) Dir() string { return w.dir }

// Write assigns j.ID (if empty), j.V and j.Time (if zero) and writes the file
// atomically: the job is staged in dir/.tmp and renamed into dir.
//
// The file is deliberately not fsynced: during event storms the watcher
// writes thousands of jobs per second and a sync per job would throttle it
// to the disk's flush rate. Jobs lost in a crash or power failure are
// reconciled by the rescan the watcher emits for every tree at startup
// (scan.on_startup), and a torn file left behind is moved to .bad by the
// reader.
func (w *Writer) Write(j *model.Job) error {
	if j == nil {
		return errors.New("jobs: nil job")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if j.ID == "" {
		j.ID = snowflake.Format(w.gen.Next())
	} else if !validName(j.ID + fileSuffix) {
		return fmt.Errorf("jobs: invalid job id %q", j.ID)
	}
	j.V = model.JobVersion
	if j.Time.IsZero() {
		j.Time = time.Now().UTC()
	}
	data, err := json.Marshal(j)
	if err != nil {
		return fmt.Errorf("jobs: encode job %s: %w", j.ID, err)
	}
	name := j.ID + fileSuffix
	tmp := filepath.Join(w.tmp, name)
	if err := writeFile(tmp, data); err != nil {
		return fmt.Errorf("jobs: write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, filepath.Join(w.dir, name)); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("jobs: publish %s: %w", name, err)
	}
	return nil
}

func writeFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, fileMode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// validName reports whether name is a job file name: exactly
// snowflake.Width decimal digits followed by ".json".
func validName(name string) bool {
	if len(name) != snowflake.Width+len(fileSuffix) || name[snowflake.Width:] != fileSuffix {
		return false
	}
	for i := 0; i < snowflake.Width; i++ {
		if name[i] < '0' || name[i] > '9' {
			return false
		}
	}
	return true
}

// idFromName parses a job file name; ok is false for dotfiles and other
// names that are not job files.
func idFromName(name string) (int64, bool) {
	if !validName(name) {
		return 0, false
	}
	id, err := snowflake.Parse(name[:snowflake.Width])
	if err != nil {
		return 0, false
	}
	return id, true
}

// IndexerNode is the snowflake node id used for jobs written by the indexer
// process (CLI-triggered rescans), distinct from the watcher's node id.
func IndexerNode(node int) int { return (node + 512) % 1024 }

// CLINode is the snowflake node id used for jobs written by the CLI itself
// (index-watcher --direct rescan), distinct from the watcher and the indexer.
func CLINode(node int) int { return (node + 256) % 1024 }

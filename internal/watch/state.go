package watch

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/model"
)

// File names inside the data dir.
const (
	// TreesFileName holds the mount identity recorded for every tree.
	TreesFileName = "trees.json"
	// StatusFileName is the status written by a running watcher.
	StatusFileName = "watcher.status.json"
	// ControlDirName is the directory for requests to the watcher.
	ControlDirName = "control"
)

// Status is the state of a watcher. A running watcher writes it to
// <data_dir>/watcher.status.json on every state change and at most every
// two seconds otherwise. Times are RFC 3339 strings.
type Status struct {
	PID         int          `json:"pid"`
	StartedAt   string       `json:"started_at,omitempty"`
	UpdatedAt   string       `json:"updated_at,omitempty"`
	JobsOut     int64        `json:"jobs_out"`               // job files written
	WriteErrors int64        `json:"write_errors,omitempty"` // job files that could not be written
	Trees       []TreeStatus `json:"trees"`
}

// TreeStatus is the watcher's view of one tree.
type TreeStatus struct {
	Path         string `json:"path"`
	State        string `json:"state"` // unknown | online | offline | deleted
	Reason       string `json:"reason,omitempty"`
	Since        string `json:"since,omitempty"`
	Backend      string `json:"backend,omitempty"` // fanotify | inotify | scan ("" = none)
	BackendError string `json:"backend_error,omitempty"`
	MountPoint   string `json:"mount_point,omitempty"`
	FSType       string `json:"fs_type,omitempty"`
	Network      bool   `json:"network,omitempty"`
	ScanInterval string `json:"scan_interval,omitempty"` // "" = events only
	LastScan     string `json:"last_scan,omitempty"`     // last rescan job written
	NextScan     string `json:"next_scan,omitempty"`
}

// Tree states reported in TreeStatus.State besides model.TreeOnline,
// model.TreeOffline and model.TreeUnknown.
const TreeDeleted = "deleted"

// StatusPath returns the path of the watcher status file.
func StatusPath(cfg *config.Config) string { return filepath.Join(cfg.DataDir, StatusFileName) }

// ControlDir returns the watcher's request directory.
func ControlDir(cfg *config.Config) string { return filepath.Join(cfg.DataDir, ControlDirName) }

// ReadStatus reads the status file written by the watcher. The file may be
// stale if no watcher runs; callers check the watcher lock for that.
func ReadStatus(cfg *config.Config) (*Status, error) {
	b, err := os.ReadFile(StatusPath(cfg))
	if err != nil {
		return nil, fmt.Errorf("watch: read status: %w", err)
	}
	var s Status
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("watch: parse %s: %w", StatusPath(cfg), err)
	}
	return &s, nil
}

// identityFile is the format of <data_dir>/trees.json.
type identityFile struct {
	Version int                            `json:"version"`
	Trees   map[string]model.MountIdentity `json:"trees"`
}

// loadIdentities reads trees.json; a missing file yields an empty map.
func loadIdentities(path string) (map[string]model.MountIdentity, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]model.MountIdentity{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("watch: read %s: %w", path, err)
	}
	var f identityFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("watch: parse %s: %w", path, err)
	}
	if f.Trees == nil {
		f.Trees = map[string]model.MountIdentity{}
	}
	return f.Trees, nil
}

// saveIdentities writes trees.json atomically and durably.
func saveIdentities(path string, ids map[string]model.MountIdentity) error {
	b, err := json.MarshalIndent(identityFile{Version: 1, Trees: ids}, "", "  ")
	if err != nil {
		return fmt.Errorf("watch: encode identities: %w", err)
	}
	return writeFileAtomic(path, append(b, '\n'), true)
}

// writeFileAtomic writes data to a hidden temporary file in the target
// directory and renames it over path (mode 0600). With durable set the
// file is fsynced before the rename.
func writeFileAtomic(path string, data []byte, durable bool) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("watch: create temporary file for %s: %w", path, err)
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return fmt.Errorf("watch: chmod %s: %w", tmp, err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("watch: write %s: %w", tmp, err)
	}
	if durable {
		if err := f.Sync(); err != nil {
			f.Close()
			return fmt.Errorf("watch: sync %s: %w", tmp, err)
		}
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("watch: close %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("watch: rename %s: %w", path, err)
	}
	ok = true
	return nil
}

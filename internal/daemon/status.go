package daemon

import (
	"slices"
	"strings"
	"time"

	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/engine"
	"github.com/daropotter/index-watcher/internal/indexer"
	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/watch"
)

// Status row roles.
const (
	RoleRowIndexer = "indexer"
	RoleRowWatcher = "watcher"
	RoleRowTree    = "tree"
)

// Process states in status rows.
const (
	StateRunning = "running"
	StateStopped = "stopped"
	StateUnknown = "unknown"
)

// StatusFields lists every field a status row may carry, in display order.
var StatusFields = []string{
	"role", "state", "pid", "version", "queue_len", "jobs_processed", "jobs_written",
	"last_job_id", "last_job_at", "scanning", "last_error", "hash_algo",
	"path", "backend", "fs_type", "reason", "scan_interval", "last_scan", "watcher_state",
	"started_at", "updated_at",
}

// StatusInput is everything BuildStatusRows needs. Nil pointers mean
// "not known".
type StatusInput struct {
	Cfg     *config.Config
	Version string

	IndexerState string // running | stopped | unknown
	IndexerPID   int
	Indexer      *indexer.Status

	WatcherState string
	WatcherPID   int
	Watcher      *watch.Status

	Trees []model.TreeState // database view (state as recorded by the indexer)
}

// BuildStatusRows renders the status rows: one for the indexer, one for the
// watcher and one per tree (configured trees first, then trees only known
// to the database or the watcher). Times are RFC 3339 strings.
func BuildStatusRows(in StatusInput) []engine.Row {
	var rows []engine.Row

	ix := engine.Row{"role": RoleRowIndexer, "state": orUnknown(in.IndexerState)}
	if in.IndexerPID > 0 {
		ix["pid"] = int64(in.IndexerPID)
	}
	if in.Version != "" {
		ix["version"] = in.Version
	}
	if in.Cfg != nil {
		ix["hash_algo"] = in.Cfg.Hash.Algorithm
	}
	if s := in.Indexer; s != nil {
		ix["queue_len"] = int64(s.QueueLen)
		ix["jobs_processed"] = s.JobsProcessed
		ix["last_job_id"] = s.LastJobID
		ix["last_job_at"] = s.LastJobAt
		ix["scanning"] = s.Scanning
		ix["last_error"] = s.LastError
	}
	rows = append(rows, ix)

	w := engine.Row{"role": RoleRowWatcher, "state": orUnknown(in.WatcherState)}
	if in.WatcherPID > 0 {
		w["pid"] = int64(in.WatcherPID)
	}
	if s := in.Watcher; s != nil {
		if in.WatcherPID <= 0 && s.PID > 0 && in.WatcherState == StateRunning {
			w["pid"] = int64(s.PID)
		}
		w["jobs_written"] = s.JobsOut
		w["started_at"] = s.StartedAt
		w["updated_at"] = s.UpdatedAt
	}
	rows = append(rows, w)

	// Trees: union of configured, database and watcher views.
	type treeInfo struct {
		configured bool
		db         *model.TreeState
		watcher    *watch.TreeStatus
		cfg        *config.Tree
	}
	infos := map[string]*treeInfo{}
	var order []string
	get := func(p string) *treeInfo {
		ti := infos[p]
		if ti == nil {
			ti = &treeInfo{}
			infos[p] = ti
			order = append(order, p)
		}
		return ti
	}
	if in.Cfg != nil {
		for i := range in.Cfg.Trees {
			ti := get(in.Cfg.Trees[i].Path)
			ti.configured = true
			ti.cfg = &in.Cfg.Trees[i]
		}
	}
	extra := len(order)
	for i := range in.Trees {
		get(in.Trees[i].Path).db = &in.Trees[i]
	}
	if in.Watcher != nil && in.WatcherState == StateRunning {
		for i := range in.Watcher.Trees {
			get(in.Watcher.Trees[i].Path).watcher = &in.Watcher.Trees[i]
		}
	}
	slices.Sort(order[extra:])

	for _, p := range order {
		ti := infos[p]
		r := engine.Row{"role": RoleRowTree, "path": p}
		state := StateUnknown
		if ti.db != nil {
			state = ti.db.State
			if ti.db.StateReason != "" {
				r["reason"] = ti.db.StateReason
			}
			if ti.db.LastScanNs > 0 {
				r["last_scan"] = time.Unix(0, ti.db.LastScanNs).UTC().Format(time.RFC3339)
			}
			if ti.db.Identity != nil {
				r["fs_type"] = ti.db.Identity.FSType
			}
		}
		if ti.cfg != nil {
			r["backend"] = ti.cfg.BackendFor()
		}
		if ti.watcher != nil {
			r["watcher_state"] = ti.watcher.State
			if ti.watcher.Backend != "" {
				r["backend"] = ti.watcher.Backend
			}
			if ti.watcher.FSType != "" {
				r["fs_type"] = ti.watcher.FSType
			}
			if ti.watcher.ScanInterval != "" {
				r["scan_interval"] = ti.watcher.ScanInterval
			}
			if ti.db == nil || state == StateUnknown {
				state = ti.watcher.State
				if ti.watcher.Reason != "" {
					r["reason"] = ti.watcher.Reason
				}
			}
		}
		if !ti.configured {
			// Known to the database or the watcher, but removed from the
			// configuration.
			state = "removed"
		}
		r["state"] = orUnknown(state)
		rows = append(rows, r)
	}
	return rows
}

func orUnknown(s string) string {
	if s == "" {
		return StateUnknown
	}
	return s
}

// RedactStatusRow removes details a non-root caller must not see: paths
// being scanned and error messages may name files in directories the
// caller cannot access.
func RedactStatusRow(r engine.Row) engine.Row {
	out := engine.Row{}
	for k, v := range r {
		switch k {
		case "last_error":
			if s, _ := v.(string); s != "" {
				out[k] = "(hidden)"
			}
			continue
		case "scanning":
			if s, _ := v.(string); strings.TrimSpace(s) != "" {
				out[k] = "yes"
			}
			continue
		case "reason":
			// Offline reasons may embed paths below the tree root.
			if red := engine.RedactReason(v); red != nil {
				out[k] = red
			}
			continue
		}
		out[k] = v
	}
	return out
}

package engine

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/daropotter/index-watcher/internal/access"
	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/store"
)

// projectFields validates requested fields of ops that do not go through
// the SQL path and returns the fields to emit (nil = all).
func projectFields(op string, requested []string) ([]string, error) {
	if len(requested) == 0 {
		return DefaultFields(op), nil
	}
	valid := FieldNames(op)
	var out []string
	for _, f := range requested {
		f = strings.ToLower(strings.TrimSpace(f))
		if f == "" || slices.Contains(out, f) {
			continue
		}
		if valid != nil && !slices.Contains(valid, f) {
			return nil, usagef("unknown field %q for %s (available: %s)", f, op, strings.Join(valid, ", "))
		}
		out = append(out, f)
	}
	return out, nil
}

func project(row Row, fields []string) Row {
	if fields == nil {
		return maps.Clone(row)
	}
	out := make(Row, len(fields))
	for _, f := range fields {
		out[f] = row[f]
	}
	return out
}

// statusOp emits the hash algorithm (needed by non-root clients for
// "hash --file") followed by the rows of the status provider.
func (r *run) statusOp() (Summary, error) {
	rows := []Row{{"key": "hash_algo", "value": r.cfg.Hash.Algorithm}}
	if f := r.e.status.Load(); f != nil && *f != nil {
		rows = append(rows, (*f)()...)
	}
	var fields []string
	if len(r.req.Fields) > 0 {
		fields = r.fields
	}
	for _, row := range rows {
		if r.limitReached() {
			break
		}
		if r.k != nil && !r.statusRowVisible(row) {
			continue
		}
		if err := r.emitRow(project(row, fields)); err != nil {
			return Summary{}, err
		}
	}
	return Summary{Count: r.count}, nil
}

func (r *run) statusRowVisible(row Row) bool {
	for _, key := range []string{"path", "tree"} {
		if s, ok := row[key].(string); ok && s != "" && !r.k.Visible(s) {
			return false
		}
	}
	return true
}

func nsOrNil(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func strOrNil(s sql.NullString) any {
	if !s.Valid || s.String == "" {
		return nil
	}
	return s.String
}

// RedactReason returns the form of a tree state reason (or another free-text
// status message) shown to non-root callers: reasons produced by the
// indexer embed error messages that name files below the tree root (for
// example "indexer: statx /tree/alice/salary.ods: input/output error"), so
// any reason containing a path separator is replaced by "(hidden)". Fixed
// reasons such as "unmounted" or "mount changed" are kept. nil and "" stay
// nil.
func RedactReason(v any) any {
	s, _ := v.(string)
	switch {
	case s == "":
		return nil
	case strings.Contains(s, "/"):
		return "(hidden)"
	}
	return s
}

// trees lists recorded and configured trees. Non-root callers see only
// trees whose root is visible to them, without entry counts, mount sources
// or reasons that may name files (RedactReason).
func (r *run) trees() (Summary, error) {
	rows, err := r.tx.QueryContext(r.ctx, `
		SELECT t.path, t.state, t.state_reason, t.state_changed_ns, t.mount_point, t.fs_type,
		       t.mount_source, t.last_scan_ns,
		       (SELECT COUNT(*) FROM entries e WHERE e.tree_id = t.id AND e.deleted_ns IS NULL)
		FROM trees t ORDER BY t.path`)
	if err != nil {
		return Summary{}, fmt.Errorf("trees query: %w", err)
	}
	var list []Row
	seen := map[string]bool{}
	for rows.Next() {
		var (
			path, state, reason      string
			changed, lastScan, count int64
			mp, fsType, src          sql.NullString
		)
		if err := rows.Scan(&path, &state, &reason, &changed, &mp, &fsType, &src, &lastScan, &count); err != nil {
			rows.Close()
			return Summary{}, fmt.Errorf("trees query: %w", err)
		}
		seen[path] = true
		row := Row{
			"path": path, "state": state, "reason": strOrNil(sql.NullString{String: reason, Valid: true}),
			"state_changed": nsOrNil(changed), "mount_point": strOrNil(mp), "fs_type": strOrNil(fsType),
			"mount_source": strOrNil(src), "last_scan": nsOrNil(lastScan), "entries": count,
			"configured": false, "backend": nil,
		}
		if t := r.cfg.FindTree(path); t != nil {
			row["configured"], row["backend"] = true, t.BackendFor()
		}
		list = append(list, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return Summary{}, fmt.Errorf("trees query: %w", err)
	}
	rows.Close()
	for _, t := range r.cfg.Trees {
		if seen[t.Path] {
			continue
		}
		list = append(list, Row{
			"path": t.Path, "state": model.TreeUnknown, "reason": nil, "state_changed": nil,
			"mount_point": nil, "fs_type": nil, "mount_source": nil, "last_scan": nil,
			"entries": int64(0), "configured": true, "backend": t.BackendFor(),
		})
	}
	slices.SortFunc(list, func(a, b Row) int { return strings.Compare(a["path"].(string), b["path"].(string)) })
	for _, row := range list {
		if r.limitReached() {
			break
		}
		if r.k != nil {
			if !r.k.Visible(row["path"].(string)) {
				continue
			}
			row["entries"] = nil // counts would reveal files the caller cannot see
			row["reason"] = RedactReason(row["reason"])
			row["mount_source"] = nil // server/share or device names are not the caller's business
		}
		if err := r.emitRow(project(row, r.fields)); err != nil {
			return Summary{}, err
		}
	}
	return Summary{Count: r.count}, nil
}

// rescan queues rescan jobs for a path inside a configured tree, or for
// every configured tree when no path is given.
func (e *Engine) rescan(req *Request, c access.Creds, cfg *config.Config, emit func(Row) error) (Summary, error) {
	fields, err := projectFields(OpRescan, req.Fields)
	if err != nil {
		return Summary{}, err
	}
	p, err := cleanAbs(req.Path)
	if err != nil {
		return Summary{}, &UsageError{Err: err}
	}
	type target struct{ tree, path string }
	var targets []target
	if p == "" {
		for _, t := range cfg.Trees {
			targets = append(targets, target{t.Path, t.Path})
		}
		if len(targets) == 0 {
			return Summary{}, usagef("no trees configured")
		}
	} else {
		t := cfg.TreeFor(p)
		if t == nil {
			return Summary{}, usagef("%s is not inside a configured tree", p)
		}
		targets = append(targets, target{t.Path, p})
	}
	w, err := e.jobWriterFor(cfg)
	if err != nil {
		return Summary{}, err
	}
	sum := Summary{}
	for _, t := range targets {
		j := &model.Job{
			Type:   model.JobRescan,
			Tree:   t.tree,
			Path:   t.path,
			Source: "cli",
			Reason: fmt.Sprintf("requested by uid %d (pid %d)", c.UID, c.PID),
		}
		if err := w.Write(j); err != nil {
			return sum, fmt.Errorf("queue rescan of %s: %w", t.path, err)
		}
		if err := emit(project(Row{"path": t.path, "tree": t.tree, "id": j.ID}, fields)); err != nil {
			return sum, err
		}
		sum.Count++
	}
	sum.Message = fmt.Sprintf("rescan queued for %d path(s)", sum.Count)
	return sum, nil
}

func (e *Engine) doPrune(ctx context.Context, req *Request) (Summary, error) {
	if req.Before <= 0 {
		return Summary{}, usagef("prune requires a positive 'before' time")
	}
	e.mu.Lock()
	prune := e.prune
	e.mu.Unlock()
	if prune == nil {
		return Summary{}, fmt.Errorf("prune: no database")
	}
	n, err := prune(ctx, req.Before)
	if err != nil {
		return Summary{}, fmt.Errorf("prune: %w", err)
	}
	return Summary{
		Count:   int(n),
		Message: fmt.Sprintf("pruned %d rows older than %s", n, time.Unix(0, req.Before).UTC().Format(time.RFC3339)),
	}, nil
}

// doResetMount forgets the recorded mount identity of a tree in the
// database and asks the watcher to re-evaluate the tree.
func (e *Engine) doResetMount(ctx context.Context, req *Request, cfg *config.Config) (Summary, error) {
	p, err := cleanAbs(req.Path)
	if err != nil {
		return Summary{}, &UsageError{Err: err}
	}
	if p == "" {
		return Summary{}, usagef("reset-mount requires a tree path")
	}
	if cfg.FindTree(p) == nil {
		return Summary{}, usagef("%s is not a configured tree root", p)
	}
	e.mu.Lock()
	resetID, reset := e.resetIdentity, e.resetMount
	e.mu.Unlock()
	if resetID == nil {
		return Summary{}, fmt.Errorf("reset-mount: no database")
	}
	if err := resetID(ctx, p); err != nil {
		return Summary{}, fmt.Errorf("reset-mount %s: %w", p, err)
	}
	if reset != nil {
		if err := reset(cfg, p); err != nil {
			return Summary{}, fmt.Errorf("reset-mount %s: notify watcher: %w", p, err)
		}
	}
	return Summary{Message: fmt.Sprintf("mount identity of %s reset; the watcher re-evaluates the tree", p)}, nil
}

// resetTreeIdentity forgets the recorded mount identity of the tree at path.
// It writes through the store's write connection (Store.Begin): Store.DB is
// the query_only read pool, and the write connection serializes the update
// with the indexer's batches, which re-read tree rows in every transaction.
// A configured tree that has no row yet gets one (the indexer would create
// it on its first job anyway).
func resetTreeIdentity(ctx context.Context, s *store.Store, path string) error {
	tx, err := s.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	ts, err := tx.EnsureTree(path)
	if err != nil {
		return err
	}
	if err := tx.ResetTreeIdentity(ts.ID); err != nil {
		return err
	}
	return tx.Commit()
}

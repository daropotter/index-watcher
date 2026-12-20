package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/daropotter/index-watcher/internal/model"
)

// JobsDoneRetention is how long applied job ids are remembered.
const JobsDoneRetention = 7 * 24 * time.Hour

// SplitPath returns the parent directory and base name of a clean absolute
// path, as stored in parent_path/name. The parent of "/" is "".
func SplitPath(p string) (parent, name string) {
	if p == "/" {
		return "", "/"
	}
	dir, base := path.Split(p)
	if dir != "/" {
		dir = strings.TrimSuffix(dir, "/")
	}
	return dir, base
}

// EncodeXattrs encodes xattrs as JSON {"name": "base64"}; nil/empty => "".
// Keys are sorted, so equal maps encode identically.
func EncodeXattrs(x map[string][]byte) (string, error) {
	if len(x) == 0 {
		return "", nil
	}
	b, err := json.Marshal(x) // []byte values are base64 (std) encoded
	if err != nil {
		return "", fmt.Errorf("store: encode xattrs: %w", err)
	}
	return string(b), nil
}

// DecodeXattrs is the inverse of EncodeXattrs.
func DecodeXattrs(s string) (map[string][]byte, error) {
	if s == "" {
		return nil, nil
	}
	var x map[string][]byte
	if err := json.Unmarshal([]byte(s), &x); err != nil {
		return nil, fmt.Errorf("store: decode xattrs: %w", err)
	}
	return x, nil
}

// EncodeACL encodes an ACL as compact JSON; nil => "".
func EncodeACL(a *model.ACL) (string, error) {
	if a == nil {
		return "", nil
	}
	b, err := json.Marshal(a)
	if err != nil {
		return "", fmt.Errorf("store: encode acl: %w", err)
	}
	return string(b), nil
}

// DecodeACL is the inverse of EncodeACL.
func DecodeACL(s string) (*model.ACL, error) {
	if s == "" {
		return nil, nil
	}
	var a model.ACL
	if err := json.Unmarshal([]byte(s), &a); err != nil {
		return nil, fmt.Errorf("store: decode acl: %w", err)
	}
	return &a, nil
}

// Trees lists all trees ordered by path.
func (s *Store) Trees(ctx context.Context) ([]model.TreeState, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+treeCols+` FROM trees ORDER BY path`)
	if err != nil {
		return nil, fmt.Errorf("store: trees: %w", err)
	}
	defer rows.Close()
	var out []model.TreeState
	for rows.Next() {
		ts, err := scanTree(rows)
		if err != nil {
			return nil, fmt.Errorf("store: trees: %w", err)
		}
		out = append(out, *ts)
	}
	return out, rows.Err()
}

// Thumbnail loads a thumbnail; (nil, nil) if there is none with this id.
func (s *Store) Thumbnail(ctx context.Context, id int64) (*model.Thumbnail, error) {
	var th model.Thumbnail
	err := s.DB.QueryRowContext(ctx, `SELECT id, sha256, mime, width, height, data FROM thumbnails WHERE id = ?`, id).
		Scan(&th.ID, &th.SHA256, &th.MIME, &th.Width, &th.Height, &th.Data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: thumbnail %d: %w", id, err)
	}
	return &th, nil
}

// LatestState returns the latest known version (live or last before
// deletion) of the entry at path, or (nil, nil) if the path was never seen.
// A live entry is preferred; otherwise the most recently deleted one.
func (s *Store) LatestState(ctx context.Context, p string) (*model.FileMeta, error) {
	row := s.DB.QueryRowContext(ctx, `SELECT v.path, v.parent_path, v.name, v.kind, v.size, v.mode, v.uid, v.gid,
			v.nlink, v.dev, v.inode, v.mtime_ns, v.ctime_ns, v.atime_ns, v.btime_ns, v.symlink_target, v.flags,
			v.xattrs, v.acl, v.hash_algo, v.hash, v.thumb_id`+entryFrom+`
		WHERE e.path = ?
		ORDER BY e.deleted_ns IS NULL DESC, e.deleted_ns DESC, e.id DESC LIMIT 1`, p)
	m, err := scanMeta(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: latest state %s: %w", p, err)
	}
	return m, nil
}

// Prune deletes history older than before (Unix ns) and returns the number
// of removed rows:
//
//   - closed versions with valid_to_ns < before, except the current (for
//     deleted entries: last) version of their entry;
//   - entries deleted before the cutoff, with all their versions and events;
//   - events older than before that no remaining version refers to;
//   - thumbnails no version refers to;
//   - jobs_done rows older than JobsDoneRetention.
func (s *Store) Prune(ctx context.Context, before int64) (int64, error) {
	tx, err := s.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var total int64
	steps := []struct {
		what  string
		query string
		args  []any
	}{
		{"deleted entries' versions", `DELETE FROM versions WHERE entry_id IN
			(SELECT id FROM entries WHERE deleted_ns IS NOT NULL AND deleted_ns < ?)`, []any{before}},
		{"deleted entries' events", `DELETE FROM events WHERE entry_id IN
			(SELECT id FROM entries WHERE deleted_ns IS NOT NULL AND deleted_ns < ?)`, []any{before}},
		{"deleted entries", `DELETE FROM entries WHERE deleted_ns IS NOT NULL AND deleted_ns < ?`, []any{before}},
		{"closed versions", `DELETE FROM versions WHERE valid_to_ns IS NOT NULL AND valid_to_ns < ?
			AND id NOT IN (SELECT current_version_id FROM entries WHERE current_version_id IS NOT NULL)`, []any{before}},
		{"old events", `DELETE FROM events WHERE time_ns < ?
			AND id NOT IN (SELECT event_id FROM versions WHERE event_id IS NOT NULL)`, []any{before}},
		{"orphan thumbnails", `DELETE FROM thumbnails
			WHERE id NOT IN (SELECT thumb_id FROM versions WHERE thumb_id IS NOT NULL)`, nil},
		{"jobs_done", `DELETE FROM jobs_done WHERE done_ns < ?`,
			[]any{time.Now().Add(-JobsDoneRetention).UnixNano()}},
	}
	for _, st := range steps {
		res, err := tx.tx.ExecContext(ctx, st.query, st.args...)
		if err != nil {
			return 0, fmt.Errorf("store: prune %s: %w", st.what, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		total += n
	}
	// Remaining events must not point at removed versions.
	if _, err := tx.tx.ExecContext(ctx, `UPDATE events SET version_id = NULL
		WHERE version_id IS NOT NULL AND version_id NOT IN (SELECT id FROM versions)`); err != nil {
		return 0, fmt.Errorf("store: prune: unlink events: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return total, nil
}

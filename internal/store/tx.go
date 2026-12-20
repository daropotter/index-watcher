package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/daropotter/index-watcher/internal/model"
)

// Tx is a write transaction. It is not safe for concurrent use.
//
// The context given to Begin is used for every statement; when it is
// canceled database/sql rolls the transaction back. Callers that want to
// finish a batch after cancellation should pass context.WithoutCancel.
type Tx struct {
	s     *Store
	tx    *sql.Tx
	ctx   context.Context
	stmts map[string]*sql.Stmt
	done  bool
}

// Begin starts a write transaction (BEGIN IMMEDIATE on the single write
// connection, so writers are serialized).
func (s *Store) Begin(ctx context.Context) (*Tx, error) {
	if s.wdb == nil {
		return nil, ErrReadOnly
	}
	tx, err := s.wdb.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: begin: %w", err)
	}
	return &Tx{s: s, tx: tx, ctx: ctx, stmts: map[string]*sql.Stmt{}}, nil
}

// Commit commits the transaction.
func (t *Tx) Commit() error {
	if t.done {
		return sql.ErrTxDone
	}
	t.done = true
	if err := t.tx.Commit(); err != nil {
		return fmt.Errorf("store: commit: %w", err)
	}
	return nil
}

// Rollback aborts the transaction. Calling it after Commit or Rollback is a
// no-op returning nil, so it can be deferred.
func (t *Tx) Rollback() error {
	if t.done {
		return nil
	}
	t.done = true
	if err := t.tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return fmt.Errorf("store: rollback: %w", err)
	}
	return nil
}

// Savepoint starts a nested savepoint (SAVEPOINT name). name must be a
// plain identifier.
func (t *Tx) Savepoint(name string) error {
	_, err := t.tx.ExecContext(t.ctx, "SAVEPOINT "+name)
	if err != nil {
		return fmt.Errorf("store: savepoint: %w", err)
	}
	return nil
}

// RollbackTo undoes everything since the savepoint and removes it.
func (t *Tx) RollbackTo(name string) error {
	if _, err := t.tx.ExecContext(t.ctx, "ROLLBACK TO "+name); err != nil {
		return fmt.Errorf("store: rollback to savepoint: %w", err)
	}
	return t.Release(name)
}

// Release keeps the changes since the savepoint and removes it.
func (t *Tx) Release(name string) error {
	if _, err := t.tx.ExecContext(t.ctx, "RELEASE "+name); err != nil {
		return fmt.Errorf("store: release savepoint: %w", err)
	}
	return nil
}

func (t *Tx) stmt(query string) (*sql.Stmt, error) {
	if st, ok := t.stmts[query]; ok {
		return st, nil
	}
	// Statements are prepared on the transaction itself: the write pool has
	// a single connection, which the transaction holds, so preparing on the
	// pool would deadlock. database/sql closes them when the tx ends.
	st, err := t.tx.PrepareContext(t.ctx, query)
	if err != nil {
		return nil, err
	}
	t.stmts[query] = st
	return st, nil
}

func (t *Tx) exec(query string, args ...any) (sql.Result, error) {
	st, err := t.stmt(query)
	if err != nil {
		return nil, err
	}
	return st.ExecContext(t.ctx, args...)
}

func (t *Tx) query(query string, args ...any) (*sql.Rows, error) {
	st, err := t.stmt(query)
	if err != nil {
		return nil, err
	}
	return st.QueryContext(t.ctx, args...)
}

func (t *Tx) queryRow(query string, args ...any) *sql.Row {
	st, err := t.stmt(query)
	if err != nil {
		// Surface the prepare error through Scan.
		return t.tx.QueryRowContext(t.ctx, query, args...)
	}
	return st.QueryRowContext(t.ctx, args...)
}

// ---- trees ----

const treeCols = `id, path, state, state_reason, state_changed_ns, mount_point, fs_type, mount_source, last_scan_ns,
	mount_root, fs_id`

func scanTree(sc interface{ Scan(...any) error }) (*model.TreeState, error) {
	var ts model.TreeState
	var mp, ft, src, root, fsid sql.NullString
	if err := sc.Scan(&ts.ID, &ts.Path, &ts.State, &ts.StateReason, &ts.StateChangedNs, &mp, &ft, &src, &ts.LastScanNs,
		&root, &fsid); err != nil {
		return nil, err
	}
	if mp.Valid {
		ts.Identity = &model.MountIdentity{MountPoint: mp.String, FSType: ft.String, Source: src.String,
			Root: root.String, FSID: fsid.String}
	}
	return &ts, nil
}

// nullString maps "" to NULL (identity fields not known).
func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// EnsureTree returns the tree row, creating it in state unknown.
func (t *Tx) EnsureTree(p string) (*model.TreeState, error) {
	if _, err := t.exec(`INSERT INTO trees(path) VALUES(?) ON CONFLICT(path) DO NOTHING`, p); err != nil {
		return nil, fmt.Errorf("store: ensure tree %s: %w", p, err)
	}
	ts, err := scanTree(t.queryRow(`SELECT `+treeCols+` FROM trees WHERE path = ?`, p))
	if err != nil {
		return nil, fmt.Errorf("store: load tree %s: %w", p, err)
	}
	return ts, nil
}

// TreeByID loads a tree row (nil, nil if there is none).
func (t *Tx) TreeByID(id int64) (*model.TreeState, error) {
	ts, err := scanTree(t.queryRow(`SELECT `+treeCols+` FROM trees WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: load tree %d: %w", id, err)
	}
	return ts, nil
}

// execOne executes a statement that must affect at least one row.
func (t *Tx) execOne(what, query string, args ...any) error {
	res, err := t.exec(query, args...)
	if err != nil {
		return fmt.Errorf("store: %s: %w", what, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: %s: %w", what, err)
	}
	if n == 0 {
		return fmt.Errorf("store: %s: no such row", what)
	}
	return nil
}

// SetTreeState updates state; id (if non-nil) is recorded as the mount identity.
func (t *Tx) SetTreeState(treeID int64, state, reason string, at int64, id *model.MountIdentity) error {
	if id != nil {
		return t.execOne("set tree state", `UPDATE trees SET state = ?, state_reason = ?, state_changed_ns = ?,
			mount_point = ?, fs_type = ?, mount_source = ?, mount_root = ?, fs_id = ? WHERE id = ?`,
			state, reason, at, id.MountPoint, id.FSType, id.Source, nullString(id.Root), nullString(id.FSID), treeID)
	}
	return t.execOne("set tree state", `UPDATE trees SET state = ?, state_reason = ?, state_changed_ns = ? WHERE id = ?`,
		state, reason, at, treeID)
}

// ResetTreeIdentity forgets the recorded mount identity.
func (t *Tx) ResetTreeIdentity(treeID int64) error {
	return t.execOne("reset tree identity", `UPDATE trees SET mount_point = NULL, fs_type = NULL, mount_source = NULL,
		mount_root = NULL, fs_id = NULL WHERE id = ?`,
		treeID)
}

// SetTreeScanned records the end of a rescan.
func (t *Tx) SetTreeScanned(treeID int64, at int64) error {
	return t.execOne("set tree scanned", `UPDATE trees SET last_scan_ns = ? WHERE id = ?`, at, treeID)
}

// ---- entries ----

// entryCols selects an entry joined with its current version.
const entryCols = `e.id, e.tree_id, e.first_seen_ns, e.created_ns, e.deleted_ns,
	v.id, v.seq, v.path, v.parent_path, v.name, v.kind, v.size, v.mode, v.uid, v.gid, v.nlink,
	v.dev, v.inode, v.mtime_ns, v.ctime_ns, v.atime_ns, v.btime_ns, v.symlink_target, v.flags,
	v.xattrs, v.acl, v.hash_algo, v.hash, v.thumb_id`

const entryFrom = ` FROM entries e JOIN versions v ON v.id = e.current_version_id `

func scanEntry(sc interface{ Scan(...any) error }) (*model.EntryState, error) {
	var e model.EntryState
	var created, deleted sql.NullInt64
	m, err := scanMeta(sc, &e.EntryID, &e.TreeID, &e.FirstSeenNs, &created, &deleted, &e.VersionID, &e.VersionSeq)
	if err != nil {
		return nil, err
	}
	if created.Valid {
		e.CreatedNs = &created.Int64
	}
	if deleted.Valid {
		e.DeletedNs = &deleted.Int64
	}
	e.Meta = *m
	return &e, nil
}

// scanMeta scans the version columns (in entryCols order, starting at
// v.path) after the given leading destinations.
func scanMeta(sc interface{ Scan(...any) error }, lead ...any) (*model.FileMeta, error) {
	var m model.FileMeta
	var mode, uid, gid, nlink, dev, inode, flags int64
	var btime, thumb sql.NullInt64
	var xattrs, acl string
	dst := append(lead, &m.Path, &m.ParentPath, &m.Name, &m.Kind, &m.Size, &mode, &uid, &gid, &nlink,
		&dev, &inode, &m.MtimeNs, &m.CtimeNs, &m.AtimeNs, &btime, &m.SymlinkTarget, &flags,
		&xattrs, &acl, &m.HashAlgo, &m.Hash, &thumb)
	if err := sc.Scan(dst...); err != nil {
		return nil, err
	}
	m.Mode, m.UID, m.GID, m.Flags = uint32(mode), uint32(uid), uint32(gid), uint32(flags)
	m.Nlink, m.Dev, m.Inode = uint64(nlink), uint64(dev), uint64(inode)
	if btime.Valid {
		m.BtimeNs = &btime.Int64
	}
	if thumb.Valid {
		m.ThumbID = &thumb.Int64
	}
	var err error
	if m.Xattrs, err = DecodeXattrs(xattrs); err != nil {
		return nil, err
	}
	if m.ACL, err = DecodeACL(acl); err != nil {
		return nil, err
	}
	return &m, nil
}

func (t *Tx) entries(query string, args ...any) ([]*model.EntryState, error) {
	rows, err := t.query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.EntryState
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// LiveEntryByPath returns the live entry at path or nil.
func (t *Tx) LiveEntryByPath(p string) (*model.EntryState, error) {
	e, err := scanEntry(t.queryRow(`SELECT `+entryCols+entryFrom+`WHERE e.path = ? AND e.deleted_ns IS NULL`, p))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: live entry %s: %w", p, err)
	}
	return e, nil
}

// LiveEntryByID returns the entry with this id if it is live, else nil.
func (t *Tx) LiveEntryByID(id int64) (*model.EntryState, error) {
	e, err := scanEntry(t.queryRow(`SELECT `+entryCols+entryFrom+`WHERE e.id = ? AND e.deleted_ns IS NULL`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: live entry %d: %w", id, err)
	}
	return e, nil
}

// LiveEntriesByInode returns live entries with this identity.
func (t *Tx) LiveEntriesByInode(dev, inode uint64, kind string) ([]*model.EntryState, error) {
	es, err := t.entries(`SELECT `+entryCols+entryFrom+
		`WHERE e.dev = ? AND e.inode = ? AND e.kind = ? AND e.deleted_ns IS NULL ORDER BY e.id`,
		int64(dev), int64(inode), kind)
	if err != nil {
		return nil, fmt.Errorf("store: entries by inode: %w", err)
	}
	return es, nil
}

// LiveEntriesIn returns the live entries whose parent directory is dir.
func (t *Tx) LiveEntriesIn(dir string) ([]*model.EntryState, error) {
	es, err := t.entries(`SELECT `+entryCols+entryFrom+
		`WHERE e.parent_path = ? AND e.deleted_ns IS NULL ORDER BY e.path`, dir)
	if err != nil {
		return nil, fmt.Errorf("store: entries in %s: %w", dir, err)
	}
	return es, nil
}

// Subtree conditions. Paths are compared as byte strings (BINARY collation):
// every descendant of P starts with P+"/" and therefore sorts strictly after
// P+"/" and strictly before P+"0" ('0' is the byte after '/'). This is exact,
// index-friendly and immune to LIKE wildcards (% and _) in file names. For the
// root "/" the descendant prefix is "/" itself.

// subtreeBounds returns the exclusive bounds (lo, hi) of the descendants of p.
func subtreeBounds(p string) (lo, hi string) {
	if p == "/" {
		return "/", "0"
	}
	return p + "/", p + "0"
}

// IsUnder reports whether p equals root or lies below it.
func IsUnder(p, root string) bool {
	if p == root {
		return true
	}
	lo, hi := subtreeBounds(root)
	return p > lo && p < hi
}

// pageSize bounds memory use when iterating large subtrees.
const pageSize = 1000

// LiveEntriesUnder calls fn for every live descendant of prefix (excluding
// prefix itself), in path order. fn may modify the database (the iteration
// is paginated by path and does not hold a cursor open across calls).
func (t *Tx) LiveEntriesUnder(prefix string, fn func(*model.EntryState) error) error {
	lo, hi := subtreeBounds(prefix)
	after := lo
	for {
		page, err := t.entries(`SELECT `+entryCols+entryFrom+
			`WHERE e.deleted_ns IS NULL AND e.path > ? AND e.path < ? ORDER BY e.path LIMIT ?`,
			after, hi, pageSize)
		if err != nil {
			return fmt.Errorf("store: entries under %s: %w", prefix, err)
		}
		for _, e := range page {
			if err := fn(e); err != nil {
				return err
			}
		}
		if len(page) < pageSize {
			return nil
		}
		after = page[len(page)-1].Meta.Path
	}
}

// LiveOrphansUnder calls fn for every live descendant of prefix (excluding
// prefix itself) whose parent directory has no live entry and is not prefix
// itself, in path order. Such entries are not reachable by a walk that
// compares directory listings with LiveEntriesIn. fn may modify the
// database.
func (t *Tx) LiveOrphansUnder(prefix string, fn func(*model.EntryState) error) error {
	lo, hi := subtreeBounds(prefix)
	after := lo
	for {
		page, err := t.entries(`SELECT `+entryCols+entryFrom+
			`WHERE e.deleted_ns IS NULL AND e.path > ? AND e.path < ? AND e.parent_path <> ?
			AND NOT EXISTS (SELECT 1 FROM entries p WHERE p.deleted_ns IS NULL AND p.path = e.parent_path)
			ORDER BY e.path LIMIT ?`,
			after, hi, prefix, pageSize)
		if err != nil {
			return fmt.Errorf("store: orphans under %s: %w", prefix, err)
		}
		for _, e := range page {
			if err := fn(e); err != nil {
				return err
			}
		}
		if len(page) < pageSize {
			return nil
		}
		after = page[len(page)-1].Meta.Path
	}
}

// ---- events ----

func nullInt(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func (t *Tx) insertEvent(ev *model.EventRecord, entryID, versionID int64) (int64, error) {
	res, err := t.exec(`INSERT INTO events(job_id, time_ns, type, tree_id, entry_id, version_id, path, old_path, source, detail)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ev.JobID, ev.TimeNs, ev.Type, nullInt(ev.TreeID), nullInt(entryID), nullInt(versionID),
		ev.Path, ev.OldPath, ev.Source, ev.Detail)
	if err != nil {
		return 0, fmt.Errorf("store: insert event: %w", err)
	}
	return res.LastInsertId()
}

func (t *Tx) linkEvent(eventID, entryID, versionID int64) error {
	if eventID == 0 {
		return nil
	}
	_, err := t.exec(`UPDATE events SET entry_id = ?, version_id = ? WHERE id = ?`,
		nullInt(entryID), nullInt(versionID), eventID)
	if err != nil {
		return fmt.Errorf("store: link event: %w", err)
	}
	return nil
}

// InsertEvent inserts an event that produced no version and refers to no
// entry (e.g. tree_offline).
func (t *Tx) InsertEvent(ev *model.EventRecord) (int64, error) {
	return t.insertEvent(ev, 0, 0)
}

// InsertEventFor inserts an event about an entry that produced no version.
func (t *Tx) InsertEventFor(entryID int64, ev *model.EventRecord) (int64, error) {
	return t.insertEvent(ev, entryID, 0)
}

// maybeEvent inserts ev (if non-nil) and returns its id (0 for nil).
func (t *Tx) maybeEvent(ev *model.EventRecord, entryID int64) (int64, error) {
	if ev == nil {
		return 0, nil
	}
	return t.insertEvent(ev, entryID, 0)
}

// ---- versions ----

const versionInsert = `INSERT INTO versions(entry_id, seq, valid_from_ns, valid_to_ns, path, parent_path, name, kind,
	size, mode, uid, gid, nlink, dev, inode, mtime_ns, ctime_ns, atime_ns, btime_ns, symlink_target, flags,
	xattrs, acl, hash_algo, hash, thumb_id, change_mask, event_id)
	VALUES(?, ?, ?, NULL, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

func metaArgs(m *model.FileMeta) ([]any, error) {
	xattrs, err := EncodeXattrs(m.Xattrs)
	if err != nil {
		return nil, err
	}
	acl, err := EncodeACL(m.ACL)
	if err != nil {
		return nil, err
	}
	var btime, thumb any
	if m.BtimeNs != nil {
		btime = *m.BtimeNs
	}
	if m.ThumbID != nil {
		thumb = *m.ThumbID
	}
	return []any{m.Path, m.ParentPath, m.Name, m.Kind, m.Size, int64(m.Mode), int64(m.UID), int64(m.GID),
		int64(m.Nlink), int64(m.Dev), int64(m.Inode), m.MtimeNs, m.CtimeNs, m.AtimeNs, btime,
		m.SymlinkTarget, int64(m.Flags), xattrs, acl, m.HashAlgo, m.Hash, thumb}, nil
}

func (t *Tx) insertVersion(entryID, seq, from int64, m *model.FileMeta, mask uint32, eventID int64) (int64, error) {
	ma, err := metaArgs(m)
	if err != nil {
		return 0, err
	}
	args := append([]any{entryID, seq, from}, ma...)
	args = append(args, int64(mask), nullInt(eventID))
	res, err := t.exec(versionInsert, args...)
	if err != nil {
		return 0, fmt.Errorf("store: insert version: %w", err)
	}
	return res.LastInsertId()
}

func checkMeta(m *model.FileMeta) error {
	if m == nil || m.Path == "" || m.Kind == "" {
		return errors.New("store: incomplete file metadata")
	}
	return nil
}

// CreateEntry inserts an entry with its first version (change_mask CREATED)
// and the event (ev may be nil). first_seen_ns is ev.TimeNs.
func (t *Tx) CreateEntry(treeID int64, m *model.FileMeta, ev *model.EventRecord) (*model.EntryState, error) {
	if err := checkMeta(m); err != nil {
		return nil, err
	}
	if ev == nil {
		return nil, errors.New("store: CreateEntry needs an event (its time is first_seen)")
	}
	at := ev.TimeNs
	eventID, err := t.maybeEvent(ev, 0)
	if err != nil {
		return nil, err
	}
	var created any
	if m.BtimeNs != nil {
		created = *m.BtimeNs
	}
	res, err := t.exec(`INSERT INTO entries(tree_id, path, parent_path, name, kind, dev, inode, first_seen_ns, created_ns)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		treeID, m.Path, m.ParentPath, m.Name, m.Kind, int64(m.Dev), int64(m.Inode), at, created)
	if err != nil {
		return nil, fmt.Errorf("store: create entry %s: %w", m.Path, err)
	}
	entryID, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	vid, err := t.insertVersion(entryID, 1, at, m, model.ChangeCreated, eventID)
	if err != nil {
		return nil, err
	}
	if _, err := t.exec(`UPDATE entries SET current_version_id = ? WHERE id = ?`, vid, entryID); err != nil {
		return nil, fmt.Errorf("store: create entry %s: %w", m.Path, err)
	}
	if err := t.linkEvent(eventID, entryID, vid); err != nil {
		return nil, err
	}
	e := &model.EntryState{EntryID: entryID, TreeID: treeID, FirstSeenNs: at, VersionID: vid, VersionSeq: 1, Meta: *m}
	if m.BtimeNs != nil {
		b := *m.BtimeNs
		e.CreatedNs = &b
	}
	return e, nil
}

// closeVersion sets valid_to_ns of a current version (never before its
// valid_from_ns) and returns the effective time.
func (t *Tx) closeVersion(versionID, at int64) (int64, error) {
	var to int64
	err := t.queryRow(`UPDATE versions SET valid_to_ns = MAX(?, valid_from_ns) WHERE id = ? AND valid_to_ns IS NULL
		RETURNING valid_to_ns`, at, versionID).Scan(&to)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("store: version %d is not current", versionID)
	}
	if err != nil {
		return 0, fmt.Errorf("store: close version: %w", err)
	}
	return to, nil
}

// AddVersion closes the current version of e and inserts a new one with
// metadata m; inserts the event (ev may be nil). e is updated in place to the
// new version. Path fields and identity (kind, dev, inode) of the entry
// follow m.
func (t *Tx) AddVersion(e *model.EntryState, m *model.FileMeta, mask uint32, ev *model.EventRecord) (int64, error) {
	if err := checkMeta(m); err != nil {
		return 0, err
	}
	at := e.FirstSeenNs
	if ev != nil {
		at = ev.TimeNs
	}
	var cur, seq int64
	err := t.queryRow(`SELECT e.current_version_id, (SELECT MAX(seq) FROM versions WHERE entry_id = e.id)
		FROM entries e WHERE e.id = ? AND e.deleted_ns IS NULL`, e.EntryID).Scan(&cur, &seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: %d", ErrNoEntry, e.EntryID)
	}
	if err != nil {
		return 0, fmt.Errorf("store: add version: %w", err)
	}
	eventID, err := t.maybeEvent(ev, e.EntryID)
	if err != nil {
		return 0, err
	}
	from, err := t.closeVersion(cur, at)
	if err != nil {
		return 0, err
	}
	vid, err := t.insertVersion(e.EntryID, seq+1, from, m, mask, eventID)
	if err != nil {
		return 0, err
	}
	// The entry follows the identity of its current version. Normally the
	// identity never changes (a replaced file becomes a new entry); it does
	// when the indexer records a replacement as a new version because
	// deletions are disabled.
	if _, err := t.exec(`UPDATE entries SET current_version_id = ?, path = ?, parent_path = ?, name = ?,
			kind = ?, dev = ?, inode = ? WHERE id = ?`,
		vid, m.Path, m.ParentPath, m.Name, m.Kind, int64(m.Dev), int64(m.Inode), e.EntryID); err != nil {
		return 0, fmt.Errorf("store: add version: %w", err)
	}
	if err := t.linkEvent(eventID, e.EntryID, vid); err != nil {
		return 0, err
	}
	e.VersionID, e.VersionSeq, e.Meta = vid, seq+1, *m
	return vid, nil
}

// ReviseCurrentVersion overwrites the metadata of the current version of e
// with m (keeping its path fields) and ORs addMask into its change mask. It
// is meant for a version created earlier in the same transaction by the same
// event (e.g. MovePath followed by the fresh lstat of the moved entry), so
// that one event yields one version.
func (t *Tx) ReviseCurrentVersion(e *model.EntryState, m *model.FileMeta, addMask uint32) error {
	if err := checkMeta(m); err != nil {
		return err
	}
	xattrs, err := EncodeXattrs(m.Xattrs)
	if err != nil {
		return err
	}
	acl, err := EncodeACL(m.ACL)
	if err != nil {
		return err
	}
	var btime, thumb any
	if m.BtimeNs != nil {
		btime = *m.BtimeNs
	}
	if m.ThumbID != nil {
		thumb = *m.ThumbID
	}
	err = t.execOne("revise version", `UPDATE versions SET kind = ?, size = ?, mode = ?, uid = ?, gid = ?, nlink = ?, dev = ?, inode = ?,
		mtime_ns = ?, ctime_ns = ?, atime_ns = ?, btime_ns = ?, symlink_target = ?, flags = ?, xattrs = ?, acl = ?,
		hash_algo = ?, hash = ?, thumb_id = ?, change_mask = change_mask | ?
		WHERE id = (SELECT current_version_id FROM entries WHERE id = ? AND deleted_ns IS NULL)`,
		m.Kind, m.Size, int64(m.Mode), int64(m.UID), int64(m.GID), int64(m.Nlink), int64(m.Dev), int64(m.Inode),
		m.MtimeNs, m.CtimeNs, m.AtimeNs, btime, m.SymlinkTarget, int64(m.Flags), xattrs, acl,
		m.HashAlgo, m.Hash, thumb, int64(addMask), e.EntryID)
	if err != nil {
		return err
	}
	path, parent, name := e.Meta.Path, e.Meta.ParentPath, e.Meta.Name
	e.Meta = *m
	e.Meta.Path, e.Meta.ParentPath, e.Meta.Name = path, parent, name
	return nil
}

// UpdateVersionContent fills in content-derived data (hash, thumbnail) of an
// existing version in place. It is used when the content of an unchanged
// file becomes known (e.g. the hash was skipped earlier because more writes
// were pending), so no new version is needed.
func (t *Tx) UpdateVersionContent(versionID int64, hashAlgo, hash string, thumbID *int64) error {
	var thumb any
	if thumbID != nil {
		thumb = *thumbID
	}
	return t.execOne("update version content", `UPDATE versions SET hash_algo = ?, hash = ?, thumb_id = ? WHERE id = ?`,
		hashAlgo, hash, thumb, versionID)
}

// MarkDeleted marks the entry (and, if recursive, all its live descendants)
// deleted at `at`, closing their current versions; inserts the event (ev may
// be nil; it is linked to the entry). Returns the number of entries marked.
// An entry that is not live is not touched (count 0).
func (t *Tx) MarkDeleted(entryID int64, at int64, ev *model.EventRecord, recursive bool) (int, error) {
	var p string
	err := t.queryRow(`SELECT path FROM entries WHERE id = ? AND deleted_ns IS NULL`, entryID).Scan(&p)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := t.maybeEvent(ev, entryID); err != nil {
			return 0, err
		}
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("store: mark deleted: %w", err)
	}
	if _, err := t.maybeEvent(ev, entryID); err != nil {
		return 0, err
	}
	lo, hi := subtreeBounds(p)
	rec := 0
	if recursive {
		rec = 1
	}
	const sel = `SELECT id FROM entries WHERE deleted_ns IS NULL AND (id = ?1 OR (?2 AND path > ?3 AND path < ?4))`
	if _, err := t.exec(`UPDATE versions SET valid_to_ns = MAX(?5, valid_from_ns)
		WHERE valid_to_ns IS NULL AND entry_id IN (`+sel+`)`, entryID, rec, lo, hi, at); err != nil {
		return 0, fmt.Errorf("store: mark deleted: %w", err)
	}
	res, err := t.exec(`UPDATE entries SET deleted_ns = ?5 WHERE id IN (`+sel+`)`, entryID, rec, lo, hi, at)
	if err != nil {
		return 0, fmt.Errorf("store: mark deleted: %w", err)
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// MarkDeletedUnder marks all live descendants of prefix (excluding prefix
// itself) deleted, like MarkDeleted. ev (may be nil) is inserted without an
// entry. Returns the number of entries marked.
func (t *Tx) MarkDeletedUnder(prefix string, at int64, ev *model.EventRecord) (int, error) {
	if _, err := t.maybeEvent(ev, 0); err != nil {
		return 0, err
	}
	lo, hi := subtreeBounds(prefix)
	const sel = `SELECT id FROM entries WHERE deleted_ns IS NULL AND path > ?1 AND path < ?2`
	if _, err := t.exec(`UPDATE versions SET valid_to_ns = MAX(?3, valid_from_ns)
		WHERE valid_to_ns IS NULL AND entry_id IN (`+sel+`)`, lo, hi, at); err != nil {
		return 0, fmt.Errorf("store: mark deleted under: %w", err)
	}
	res, err := t.exec(`UPDATE entries SET deleted_ns = ?3 WHERE id IN (`+sel+`)`, lo, hi, at)
	if err != nil {
		return 0, fmt.Errorf("store: mark deleted under: %w", err)
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// MovePath moves the live entry to newPath: the entry and all its live
// descendants get their path fields rewritten and a new version (a copy of
// the current one with the new path; change_mask NAME|PATH for the entry,
// PATH for descendants) whose event is ev (may be nil; linked to the entry
// and its new version). If ev.TreeID is set, the moved entries are assigned
// to that tree (moves between trees).
//
// The destination must be free: if a live entry that is not being moved
// exists at newPath, or below it at a path that one of the moved descendants
// would take, ErrPathConflict is returned and nothing is changed (resolve
// such collisions first, see MoveCollisions). Other live entries below
// newPath are kept: they may describe files that really are in the moved
// directory (e.g. events resolved after the rename, DESIGN §7.4).
func (t *Tx) MovePath(entryID int64, newPath string, at int64, ev *model.EventRecord) error {
	var oldPath string
	err := t.queryRow(`SELECT path FROM entries WHERE id = ? AND deleted_ns IS NULL`, entryID).Scan(&oldPath)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %d", ErrNoEntry, entryID)
	}
	if err != nil {
		return fmt.Errorf("store: move: %w", err)
	}
	if newPath == "" || newPath[0] != '/' {
		return fmt.Errorf("store: move %s: invalid destination %q", oldPath, newPath)
	}
	if newPath == oldPath {
		_, err := t.maybeEvent(ev, entryID)
		return err
	}
	if IsUnder(newPath, oldPath) || IsUnder(oldPath, newPath) {
		return fmt.Errorf("store: move %s -> %s: destination overlaps source", oldPath, newPath)
	}
	oLo, oHi := subtreeBounds(oldPath)
	nLo, nHi := subtreeBounds(newPath)
	var conflict int
	err = t.queryRow(`SELECT EXISTS(SELECT 1 FROM entries n WHERE n.deleted_ns IS NULL
		AND (n.path = ?1 OR (n.path > ?2 AND n.path < ?3 AND EXISTS(SELECT 1 FROM entries o
			WHERE o.deleted_ns IS NULL AND o.path = ?4 || CAST(substr(CAST(n.path AS BLOB), ?5 + 1) AS TEXT)))))`,
		newPath, nLo, nHi, oldPath, len(newPath)).Scan(&conflict)
	if err != nil {
		return fmt.Errorf("store: move: %w", err)
	}
	if conflict != 0 {
		return fmt.Errorf("%w: %s", ErrPathConflict, newPath)
	}

	eventID, err := t.maybeEvent(ev, entryID)
	if err != nil {
		return err
	}
	newParent, newName := SplitPath(newPath)
	oldLen := len(oldPath) // bytes; paths are rewritten bytewise (BLOB substr)
	if oldPath == "/" {
		oldLen = 0 // unreachable (nothing can move the root), kept for safety
	}
	// moving: the entry itself and its live descendants.
	const moving = `e.deleted_ns IS NULL AND (e.id = :id OR (e.path > :olo AND e.path < :ohi))`
	// Replace the old prefix by the new one, bytewise.
	const rewrite = `:new || CAST(substr(CAST(%s AS BLOB), :olen + 1) AS TEXT)`
	args := []any{
		sql.Named("id", entryID), sql.Named("olo", oLo), sql.Named("ohi", oHi),
		sql.Named("new", newPath), sql.Named("olen", oldLen), sql.Named("at", at),
		sql.Named("npar", newParent), sql.Named("nname", newName), sql.Named("ev", nullInt(eventID)),
		sql.Named("mself", int64(model.ChangeName|model.ChangePath)), sql.Named("mdesc", int64(model.ChangePath)),
	}

	// 1. New versions (copies of the current ones with rewritten paths; the
	// paths are taken from the entries, which mirror their current versions
	// except while ExchangePaths has parked them).
	if _, err := t.exec(`INSERT INTO versions(entry_id, seq, valid_from_ns, valid_to_ns, path, parent_path, name, kind,
			size, mode, uid, gid, nlink, dev, inode, mtime_ns, ctime_ns, atime_ns, btime_ns, symlink_target, flags,
			xattrs, acl, hash_algo, hash, thumb_id, change_mask, event_id)
		SELECT v.entry_id, (SELECT MAX(seq) FROM versions x WHERE x.entry_id = v.entry_id) + 1,
			MAX(:at, v.valid_from_ns), NULL,
			CASE WHEN e.id = :id THEN :new ELSE `+fmt.Sprintf(rewrite, "e.path")+` END,
			CASE WHEN e.id = :id THEN :npar ELSE `+fmt.Sprintf(rewrite, "e.parent_path")+` END,
			CASE WHEN e.id = :id THEN :nname ELSE v.name END,
			v.kind, v.size, v.mode, v.uid, v.gid, v.nlink, v.dev, v.inode, v.mtime_ns, v.ctime_ns, v.atime_ns,
			v.btime_ns, v.symlink_target, v.flags, v.xattrs, v.acl, v.hash_algo, v.hash, v.thumb_id,
			CASE WHEN e.id = :id THEN :mself ELSE :mdesc END, :ev
		FROM entries e JOIN versions v ON v.id = e.current_version_id
		WHERE `+moving, args...); err != nil {
		return fmt.Errorf("store: move %s: new versions: %w", oldPath, err)
	}
	// 2. Close the previous versions.
	if _, err := t.exec(`UPDATE versions SET valid_to_ns = MAX(:at, valid_from_ns)
		WHERE id IN (SELECT e.current_version_id FROM entries e WHERE `+moving+`)`, args...); err != nil {
		return fmt.Errorf("store: move %s: close versions: %w", oldPath, err)
	}
	// 3. Rewrite the entries and point them at their new versions.
	treeSet := ""
	if ev != nil && ev.TreeID != 0 {
		treeSet = ", tree_id = :tree"
		args = append(args, sql.Named("tree", ev.TreeID))
	}
	if _, err := t.exec(`UPDATE entries AS e SET
			path = CASE WHEN e.id = :id THEN :new ELSE `+fmt.Sprintf(rewrite, "e.path")+` END,
			parent_path = CASE WHEN e.id = :id THEN :npar ELSE `+fmt.Sprintf(rewrite, "e.parent_path")+` END,
			name = CASE WHEN e.id = :id THEN :nname ELSE e.name END,
			current_version_id = (SELECT x.id FROM versions x WHERE x.entry_id = e.id ORDER BY x.seq DESC LIMIT 1)`+treeSet+`
		WHERE `+moving, args...); err != nil {
		return fmt.Errorf("store: move %s: rewrite entries: %w", oldPath, err)
	}
	if eventID != 0 {
		if _, err := t.exec(`UPDATE events SET entry_id = :id,
			version_id = (SELECT current_version_id FROM entries WHERE id = :id) WHERE id = :ev`, args...); err != nil {
			return fmt.Errorf("store: move: link event: %w", err)
		}
	}
	return nil
}

// Collision is a pair of live entries that would take the same path if the
// entry at a source path was moved: Moving is in the moved subtree, Occupant
// is already at Moving's destination.
type Collision struct {
	Moving, Occupant *model.EntryState
}

// MoveCollisions returns the live entries below dst whose counterpart below
// src (same path relative to dst and src) is live as well, i.e. what blocks
// MovePath(entry at src, dst). Entries at dst itself are not included.
func (t *Tx) MoveCollisions(src, dst string) ([]Collision, error) {
	lo, hi := subtreeBounds(dst)
	rows, err := t.query(`SELECT o.id, n.id FROM entries n JOIN entries o
		ON o.deleted_ns IS NULL AND o.path = ?1 || CAST(substr(CAST(n.path AS BLOB), ?2 + 1) AS TEXT)
		WHERE n.deleted_ns IS NULL AND n.path > ?3 AND n.path < ?4 ORDER BY n.path`, src, len(dst), lo, hi)
	if err != nil {
		return nil, fmt.Errorf("store: move collisions %s -> %s: %w", src, dst, err)
	}
	var ids [][2]int64
	for rows.Next() {
		var pair [2]int64
		if err := rows.Scan(&pair[0], &pair[1]); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: move collisions: %w", err)
		}
		ids = append(ids, pair)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: move collisions: %w", err)
	}
	var out []Collision
	for _, pair := range ids {
		mv, err := t.LiveEntryByID(pair[0])
		if err != nil {
			return nil, err
		}
		occ, err := t.LiveEntryByID(pair[1])
		if err != nil {
			return nil, err
		}
		if mv != nil && occ != nil {
			out = append(out, Collision{Moving: mv, Occupant: occ})
		}
	}
	return out, nil
}

// parkPrefix is prepended to the paths of entries that ExchangePaths moves
// out of the way. Real paths are absolute, so no live entry can start with
// it.
const parkPrefix = "#exchange#"

// ExchangePaths swaps the paths of two live entries and their live
// descendants, as renameat2(RENAME_EXCHANGE) does on disk: a moves to b's
// path and b to a's, each with a move version like MovePath (evA and evB
// are the events of the two moves, may be nil). Neither entry may lie below
// the other.
func (t *Tx) ExchangePaths(aID, bID int64, at int64, evA, evB *model.EventRecord) error {
	var pa, pb string
	if err := t.queryRow(`SELECT path FROM entries WHERE id = ? AND deleted_ns IS NULL`, aID).Scan(&pa); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %d", ErrNoEntry, aID)
		}
		return fmt.Errorf("store: exchange: %w", err)
	}
	if err := t.queryRow(`SELECT path FROM entries WHERE id = ? AND deleted_ns IS NULL`, bID).Scan(&pb); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %d", ErrNoEntry, bID)
		}
		return fmt.Errorf("store: exchange: %w", err)
	}
	if IsUnder(pa, pb) || IsUnder(pb, pa) {
		return fmt.Errorf("store: exchange %s <-> %s: one contains the other", pa, pb)
	}
	// Park b's subtree, so that a can take b's path; MovePath then moves b
	// from the parked path to a's (it rewrites paths from the entries).
	lo, hi := subtreeBounds(pb)
	if _, err := t.exec(`UPDATE entries SET path = ?1 || path, parent_path = ?1 || parent_path
		WHERE deleted_ns IS NULL AND (id = ?2 OR (path > ?3 AND path < ?4))`, parkPrefix, bID, lo, hi); err != nil {
		return fmt.Errorf("store: exchange %s <-> %s: %w", pa, pb, err)
	}
	if err := t.MovePath(aID, pb, at, evA); err != nil {
		return err
	}
	return t.MovePath(bID, pa, at, evB)
}

// RemapDev rewrites the device number of the live entries of a tree (and of
// their current versions) from oldDev to newDev, without new versions. It is
// used when the filesystem of a tree is mounted again and got another device
// number (anonymous device numbers of tmpfs, overlay, NFS, CIFS, FUSE, btrfs
// are allocated per mount). Returns the number of entries changed.
func (t *Tx) RemapDev(treeID int64, oldDev, newDev uint64) (int, error) {
	if _, err := t.exec(`UPDATE versions SET dev = ?3 WHERE id IN (SELECT current_version_id FROM entries
		WHERE tree_id = ?1 AND dev = ?2 AND deleted_ns IS NULL) AND dev = ?2`,
		treeID, int64(oldDev), int64(newDev)); err != nil {
		return 0, fmt.Errorf("store: remap dev: %w", err)
	}
	res, err := t.exec(`UPDATE entries SET dev = ?3 WHERE tree_id = ?1 AND dev = ?2 AND deleted_ns IS NULL`,
		treeID, int64(oldDev), int64(newDev))
	if err != nil {
		return 0, fmt.Errorf("store: remap dev: %w", err)
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// UpdateVersionTimes sets the ctime and atime of an existing version in
// place. Changes of these alone do not make a new version (DESIGN §8), but
// the stored values must follow the file so that the cheap rescan
// comparison (which includes the ctime) stays effective.
func (t *Tx) UpdateVersionTimes(versionID, ctimeNs, atimeNs int64) error {
	return t.execOne("update version times", `UPDATE versions SET ctime_ns = ?, atime_ns = ? WHERE id = ?`,
		ctimeNs, atimeNs, versionID)
}

// ---- thumbnails, jobs ----

// PutThumbnail stores the thumbnail (deduplicated by SHA-256 of the data,
// computed if empty) and returns its id; th.ID is set.
func (t *Tx) PutThumbnail(th *model.Thumbnail) (int64, error) {
	if th == nil || len(th.Data) == 0 {
		return 0, errors.New("store: empty thumbnail")
	}
	if th.SHA256 == "" {
		sum := sha256.Sum256(th.Data)
		th.SHA256 = hex.EncodeToString(sum[:])
	}
	if _, err := t.exec(`INSERT INTO thumbnails(sha256, mime, width, height, data) VALUES(?, ?, ?, ?, ?)
		ON CONFLICT(sha256) DO NOTHING`, th.SHA256, th.MIME, th.Width, th.Height, th.Data); err != nil {
		return 0, fmt.Errorf("store: put thumbnail: %w", err)
	}
	var id int64
	if err := t.queryRow(`SELECT id FROM thumbnails WHERE sha256 = ?`, th.SHA256).Scan(&id); err != nil {
		return 0, fmt.Errorf("store: put thumbnail: %w", err)
	}
	th.ID = id
	return id, nil
}

// JobDone reports whether a job id was already applied.
func (t *Tx) JobDone(jobID string) (bool, error) {
	var n int
	if err := t.queryRow(`SELECT EXISTS(SELECT 1 FROM jobs_done WHERE job_id = ?)`, jobID).Scan(&n); err != nil {
		return false, fmt.Errorf("store: job done: %w", err)
	}
	return n != 0, nil
}

// MarkJobDone records a job as applied (idempotent).
func (t *Tx) MarkJobDone(jobID string, at int64) error {
	if _, err := t.exec(`INSERT INTO jobs_done(job_id, done_ns) VALUES(?, ?) ON CONFLICT(job_id) DO NOTHING`,
		jobID, at); err != nil {
		return fmt.Errorf("store: mark job done: %w", err)
	}
	return nil
}

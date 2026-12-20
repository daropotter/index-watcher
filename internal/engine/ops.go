package engine

import (
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/daropotter/index-watcher/internal/access"
	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/query"
)

// rowKind selects which internal columns a query carries for permission
// checks.
type rowKind int

const (
	versionRows rowKind = iota // one version per row (find, ls, hash, dupes)
	eventRows                  // events joined with versions (history, changes)
)

// arm is one SELECT of a (possibly compound) query.
type arm struct {
	from  string
	where []string
	args  []any
}

func (a *arm) and(cond string, args ...any) {
	a.where = append(a.where, cond)
	a.args = append(a.args, args...)
}

// Internal columns appended after the output and sort columns.
var versionInternals = []string{
	"c.path AS _p", "c.mode AS _m", "c.uid AS _u", "c.gid AS _g", "c.acl AS _a", "c.version_id AS _v",
	"c.valid_to_ns AS _vt", "c.entry_id AS _e",
}

var eventInternals = []string{"ev.path AS _ep", "ev.old_path AS _eop", "ev.id AS _eid", "ev.time_ns AS _et"}

// rowData is a scanned row before permission filtering.
type rowData struct {
	vals           []any // output fields then sort keys
	path           sql.NullString
	mode, uid, gid sql.NullInt64
	acl            sql.NullString
	version        sql.NullInt64
	validTo        sql.NullInt64 // end of the version's validity (NULL = current)
	entry          sql.NullInt64
	evPath, evOld  sql.NullString
	evID           sql.NullInt64
	evTime         sql.NullInt64
	extra          []any // op specific trailing columns
	nOut, nSort    int
}

// selectList renders the SELECT list: output fields (_f0…), sort keys
// (_s0…), internal columns and extra columns.
func (r *run) selectList(kind rowKind, extra []string) string {
	var cols []string
	for i, f := range r.fields {
		col := "NULL"
		if d, ok := r.defs[f]; ok {
			col = d.Column
		}
		cols = append(cols, fmt.Sprintf("%s AS _f%d", col, i))
	}
	for i, s := range r.sorts {
		cols = append(cols, fmt.Sprintf("%s AS _s%d", r.defs[s.field].Column, i))
	}
	cols = append(cols, versionInternals...)
	if kind == eventRows {
		cols = append(cols, eventInternals...)
	}
	cols = append(cols, extra...)
	return strings.Join(cols, ", ")
}

// orderBy renders the ORDER BY clause: user sort keys, then the op's
// default order (aliases).
func (r *run) orderBy(defaults ...string) string {
	var keys []string
	for i, s := range r.sorts {
		if s.desc {
			keys = append(keys, fmt.Sprintf("_s%d DESC", i))
		} else {
			keys = append(keys, fmt.Sprintf("_s%d", i))
		}
	}
	keys = append(keys, defaults...)
	if len(keys) == 0 {
		return ""
	}
	return " ORDER BY " + strings.Join(keys, ", ")
}

// buildSQL renders arms with the same select list, combined by UNION ALL.
func (r *run) buildSQL(kind rowKind, arms []arm, extra []string, order string) (string, []any) {
	sel := r.selectList(kind, extra)
	var parts []string
	var args []any
	for _, a := range arms {
		// Field expressions come first in the select list, so the
		// expression's arguments (in WHERE) follow nothing else.
		var b strings.Builder
		fmt.Fprintf(&b, "SELECT %s FROM %s", sel, a.from)
		where := a.where
		if r.where != "" {
			where = append(slicesClone(where), r.where)
		}
		if len(where) > 0 {
			b.WriteString(" WHERE ")
			b.WriteString(strings.Join(where, " AND "))
		}
		parts = append(parts, b.String())
		args = append(args, a.args...)
		if r.where != "" {
			args = append(args, r.whereArgs...)
		}
	}
	return strings.Join(parts, " UNION ALL ") + order, args
}

func slicesClone(s []string) []string { return append([]string(nil), s...) }

func slicesCloneAny(s []any) []any { return append([]any(nil), s...) }

// scan reads one row into d.
func (r *run) scan(rows *sql.Rows, kind rowKind, nExtra int) (*rowData, error) {
	d := &rowData{nOut: len(r.fields), nSort: len(r.sorts)}
	d.vals = make([]any, d.nOut+d.nSort)
	d.extra = make([]any, nExtra)
	targets := make([]any, 0, len(d.vals)+12+nExtra)
	for i := range d.vals {
		targets = append(targets, &d.vals[i])
	}
	targets = append(targets, &d.path, &d.mode, &d.uid, &d.gid, &d.acl, &d.version, &d.validTo, &d.entry)
	if kind == eventRows {
		targets = append(targets, &d.evPath, &d.evOld, &d.evID, &d.evTime)
	}
	for i := range d.extra {
		targets = append(targets, &d.extra[i])
	}
	if err := rows.Scan(targets...); err != nil {
		return nil, fmt.Errorf("scan row: %w", err)
	}
	return d, nil
}

// buildRow converts the output values of d to a Row.
func (r *run) buildRow(d *rowData) Row {
	row := make(Row, len(r.fields))
	for i, f := range r.fields {
		row[f] = convert(r.fieldTypes[i], d.vals[i])
	}
	return row
}

// convert normalizes a scanned SQLite value to the wire type of t.
func convert(t query.FieldType, v any) any {
	if b, ok := v.([]byte); ok {
		v = string(b)
	}
	if v == nil {
		return nil
	}
	switch t {
	case query.Bool:
		switch x := v.(type) {
		case int64:
			return x != 0
		case float64:
			return x != 0
		case bool:
			return x
		case string:
			return x == "1" || strings.EqualFold(x, "true")
		}
	case query.Int, query.SizeT, query.Time, query.Mode:
		switch x := v.(type) {
		case int64:
			return x
		case float64:
			return int64(x)
		case string:
			if n, err := strconv.ParseInt(x, 10, 64); err == nil {
				return n
			}
			return x
		}
	default:
		switch x := v.(type) {
		case string:
			return x
		case int64:
			return strconv.FormatInt(x, 10)
		case float64:
			return strconv.FormatFloat(x, 'g', -1, 64)
		}
	}
	return v
}

// versionPerm returns the recorded permission state of the row's version.
func (d *rowData) versionPerm() (access.Perm, bool) {
	if !d.mode.Valid || !d.uid.Valid || !d.gid.Valid {
		return access.Perm{}, false
	}
	a, err := parseACL(d.acl.String)
	if err != nil {
		return access.Perm{}, false
	}
	return access.Perm{Mode: uint32(d.mode.Int64), UID: uint32(d.uid.Int64), GID: uint32(d.gid.Int64), ACL: a}, true
}

// contentOK evaluates content permission for the row's version.
func (r *run) contentOK(d *rowData) bool {
	if r.k == nil {
		return true
	}
	if !d.path.Valid || !d.version.Valid {
		return false
	}
	perm, ok := d.versionPerm()
	if !ok {
		return false
	}
	return r.k.Content(d.path.String, perm)
}

func (r *run) nullContent(row Row) {
	for _, f := range r.fields {
		if def, ok := r.defs[f]; ok && def.Content {
			row[f] = nil
		}
	}
}

// visibleThen reports whether the caller may see path p now and, if at is
// set, also at time at (the end of a closed version's validity, or the time
// of an event): rows describing the past need both (docs/DESIGN.md §10).
func (r *run) visibleThen(p string, at sql.NullInt64) (bool, error) {
	if !r.k.Visible(p) {
		return false, nil
	}
	if !at.Valid {
		return true, nil
	}
	return r.ps.visibleAt(p, at.Int64)
}

// inScope reports whether p lies within the request path of changes.
func (r *run) inScope(p string) bool {
	return r.scope == "" || config.IsUnder(p, r.scope)
}

// entryInfo summarizes which versions of an entry the caller may see.
type entryInfo struct {
	id             int64
	total, visible int64
	first, last    bool // the first / the latest version is visible
}

// entryInfo returns the visibility summary of entry id (cached for the most
// recent entry: rows of one entry are mostly adjacent).
func (r *run) entryInfo(id int64) (*entryInfo, error) {
	if r.lastEntry != nil && r.lastEntry.id == id {
		return r.lastEntry, nil
	}
	rows, err := r.tx.QueryContext(r.ctx, `SELECT path, valid_to_ns FROM versions WHERE entry_id = ? ORDER BY seq`, id)
	if err != nil {
		return nil, fmt.Errorf("versions of entry %d: %w", id, err)
	}
	defer rows.Close()
	type ver struct {
		path string
		to   sql.NullInt64
	}
	var vers []ver
	for rows.Next() {
		var v ver
		if err := rows.Scan(&v.path, &v.to); err != nil {
			return nil, fmt.Errorf("versions of entry %d: %w", id, err)
		}
		vers = append(vers, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("versions of entry %d: %w", id, err)
	}
	rows.Close()
	info := &entryInfo{id: id}
	for i, v := range vers {
		ok, err := r.visibleThen(v.path, v.to)
		if err != nil {
			return nil, err
		}
		info.total++
		if ok {
			info.visible++
		}
		if i == 0 {
			info.first = ok
		}
		info.last = ok
	}
	r.lastEntry = info
	return info, nil
}

// applyEntryFields restricts the entry-level fields of a visible row
// (entryFields) to what the caller may see of the entry: versions counts
// only visible versions; status and deleted describe the latest version
// and are hidden unless it is visible; first_seen describes the first
// version and is hidden unless that one is visible. hide nulls a field and
// marks the row for dropping when the filter or a sort key depends on it.
// It reports false when the row must be dropped.
func (r *run) applyEntryFields(d *rowData, row Row, hide func(string)) (bool, error) {
	if !r.entryRefs || !d.entry.Valid {
		return true, nil
	}
	info, err := r.entryInfo(d.entry.Int64)
	if err != nil {
		return false, err
	}
	if !info.last {
		if r.statusScope {
			// The deleted mode selected this row by a hidden status.
			return false, nil
		}
		hide("deleted")
		hide("status")
	}
	if !info.first {
		hide("first_seen")
	}
	if info.visible != info.total {
		if r.filterRefs["versions"] {
			return false, nil // the SQL filter saw the full count
		}
		if _, ok := row["versions"]; ok {
			row["versions"] = info.visible
		}
	}
	return true, nil
}

// filter applies the permission rules to a row; it reports whether the row
// is kept and may null fields of row.
func (r *run) filter(kind rowKind, d *rowData, row Row) (bool, error) {
	if r.k == nil {
		return true, nil
	}
	// Values the caller may not see are nulled; if the filter expression or
	// a sort key depends on such a value, the row is dropped entirely, so
	// that filters cannot probe hidden paths or metadata.
	drop := false
	hide := func(f string) {
		if _, ok := row[f]; ok {
			row[f] = nil
		}
		if r.filterRefs[f] {
			drop = true
		}
	}
	if kind == versionRows {
		if !d.path.Valid {
			return false, nil
		}
		if ok, err := r.visibleThen(d.path.String, d.validTo); err != nil || !ok {
			return false, err
		}
		if ok, err := r.applyEntryFields(d, row, hide); err != nil || !ok || drop {
			return false, err
		}
		if r.anyContent && !r.contentOK(d) {
			if r.needContent {
				return false, nil
			}
			r.nullContent(row)
		}
		return true, nil
	}

	// Event rows: the event's paths are judged now and at the event time,
	// the version shown with it now and at the end of its validity.
	verVisible := false
	if d.path.Valid {
		ok, err := r.visibleThen(d.path.String, d.validTo)
		if err != nil {
			return false, err
		}
		verVisible = ok
	}
	evPath, evOld := d.evPath.String, d.evOld.String
	pathVisible, oldVisible := false, false
	if evPath != "" {
		ok, err := r.visibleThen(evPath, d.evTime)
		if err != nil {
			return false, err
		}
		pathVisible = ok
	}
	if evOld != "" {
		ok, err := r.visibleThen(evOld, d.evTime)
		if err != nil {
			return false, err
		}
		oldVisible = ok
	}
	switch r.op {
	case OpHistory:
		// The row describes the entry at its path at that time.
		if (d.path.Valid && !verVisible) || (evPath != "" && !pathVisible) || (!d.path.Valid && evPath == "") {
			return false, nil
		}
	default: // changes
		// A side of the event that lies within the request path must be
		// visible: otherwise the request path would act as a filter on a
		// hidden path (docs/DESIGN.md §10).
		if !(pathVisible && r.inScope(evPath)) && !(oldVisible && r.inScope(evOld)) {
			return false, nil
		}
		if !pathVisible && evPath != "" {
			hide("path")
		}
	}
	if evOld != "" && !oldVisible {
		hide("old_path")
	}
	if !verVisible && d.version.Valid {
		// The version describes an entry at a path the caller cannot see:
		// hide all of its data.
		for name, def := range r.defs {
			if !def.Event && name != "path" {
				hide(name)
			}
		}
	} else if verVisible {
		if ok, err := r.applyEntryFields(d, row, hide); err != nil || !ok {
			return false, err
		}
	}
	if drop {
		return false, nil
	}
	if r.anyContent && (!verVisible || !r.contentOK(d)) {
		if r.needContent {
			return false, nil
		}
		r.nullContent(row)
	}
	return true, nil
}

// stream runs the query and emits the permitted rows up to the limit. extra
// are ordering-only columns. It returns the number of rows emitted by this
// call.
func (r *run) stream(kind rowKind, arms []arm, extra []string, order string) (int, error) {
	q, args := r.buildSQL(kind, arms, extra, order)
	rows, err := r.tx.QueryContext(r.ctx, q, args...)
	if err != nil {
		return 0, fmt.Errorf("%s query: %w", r.op, err)
	}
	defer rows.Close()
	n := 0
	for !r.limitReached() && rows.Next() {
		d, err := r.scan(rows, kind, len(extra))
		if err != nil {
			return n, err
		}
		row := r.buildRow(d)
		keep, err := r.filter(kind, d, row)
		if err != nil {
			return n, err
		}
		if !keep {
			continue
		}
		if err := r.emitRow(row); err != nil {
			return n, err
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return n, fmt.Errorf("%s query: %w", r.op, err)
	}
	return n, nil
}

// subtree returns a condition selecting col == p or below p (index friendly).
func subtree(col, p string) (string, []any) {
	if p == "/" {
		return "1", nil
	}
	return fmt.Sprintf("(%s = ? OR (%s > ? AND %s < ?))", col, col, col), []any{p, p + "/", p + "0"}
}

// below selects strictly below p.
func below(col, p string) (string, []any) {
	if p == "/" {
		return fmt.Sprintf("(%s <> '/')", col), nil
	}
	return fmt.Sprintf("(%s > ? AND %s < ?)", col, col), []any{p + "/", p + "0"}
}

func (r *run) deletedCond(a *arm) {
	switch r.req.Deleted {
	case "", "exclude":
		a.and("c.deleted_ns IS NULL")
	case "only":
		a.and("c.deleted_ns IS NOT NULL")
	}
}

func (r *run) requestPath(required bool) (string, error) {
	p, err := cleanAbs(r.req.Path)
	if err != nil {
		return "", &UsageError{Err: err}
	}
	if required && p == "" {
		return "", usagef("%s requires a path", r.op)
	}
	return p, nil
}

func (r *run) find() (Summary, error) {
	p, err := r.requestPath(false)
	if err != nil {
		return Summary{}, err
	}
	a := arm{from: "current c"}
	if r.req.Versions {
		a.from = "all_versions c"
	}
	r.deletedCond(&a)
	if p != "" {
		cond, args := subtree("c.path", p)
		a.and(cond, args...)
	}
	order := r.orderBy("_p", "_v")
	if _, err := r.stream(versionRows, []arm{a}, nil, order); err != nil {
		return Summary{}, err
	}
	return Summary{Count: r.count}, nil
}

func (r *run) ls() (Summary, error) {
	p, err := r.requestPath(false)
	if err != nil {
		return Summary{}, err
	}
	a := arm{from: "current c"}
	r.deletedCond(&a)
	switch {
	case p == "":
		if r.req.Recursive {
			a.and("c.tree_id IN (SELECT id FROM trees)")
		} else {
			a.and("c.path IN (SELECT path FROM trees)")
		}
	default:
		var kind sql.NullString
		err := r.tx.QueryRowContext(r.ctx,
			`SELECT kind FROM entries WHERE path = ? AND deleted_ns IS NULL`, p).Scan(&kind)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return Summary{}, fmt.Errorf("ls: %w", err)
		}
		switch {
		case kind.Valid && kind.String != "dir":
			a.and("c.path = ?", p)
		case r.req.Recursive:
			cond, args := below("c.path", p)
			a.and(cond, args...)
		default:
			a.and("c.parent_path = ?", p)
		}
	}
	if _, err := r.stream(versionRows, []arm{a}, nil, r.orderBy("_p", "_v")); err != nil {
		return Summary{}, err
	}
	return Summary{Count: r.count}, nil
}

// versionAt selects the id of the version of ev's entry valid at ev's time.
// versionAt is the version of the event's entry valid at the event time. An
// event can predate the entry's first version (a rescan records the time it
// discovered the file, which may be later than queued live events for it);
// such events are shown with the first version.
const versionAt = `coalesce((SELECT v2.id FROM versions v2 WHERE v2.entry_id = ev.entry_id AND v2.valid_from_ns <= ev.time_ns
	ORDER BY v2.valid_from_ns DESC, v2.seq DESC LIMIT 1),
	(SELECT v2.id FROM versions v2 WHERE v2.entry_id = ev.entry_id ORDER BY v2.seq LIMIT 1))`

// historyEntries returns the entries whose history a non-root caller may
// ask for by path p: those with a version or an event at p that the caller
// may see (now and at that time). Entries known at p only while p was
// hidden are left out, so that the request path cannot confirm hidden
// names through the entry's visible life elsewhere (docs/DESIGN.md §10).
func (r *run) historyEntries(p string) ([]any, error) {
	rows, err := r.tx.QueryContext(r.ctx, `
		SELECT entry_id, valid_to_ns FROM versions WHERE path = ?
		UNION ALL
		SELECT entry_id, time_ns FROM events WHERE path = ? AND entry_id IS NOT NULL`, p, p)
	if err != nil {
		return nil, fmt.Errorf("history: %w", err)
	}
	type occ struct {
		entry int64
		at    sql.NullInt64
	}
	var occs []occ
	for rows.Next() {
		var o occ
		if err := rows.Scan(&o.entry, &o.at); err != nil {
			rows.Close()
			return nil, fmt.Errorf("history: %w", err)
		}
		occs = append(occs, o)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, fmt.Errorf("history: %w", err)
	}
	var ids []any
	seen := map[int64]bool{}
	for _, o := range occs {
		if seen[o.entry] {
			continue
		}
		ok, err := r.visibleThen(p, o.at)
		if err != nil {
			return nil, err
		}
		if ok {
			seen[o.entry] = true
			ids = append(ids, o.entry)
		}
	}
	return ids, nil
}

func (r *run) history() (Summary, error) {
	p, err := r.requestPath(true)
	if err != nil {
		return Summary{}, err
	}
	// The entries of the history: by default those with a version or an
	// event at p; for non-root callers only those visible there.
	ents := `(SELECT entry_id FROM versions WHERE path = ? UNION SELECT entry_id FROM events WHERE path = ? AND entry_id IS NOT NULL)`
	entArgs := []any{p, p}
	if r.k != nil {
		// A path the caller cannot see yields the same (empty) answer as
		// a path that never existed.
		if !r.k.Visible(p) {
			return Summary{}, nil
		}
		ids, err := r.historyEntries(p)
		if err != nil {
			return Summary{}, err
		}
		ents = "(SELECT NULL WHERE 0)"
		if len(ids) > 0 {
			ents = "(" + strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") + ")"
		}
		entArgs = ids
	}
	// Versions with the event that produced them.
	a1 := arm{from: "all_versions c LEFT JOIN events ev ON ev.id = c.event_id"}
	a1.and("c.entry_id IN "+ents, entArgs...)
	// Events that produced no version of their entry (deletions, attrib-only
	// changes that changed nothing recorded, …) with the version valid at
	// that time; and entry-less events at the path (tree_offline/online).
	// Unless AllEvents is set, create/modify/attrib events that changed
	// nothing (version_id NULL: e.g. the close_write after a write, an
	// atime/ctime-only change) are left out.
	quiet := ""
	if !r.req.AllEvents {
		quiet = ` AND NOT (ev.version_id IS NULL AND ev.type IN ('create', 'modify', 'attrib'))`
	}
	a2 := arm{from: "events ev LEFT JOIN all_versions c ON c.version_id = " + versionAt}
	a2.and(`((ev.entry_id IN `+ents+` AND (ev.version_id IS NULL OR NOT EXISTS
		(SELECT 1 FROM versions v3 WHERE v3.id = ev.version_id AND v3.event_id = ev.id))`+quiet+`)
		OR (ev.entry_id IS NULL AND ev.path = ?))`, append(slicesCloneAny(entArgs), p)...)
	order := r.orderBy("_t", "_seq", "_eid")
	extra := []string{"coalesce(ev.time_ns, c.valid_from_ns) AS _t", "c.seq AS _seq"}
	if _, err := r.stream(eventRows, []arm{a1, a2}, extra, order); err != nil {
		return Summary{}, err
	}
	return Summary{Count: r.count}, nil
}

func (r *run) changes() (Summary, error) {
	p, err := r.requestPath(false)
	if err != nil {
		return Summary{}, err
	}
	a := arm{from: "events ev LEFT JOIN all_versions c ON c.version_id = coalesce(ev.version_id, " + versionAt + ")"}
	r.scope = p
	if p != "" {
		c1, a1 := subtree("ev.path", p)
		c2, a2 := subtree("ev.old_path", p)
		a.and("("+c1+" OR "+c2+")", append(a1, a2...)...)
	}
	if _, err := r.stream(eventRows, []arm{a}, []string{"ev.time_ns AS _t"}, r.orderBy("_t", "_eid")); err != nil {
		return Summary{}, err
	}
	return Summary{Count: r.count}, nil
}

func isHex(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// minHashPrefix is the shortest hash prefix accepted for prefix lookups.
const minHashPrefix = 8

func (r *run) hash() (Summary, error) {
	h := strings.ToLower(strings.TrimSpace(r.req.Hash))
	if !isHex(h) {
		return Summary{}, usagef("invalid hash %q: expected lowercase hex digits", r.req.Hash)
	}
	p, err := r.requestPath(false)
	if err != nil {
		return Summary{}, err
	}
	base := func() arm {
		a := arm{from: "current c"}
		if r.req.Versions {
			a.from = "all_versions c"
		}
		r.deletedCond(&a)
		if p != "" {
			cond, args := subtree("c.path", p)
			a.and(cond, args...)
		}
		return a
	}
	order := r.orderBy("_p", "_v")
	exact := base()
	exact.and("c.hash = ?", h)
	n, err := r.stream(versionRows, []arm{exact}, nil, order)
	if err != nil {
		return Summary{}, err
	}
	if n > 0 || len(h) < minHashPrefix {
		return Summary{Count: r.count}, nil
	}
	prefix := base()
	// Every hex digit sorts below 'g', so [h, h+"g") is exactly the prefix range.
	prefix.and("c.hash >= ? AND c.hash < ?", h, h+"g")
	if _, err := r.stream(versionRows, []arm{prefix}, nil, order); err != nil {
		return Summary{}, err
	}
	sum := Summary{Count: r.count}
	if r.count > 0 {
		sum.Message = "matched by hash prefix"
	}
	return sum, nil
}

// errNoThumbnail is returned for a missing thumbnail, a missing file and a
// file the caller may not read alike, so the answer reveals nothing. It is
// a plain error (exit 1), like any path the index does not know: the
// request itself is well-formed.
func errNoThumbnail(p string) error {
	return fmt.Errorf("no thumbnail available for %s", p)
}

func (r *run) thumb() (Summary, error) {
	p, err := r.requestPath(true)
	if err != nil {
		return Summary{}, err
	}
	q := `SELECT c.path, t.mime, t.width, t.height, t.data, c.size,
			c.path, c.mode, c.uid, c.gid, c.acl, c.version_id
		FROM current c JOIN thumbnails t ON t.id = c.thumb_id
		WHERE c.path = ? AND c.deleted_ns IS NULL
		LIMIT 1`
	var (
		path, mime    string
		width, height int64
		data          []byte
		size          int64
		d             rowData
	)
	err = r.tx.QueryRowContext(r.ctx, q, p).Scan(&path, &mime, &width, &height, &data, &size,
		&d.path, &d.mode, &d.uid, &d.gid, &d.acl, &d.version)
	if errors.Is(err, sql.ErrNoRows) {
		return Summary{}, errNoThumbnail(p)
	}
	if err != nil {
		return Summary{}, fmt.Errorf("thumb query: %w", err)
	}
	if r.k != nil && (!r.k.Visible(p) || !r.contentOK(&d)) {
		return Summary{}, errNoThumbnail(p)
	}
	all := Row{
		"path": path, "mime": mime, "width": width, "height": height,
		"data": base64.StdEncoding.EncodeToString(data), "size": size,
	}
	row := Row{}
	for _, f := range r.fields {
		row[f] = all[f]
	}
	if err := r.emitRow(row); err != nil {
		return Summary{}, err
	}
	return Summary{Count: r.count}, nil
}

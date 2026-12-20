package engine

import (
	"maps"
	"slices"

	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/query"
)

// Operations.
const (
	OpFind       = "find"
	OpLs         = "ls"
	OpHistory    = "history"
	OpChanges    = "changes"
	OpDupes      = "dupes"
	OpHash       = "hash"
	OpThumb      = "thumb"
	OpStatus     = "status"
	OpTrees      = "trees"
	OpRescan     = "rescan"
	OpPrune      = "prune"
	OpResetMount = "reset-mount"
)

// Ops lists all operations.
var Ops = []string{OpFind, OpLs, OpHistory, OpChanges, OpDupes, OpHash, OpThumb, OpStatus, OpTrees, OpRescan, OpPrune, OpResetMount}

// IsOp reports whether op is exactly (case-sensitively, without surrounding
// space) one of Ops. Op names are never normalized: every dispatcher (the
// daemon and Execute) must agree on which handler a name selects, so a
// variant spelling such as "Status" is rejected instead of being routed to a
// different handler than "status".
func IsOp(op string) bool { return slices.Contains(Ops, op) }

// Kinds lists the entry kinds accepted by the kind field.
var Kinds = []string{model.KindFile, model.KindDir, model.KindSymlink, model.KindFIFO, model.KindSocket, model.KindCharDev, model.KindBlockDev}

// kindAliases are find(1)-style abbreviations for kinds.
var kindAliases = map[string]string{
	"f": model.KindFile, "d": model.KindDir, "l": model.KindSymlink, "p": model.KindFIFO,
	"s": model.KindSocket, "c": model.KindCharDev, "b": model.KindBlockDev,
	"directory": model.KindDir, "link": model.KindSymlink,
}

var eventTypes = []string{model.EventCreate, model.EventModify, model.EventAttrib, model.EventDelete,
	model.EventMove, model.EventTreeOffline, model.EventTreeOnline}

// Field type names reported by FieldTypes beyond query.FieldType names.
const typeBase64 = "base64"

// baseFieldOrder is the order of the version/entry fields (§11.2).
var baseFieldOrder = []string{
	"path", "name", "dir", "ext", "tree", "kind", "type", "size", "mode", "perms",
	"uid", "gid", "user", "group", "nlink", "inode", "dev",
	"created", "modified", "changed", "accessed", "first_seen", "deleted",
	"version", "versions", "valid_from", "valid_to", "status",
	"hash", "hash_algo", "thumb", "target", "flags", "xattr", "change", "entry",
}

var eventFieldOrder = []string{"event", "time", "old_path", "source"}

// baseFields returns the version/entry fields over the view aliased "c".
func baseFields() map[string]query.Field {
	f := func(name string, t query.FieldType, col string) query.Field {
		return query.Field{Name: name, Type: t, Column: col}
	}
	kind := query.Field{Name: "kind", Type: query.Enum, Column: "c.kind", Values: Kinds, Aliases: kindAliases}
	typ := kind
	typ.Name = "type"
	m := map[string]query.Field{
		"path":       f("path", query.String, "c.path"),
		"name":       f("name", query.String, "c.name"),
		"dir":        f("dir", query.String, "c.parent_path"),
		"ext":        f("ext", query.String, "iw_ext(c.name)"),
		"tree":       f("tree", query.String, "c.tree"),
		"kind":       kind,
		"type":       typ,
		"size":       f("size", query.SizeT, "c.size"),
		"mode":       f("mode", query.Mode, "c.mode"),
		"perms":      f("perms", query.String, "iw_perms(c.mode)"),
		"uid":        f("uid", query.Int, "c.uid"),
		"gid":        f("gid", query.Int, "c.gid"),
		"user":       f("user", query.String, "iw_user(c.uid)"),
		"group":      f("group", query.String, "iw_group(c.gid)"),
		"nlink":      f("nlink", query.Int, "c.nlink"),
		"inode":      f("inode", query.Int, "c.inode"),
		"dev":        f("dev", query.Int, "c.dev"),
		"created":    f("created", query.Time, "c.btime_ns"),
		"modified":   f("modified", query.Time, "c.mtime_ns"),
		"changed":    f("changed", query.Time, "c.ctime_ns"),
		"accessed":   f("accessed", query.Time, "c.atime_ns"),
		"first_seen": f("first_seen", query.Time, "c.first_seen_ns"),
		"deleted":    f("deleted", query.Time, "c.deleted_ns"),
		"version":    f("version", query.Int, "c.seq"),
		"versions":   f("versions", query.Int, "c.versions"),
		"valid_from": f("valid_from", query.Time, "c.valid_from_ns"),
		"valid_to":   f("valid_to", query.Time, "c.valid_to_ns"),
		"status": {Name: "status", Type: query.Enum, Column: "c.status",
			Values: []string{"live", "deleted"}},
		"hash":      {Name: "hash", Type: query.String, Column: "NULLIF(c.hash, '')", Content: true},
		"hash_algo": {Name: "hash_algo", Type: query.String, Column: "NULLIF(c.hash_algo, '')", Content: true},
		"thumb": {Name: "thumb", Type: query.Bool, Content: true,
			Column: "CASE WHEN c.version_id IS NULL THEN NULL ELSE c.thumb_id IS NOT NULL END"},
		"target": f("target", query.String, "NULLIF(c.symlink_target, '')"),
		"flags":  f("flags", query.String, "NULLIF(iw_flags(c.flags), '')"),
		"xattr":  f("xattr", query.String, "NULLIF(iw_xattr_names(c.xattrs), '')"),
		"change": f("change", query.String, "iw_change(c.change_mask)"),
		"entry":  f("entry", query.Int, "c.entry_id"),
	}
	return m
}

// eventFields returns the fields of event-based ops (history, changes)
// over "events ev LEFT JOIN all_versions c".
func eventFields(op string) map[string]query.Field {
	m := baseFields()
	m["event"] = query.Field{Name: "event", Type: query.Enum, Column: "ev.type", Event: true, Values: eventTypes}
	m["time"] = query.Field{Name: "time", Type: query.Time, Column: "ev.time_ns", Event: true}
	m["old_path"] = query.Field{Name: "old_path", Type: query.String, Column: "NULLIF(ev.old_path, '')", Event: true}
	m["source"] = query.Field{Name: "source", Type: query.String, Column: "NULLIF(ev.source, '')", Event: true}
	// The change mask belongs to the version an event produced. Rows that
	// pair an event with the version valid at its time (the event changed
	// nothing recorded, or deleted the entry) have no change of their own.
	m["change"] = query.Field{Name: "change", Type: query.String,
		Column: "CASE WHEN ev.id IS NULL OR c.event_id = ev.id OR c.version_id = ev.version_id THEN iw_change(c.change_mask) END"}
	switch op {
	case OpChanges:
		m["path"] = query.Field{Name: "path", Type: query.String, Column: "NULLIF(ev.path, '')"}
	case OpHistory:
		m["path"] = query.Field{Name: "path", Type: query.String, Column: "coalesce(c.path, NULLIF(ev.path, ''))"}
		m["time"] = query.Field{Name: "time", Type: query.Time, Column: "coalesce(ev.time_ns, c.valid_from_ns)", Event: true}
	}
	return m
}

// entryFields are the fields that describe an entry's whole lifetime rather
// than the version of the row (see run.applyEntryFields).
var entryFields = []string{"first_seen", "deleted", "status", "versions"}

// exprFields returns the fields usable in expressions and sort keys of op.
func exprFields(op string) map[string]query.Field {
	switch op {
	case OpFind, OpLs, OpHash, OpThumb:
		return baseFields()
	case OpDupes:
		m := baseFields()
		delete(m, "group") // "group" is the duplicate group number in dupes output
		return m
	case OpHistory, OpChanges:
		return eventFields(op)
	}
	return nil
}

// Output-only fields of special ops.
var (
	thumbFieldOrder  = []string{"path", "mime", "width", "height", "data", "size"}
	treesFieldOrder  = []string{"path", "state", "reason", "state_changed", "mount_point", "fs_type", "mount_source", "last_scan", "entries", "configured", "backend"}
	rescanFieldOrder = []string{"path", "tree", "id"}
	statusFieldOrder = []string{"key", "value"}
)

var specialTypes = map[string]string{
	"mime": "string", "width": "int", "height": "int", "data": typeBase64,
	"state": "enum", "reason": "string", "state_changed": "time", "mount_point": "string",
	"fs_type": "string", "mount_source": "string", "last_scan": "time", "entries": "int",
	"configured": "bool", "backend": "string", "id": "string", "key": "string", "value": "string",
}

// DefaultFields returns the default output fields of an op (nil = all fields
// of each row, used by status).
func DefaultFields(op string) []string {
	switch op {
	case OpLs, OpFind:
		return []string{"perms", "size", "modified", "path"}
	case OpHistory:
		// "time" is the event time; valid_from would show an event that
		// created no version (a delete, a touch) at the time of the
		// previous version.
		return []string{"version", "time", "event", "change", "size", "hash", "path"}
	case OpChanges:
		return []string{"time", "event", "path", "old_path"}
	case OpDupes:
		return []string{"group", "size", "hash", "path"}
	case OpHash:
		return []string{"hash", "size", "modified", "path"}
	case OpThumb:
		return slices.Clone(thumbFieldOrder)
	case OpTrees:
		return []string{"path", "state", "fs_type", "entries", "last_scan", "reason"}
	case OpRescan:
		return slices.Clone(rescanFieldOrder)
	}
	return nil
}

// FieldNames lists the fields available for an op (for --fields help and
// validation). nil means the op's rows are not validated (status).
func FieldNames(op string) []string {
	switch op {
	case OpFind, OpLs, OpHash:
		return slices.Clone(baseFieldOrder)
	case OpDupes:
		return slices.Clone(baseFieldOrder) // "group" = group number
	case OpHistory, OpChanges:
		return append(slices.Clone(baseFieldOrder), eventFieldOrder...)
	case OpThumb:
		return slices.Clone(thumbFieldOrder)
	case OpTrees:
		return slices.Clone(treesFieldOrder)
	case OpRescan:
		return slices.Clone(rescanFieldOrder)
	case OpStatus:
		return nil
	}
	return nil
}

// FieldTypes maps field name -> type name ("string", "int", "size", "time",
// "bool", "enum", "mode", "base64") for output formatting. Names have one
// type across ops; "group" is "string" (a group name, or the duplicate
// group number in dupes, which formats as a plain number).
func FieldTypes() map[string]string {
	m := map[string]string{}
	for name, f := range eventFields(OpHistory) {
		m[name] = f.Type.String()
	}
	maps.Copy(m, specialTypes)
	return m
}

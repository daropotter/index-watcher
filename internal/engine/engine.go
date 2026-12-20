// Package engine executes query requests against the index database with
// permission filtering (docs/DESIGN.md §10, §11).
//
// The engine reads the database only through raw SQL on the views and tables
// of the schema (internal/store/migrations). Every non-admin request runs in
// one read transaction, so the result and the permission lookups see the
// same snapshot.
package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/daropotter/index-watcher/internal/access"
	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/jobs"
	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/query"
	"github.com/daropotter/index-watcher/internal/snowflake"
	"github.com/daropotter/index-watcher/internal/store"
	"github.com/daropotter/index-watcher/internal/watch"
)

// Request is a query or admin request (see docs/DESIGN.md §11.3).
type Request struct {
	Op        string `json:"op"`
	Expr      string `json:"expr,omitempty"`
	Path      string `json:"path,omitempty"`
	Recursive bool   `json:"recursive,omitempty"`
	Deleted   string `json:"deleted,omitempty"`
	Versions  bool   `json:"versions,omitempty"`
	// AllEvents (history): also list create/modify/attrib events that
	// changed nothing recorded (no new version). By default they are left
	// out; deletions, moves and the entry-less tree_offline/tree_online
	// events at the path (a tree root) are always listed.
	AllEvents bool     `json:"all_events,omitempty"`
	Fields    []string `json:"fields,omitempty"`
	Sort      []string `json:"sort,omitempty"`
	Limit     int      `json:"limit,omitempty"`
	DupesBy   []string `json:"dupes_by,omitempty"`
	Hash      string   `json:"hash,omitempty"`
	Before    int64    `json:"before,omitempty"`
	TZ        string   `json:"tz,omitempty"`
}

// Row is one result row. Time fields are int64 unix nanoseconds; sizes int64.
type Row map[string]any

// Summary ends a response.
type Summary struct {
	Count   int    `json:"count"`
	Groups  int    `json:"groups,omitempty"`
	Message string `json:"message,omitempty"`
}

// StatusFunc supplies daemon status rows for op "status". Rows that carry a
// "path" or "tree" string field are shown to non-root callers only when that
// path is visible to them; all other rows are shown to everyone, so they
// must not contain anything secret.
type StatusFunc func() []Row

// JobWriter writes job files (implemented by *jobs.Writer).
type JobWriter interface {
	Write(j *model.Job) error
}

// ResetMountFunc asks the watcher to forget a tree's mount identity.
type ResetMountFunc func(cfg *config.Config, tree string) error

// PruneFunc deletes history older than before (unix ns).
type PruneFunc func(ctx context.Context, before int64) (int64, error)

// ResetIdentityFunc forgets the recorded mount identity of the tree at path
// in the database.
type ResetIdentityFunc func(ctx context.Context, tree string) error

// Engine executes requests. It is safe for concurrent use.
type Engine struct {
	s      *store.Store
	cfg    atomic.Pointer[config.Config]
	status atomic.Pointer[StatusFunc]
	log    atomic.Pointer[slog.Logger]

	reads *readLimiter // bounds concurrent non-root read transactions

	mu            sync.Mutex // guards the fields below
	liveStat      LiveStatFunc
	readlink      func(string) (string, error)
	resetMount    ResetMountFunc
	resetIdentity ResetIdentityFunc
	prune         PruneFunc
	now           func() time.Time
	jobWriter     JobWriter // injected or lazily created
	jobKey        string    // jobs dir + node of the lazily created writer
	jobGen        *snowflake.Generator
	jobGenNode    int
	jobFixed      bool // jobWriter was injected
}

// New creates an engine. cfg may be replaced with SetConfig on reload.
func New(s *store.Store, cfg *config.Config) *Engine {
	e := &Engine{
		s:          s,
		liveStat:   LiveStat,
		readlink:   os.Readlink,
		resetMount: watch.RequestResetMount,
		now:        time.Now,
	}
	pool := 0
	if s != nil {
		e.prune = s.Prune
		e.resetIdentity = func(ctx context.Context, tree string) error { return resetTreeIdentity(ctx, s, tree) }
		if s.DB != nil {
			pool = s.DB.Stats().MaxOpenConnections
		}
	}
	e.reads = newReadLimiter(pool)
	if cfg == nil {
		cfg = config.Default()
	}
	e.cfg.Store(cfg)
	e.log.Store(slog.Default())
	if err := query.Register(); err != nil {
		e.logger().Error("registering SQL functions failed", "err", err)
	}
	return e
}

// SetConfig replaces the configuration.
func (e *Engine) SetConfig(cfg *config.Config) {
	if cfg != nil {
		e.cfg.Store(cfg)
	}
}

// SetStatus registers the status provider.
func (e *Engine) SetStatus(f StatusFunc) {
	if f == nil {
		e.status.Store(nil)
		return
	}
	e.status.Store(&f)
}

// SetLogger sets the logger (default slog.Default()).
func (e *Engine) SetLogger(l *slog.Logger) {
	if l != nil {
		e.log.Store(l)
	}
}

// SetJobWriter replaces the writer used by op rescan (default: a jobs.Writer
// on cfg.JobsDir() with snowflake node jobs.IndexerNode(cfg.NodeID), created
// on first use).
func (e *Engine) SetJobWriter(w JobWriter) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.jobWriter, e.jobFixed = w, w != nil
}

// SetResetMountFunc replaces watch.RequestResetMount for op reset-mount.
func (e *Engine) SetResetMountFunc(f ResetMountFunc) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.resetMount = f
}

// SetPruneFunc replaces (*store.Store).Prune for op prune.
func (e *Engine) SetPruneFunc(f PruneFunc) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.prune = f
}

// SetResetIdentityFunc replaces the database update of op reset-mount
// (default: a write transaction on the store, see resetTreeIdentity).
func (e *Engine) SetResetIdentityFunc(f ResetIdentityFunc) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.resetIdentity = f
}

// SetReadLimits bounds the number of concurrent read transactions of
// non-root callers: total over all users and perUID per user (<= 0 =
// unlimited). The defaults leave a quarter of the store's read pool to root
// and allow two concurrent queries per user.
func (e *Engine) SetReadLimits(total, perUID int) {
	e.reads.setLimits(total, perUID)
}

// SetLiveStat replaces the live lstat used for permission checks above the
// trees (default LiveStat).
func (e *Engine) SetLiveStat(f LiveStatFunc) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.liveStat = f
}

func (e *Engine) logger() *slog.Logger { return e.log.Load() }

// UsageError marks errors caused by the request itself (bad field, bad
// expression, permission denied), as opposed to internal failures.
type UsageError struct{ Err error }

func (u *UsageError) Error() string { return u.Err.Error() }
func (u *UsageError) Unwrap() error { return u.Err }

func usagef(format string, args ...any) error {
	return &UsageError{Err: fmt.Errorf(format, args...)}
}

// ErrPermission is returned (wrapped) when a non-root caller requests an
// admin operation.
var ErrPermission = errors.New("permission denied")

// Execute runs req for caller c, calling emit per row.
func (e *Engine) Execute(ctx context.Context, req *Request, c access.Creds, emit func(Row) error) (Summary, error) {
	if req == nil {
		return Summary{}, usagef("empty request")
	}
	op := req.Op
	if !IsOp(op) {
		return Summary{}, usagef("unknown op %q (known: %s)", req.Op, strings.Join(Ops, ", "))
	}
	cfg := e.cfg.Load()
	start := time.Now()
	var (
		sum Summary
		err error
	)
	switch op {
	case OpRescan, OpPrune, OpResetMount:
		if !c.IsRoot() {
			return Summary{}, &UsageError{Err: fmt.Errorf("%s: %w (requires root)", op, ErrPermission)}
		}
		switch op {
		case OpRescan:
			sum, err = e.rescan(req, c, cfg, emit)
		case OpPrune:
			sum, err = e.doPrune(ctx, req)
		default:
			sum, err = e.doResetMount(ctx, req, cfg)
		}
	default:
		sum, err = e.query(ctx, op, req, c, cfg, emit)
	}
	e.logger().Debug("request executed", "op", op, "uid", c.UID, "pid", c.PID,
		"rows", sum.Count, "duration", time.Since(start), "err", err)
	return sum, err
}

// run is the state of one query request.
type run struct {
	e     *Engine
	ctx   context.Context
	op    string
	req   *Request
	creds access.Creds
	cfg   *config.Config
	tx    *sql.Tx
	k     *access.Checker // nil for root
	ps    *permSource     // nil for root
	now   time.Time
	loc   *time.Location

	defs        map[string]query.Field // expression/sort fields
	fields      []string               // output fields
	fieldTypes  []query.FieldType
	sorts       []sortKey
	where       string // compiled expression
	whereArgs   []any
	exprRefs    []string
	filterRefs  map[string]bool // fields the expression or the sort keys depend on
	needContent bool            // rows without content permission are dropped
	anyContent  bool            // some content-derived value is involved at all
	entryRefs   bool            // an entry-level field (entryFields) is shown or filtered on
	statusScope bool            // the deleted mode filters version rows by their entry's status
	scope       string          // changes: the request path (rows need a visible side in it)
	lastEntry   *entryInfo      // cache of entryInfo (rows of one entry are mostly adjacent)
	emit        func(Row) error
	count       int
}

type sortKey struct {
	field string
	desc  bool
}

func (e *Engine) query(ctx context.Context, op string, req *Request, c access.Creds, cfg *config.Config, emit func(Row) error) (Summary, error) {
	if e.s == nil || e.s.DB == nil {
		return Summary{}, errors.New("engine: no database")
	}
	e.mu.Lock()
	live, readlink, now := e.liveStat, e.readlink, e.now
	e.mu.Unlock()

	r := &run{e: e, ctx: ctx, op: op, req: req, creds: c, cfg: cfg, now: now(), emit: emit, loc: time.Local}
	if req.TZ != "" {
		loc, err := time.LoadLocation(req.TZ)
		if err != nil {
			return Summary{}, usagef("invalid time zone %q: %v", req.TZ, err)
		}
		r.loc = loc
	}
	if req.Limit < 0 {
		return Summary{}, usagef("limit must not be negative")
	}
	switch req.Deleted {
	case "", "exclude", "include", "only":
	default:
		return Summary{}, usagef("invalid deleted mode %q (exclude, include, only)", req.Deleted)
	}
	if err := r.prepare(); err != nil {
		return Summary{}, err
	}

	if !c.IsRoot() {
		if err := e.reads.acquire(ctx, c.UID); err != nil {
			return Summary{}, err
		}
		defer e.reads.release(c.UID)
	}
	tx, err := e.s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Summary{}, fmt.Errorf("begin read transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // read-only
	r.tx = tx
	if !c.IsRoot() {
		ps, err := newPermSource(ctx, tx, cfg, live, readlink)
		if err != nil {
			return Summary{}, err
		}
		r.k = newChecker(c, ps)
		r.ps = ps
	}

	switch op {
	case OpFind:
		return r.find()
	case OpLs:
		return r.ls()
	case OpHistory:
		return r.history()
	case OpChanges:
		return r.changes()
	case OpDupes:
		return r.dupes()
	case OpHash:
		return r.hash()
	case OpThumb:
		return r.thumb()
	case OpStatus:
		return r.statusOp()
	case OpTrees:
		return r.trees()
	}
	return Summary{}, usagef("unsupported op %q", op)
}

// prepare validates fields, sort keys and the expression.
func (r *run) prepare() error {
	r.defs = exprFields(r.op)
	valid := FieldNames(r.op)

	// Output fields.
	fields := r.req.Fields
	if len(fields) == 0 {
		fields = DefaultFields(r.op)
	}
	seen := map[string]bool{}
	for _, f := range fields {
		f = strings.ToLower(strings.TrimSpace(f))
		if f == "" || seen[f] {
			continue
		}
		if valid != nil && !slices.Contains(valid, f) {
			return usagef("unknown field %q for %s (available: %s)", f, r.op, strings.Join(valid, ", "))
		}
		seen[f] = true
		r.fields = append(r.fields, f)
	}
	for _, f := range r.fields {
		r.fieldTypes = append(r.fieldTypes, r.fieldType(f))
	}

	// Explicitly requested content fields. A field list that contains all
	// of the op's defaults (exactly them, or them plus extra fields as in
	// `-f +uid`) does not reference the content fields among the defaults:
	// clients may send the defaults they display, and those content fields
	// are nulled per row instead of dropping the row; only content fields
	// outside the defaults count (docs/DESIGN.md §10). Nulled values reveal
	// nothing, so this allows no probing.
	defaults := DefaultFields(r.op)
	withDefaults := len(defaults) > 0 && containsAll(r.fields, defaults)
	explicit := func(f string) bool {
		return len(r.req.Fields) > 0 && !(withDefaults && slices.Contains(defaults, f))
	}
	if r.defs != nil {
		for _, f := range r.fields {
			if d, ok := r.defs[f]; ok && d.Content && explicit(f) {
				r.needContent = true
			}
		}
	}
	if r.op == OpThumb && slices.Contains(r.fields, "data") && explicit("data") {
		r.needContent = true
	}

	// Sort keys.
	for _, s := range r.req.Sort {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" {
			continue
		}
		k := sortKey{field: s}
		switch s[0] {
		case '-':
			k.desc, k.field = true, s[1:]
		case '+':
			k.field = s[1:]
		}
		d, ok := r.defs[k.field]
		if !ok {
			names := r.sortableNames()
			if len(names) == 0 {
				return usagef("%s does not support sorting", r.op)
			}
			return usagef("unknown sort field %q for %s (available: %s)", k.field, r.op, strings.Join(names, ", "))
		}
		if d.Content {
			r.needContent = true
		}
		r.sorts = append(r.sorts, k)
	}

	// Expression.
	if strings.TrimSpace(r.req.Expr) != "" {
		if r.defs == nil {
			return usagef("%s does not support filter expressions", r.op)
		}
		n, err := query.Parse(r.req.Expr)
		if err != nil {
			return &UsageError{Err: err}
		}
		r.exprRefs = query.Referenced(n)
		for _, f := range r.exprRefs {
			if d, ok := r.defs[f]; ok && d.Content {
				r.needContent = true
			}
		}
		r.where, r.whereArgs, err = query.Compile(n, query.Options{
			Now: r.now, Loc: r.loc, Fields: r.defs, Input: r.req.Expr,
			LookupUID: query.LookupUser, LookupGID: query.LookupGroup,
		})
		if err != nil {
			return &UsageError{Err: err}
		}
	}

	r.filterRefs = map[string]bool{}
	for _, f := range r.exprRefs {
		r.filterRefs[f] = true
	}
	for _, k := range r.sorts {
		r.filterRefs[k.field] = true
	}

	if r.op == OpHash || r.op == OpThumb {
		r.needContent = true
	}
	r.anyContent = r.needContent
	for _, f := range r.fields {
		if d, ok := r.defs[f]; ok && d.Content {
			r.anyContent = true
		}
	}
	if r.op == OpThumb {
		r.anyContent = true
	}
	for _, f := range entryFields {
		if r.filterRefs[f] || slices.Contains(r.fields, f) {
			r.entryRefs = true
		}
	}
	// find/hash over all versions: the deleted mode selects rows by the
	// status of their entry, which may describe a later, hidden version.
	if r.req.Versions && (r.op == OpFind || r.op == OpHash) && r.req.Deleted != "include" {
		r.statusScope, r.entryRefs = true, true
	}
	return nil
}

// containsAll reports whether every field of want is in have.
func containsAll(have, want []string) bool {
	for _, f := range want {
		if !slices.Contains(have, f) {
			return false
		}
	}
	return true
}

func (r *run) sortableNames() []string {
	names := make([]string, 0, len(r.defs))
	for k := range r.defs {
		names = append(names, k)
	}
	slices.Sort(names)
	return names
}

// fieldType returns the type of an output field of this op.
func (r *run) fieldType(f string) query.FieldType {
	if r.op == OpDupes && f == "group" {
		return query.Int
	}
	if d, ok := r.defs[f]; ok {
		return d.Type
	}
	switch specialTypes[f] {
	case "int":
		return query.Int
	case "time":
		return query.Time
	case "bool":
		return query.Bool
	case "enum":
		return query.Enum
	}
	if f == "size" {
		return query.SizeT
	}
	return query.String
}

func (r *run) emitRow(row Row) error {
	if err := r.emit(row); err != nil {
		return err
	}
	r.count++
	return nil
}

func (r *run) limitReached() bool {
	return r.req.Limit > 0 && r.count >= r.req.Limit
}

// jobWriterFor returns the rescan job writer for cfg.
func (e *Engine) jobWriterFor(cfg *config.Config) (JobWriter, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.jobFixed {
		return e.jobWriter, nil
	}
	node := jobs.IndexerNode(cfg.NodeID)
	key := fmt.Sprintf("%s\x00%d", cfg.JobsDir(), node)
	if e.jobWriter != nil && e.jobKey == key {
		return e.jobWriter, nil
	}
	if e.jobGen == nil || e.jobGenNode != node {
		g, err := snowflake.New(node)
		if err != nil {
			return nil, fmt.Errorf("snowflake generator: %w", err)
		}
		e.jobGen, e.jobGenNode = g, node
	}
	w, err := jobs.NewWriter(cfg.JobsDir(), e.jobGen)
	if err != nil {
		return nil, fmt.Errorf("open job queue %s: %w", cfg.JobsDir(), err)
	}
	e.jobWriter, e.jobKey = w, key
	return w, nil
}

package cli

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/template/parse"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/daropotter/index-watcher/internal/cli/qflags"
	"github.com/daropotter/index-watcher/internal/engine"
	"github.com/daropotter/index-watcher/internal/hashing"
	"github.com/daropotter/index-watcher/internal/ipc"
	"github.com/daropotter/index-watcher/internal/output"
	"github.com/daropotter/index-watcher/internal/query"
)

// outputFlags are the common output options.
type outputFlags struct {
	format     string
	fields     string
	template   string
	dateFormat string
	sizeFormat string
	modeFormat string
	tz         string
	sort       []string
	limit      int
	noHeader   bool
	color      string
}

func (o *outputFlags) register(fs *pflag.FlagSet, sortLimit bool) {
	fs.StringVarP(&o.format, "output", "o", "default", "output format: "+strings.Join(output.Formats, ", "))
	fs.StringVarP(&o.fields, "fields", "f", "", "comma-separated output fields; \"+a,b\" adds to the defaults; \"all\" for every field")
	fs.StringVar(&o.template, "template", "", "Go text/template per row (implies -o template), e.g. '{{.path}} {{.size}}'")
	fs.StringVar(&o.dateFormat, "date-format", "", "iso (default), rfc3339, rfc3339nano, unix, unixms, unixns, relative, date, a Go layout or strftime (%Y-%m-%d)")
	fs.StringVar(&o.sizeFormat, "size-format", "", "human (default), iec, si, bytes")
	fs.StringVar(&o.modeFormat, "mode-format", "", "symbolic (default) or octal")
	fs.StringVar(&o.tz, "tz", "", "time zone for displaying and interpreting times, e.g. UTC or Europe/Warsaw (default: local)")
	fs.BoolVar(&o.noHeader, "no-header", false, "omit the header line (table, csv, tsv)")
	fs.StringVar(&o.color, "color", "auto", "colorize the default output: auto, always, never")
	if sortLimit {
		fs.StringSliceVar(&o.sort, "sort", nil, "sort by fields, \"-\" prefix for descending, e.g. --sort -size,path")
		fs.IntVar(&o.limit, "limit", 0, "return at most N rows (0 = no limit)")
	}
}

// location resolves --tz (nil = local).
func (o *outputFlags) location() (*time.Location, string, error) {
	if o.tz == "" {
		return nil, localZoneName(), nil
	}
	loc, err := time.LoadLocation(o.tz)
	if err != nil {
		return nil, "", usagef("--tz: unknown time zone %q", o.tz)
	}
	return loc, o.tz, nil
}

// resolveFields computes the fields of op from -f/--fields and --template.
//
// request is what goes into Request.Fields: only the fields the user
// explicitly asked for (with -f or by referencing them in --template). It
// is nil when the user selected nothing, so the engine applies the op's
// defaults; content fields that are merely part of the default output then
// do not count as a content reference (DESIGN §10) and are nulled per row
// for callers who cannot read the file instead of dropping the row.
//
// output are the columns of the writer: request, or the op's defaults.
func (o *outputFlags) resolveFields(op string) (request, output []string, err error) {
	valid := engine.FieldNames(op)
	defaults := engine.DefaultFields(op)
	spec := strings.TrimSpace(o.fields)
	switch {
	case spec == "":
	case spec == "all":
		if valid == nil {
			// Every field the op has; nothing to add from a template.
			return nil, nil, nil
		}
		request = slices.Clone(valid)
	default:
		if rest, ok := strings.CutPrefix(spec, "+"); ok {
			request = slices.Clone(defaults)
			spec = rest
		}
		n := len(request)
		for _, f := range strings.Split(spec, ",") {
			f = strings.ToLower(strings.TrimSpace(f))
			if f == "" {
				continue
			}
			if valid != nil && !slices.Contains(valid, f) {
				return nil, nil, usagef("unknown field %q for %s (available: %s)", f, op, strings.Join(valid, ", "))
			}
			if !slices.Contains(request, f) {
				request = append(request, f)
			}
			n++
		}
		if n == 0 {
			return nil, nil, usagef("--fields: no fields given")
		}
	}
	// A template needs every field it references, whether or not -f lists
	// it. References to unknown fields are left to the template itself
	// (missing keys are an execution error naming the key).
	if o.template != "" {
		for _, r := range templateFields(o.template) {
			if (valid == nil || slices.Contains(valid, r)) && !slices.Contains(request, r) {
				request = append(request, r)
			}
		}
	}
	if len(request) == 0 {
		return nil, defaults, nil
	}
	return request, request, nil
}

// resolveSort validates --sort keys for op.
func (o *outputFlags) resolveSort(op string) ([]string, error) {
	valid := engine.FieldNames(op)
	var keys []string
	for _, k := range o.sort {
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" {
			continue
		}
		name := strings.TrimLeft(k, "+-")
		if valid != nil && !slices.Contains(valid, name) {
			return nil, usagef("--sort: unknown field %q for %s (available: %s)", name, op, strings.Join(valid, ", "))
		}
		keys = append(keys, strings.TrimPrefix(k, "+"))
	}
	return keys, nil
}

// writerOptions builds the output options.
func (o *outputFlags) writerOptions(fields []string, loc *time.Location) (output.Options, error) {
	format := strings.ToLower(o.format)
	if o.template != "" && (format == "" || format == "default") {
		format = "template"
	}
	if !slices.Contains(output.Formats, format) {
		return output.Options{}, usagef("unknown output format %q (available: %s)", o.format, strings.Join(output.Formats, ", "))
	}
	if format == "template" && o.template == "" {
		return output.Options{}, usagef("-o template needs --template")
	}
	switch o.color {
	case "auto", "always", "never":
	default:
		return output.Options{}, usagef("--color must be auto, always or never")
	}
	return output.Options{
		Format:     format,
		Fields:     fields,
		Template:   o.template,
		DateFormat: o.dateFormat,
		SizeFormat: o.sizeFormat,
		ModeFormat: o.modeFormat,
		TZ:         loc,
		NoHeader:   o.noHeader,
		Color:      o.color,
	}, nil
}

// templateFields returns the field names a row template references, in
// order of appearance: {{.name}}, {{.raw.name}}, {{$.name}},
// {{$.raw.name}}, {{index .raw "name"}} and {{index . "name"}}. Inside
// {{with}}/{{range}} bodies dot may be something else; references there
// are collected too (at worst a field is requested needlessly).
func templateFields(text string) []string {
	t := parse.New("row")
	t.Mode = parse.SkipFuncCheck
	trees := map[string]*parse.Tree{}
	if _, err := t.Parse(text, "", "", trees); err != nil {
		return nil
	}
	var out []string
	add := func(name string) {
		if name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	// fieldOf maps a field chain on the row (without "$") to the field it
	// names: [name ...] or ["raw", name ...]; "" for the raw map itself.
	fieldOf := func(ident []string) string {
		if len(ident) > 0 && ident[0] == "raw" {
			ident = ident[1:]
		}
		if len(ident) == 0 {
			return ""
		}
		return ident[0]
	}
	// isRowMap reports whether n denotes the row (.) or its raw map (.raw,
	// $.raw, $).
	isRowMap := func(n parse.Node) bool {
		switch x := n.(type) {
		case *parse.DotNode:
			return true
		case *parse.FieldNode:
			return len(x.Ident) == 1 && x.Ident[0] == "raw"
		case *parse.VariableNode:
			return x.Ident[0] == "$" && (len(x.Ident) == 1 || len(x.Ident) == 2 && x.Ident[1] == "raw")
		}
		return false
	}
	var walk func(parse.Node)
	walk = func(n parse.Node) {
		switch x := n.(type) {
		case *parse.ListNode:
			if x == nil {
				return
			}
			for _, c := range x.Nodes {
				walk(c)
			}
		case *parse.ActionNode:
			walk(x.Pipe)
		case *parse.PipeNode:
			if x == nil {
				return
			}
			for _, c := range x.Cmds {
				walk(c)
			}
		case *parse.CommandNode:
			// {{index .raw "name"}}, {{index . "name"}}
			if len(x.Args) >= 3 {
				if id, ok := x.Args[0].(*parse.IdentifierNode); ok && id.Ident == "index" && isRowMap(x.Args[1]) {
					if s, ok := x.Args[2].(*parse.StringNode); ok {
						add(s.Text)
					}
				}
			}
			for _, c := range x.Args {
				walk(c)
			}
		case *parse.FieldNode:
			add(fieldOf(x.Ident))
		case *parse.VariableNode:
			if len(x.Ident) > 1 && x.Ident[0] == "$" {
				add(fieldOf(x.Ident[1:]))
			}
		case *parse.ChainNode:
			walk(x.Node)
		case *parse.IfNode:
			walk(x.Pipe)
			walk(x.List)
			walk(x.ElseList)
		case *parse.RangeNode:
			walk(x.Pipe)
			walk(x.List)
			walk(x.ElseList)
		case *parse.WithNode:
			walk(x.Pipe)
			walk(x.List)
			walk(x.ElseList)
		case *parse.TemplateNode:
			walk(x.Pipe)
		}
	}
	// Walk the main template first so the order follows the row template.
	if tr := trees["row"]; tr != nil {
		walk(tr.Root)
	}
	names := make([]string, 0, len(trees))
	for name := range trees {
		if name != "row" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		walk(trees[name].Root)
	}
	return out
}

// filterFlags are the shortcut filters of a query command.
type filterFlags struct {
	qflags.Filters
	deleted     bool
	onlyDeleted bool
}

type filterSet struct {
	events, deleted bool
}

func (f *filterFlags) register(fs *pflag.FlagSet, set filterSet) {
	fs.StringArrayVarP(&f.Where, "where", "w", nil, "filter expression (see 'index-watcher find --help'); repeatable, ANDed with each other and the other filters")
	fs.StringArrayVar(&f.Names, "name", nil, "name matches glob (repeatable; ORed), e.g. --name '*.jpg'")
	fs.StringArrayVar(&f.INames, "iname", nil, "like --name but case-insensitive")
	fs.StringSliceVar(&f.Exts, "ext", nil, "extension(s) without dot, e.g. --ext jpg,png")
	fs.StringSliceVar(&f.Types, "type", nil, "kind(s): file, dir, symlink, fifo, socket, chardev, blockdev (f, d, l)")
	fs.StringVar(&f.Size, "size", "", "size or range A..B (either side optional), e.g. 1M..10M, ..4K")
	fs.StringVar(&f.MinSize, "min-size", "", "minimum size, e.g. 100K")
	fs.StringVar(&f.MaxSize, "max-size", "", "maximum size, e.g. 2GiB")
	fs.StringVar(&f.Modified, "modified", "", "modification time or range A..B, e.g. 2026-01-01..2026-02-01, yesterday")
	fs.StringVar(&f.Created, "created", "", "creation (birth) time or range A..B")
	fs.StringVar(&f.Since, "since", "", "at or after time T (changes/history: event time; otherwise: modified), e.g. 7d, today, 2026-01-01")
	fs.StringVar(&f.Until, "until", "", "at or before time T (same field as --since)")
	if set.events {
		fs.StringSliceVar(&f.Events, "event", nil, "event type(s): create, modify, attrib, delete, move, tree_offline, tree_online")
	}
	fs.StringVar(&f.Hash, "hash", "", "content hash equals H (only files you can read)")
	fs.StringVar(&f.User, "user", "", "owner name or uid")
	fs.StringVar(&f.Group, "group", "", "group name or gid")
	if set.deleted {
		fs.BoolVar(&f.deleted, "deleted", false, "include deleted entries")
		fs.BoolVar(&f.onlyDeleted, "only-deleted", false, "show only deleted entries")
	}
}

// expr builds the request expression of op and validates it locally: the
// syntax, field names and literal values of every part are checked against
// the fields of op, so mistakes are usage errors (exit 2) that point into
// the text the user typed. The daemon only sees the combined expression;
// it validates again (enum values, for one, are left to it).
func (f *filterFlags) expr(op string, ctx qflags.Context, loc *time.Location) (string, error) {
	if ctx.NoGroupField && ctx.ResolveGroup == nil {
		ctx.ResolveGroup = resolveGroup
	}
	parts, err := f.Parts(ctx)
	if err != nil {
		return "", &usageError{err: err}
	}
	fields := localExprFields(op)
	for _, p := range parts {
		n, err := query.Parse(p.Expr)
		if err == nil && fields != nil {
			_, _, err = query.Compile(n, query.Options{Loc: loc, Fields: fields, Input: p.Expr})
		}
		if err != nil {
			return "", partError(p, err)
		}
	}
	return qflags.Join(parts), nil
}

// partError reports an invalid expression part as a usage error: for
// --where with the expression and a caret under the offending position, for
// the shortcut flags just the flag and the problem.
func partError(p qflags.Part, err error) error {
	var qe *query.Error
	if !errors.As(err, &qe) {
		return usagef("--%s: %v", p.Flag, err)
	}
	if p.Flag != "where" {
		return usagef("--%s: %s", p.Flag, qe.Msg)
	}
	return usagef("--where: %v\n  %s", err, strings.ReplaceAll(qe.Caret(), "\n", "\n  "))
}

// fieldTypes maps engine.FieldTypes names to expression field types.
var fieldTypes = map[string]query.FieldType{
	"string": query.String, "int": query.Int, "size": query.SizeT, "time": query.Time,
	"bool": query.Bool, "enum": query.Enum, "mode": query.Mode,
}

// localExprFields describes the filterable fields of op for local
// validation of expressions: names and types (which decide how literals
// are parsed). nil disables local validation. Enum values are not checked
// locally (the engine knows their aliases). In dupes "group" is the
// duplicate group number, not a filter field.
func localExprFields(op string) map[string]query.Field {
	names := engine.FieldNames(op)
	if names == nil {
		return nil
	}
	types := engine.FieldTypes()
	m := make(map[string]query.Field, len(names))
	for _, name := range names {
		if op == engine.OpDupes && name == "group" {
			continue
		}
		t, ok := fieldTypes[types[name]]
		if !ok {
			// A type this check does not know: leave validation to the
			// daemon rather than reject a valid expression.
			return nil
		}
		m[name] = query.Field{Name: name, Type: t, Column: name}
	}
	return m
}

func resolveGroup(name string) (string, error) {
	g, err := user.LookupGroup(name)
	if err != nil {
		return "", fmt.Errorf("unknown group %q", name)
	}
	return g.Gid, nil
}

// absPath makes a command-line path absolute and clean (lexically, like
// the shell: symlinks are not resolved).
func absPath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", p, err)
	}
	return abs, nil
}

// resolveTimeout bounds symlink resolution: a hung network mount must not
// block a query the index can answer without touching the filesystem.
const resolveTimeout = 2 * time.Second

// indexPath turns a command-line path into the form the index stores:
// absolute, clean and with symlinks resolved (trees are recorded with
// their real paths, so /data/x must become /srv/data/x when /data links to
// /srv/data, also when the current directory was entered through /data).
// With followLast the final component is resolved too (a directory scope:
// "ls /data"); otherwise it is kept, so the history of a symlink entry is
// the symlink's own. Components that do not exist (deleted entries,
// unmounted shares) are kept as typed below the deepest existing ancestor.
// If resolution takes longer than resolveTimeout the lexical path is used.
func indexPath(p string, followLast bool) (string, error) {
	abs, err := absPath(p)
	if err != nil || abs == "" {
		return abs, err
	}
	done := make(chan string, 1)
	go func() {
		if followLast || abs == "/" {
			done <- resolveExisting(abs)
			return
		}
		done <- filepath.Join(resolveExisting(filepath.Dir(abs)), filepath.Base(abs))
	}()
	select {
	case r := <-done:
		return r, nil
	case <-time.After(resolveTimeout):
		return abs, nil
	}
}

// resolveExisting resolves symlinks in the longest prefix of the absolute,
// clean path p that can be resolved and appends the rest unchanged.
func resolveExisting(p string) string {
	rest := ""
	for cur := p; ; {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// optionalPath resolves the optional directory-scope PATH argument.
func optionalPath(args []string) (string, error) {
	if len(args) == 0 {
		return "", nil
	}
	return indexPath(args[0], true)
}

// queryCmd bundles the pieces every query command needs.
type queryCmd struct {
	a   *app
	out outputFlags
	flt filterFlags

	columns []string // output columns (set by buildRequest)
	groupBy string   // output.Options.GroupBy
}

// buildRequest fills the shared request fields from the flags.
func (q *queryCmd) buildRequest(req *engine.Request, ctx qflags.Context) error {
	loc, tz, err := q.out.location()
	if err != nil {
		return err
	}
	req.TZ = tz
	if req.Expr, err = q.flt.expr(req.Op, ctx, loc); err != nil {
		return err
	}
	if req.Deleted == "" {
		d, err := qflags.DeletedMode(q.flt.deleted, q.flt.onlyDeleted)
		if err != nil {
			return &usageError{err: err}
		}
		req.Deleted = d
	}
	if req.Fields, q.columns, err = q.out.resolveFields(req.Op); err != nil {
		return err
	}
	if req.Sort, err = q.out.resolveSort(req.Op); err != nil {
		return err
	}
	if q.out.limit < 0 {
		return usagef("--limit must not be negative")
	}
	req.Limit = q.out.limit
	return nil
}

// execute runs req and renders the rows.
func (q *queryCmd) execute(cmd *cobra.Command, req *engine.Request) error {
	loc, _, err := q.out.location()
	if err != nil {
		return err
	}
	opts, err := q.out.writerOptions(q.columns, loc)
	if err != nil {
		return err
	}
	opts.GroupBy = q.groupBy
	w, err := output.New(q.a.stdout, opts)
	if err != nil {
		return &usageError{err: err}
	}
	ctx, cancel := signalContext(cmd.Context())
	defer cancel()
	rows := 0
	sum, err := q.a.do(ctx, req, func(r engine.Row) error {
		rows++
		return w.Write(r)
	})
	var re *ipc.RemoteError
	if errors.As(err, &re) && !re.Usage && strings.HasPrefix(re.Message, query.ErrorPrefix) {
		// A daemon that predates the usage marking (DESIGN §11.4) rejected
		// the expression (checks the local validation leaves to it, e.g.
		// enum values): a usage error, as it would be with --direct.
		re.Usage = true
	}
	if err != nil {
		return err
	}
	if err := w.Close(sum); err != nil {
		return err
	}
	if rows == 0 && req.Path != "" && !q.a.pathIndexed(ctx, req.Path) {
		return fmt.Errorf("%s: no such path in the index (it is not inside an observed tree, not recorded, or not visible to you)", req.Path)
	}
	return nil
}

// pathIndexed reports whether the index has (or had) an entry at or below
// p that the caller may see. It tells an empty result for a known path
// apart from a typo or a path outside every tree. Visibility is decided
// by the engine as for any query, so this reveals nothing a find would
// not. When the check itself fails the path is assumed to be known.
func (a *app) pathIndexed(ctx context.Context, p string) bool {
	req := &engine.Request{Op: engine.OpFind, Path: p, Versions: true, Deleted: "include", Limit: 1, Fields: []string{"path"}}
	n := 0
	if _, err := a.do(ctx, req, func(engine.Row) error { n++; return nil }); err != nil {
		a.logger().Debug("path check failed", "path", p, "err", err)
		return true
	}
	return n > 0
}

func (a *app) newQueryCmd() *queryCmd { return &queryCmd{a: a} }

func (a *app) lsCmd() *cobra.Command {
	q := a.newQueryCmd()
	var recursive bool
	c := &cobra.Command{
		Use:   "ls [PATH]",
		Short: "List the indexed entries of a directory",
		Long: `List the current state of the entries in directory PATH as recorded in the
index (PATH may be relative to the current directory). Without PATH the
roots of all observed trees are listed. With -R the whole subtree is
listed. Filters (see 'index-watcher find --help') narrow the result.`,
		Example: `  index-watcher ls /srv/data
  index-watcher ls -R /srv/data --type file --sort -size --limit 20
  index-watcher ls . --deleted -f +status,deleted`,
		Args: maxArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := optionalPath(args)
			if err != nil {
				return err
			}
			req := &engine.Request{Op: engine.OpLs, Path: p, Recursive: recursive}
			if err := q.buildRequest(req, qflags.Context{TimeField: "modified"}); err != nil {
				return err
			}
			return q.execute(cmd, req)
		},
	}
	c.Flags().BoolVarP(&recursive, "recursive", "R", false, "list the whole subtree")
	q.flt.register(c.Flags(), filterSet{deleted: true})
	q.out.register(c.Flags(), true)
	return c
}

func (a *app) findCmd() *cobra.Command {
	q := a.newQueryCmd()
	var versions bool
	c := &cobra.Command{
		Use:     "find [PATH] [filters]",
		Short:   "Search the index with filters and expressions",
		Long:    findHelp(),
		Example: findExamples,
		Args:    maxArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := optionalPath(args)
			if err != nil {
				return err
			}
			req := &engine.Request{Op: engine.OpFind, Path: p, Versions: versions}
			if err := q.buildRequest(req, qflags.Context{TimeField: "modified"}); err != nil {
				return err
			}
			return q.execute(cmd, req)
		},
	}
	c.Flags().BoolVar(&versions, "versions", false, "search all historical versions instead of the current state")
	q.flt.register(c.Flags(), filterSet{deleted: true})
	q.out.register(c.Flags(), true)
	return c
}

func (a *app) historyCmd() *cobra.Command {
	q := a.newQueryCmd()
	var allEvents bool
	c := &cobra.Command{
		Use:   "history PATH",
		Short: "Show every recorded version of a file and the events behind it",
		Long: `Show the history of the entry at PATH: every version (distinct state) with
the event that produced it and what changed. The history follows the file
across renames and moves (it is tracked by identity, not by name), so a
file that was renamed shows its versions under the old and new names.

Events that changed nothing recorded (a create, modify or attrib event that
produced no new version, e.g. the close_write after a write) are left out;
--all-events lists them too. Deletions and moves are always listed.

--since/--until filter by event time; --event by event type.`,
		Example: `  index-watcher history /srv/data/report.odt
  index-watcher history ./notes.txt -f +modified,uid,mode --date-format rfc3339
  index-watcher history /srv/data/a.txt --event move -o json
  index-watcher history /srv/data/app.log --all-events --since 1h`,
		Args: exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := indexPath(args[0], false)
			if err != nil {
				return err
			}
			req := &engine.Request{Op: engine.OpHistory, Path: p, Deleted: "include", AllEvents: allEvents}
			if err := q.buildRequest(req, qflags.Context{TimeField: "time", AllowEvents: true}); err != nil {
				return err
			}
			return q.execute(cmd, req)
		},
	}
	q.flt.register(c.Flags(), filterSet{events: true})
	c.Flags().BoolVar(&allEvents, "all-events", false, "also list events that changed nothing recorded (no new version)")
	q.out.register(c.Flags(), true)
	return c
}

func (a *app) changesCmd() *cobra.Command {
	q := a.newQueryCmd()
	c := &cobra.Command{
		Use:   "changes [PATH]",
		Short: "List recorded change events in a time range",
		Long: `List change events (create, modify, attrib, delete, move, tree_offline,
tree_online) below PATH (default: all trees), oldest first.

--since/--until select the event time range; times accept dates
(2026-01-01), date-times (2026-01-01T12:00), RFC 3339, now, today,
yesterday, relative values (7d = seven days ago, 2h, 30m) and @unix.
A date covers the whole day: --until 2026-01-31 includes that day.`,
		Example: `  index-watcher changes --since today
  index-watcher changes /srv/data --since 2026-01-01 --until 2026-01-31 --event delete,move
  index-watcher changes --since 1h -o ndjson
  index-watcher changes --where "event = move and old_path ~ '/srv/data/inbox/*'"`,
		Args: maxArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := optionalPath(args)
			if err != nil {
				return err
			}
			req := &engine.Request{Op: engine.OpChanges, Path: p, Deleted: "include"}
			if err := q.buildRequest(req, qflags.Context{TimeField: "time", AllowEvents: true}); err != nil {
				return err
			}
			return q.execute(cmd, req)
		},
	}
	q.flt.register(c.Flags(), filterSet{events: true})
	q.out.register(c.Flags(), true)
	return c
}

func (a *app) dupesCmd() *cobra.Command {
	q := a.newQueryCmd()
	var by []string
	c := &cobra.Command{
		Use:   "dupes [PATH]",
		Short: "Find duplicate files",
		Long: `Find groups of files below PATH (default: all trees) that are duplicates by
the chosen criteria (default: same hash and size). Criteria: ` + strings.Join(engine.DupesCriteria, ", ") + `.
Only regular files are considered unless --type says otherwise. Groups
need at least two members you are allowed to see; with hash criteria
only files you can read count.

Output rows carry a "group" number; the default and table output print a
blank line between groups.`,
		Example: `  index-watcher dupes /srv/data --min-size 1M
  index-watcher dupes --by name,size --ext jpg
  index-watcher dupes -o json --sort -size`,
		Args: maxArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := optionalPath(args)
			if err != nil {
				return err
			}
			req := &engine.Request{Op: engine.OpDupes, Path: p}
			for _, b := range by {
				b = strings.ToLower(strings.TrimSpace(b))
				if b == "" {
					continue
				}
				if !slices.Contains(engine.DupesCriteria, b) {
					return usagef("--by: unknown criterion %q (available: %s)", b, strings.Join(engine.DupesCriteria, ", "))
				}
				req.DupesBy = append(req.DupesBy, b)
			}
			if err := q.buildRequest(req, qflags.Context{TimeField: "modified", NoGroupField: true}); err != nil {
				return err
			}
			// The default and table output print a blank line between
			// groups, told apart by the group number: request it also
			// when -f does not show it (nil Fields = defaults, with group).
			q.groupBy = "group"
			if req.Fields != nil && !slices.Contains(req.Fields, "group") {
				req.Fields = append(slices.Clone(req.Fields), "group")
			}
			return q.execute(cmd, req)
		},
	}
	c.Flags().StringSliceVar(&by, "by", nil, "duplicate criteria, e.g. hash,size (default), size, name, name,size")
	q.flt.register(c.Flags(), filterSet{deleted: true})
	q.out.register(c.Flags(), true)
	return c
}

func (a *app) hashCmd() *cobra.Command {
	q := a.newQueryCmd()
	var file string
	c := &cobra.Command{
		Use:   "hash HASH | --file FILE",
		Short: "Find indexed files by content hash",
		Long: `Find files whose content hash is HASH (hex, as shown by other commands), or
— with --file — whose content equals that of FILE: the file is hashed
locally with the algorithm the daemon uses. Only files you are allowed to
read are reported.`,
		Example: `  index-watcher hash 9c5e1f0b6d1a4f3c8e2b7a6d5c4b3a29
  index-watcher hash --file ~/Downloads/photo.jpg
  index-watcher hash --file ./a.iso --deleted -f +status`,
		Args: maxArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if (len(args) == 1) == (file != "") {
				return usagef("give either HASH or --file FILE")
			}
			req := &engine.Request{Op: engine.OpHash}
			if file != "" {
				ctx, cancel := signalContext(cmd.Context())
				defer cancel()
				h, err := a.hashLocalFile(ctx, file)
				if err != nil {
					return err
				}
				req.Hash = h
			} else {
				h := strings.ToLower(strings.TrimSpace(args[0]))
				if h == "" || strings.Trim(h, "0123456789abcdef") != "" {
					return usagef("HASH must be hexadecimal")
				}
				req.Hash = h
			}
			if err := q.buildRequest(req, qflags.Context{TimeField: "modified"}); err != nil {
				return err
			}
			return q.execute(cmd, req)
		},
	}
	c.Flags().StringVar(&file, "file", "", "hash this local file and look up its content")
	q.flt.register(c.Flags(), filterSet{deleted: true})
	q.out.register(c.Flags(), true)
	return c
}

// hashAlgo asks the daemon which hash algorithm the index uses (non-root
// users cannot read the configuration).
func (a *app) hashAlgo(ctx context.Context) (string, error) {
	if a.direct {
		cfg, err := a.loadConfig()
		if err != nil {
			return "", err
		}
		return cfg.Hash.Algorithm, nil
	}
	var algo string
	_, err := a.do(ctx, &engine.Request{Op: engine.OpStatus}, func(r engine.Row) error {
		if s, ok := r["hash_algo"].(string); ok && s != "" && algo == "" {
			algo = s
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if algo == "" {
		return "", errors.New("the daemon did not report its hash algorithm")
	}
	return algo, nil
}

func (a *app) hashLocalFile(ctx context.Context, path string) (string, error) {
	algo, err := a.hashAlgo(ctx)
	if err != nil {
		return "", err
	}
	if algo == "none" {
		return "", errors.New("hashing is disabled in the configuration (hash.algorithm = none)")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", usagef("%s is not a regular file", path)
	}
	h, err := hashing.HashReader(algo, ctxReader{ctx, f})
	if err != nil {
		return "", fmt.Errorf("hash %s: %w", path, err)
	}
	a.logger().Debug("hashed local file", "path", path, "algo", algo, "hash", h)
	return h, nil
}

// ctxReader aborts a long read when ctx is cancelled.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func (a *app) thumbCmd() *cobra.Command {
	var outFile string
	var force bool
	c := &cobra.Command{
		Use:   "thumb PATH [-o FILE]",
		Short: "Extract the stored thumbnail of an image",
		Long: `Write the thumbnail recorded for the image at PATH to FILE. Without -o the
file is named after PATH with .jpg or .png appended, in the current
directory. Existing files are not overwritten unless --force is given.
"-o -" writes to standard output. Thumbnails must be enabled in the
configuration (thumbnails.enabled = true); only images you can read are
available.`,
		Example: `  index-watcher thumb /srv/photos/IMG_0001.HEIC.jpg
  index-watcher thumb ./cat.png -o /tmp/cat-thumb.png --force
  index-watcher thumb ./cat.png -o - | display`,
		Args: exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := indexPath(args[0], false)
			if err != nil {
				return err
			}
			ctx, cancel := signalContext(cmd.Context())
			defer cancel()
			var row engine.Row
			_, err = a.do(ctx, &engine.Request{Op: engine.OpThumb, Path: p}, func(r engine.Row) error {
				if row == nil {
					row = r
				}
				return nil
			})
			if err != nil {
				return err
			}
			if row == nil {
				return fmt.Errorf("no thumbnail for %s", p)
			}
			return a.writeThumb(row, p, outFile, force)
		},
	}
	c.Flags().StringVarP(&outFile, "output", "o", "", "output file (\"-\" = standard output)")
	c.Flags().BoolVar(&force, "force", false, "overwrite an existing output file")
	return c
}

// thumbExt maps a thumbnail MIME type to a file extension.
func thumbExt(mime string) string {
	switch mime {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	}
	return ".img"
}

func (a *app) writeThumb(row engine.Row, src, outFile string, force bool) error {
	b64, _ := row["data"].(string)
	if b64 == "" {
		return fmt.Errorf("the daemon returned no thumbnail data for %s", src)
	}
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return fmt.Errorf("decode thumbnail: %w", err)
	}
	if outFile == "-" {
		_, err := a.stdout.Write(data)
		return err
	}
	if outFile == "" {
		mime, _ := row["mime"].(string)
		outFile = filepath.Base(src) + thumbExt(mime)
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if force {
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	f, err := os.OpenFile(outFile, flags, 0o644)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s already exists (use --force to overwrite)", outFile)
	}
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	w, _ := toInt64(row["width"])
	h, _ := toInt64(row["height"])
	fmt.Fprintf(a.stderr, "wrote %s (%dx%d, %d bytes)\n", outFile, w, h, len(data))
	return nil
}

// toInt64 converts a row value to int64.
func toInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case float64:
		return int64(x), true
	case string:
		n, err := strconv.ParseInt(x, 10, 64)
		return n, err == nil
	}
	return 0, false
}

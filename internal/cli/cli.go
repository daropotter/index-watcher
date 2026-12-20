// Package cli implements the index-watcher command line interface
// (docs/DESIGN.md §13).
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/daropotter/index-watcher/internal/access"
	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/daemon"
	"github.com/daropotter/index-watcher/internal/engine"
	"github.com/daropotter/index-watcher/internal/ipc"
	"github.com/daropotter/index-watcher/internal/jobs"
	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/snowflake"
	"github.com/daropotter/index-watcher/internal/store"
)

// Version is the program version, set at build time with
// -ldflags "-X github.com/daropotter/index-watcher/internal/cli.Version=...".
var Version = "dev"

// ConfigEnv names the environment variable that overrides the default
// configuration path.
const ConfigEnv = "INDEX_WATCHER_CONFIG"

// Exit codes.
const (
	ExitOK    = 0
	ExitError = 1
	ExitUsage = 2
)

// usageError marks errors caused by how the command was invoked (exit 2).
type usageError struct{ err error }

func (u *usageError) Error() string { return u.err.Error() }
func (u *usageError) Unwrap() error { return u.err }

func usagef(format string, args ...any) error {
	return &usageError{err: fmt.Errorf(format, args...)}
}

// silentError is returned when the message was already printed.
type silentError struct{ code int }

func (s *silentError) Error() string { return fmt.Sprintf("exit status %d", s.code) }

// Main runs the CLI with the given arguments (without the program name)
// and returns the process exit code.
func Main(args []string) int {
	a := newApp(os.Stdout, os.Stderr)
	return a.run(args)
}

// app holds global state of one CLI invocation.
type app struct {
	stdout, stderr io.Writer

	// Global flags.
	configPath string
	socket     string
	direct     bool
	logLevel   string

	// Hooks (tests).
	euid       func() int
	getenv     func(string) string
	newBackend func() (backend, error)
}

func newApp(stdout, stderr io.Writer) *app {
	a := &app{stdout: stdout, stderr: stderr, euid: os.Geteuid, getenv: os.Getenv}
	a.newBackend = a.defaultBackend
	return a
}

func (a *app) run(args []string) int {
	root := a.rootCmd()
	root.SetArgs(args)
	err := root.Execute()
	return a.report(err)
}

// report prints err and maps it to an exit code.
func (a *app) report(err error) int {
	if err == nil {
		return ExitOK
	}
	var silent *silentError
	if errors.As(err, &silent) {
		return silent.code
	}
	code := ExitError
	var ue *usageError
	var eu *engine.UsageError
	var re *ipc.RemoteError
	switch {
	case errors.As(err, &ue), errors.As(err, &eu), errors.As(err, &re) && re.Usage, isCobraUsageError(err):
		code = ExitUsage
	case errors.Is(err, context.Canceled):
		return 130
	}
	fmt.Fprintf(a.stderr, "index-watcher: %s\n", err)
	if code == ExitUsage && (errors.As(err, &ue) || isCobraUsageError(err)) {
		fmt.Fprintln(a.stderr, "Run 'index-watcher --help' or 'index-watcher COMMAND --help' for usage.")
	}
	return code
}

// isCobraUsageError recognizes the errors cobra creates for unknown
// commands, missing required flags and flag-group conflicts (flag parse
// errors are wrapped by the root's flag error function and positional
// argument checks return usageError).
func isCobraUsageError(err error) bool {
	msg := err.Error()
	for _, p := range []string{"unknown command ", "required flag", "if any flags in the group",
		"at least one of the flags in the group"} {
		if strings.HasPrefix(msg, p) {
			return true
		}
	}
	return false
}

// positional argument validators that produce usage errors.
func exactArgs(n int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) != n {
			return usagef("%s expects %d argument(s), got %d", cmd.CommandPath(), n, len(args))
		}
		return nil
	}
}

func maxArgs(n int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) > n {
			return usagef("%s expects at most %d argument(s), got %d", cmd.CommandPath(), n, len(args))
		}
		return nil
	}
}

func rangeArgs(lo, hi int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) < lo || len(args) > hi {
			return usagef("%s expects %d to %d argument(s), got %d", cmd.CommandPath(), lo, hi, len(args))
		}
		return nil
	}
}

func (a *app) rootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "index-watcher",
		Short: "Record and query the full change history of directory trees",
		Long: `index-watcher observes directory trees and records every change of every file
and directory (create, modify, attribute change, delete, rename/move) in a
database, keeping a full history of versions. The CLI queries that history
with filters and a small expression language, finds duplicates, looks up
files by content hash and manages the configuration.

Queries are answered by the indexer daemon over a Unix socket. Results are
permission-aware: unprivileged users only see entries they could see on
the filesystem, and hashes/thumbnails only of files they could read.`,
		Example: `  index-watcher tree add /srv/data          # observe a tree (root)
  index-watcher ls /srv/data
  index-watcher find /srv/data --ext jpg --min-size 1M --since 7d
  index-watcher find --where "size > 100MB and modified < 2025-01-01"
  index-watcher history /srv/data/report.odt
  index-watcher changes --since today --event delete,move
  index-watcher dupes /srv/data --min-size 10M
  index-watcher hash --file ~/Downloads/photo.jpg
  index-watcher status`,
		SilenceErrors:     true,
		SilenceUsage:      true,
		CompletionOptions: cobra.CompletionOptions{HiddenDefaultCmd: true},
		Version:           Version,
	}
	root.SetVersionTemplate("index-watcher {{.Version}}\n")
	root.SetOut(a.stdout)
	root.SetErr(a.stderr)
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return &usageError{err: err} })

	defCfg := config.DefaultPath
	if env := a.getenv(ConfigEnv); env != "" {
		defCfg = env
	}
	pf := root.PersistentFlags()
	pf.StringVar(&a.configPath, "config", defCfg, "configuration file (env "+ConfigEnv+")")
	pf.StringVar(&a.socket, "socket", "", "daemon socket (default: from the configuration if readable, else "+config.Default().Socket+")")
	pf.BoolVar(&a.direct, "direct", false, "root only: read the database directly instead of asking the daemon")
	pf.StringVar(&a.logLevel, "log-level", "info", "log level: debug, info, warn, error")

	root.AddGroup(
		&cobra.Group{ID: "query", Title: "Query commands:"},
		&cobra.Group{ID: "admin", Title: "Administration:"},
		&cobra.Group{ID: "daemon", Title: "Daemons:"},
	)
	add := func(group string, cmds ...*cobra.Command) {
		for _, c := range cmds {
			c.GroupID = group
			root.AddCommand(c)
		}
	}
	add("query", a.lsCmd(), a.findCmd(), a.historyCmd(), a.changesCmd(), a.dupesCmd(), a.hashCmd(), a.thumbCmd())
	add("admin", a.statusCmd(), a.treeCmd(), a.configCmd(), a.rescanCmd(), a.pruneCmd(),
		a.installCmd(), a.uninstallCmd(), a.versionCmd())
	add("daemon", a.daemonCmd("daemon", daemon.RoleBoth), a.daemonCmd("watch", daemon.RoleWatcher),
		a.daemonCmd("index", daemon.RoleIndexer))
	root.SetHelpCommandGroupID("admin")
	return root
}

// signalContext returns a context cancelled on SIGINT/SIGTERM.
func signalContext(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
}

// logger returns a logger for client-side diagnostics on stderr.
func (a *app) logger() *slog.Logger {
	lvl, err := daemon.ParseLevel(a.logLevel)
	if err != nil {
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(a.stderr, &slog.HandlerOptions{Level: lvl}))
}

// loadConfig reads the configuration file with a helpful error when it is
// not readable (it is root-only by default).
func (a *app) loadConfig() (*config.Config, error) {
	cfg, err := config.Load(a.configPath)
	if errors.Is(err, os.ErrPermission) {
		return nil, fmt.Errorf("cannot read %s: permission denied (the configuration is readable by root only)", a.configPath)
	}
	if err != nil {
		return nil, fmt.Errorf("configuration: %w", err)
	}
	return cfg, nil
}

// socketPath resolves the daemon socket: --socket, else the configured
// socket when the configuration is readable, else the default.
func (a *app) socketPath() string {
	return a.socketCandidates()[0]
}

// socketCandidates lists the sockets to try, in order. With --socket only
// that one. Otherwise the configured socket (when the configuration is
// readable), then the socket a running daemon was last confirmed to listen
// on when the configured one was changed (see activeSocketFile), then the
// default. The daemons bind their socket at startup, so after 'config set
// socket' the running daemon stays on the old one until it restarts; the
// fallbacks keep the CLI working in the meantime. A fallback is only used
// when the earlier socket cannot be connected to at all.
func (a *app) socketCandidates() []string {
	if a.socket != "" {
		return []string{a.socket}
	}
	def := config.Default().Socket
	cfg, err := config.Load(a.configPath)
	if err != nil {
		return []string{def}
	}
	list := []string{cfg.Socket}
	if s, ok := readActiveSocket(cfg.DataDir); ok && !slices.Contains(list, s) {
		list = append(list, s)
	}
	if !slices.Contains(list, def) {
		list = append(list, def)
	}
	return list
}

// activeSocketName is the file in the data directory that records the
// socket the running daemon listens on, written by 'config set socket'
// while the daemon runs on the previous socket (it applies the new one only
// after a restart). It is a hint for the CLI only (see socketCandidates):
// stale content is harmless because it is consulted only when the
// configured socket cannot be reached.
const activeSocketName = "cli-active-socket"

func activeSocketFile(dataDir string) string { return filepath.Join(dataDir, activeSocketName) }

// readActiveSocket returns the recorded socket of the running daemon.
func readActiveSocket(dataDir string) (string, bool) {
	b, err := os.ReadFile(activeSocketFile(dataDir))
	if err != nil {
		return "", false
	}
	s := strings.TrimSpace(string(b))
	return s, filepath.IsAbs(s)
}

// requireRoot rejects non-root callers of root-only commands. Like the
// engine's root-only ops, this is a usage error (exit 2), without the
// "--help" hint.
func (a *app) requireRoot(what string) error {
	if a.euid() != 0 {
		return &engine.UsageError{Err: fmt.Errorf("%s requires root (try sudo)", what)}
	}
	return nil
}

// backend executes requests: through the daemon socket, or in-process on a
// read-only database with --direct.
type backend interface {
	Do(ctx context.Context, req *engine.Request, onRow func(engine.Row) error) (engine.Summary, error)
	Close() error
}

func (a *app) defaultBackend() (backend, error) {
	if !a.direct {
		return &socketBackend{paths: a.socketCandidates(), log: a.logger()}, nil
	}
	if a.euid() != 0 {
		return nil, usagef("--direct requires root (the database is readable by root only)")
	}
	cfg, err := a.loadConfig()
	if err != nil {
		return nil, err
	}
	st, err := store.OpenReadOnly(cfg.DBPath())
	if err != nil {
		return nil, fmt.Errorf("open database %s: %w", cfg.DBPath(), err)
	}
	e := engine.New(st, cfg)
	e.SetLogger(a.logger())
	// Jobs written from here use their own snowflake node so their ids never
	// collide with jobs written by a running daemon.
	e.SetJobWriter(&lazyJobWriter{dir: cfg.JobsDir(), node: jobs.CLINode(cfg.NodeID)})
	return &directBackend{cfg: cfg, st: st, eng: e}, nil
}

// lazyJobWriter creates the job writer on first use (most direct requests
// are read-only queries).
type lazyJobWriter struct {
	dir  string
	node int
	w    *jobs.Writer
}

func (l *lazyJobWriter) Write(j *model.Job) error {
	if l.w == nil {
		gen, err := snowflake.New(l.node)
		if err != nil {
			return err
		}
		if l.w, err = jobs.NewWriter(l.dir, gen); err != nil {
			return err
		}
	}
	return l.w.Write(j)
}

// socketBackend talks to the daemon. paths are tried in order until one
// accepts the connection (see socketCandidates); the request is sent only
// once, to the first socket that answers.
type socketBackend struct {
	paths []string
	log   *slog.Logger
	used  string // the socket that accepted the connection
}

func (s *socketBackend) Do(ctx context.Context, req *engine.Request, onRow func(engine.Row) error) (engine.Summary, error) {
	var first error
	for i, p := range s.paths {
		c, err := ipc.DialContext(ctx, p)
		if err == nil {
			s.used = p
			if i > 0 {
				s.log.Debug("configured socket unreachable; using the fallback", "configured", s.paths[0], "socket", p)
			}
			return c.Do(ctx, req, onRow)
		}
		if first == nil {
			first = err
		}
		// Only "nobody listens there" moves on to the next candidate;
		// anything else (permission denied, ...) is reported as is.
		if !errors.Is(err, syscall.ENOENT) && !errors.Is(err, syscall.ECONNREFUSED) {
			break
		}
	}
	return engine.Summary{}, first
}

func (s *socketBackend) Close() error { return nil }

type directBackend struct {
	cfg *config.Config
	st  *store.Store
	eng *engine.Engine
}

func (d *directBackend) Do(ctx context.Context, req *engine.Request, onRow func(engine.Row) error) (engine.Summary, error) {
	switch req.Op {
	case daemon.OpStatus:
		rows := daemon.ReadStatus(ctx, d.cfg, d.st, Version)
		for _, r := range rows {
			if err := onRow(r); err != nil {
				return engine.Summary{}, err
			}
		}
		return engine.Summary{Count: len(rows)}, nil
	case engine.OpPrune, engine.OpResetMount, daemon.OpReload:
		return engine.Summary{}, fmt.Errorf("%s needs the running daemon (--direct opens the database read-only)", req.Op)
	}
	return d.eng.Execute(ctx, req, access.Root, onRow)
}

func (d *directBackend) Close() error { return d.st.Close() }

// do executes one request through the configured backend.
func (a *app) do(ctx context.Context, req *engine.Request, onRow func(engine.Row) error) (engine.Summary, error) {
	be, err := a.newBackend()
	if err != nil {
		return engine.Summary{}, err
	}
	defer be.Close()
	a.logger().Debug("request", "op", req.Op, "expr", req.Expr, "path", req.Path, "fields", req.Fields)
	if onRow == nil {
		onRow = func(engine.Row) error { return nil }
	}
	return be.Do(ctx, req, onRow)
}

// noSubcommand rejects unknown subcommands of a command group.
func noSubcommand(cmd *cobra.Command, args []string) error {
	if len(args) > 0 {
		return usagef("unknown command %q for %q", args[0], cmd.CommandPath())
	}
	return nil
}

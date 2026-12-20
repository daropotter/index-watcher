package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"

	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/daemon"
	"github.com/daropotter/index-watcher/internal/engine"
	"github.com/daropotter/index-watcher/internal/install"
	"github.com/daropotter/index-watcher/internal/ipc"
	"github.com/daropotter/index-watcher/internal/output"
	"github.com/daropotter/index-watcher/internal/query"
)

// ---- status ----

func (a *app) statusCmd() *cobra.Command {
	var out outputFlags
	c := &cobra.Command{
		Use:   "status",
		Short: "Show the state of the daemons and the observed trees",
		Long: `Show whether the indexer and the watcher run, the length of the job queue,
the hash algorithm and the state of every observed tree (online/offline,
backend, filesystem type, last scan). Unprivileged users only see trees
they could see on the filesystem.

With -o json/ndjson the raw status rows are printed (one per role and per
tree, distinguished by the "role" field), e.g. for scripts that wait for
the queue to drain.`,
		Example: `  index-watcher status
  index-watcher status -o json`,
		Args: exactArgs(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signalContext(cmd.Context())
			defer cancel()
			var rows []engine.Row
			_, err := a.do(ctx, &engine.Request{Op: engine.OpStatus}, func(r engine.Row) error {
				rows = append(rows, r)
				return nil
			})
			var re *ipc.RemoteError
			if err == nil || errors.As(err, &re) || a.direct || errors.Is(err, context.Canceled) {
				if err != nil {
					return err
				}
				return a.printStatus(rows, &out)
			}
			// The indexer is not reachable. Root can still see which roles
			// hold their locks and what is configured.
			if a.euid() != 0 {
				return err
			}
			cfg, cerr := a.loadConfig()
			if cerr != nil {
				return err
			}
			if perr := a.printStatus(daemon.ReadStatus(ctx, cfg, nil, Version), &out); perr != nil {
				return perr
			}
			fmt.Fprintf(a.stderr, "index-watcher: %v\n", err)
			return &silentError{code: ExitError}
		},
	}
	out.register(c.Flags(), false)
	return c
}

// statusFields returns the union of the keys of rows, in display order.
func statusFields(rows []engine.Row) []string {
	seen := map[string]bool{}
	for _, r := range rows {
		for k := range r {
			seen[k] = true
		}
	}
	var fields []string
	for _, f := range daemon.StatusFields {
		if seen[f] {
			fields = append(fields, f)
			delete(seen, f)
		}
	}
	var extra []string
	for k := range seen {
		extra = append(extra, k)
	}
	sort.Strings(extra)
	return append(fields, extra...)
}

func (a *app) printStatus(rows []engine.Row, out *outputFlags) error {
	format := strings.ToLower(out.format)
	switch {
	case format == "json":
		if rows == nil {
			rows = []engine.Row{}
		}
		enc := json.NewEncoder(a.stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rows)
	case format == "ndjson":
		enc := json.NewEncoder(a.stdout)
		for _, r := range rows {
			if err := enc.Encode(r); err != nil {
				return err
			}
		}
		return nil
	case (format == "" || format == "default") && out.template == "" && out.fields == "":
		return writeStatusText(a.stdout, rows)
	}
	fields := statusFields(rows)
	if out.fields != "" {
		fields = nil
		for _, f := range strings.Split(out.fields, ",") {
			if f = strings.TrimSpace(f); f != "" {
				fields = append(fields, f)
			}
		}
	}
	loc, _, err := out.location()
	if err != nil {
		return err
	}
	opts, err := out.writerOptions(fields, loc)
	if err != nil {
		return err
	}
	w, err := output.New(a.stdout, opts)
	if err != nil {
		return &usageError{err: err}
	}
	for _, r := range rows {
		if err := w.Write(r); err != nil {
			return err
		}
	}
	return w.Close(engine.Summary{Count: len(rows)})
}

func str(r engine.Row, k string) string {
	switch v := r[k].(type) {
	case nil:
		return ""
	case string:
		return v
	default:
		return fmt.Sprint(v)
	}
}

// writeStatusText renders status rows for humans.
func writeStatusText(w io.Writer, rows []engine.Row) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	var trees []engine.Row
	for _, r := range rows {
		role := str(r, "role")
		if role == daemon.RoleRowTree {
			trees = append(trees, r)
			continue
		}
		parts := []string{role, str(r, "state")}
		add := func(label, key string) {
			if v := str(r, key); v != "" {
				parts = append(parts, label+" "+v)
			}
		}
		add("pid", "pid")
		add("version", "version")
		add("queue", "queue_len")
		add("processed", "jobs_processed")
		add("written", "jobs_written")
		add("hash", "hash_algo")
		add("scanning", "scanning")
		add("last job", "last_job_at")
		add("error", "last_error")
		fmt.Fprintln(tw, strings.Join(parts, "\t"))
	}
	if len(trees) > 0 {
		fmt.Fprintln(tw)
		fmt.Fprintln(tw, "TREE\tSTATE\tBACKEND\tFS\tLAST SCAN\tREASON")
		for _, r := range trees {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", str(r, "path"), str(r, "state"),
				str(r, "backend"), str(r, "fs_type"), str(r, "last_scan"), str(r, "reason"))
		}
	} else {
		fmt.Fprintln(tw, "\nno trees configured (add one with 'index-watcher tree add PATH')")
	}
	return tw.Flush()
}

// ---- rescan / prune ----

func (a *app) rescanCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rescan [PATH]",
		Short: "Reconcile the index with the filesystem (root)",
		Long: `Queue a rescan of PATH (a tree root or a directory inside a tree; default:
every tree). The indexer walks the subtree and records every difference
it finds as a change. Requires root.`,
		Example: `  sudo index-watcher rescan
  sudo index-watcher rescan /srv/data/projects`,
		Args: maxArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := optionalPath(args)
			if err != nil {
				return err
			}
			ctx, cancel := signalContext(cmd.Context())
			defer cancel()
			n := 0
			sum, err := a.do(ctx, &engine.Request{Op: engine.OpRescan, Path: p}, func(r engine.Row) error {
				n++
				fmt.Fprintf(a.stdout, "queued rescan of %s (job %s)\n", str(r, "path"), str(r, "id"))
				return nil
			})
			if err != nil {
				return err
			}
			if n == 0 {
				msg := sum.Message
				if msg == "" {
					msg = "nothing to rescan (no trees configured?)"
				}
				fmt.Fprintln(a.stdout, msg)
			}
			return nil
		},
	}
}

func (a *app) pruneCmd() *cobra.Command {
	var before string
	c := &cobra.Command{
		Use:   "prune --before T",
		Short: "Delete history older than a point in time (root)",
		Long: `Delete closed versions and events older than T, and entries whose deletion
is older than T. The current state of live entries is always kept.
Requires root and the running daemon.`,
		Example: `  sudo index-watcher prune --before 2025-01-01
  sudo index-watcher prune --before 365d`,
		Args: exactArgs(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			t, err := query.ParseTime(before, time.Now(), nil)
			if err != nil {
				return usagef("--before: %v", err)
			}
			if t.After(time.Now()) {
				return usagef("--before %s lies in the future", before)
			}
			ctx, cancel := signalContext(cmd.Context())
			defer cancel()
			sum, err := a.do(ctx, &engine.Request{Op: engine.OpPrune, Before: t.UnixNano()}, nil)
			if err != nil {
				return err
			}
			if sum.Message != "" {
				fmt.Fprintln(a.stdout, sum.Message)
			} else {
				fmt.Fprintf(a.stdout, "pruned %d rows older than %s\n", sum.Count, t.Format(time.RFC3339))
			}
			return nil
		},
	}
	c.Flags().StringVar(&before, "before", "", "delete history older than this time (date, RFC 3339, 30d, ...)")
	c.MarkFlagRequired("before")
	return c
}

// ---- tree ----

func (a *app) treeCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "tree",
		Short: "Manage the observed trees",
		Long: `Add, remove and list observed directory trees. Adding and removing edits the
configuration file (root only); the daemons pick the change up
automatically.`,
		Args: noSubcommand,
		RunE: func(cmd *cobra.Command, args []string) error { return cmd.Help() },
	}
	c.AddCommand(a.treeAddCmd(), a.treeRemoveCmd(), a.treeListCmd(), a.treeResetMountCmd())
	return c
}

func (a *app) treeAddCmd() *cobra.Command {
	var (
		backend      string
		scanInterval string
		ignore       []string
		force        bool
	)
	c := &cobra.Command{
		Use:   "add PATH",
		Short: "Start observing a directory tree (root)",
		Long: `Add PATH to the observed trees. PATH must be an existing directory (use
--force to add a path that does not exist yet, e.g. an unmounted share).
Trees must not be nested in each other. Nested mounts are not crossed:
add them as separate trees.

Backends: auto (default: fanotify, else inotify, else interval scans),
fanotify, inotify, scan (interval rescans only). Network filesystems are
additionally rescanned every scan.network_interval unless --scan-interval
is given.`,
		Example: `  sudo index-watcher tree add /srv/data
  sudo index-watcher tree add /mnt/nas --scan-interval 30m --ignore '*.tmp' --ignore '.cache/'
  sudo index-watcher tree add /home --backend inotify`,
		Args: exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := a.requireRoot("editing the configuration"); err != nil {
				return err
			}
			p, err := absPath(args[0])
			if err != nil {
				return err
			}
			fi, statErr := os.Stat(p)
			switch {
			case statErr == nil && !fi.IsDir():
				if !force {
					return usagef("%s is not a directory", p)
				}
			case statErr != nil:
				if !force {
					return fmt.Errorf("%s: %w (use --force to add it anyway)", p, statErr)
				}
			}
			// Trees are recorded with symlinks resolved (the kernel reports
			// real paths), also in the ancestors of a path that does not
			// exist yet, so queries through either form find the tree.
			if real, err := indexPath(p, true); err == nil && real != p {
				fmt.Fprintf(a.stderr, "note: %s resolves to %s; adding the resolved path\n", p, real)
				p = real
			}
			t := config.Tree{Path: p, Backend: backend, Ignore: ignore}
			if scanInterval != "" {
				d, err := config.ParseDuration(scanInterval)
				if err != nil {
					return usagef("--scan-interval: %v", err)
				}
				t.ScanInterval = &d
			}
			return a.editConfig(cmd.Context(), func(cfg *config.Config) (string, error) {
				if err := cfg.AddTree(t); err != nil {
					return "", &usageError{err: err}
				}
				return "added tree " + p, nil
			})
		},
	}
	c.Flags().StringVar(&backend, "backend", "", "event backend: auto, fanotify, inotify, scan")
	c.Flags().StringVar(&scanInterval, "scan-interval", "", "interval rescans, e.g. 15m, 1d (default: by filesystem type; 0 = events only)")
	c.Flags().StringArrayVar(&ignore, "ignore", nil, "ignore pattern for this tree (repeatable), e.g. '*.swp', '/build/', 'node_modules/'")
	c.Flags().BoolVar(&force, "force", false, "add the path even if it does not exist or is not a directory")
	return c
}

func (a *app) treeRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "remove PATH",
		Short: "Stop observing a tree (root)",
		Long: `Remove PATH from the observed trees. Its recorded history stays in the
database (it is listed as "removed" by 'status') until pruned.`,
		Example: `  sudo index-watcher tree remove /srv/data`,
		Args:    exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := a.requireRoot("editing the configuration"); err != nil {
				return err
			}
			p, err := absPath(args[0])
			if err != nil {
				return err
			}
			// Trees are stored with symlinks resolved ('tree add' resolves
			// them): accept the path as typed or its resolved form.
			resolved, err := indexPath(p, true)
			if err != nil {
				return err
			}
			return a.editConfig(cmd.Context(), func(cfg *config.Config) (string, error) {
				if cfg.FindTree(p) == nil && cfg.FindTree(resolved) != nil {
					p = resolved
				}
				if err := cfg.RemoveTree(p); err != nil {
					return "", &usageError{err: err}
				}
				return "removed tree " + p, nil
			})
		},
	}
}

func (a *app) treeListCmd() *cobra.Command {
	var out outputFlags
	c := &cobra.Command{
		Use:   "list",
		Short: "List the observed trees and their state",
		Long: `List the trees known to the indexer with their state. If the daemon is not
reachable and the configuration is readable, the configured trees are
listed instead.`,
		Args: exactArgs(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			fields, columns, err := out.resolveFields(engine.OpTrees)
			if err != nil {
				return err
			}
			loc, tz, err := out.location()
			if err != nil {
				return err
			}
			opts, err := out.writerOptions(columns, loc)
			if err != nil {
				return err
			}
			ctx, cancel := signalContext(cmd.Context())
			defer cancel()
			var rows []engine.Row
			sum, err := a.do(ctx, &engine.Request{Op: engine.OpTrees, Fields: fields, TZ: tz}, func(r engine.Row) error {
				rows = append(rows, r)
				return nil
			})
			if err != nil {
				var re *ipc.RemoteError
				cfg, cerr := a.loadConfig()
				if errors.As(err, &re) || cerr != nil {
					return err
				}
				fmt.Fprintf(a.stderr, "note: %v; listing the configured trees\n", err)
				rows = nil
				for _, t := range cfg.Trees {
					rows = append(rows, engine.Row{"path": t.Path, "state": "unknown", "configured": true, "backend": t.BackendFor()})
				}
				sum = engine.Summary{Count: len(rows)}
			}
			w, err := output.New(a.stdout, opts)
			if err != nil {
				return &usageError{err: err}
			}
			for _, r := range rows {
				if err := w.Write(r); err != nil {
					return err
				}
			}
			return w.Close(sum)
		},
	}
	out.register(c.Flags(), false)
	return c
}

func (a *app) treeResetMountCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "reset-mount PATH",
		Short: "Forget the recorded mount of a tree (root)",
		Long: `A tree remembers the mount it lives on (mount point, filesystem type,
source) and goes offline when that changes, so an unmounted share is never
mistaken for deleted files. When the change is intended (e.g. the share
moved to another server), reset-mount forgets the recorded identity; the
tree is re-evaluated, comes online with the new mount and is rescanned.`,
		Example: `  sudo index-watcher tree reset-mount /mnt/nas`,
		Args:    exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := indexPath(args[0], true)
			if err != nil {
				return err
			}
			ctx, cancel := signalContext(cmd.Context())
			defer cancel()
			sum, err := a.do(ctx, &engine.Request{Op: engine.OpResetMount, Path: p}, nil)
			if err != nil {
				return err
			}
			msg := sum.Message
			if msg == "" {
				msg = "mount identity of " + p + " reset; the tree will be re-evaluated and rescanned"
			}
			fmt.Fprintln(a.stdout, msg)
			return nil
		},
	}
}

// editConfig loads the configuration, applies edit, saves it and asks the
// daemon to reload.
func (a *app) editConfig(ctx context.Context, edit func(*config.Config) (string, error)) error {
	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}
	// The daemons bind data_dir, socket and node_id at startup and keep them
	// on reload, so the running daemon listens where the CLI found it
	// before this edit (or on --socket), not necessarily on the socket the
	// edit configures.
	before := *cfg
	sockets := a.socketCandidates()
	msg, err := edit(cfg)
	if err != nil {
		return err
	}
	old, readErr := os.ReadFile(a.configPath)
	if err := cfg.Save(a.configPath); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("save %s: permission denied (editing the configuration requires root)", a.configPath)
		}
		return fmt.Errorf("save configuration: %w", err)
	}
	// Never leave a file behind that the daemons cannot load: verify the
	// round trip and restore the previous content if it fails.
	if _, err := config.Load(a.configPath); err != nil {
		if readErr == nil {
			if rerr := restoreFile(a.configPath, old); rerr != nil {
				return fmt.Errorf("the saved configuration does not load (%v) and restoring the previous one failed: %w", err, rerr)
			}
			return fmt.Errorf("the change cannot be stored (the saved configuration did not load back: %v); the previous configuration was restored", err)
		}
		os.Remove(a.configPath)
		return fmt.Errorf("the change cannot be stored (the saved configuration did not load back: %v)", err)
	}
	fmt.Fprintf(a.stdout, "%s (saved %s)\n", msg, a.configPath)
	running, daemonSocket, err := a.notifyReload(ctx, sockets)
	a.noteRestartOnly(&before, cfg, running, daemonSocket)
	return err
}

// noteRestartOnly warns about changed settings that the daemons apply only
// when they restart (data_dir, socket, node_id), so the change is not
// mistaken for being in effect. While the running daemon keeps its old
// socket, the CLI records that socket (activeSocketFile) so later commands
// still reach it (see socketCandidates).
func (a *app) noteRestartOnly(before, after *config.Config, running bool, daemonSocket string) {
	var changed []string
	if before.DataDir != after.DataDir {
		changed = append(changed, "data_dir")
	}
	if before.Socket != after.Socket {
		changed = append(changed, "socket")
	}
	if before.NodeID != after.NodeID {
		changed = append(changed, "node_id")
	}
	switch {
	case !running:
	case daemonSocket != after.Socket:
		// Recorded in the new data_dir: that is where the CLI looks.
		if err := os.WriteFile(activeSocketFile(after.DataDir), []byte(daemonSocket+"\n"), 0o600); err != nil {
			a.logger().Debug("cannot record the active socket", "err", err)
		}
	default:
		os.Remove(activeSocketFile(after.DataDir)) // stale hint; best effort
	}
	if len(changed) == 0 {
		return
	}
	units := before.DataDir != after.DataDir || before.Socket != after.Socket
	if before.DataDir != after.DataDir {
		fmt.Fprintf(a.stderr, "note: the recorded history stays in %s; nothing is moved to %s\n", before.DataDir, after.DataDir)
	}
	if !running {
		if units {
			// The systemd units list data_dir and the socket directory in
			// ReadWritePaths (ProtectSystem=strict).
			fmt.Fprintln(a.stderr, "note: with the systemd services, re-run 'sudo index-watcher install' so the units allow the new path")
		}
		return
	}
	fmt.Fprintf(a.stderr, "note: %s takes effect only when the daemons restart; the running daemon keeps the old value", strings.Join(changed, ", "))
	if before.Socket != after.Socket {
		fmt.Fprintf(a.stderr, " (it still listens on %s, and the CLI keeps using that socket until then)", daemonSocket)
	}
	fmt.Fprintln(a.stderr)
	if units {
		fmt.Fprintln(a.stderr, "note: with the systemd services, re-run 'sudo index-watcher install' so the units allow the new path, then restart them:")
	} else {
		fmt.Fprintln(a.stderr, "note: to apply it, restart the daemons, e.g.:")
	}
	fmt.Fprintf(a.stderr, "  sudo systemctl restart %s %s\n", install.IndexerUnit, install.WatcherUnit)
}

// notifyReload asks the running daemon to reload its configuration now.
// sockets are tried in order (see socketCandidates); it reports whether a
// daemon answered and on which socket. The daemons also watch the file, so
// an unreachable daemon is not an error.
func (a *app) notifyReload(parent context.Context, sockets []string) (running bool, socket string, err error) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	be := &socketBackend{paths: sockets, log: a.logger()}
	_, err = be.Do(ctx, &engine.Request{Op: daemon.OpReload}, func(engine.Row) error { return nil })
	var re *ipc.RemoteError
	switch {
	case err == nil:
		fmt.Fprintln(a.stdout, "the daemon reloaded the configuration")
		return true, be.used, nil
	case errors.As(err, &re):
		return true, be.used, fmt.Errorf("the configuration was saved, but the daemon reported: %s", re.Message)
	case errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ECONNREFUSED):
		fmt.Fprintf(a.stderr, "note: the daemon is not running (nothing listens on %s); the change applies when it starts\n", strings.Join(sockets, ", "))
		return false, "", nil
	}
	fmt.Fprintf(a.stderr, "note: could not notify the daemon (%v); it picks up the change by itself\n", err)
	return false, "", nil
}

// ---- config ----

func (a *app) configCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "config",
		Short: "Show or edit the configuration",
		Long: `Show or edit the configuration file (default ` + config.DefaultPath + `,
readable and writable by root only). Changes are picked up by the running
daemons automatically.

Keys: ` + strings.Join(config.Keys(), ", ") + `.
Trees are edited with 'index-watcher tree add/remove'.`,
		Args: noSubcommand,
		RunE: func(cmd *cobra.Command, args []string) error { return cmd.Help() },
	}
	c.AddCommand(
		&cobra.Command{
			Use:   "show",
			Short: "Print the effective configuration (root)",
			Args:  exactArgs(0),
			RunE: func(cmd *cobra.Command, args []string) error {
				cfg, err := a.loadConfig()
				if err != nil {
					return err
				}
				var buf bytes.Buffer
				fmt.Fprintf(&buf, "# %s\n", a.configPath)
				if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
					return err
				}
				_, err = a.stdout.Write(buf.Bytes())
				return err
			},
		},
		&cobra.Command{
			Use:     "get KEY",
			Short:   "Print one configuration value (root)",
			Example: "  sudo index-watcher config get hash.algorithm",
			Args:    exactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				cfg, err := a.loadConfig()
				if err != nil {
					return err
				}
				v, err := cfg.Get(args[0])
				if err != nil {
					return &usageError{err: err}
				}
				fmt.Fprintln(a.stdout, v)
				return nil
			},
		},
		&cobra.Command{
			Use:   "set KEY VALUE",
			Short: "Change one configuration value (root)",
			Long: `Set KEY to VALUE and save the configuration. Lists are comma-separated,
sizes accept units (100MiB), durations accept d/w (7d).`,
			Example: `  sudo index-watcher config set thumbnails.enabled true
  sudo index-watcher config set hash.algorithm blake3
  sudo index-watcher config set events create,modify,delete,move
  sudo index-watcher config set scan.network_interval 30m`,
			Args: exactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := a.requireRoot("editing the configuration"); err != nil {
					return err
				}
				return a.editConfig(cmd.Context(), func(cfg *config.Config) (string, error) {
					if err := cfg.Set(args[0], args[1]); err != nil {
						return "", &usageError{err: err}
					}
					v, _ := cfg.Get(args[0])
					return args[0] + " = " + v, nil
				})
			},
		},
		&cobra.Command{
			Use:   "path",
			Short: "Print the path of the configuration file",
			Args:  exactArgs(0),
			RunE: func(cmd *cobra.Command, args []string) error {
				fmt.Fprintln(a.stdout, a.configPath)
				return nil
			},
		},
	)
	return c
}

// ---- install ----

func (a *app) installCmd() *cobra.Command {
	var (
		noEnable, noStart bool
		bin, root         string
	)
	c := &cobra.Command{
		Use:   "install",
		Short: "Install the binary and the systemd services (root)",
		Long: `Copy this binary to ` + install.DefaultBinPath + ` (unless it is already there),
write the default configuration if there is none, create the data
directory, install the systemd units ` + install.IndexerUnit + ` and
` + install.WatcherUnit + `, reload systemd and enable and start them.`,
		Example: `  sudo ./index-watcher install
  sudo index-watcher install --no-start`,
		Args: exactArgs(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			return install.Install(install.Options{
				Root: root, BinPath: bin, ConfigPath: a.configPath,
				Enable: !noEnable, Start: !noStart, Out: a.stdout,
			})
		},
	}
	c.Flags().BoolVar(&noEnable, "no-enable", false, "do not enable the units")
	c.Flags().BoolVar(&noStart, "no-start", false, "do not start the units")
	c.Flags().StringVar(&bin, "bin", install.DefaultBinPath, "install the binary at this path")
	c.Flags().StringVar(&root, "root", "", "stage the files below this directory (no systemctl calls)")
	c.Flags().MarkHidden("root")
	return c
}

func (a *app) uninstallCmd() *cobra.Command {
	var (
		purge     bool
		bin, root string
	)
	c := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove the systemd services and the binary (root)",
		Long: `Stop and disable the services, remove the unit files and the installed
binary. With --purge also remove the configuration and the data directory
(the whole recorded history).`,
		Args: exactArgs(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			return install.Uninstall(install.Options{
				Root: root, BinPath: bin, ConfigPath: a.configPath, Purge: purge, Out: a.stdout,
			})
		},
	}
	c.Flags().BoolVar(&purge, "purge", false, "also delete the configuration and the database")
	c.Flags().StringVar(&bin, "bin", install.DefaultBinPath, "path of the installed binary")
	c.Flags().StringVar(&root, "root", "", "staging root (no systemctl calls)")
	c.Flags().MarkHidden("root")
	return c
}

// ---- version / daemons ----

func (a *app) versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Args:  exactArgs(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Fprintf(a.stdout, "index-watcher %s (%s, %s/%s)\n", Version, runtime.Version(), runtime.GOOS, runtime.GOARCH)
			return nil
		},
	}
}

var roleHelp = map[daemon.Role]string{
	daemon.RoleBoth: `Run the watcher and the indexer in one process (small setups and tests).
The packaged systemd setup runs them as two services instead, so that
indexer restarts never lose events.`,
	daemon.RoleWatcher: `Run the watcher: subscribe to filesystem events of all configured trees,
monitor mounts and write one job file per event into the job queue. The
watcher never touches the database.`,
	daemon.RoleIndexer: `Run the indexer: process the job queue in order, record the results in the
database (its only writer) and serve queries on the socket.`,
}

func (a *app) daemonCmd(name string, role daemon.Role) *cobra.Command {
	short := map[daemon.Role]string{
		daemon.RoleBoth:    "Run watcher and indexer in one process",
		daemon.RoleWatcher: "Run the watcher (filesystem events -> job queue)",
		daemon.RoleIndexer: "Run the indexer (job queue -> database, query socket)",
	}[role]
	return &cobra.Command{
		Use:   name,
		Short: short,
		Long: roleHelp[role] + `

The process reloads its configuration on SIGHUP and when the configuration
file changes, and stops gracefully on SIGTERM/SIGINT. It notifies systemd
(Type=notify) when ready. Only one instance per role may run.`,
		Args: exactArgs(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := daemon.ParseLevel(a.logLevel); err != nil {
				return &usageError{err: err}
			}
			return daemon.Run(context.Background(), daemon.Options{
				Role: role, ConfigPath: a.configPath, LogLevel: a.logLevel, Stderr: a.stderr, Version: Version,
			})
		},
	}
}

// restoreFile atomically replaces path with data (mode 0600).
func restoreFile(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".config-restore-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

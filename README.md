# index-watcher

**index-watcher** is a Linux daemon with a CLI that watches directory trees and
indexes every file and directory in them. It records every change to a single
system-wide SQLite database (create, modify, attribute change, delete,
rename/move) and keeps the full version history.

```console
$ index-watcher history /srv/data/report.odt
1  2026-12-20 14:25:17  create  created       0 B  99aa06d3014798d86001c324468d497f  /srv/data/drafts/report.odt
2  2026-12-20 14:25:17  modify  content    18 KiB  661a51f6a9988c44bf4ac4685facb79f  /srv/data/drafts/report.odt
3  2026-12-20 14:25:18  modify  content    40 KiB  5c1fa78ec88bbcd0578080e0e92f01e5  /srv/data/drafts/report.odt
4  2026-12-20 14:25:19  move    name,path  40 KiB  5c1fa78ec88bbcd0578080e0e92f01e5  /srv/data/report.odt

$ index-watcher dupes /srv/data
1  40 KiB  5c1fa78ec88bbcd0578080e0e92f01e5  /srv/data/drafts/copy.odt
1  40 KiB  5c1fa78ec88bbcd0578080e0e92f01e5  /srv/data/report.odt

$ index-watcher ls /srv/data -R -o tree
/srv/data
├── drafts  drwxr-xr-x  4.0 KiB  2026-12-20 14:25:15
│   └── copy.odt  -rw-r--r--  40 KiB  2026-12-20 14:25:19
└── report.odt  -rw-r--r--  40 KiB  2026-12-20 14:25:18

$ index-watcher changes --since today --event delete,move
$ index-watcher find --where "ext in (jpg, png) and (size > 10MB or modified < 2020-01-01)"
```

`history` lists the events that changed something recorded, plus deletions
and moves; `--all-events` adds the ones that left the recorded state
unchanged (e.g. the `close_write` after the writes), shown with `-` as
their change.

## Features

* **Event-driven.** Kernel notifications drive the watching (fanotify
  filesystem marks, with an inotify fallback), not polling. Every change is
  turned into a job right away.
* **Full history.** Every distinct state of a file is stored as a version: name,
  full path, size, mode, owner, times (including birth time where the
  filesystem has it), xattrs/ACLs, chattr flags and symlink target. Optionally
  a content hash and a thumbnail are stored too. A rename continues the same
  file's history.
* **Safe with mounts and shares.** An unmounted filesystem, a replaced mount or
  an unreachable network share marks the tree *offline* and is never recorded
  as a deletion. Trees on SMB/NFS are additionally reconciled by interval
  rescans, because the kernel only reports changes made from this machine.
* **One database per system**, owned by a single process. Nothing is ever
  written into the watched trees, so shared trees are safe.
* **Permission-aware queries.** The daemon identifies the caller via
  `SO_PEERCRED`. Unprivileged users only see entries they could see on the
  filesystem, and hashes/thumbnails only of files they can read. Hash lookups
  cannot be used to probe files you cannot read.
* **Powerful CLI.** Filter on any field with a small expression language
  (`and`/`or`/`not`, parentheses, globs, regexes, size units, relative times).
  Find duplicates by any combination of criteria (hash+size by default), look
  up files by hash, list change events in a time range. You choose the fields,
  the date/size/mode formats and the output format: aligned text, table,
  JSON, NDJSON, CSV, TSV, tree or Go templates.

## How it works

```
            kernel (fanotify / inotify / mountinfo)
                         │
                 ┌───────▼────────┐   jobs/<snowflake>.json   ┌────────────────┐
                 │    watcher     │ ─────────────────────────▶│    indexer     │──▶ index.db (SQLite)
                 │ (no DB access) │   atomic rename into dir  │ (sole DB owner)│◀── unix socket ◀── CLI
                 └────────────────┘                           └────────────────┘
```

* The **watcher** subscribes to kernel events for all configured trees and
  monitors the mount table. For each relevant event it immediately writes a
  JSON job file named after a time-ordered snowflake id. It also emits
  `rescan` jobs: at startup, for interval scans of network filesystems, after
  queue overflows and when a tree comes back online.
* The **indexer** processes jobs strictly in id order: it stats the file,
  computes the hash and thumbnail, writes the new version and event, then
  deletes the job file. It is the only process that opens the database, and
  it answers CLI queries over a Unix socket.
* Both roles live in one binary. The packaged setup runs them as two systemd
  units, so restarting the indexer never loses events: jobs wait on disk.

The full design (schema, job format, permission model, query language) is in
[docs/DESIGN.md](docs/DESIGN.md).

## Requirements

* Linux. fanotify with `FAN_MARK_FILESYSTEM` + `FAN_REPORT_DFID_NAME` needs
  kernel ≥ 5.9, and `FAN_RENAME` needs ≥ 5.17. Older kernels, and filesystems
  without file-handle support (e.g. overlayfs), fall back to inotify
  automatically.
* Root for the daemons: fanotify filesystem marks need `CAP_SYS_ADMIN`, and
  reading every file needs `CAP_DAC_READ_SEARCH`.
* Go 1.26+ to build from source. The binary is static (`CGO_ENABLED=0`, pure Go SQLite).

## Installation

```bash
make build                      # → bin/index-watcher (linux/$GOARCH)
sudo bin/index-watcher install  # binary, default config, data dir, systemd units (enabled + started)
sudo index-watcher tree add /home/user/Downloads
sudo index-watcher tree add /srv/share --scan-interval 30m
index-watcher status
```

`index-watcher uninstall` removes the units and the binary. `--purge` also
removes the configuration and the database.

## Configuration

`/etc/index-watcher/config.toml` (root only, mode 0600). Both daemons reload
it automatically when it changes. You can edit it with
`index-watcher config set KEY VALUE` and `index-watcher tree add/remove`;
values are validated first (ignore patterns are compiled exactly as the
daemons do), so a change the daemons would reject is never saved. List
values are comma-separated, except for commas inside a glob character class
(`[a,b]*`) or escaped as `\,`. `data_dir`, `socket` and `node_id` take
effect only when the daemons restart (`config set` says so; until then the
CLI keeps reaching the running daemon on its old socket).

```toml
events = ["create", "modify", "attrib", "delete", "move"]   # what to record
ignore = ["*.swp", "*~", ".cache/"]                         # gitignore-like globs

[hash]
algorithm = "xxh3-128"     # none | xxh3-64 | xxh3-128 | blake3 | sha256
max_size  = "0"            # skip hashing bigger files ("0" = no limit)

[thumbnails]
enabled = false            # JPEG/PNG/GIF/WebP/BMP/TIFF → 256 px JPEG
size    = 256

[scan]
on_startup       = true    # reconcile every tree when the watcher starts
network_interval = "15m"   # interval rescans of SMB/NFS/... trees
local_interval   = "0"     # events only

[[tree]]
path    = "/home/user/Downloads"
backend = "auto"           # auto | fanotify | inotify | scan
```

Trees must not be nested. The data directory (`/var/lib/index-watcher`) is
never observed, even if a tree contains it.

## Querying

| Command | Purpose |
|---|---|
| `ls [PATH] [-R]` | entries of a directory (or the tree roots) |
| `find [PATH] [filters]` | search the current state, deleted entries (`--deleted`, `--only-deleted`) or all versions (`--versions`) |
| `history PATH [--all-events]` | every version of a file and the events behind it, across renames |
| `changes [PATH] --since T --until T --event E,...` | change events in a time range |
| `dupes [PATH] --by hash,size` | duplicate groups by hash, size, name, ext, modified |
| `hash HASH` / `hash --file FILE` | files with this content |
| `thumb PATH -o out.jpg` | stored thumbnail |
| `status` | daemons, queue length, trees and their state |

Filters combine with AND; `--where` takes a full expression and may be
repeated. A single `--modified`/`--created` value that is a date or minute
matches that period; a relative value or `now` (`--modified 7d`) means "at
or after". `--name`/`~` are case-sensitive globs, `--iname`/`~~`
case-insensitive for all Unicode letters. Mistakes in expressions and
flag values are reported with exit code 2, before anything is sent.

PATH arguments may be relative and may go through symlinks: they are
resolved to the real paths the index records (the last component of
`history`/`thumb` is kept, so a symlink's own history is shown; paths of
deleted files work as well). A path the index does not know, or that you
may not see, is reported on stderr with exit code 1 instead of an empty
result.

Exit codes are the same with and without `--direct`: 0 on success, 2 when
the invocation itself is wrong (bad flags, fields or expressions, a path
outside the observed trees for `rescan`, a root-only command run without
root), 1 for every other error.

```bash
index-watcher find /srv --where "kind = file and (ext = pdf or name ~~ '*invoice*') and not user = backup"
index-watcher find --size 1M..10M --modified 2026-01-01..2026-03-31 --sort -size --limit 20
index-watcher find --versions --where "size > 1GiB" -f version,valid_from,size,path
index-watcher changes /srv/data --since 2026-11-01 --until 2026-11-30 --event delete -o csv
index-watcher ls /srv/data -R -o tree
index-watcher find --name '*.pdf' --template '{{.modified}}  {{.path}}'
index-watcher find --ext iso --template '{{size .raw.size}} {{date .raw.modified}} {{.path}}'
```

Output options: `-o default|table|json|ndjson|csv|tsv|tree|template`,
`-f/--fields a,b` (or `+a,b` to extend the defaults), `--date-format`
(`iso`, `rfc3339`, `unix`, `relative`, a Go layout or strftime),
`--size-format` (`human`, `si`, `bytes`), `--mode-format`, `--tz`, `--sort`,
`--limit`. Templates see every field formatted (`{{.size}}`) and as raw
values (`{{.raw.size}}`, for the `size`, `date` and `json` functions).
`dupes` prints a blank line between groups in the default and table
output. Run `index-watcher find --help` for the field list and the
expression syntax.

## Security model

* The daemons run as root with a restricted capability bounding set and
  `ProtectSystem=strict`.
* Database, jobs and configuration are readable by root only. Unprivileged
  users query through the socket, and every result row is checked against
  the caller's uid, gid and supplementary groups, including POSIX ACLs:
  * a row is visible if the caller has search (x) permission on every
    ancestor and read (r) permission on the parent directory;
  * hash and thumbnail are content: they need read permission on the file
    itself. A query that uses a content field (a hash filter, sorting by hash,
    hash-based duplicates) skips files you cannot read entirely.
* `--direct` (root only) reads the database without the daemon.

## Development

```bash
make test        # unit tests on the host
make test-linux  # all unit tests in a privileged Linux container (fanotify, tmpfs mounts, root)
make e2e         # end-to-end suite: real daemon, file operations, mounts, multi-user permission checks
make vet
```

## License

[Apache License 2.0](LICENSE)

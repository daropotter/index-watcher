-- index-watcher schema v1. All times are Unix nanoseconds (UTC).

CREATE TABLE meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
) STRICT;

CREATE TABLE trees (
    id               INTEGER PRIMARY KEY,
    path             TEXT NOT NULL UNIQUE,
    state            TEXT NOT NULL DEFAULT 'unknown',   -- online | offline | unknown
    state_reason     TEXT NOT NULL DEFAULT '',
    state_changed_ns INTEGER NOT NULL DEFAULT 0,
    mount_point      TEXT,                              -- recorded mount identity (NULL until first online)
    fs_type          TEXT,
    mount_source     TEXT,
    last_scan_ns     INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE TABLE thumbnails (
    id     INTEGER PRIMARY KEY,
    sha256 TEXT NOT NULL UNIQUE,
    mime   TEXT NOT NULL,
    width  INTEGER NOT NULL,
    height INTEGER NOT NULL,
    data   BLOB NOT NULL
) STRICT;

CREATE TABLE events (
    id         INTEGER PRIMARY KEY,
    job_id     TEXT NOT NULL DEFAULT '',
    time_ns    INTEGER NOT NULL,
    type       TEXT NOT NULL,          -- create | modify | attrib | delete | move | tree_offline | tree_online
    tree_id    INTEGER REFERENCES trees(id),
    entry_id   INTEGER,                -- references entries(id); not enforced (entries reference events too)
    version_id INTEGER,                -- resulting version, NULL when nothing changed
    path       TEXT NOT NULL DEFAULT '',
    old_path   TEXT NOT NULL DEFAULT '',
    source     TEXT NOT NULL DEFAULT '',
    detail     TEXT NOT NULL DEFAULT ''
) STRICT;

CREATE INDEX events_time  ON events(time_ns);
CREATE INDEX events_entry ON events(entry_id, time_ns);
CREATE INDEX events_path  ON events(path);
CREATE INDEX events_type  ON events(type, time_ns);

CREATE TABLE entries (
    id                 INTEGER PRIMARY KEY,
    tree_id            INTEGER NOT NULL REFERENCES trees(id),
    path               TEXT NOT NULL,     -- current path (last path when deleted)
    parent_path        TEXT NOT NULL,
    name               TEXT NOT NULL,
    kind               TEXT NOT NULL,
    dev                INTEGER NOT NULL,
    inode              INTEGER NOT NULL,
    first_seen_ns      INTEGER NOT NULL,
    created_ns         INTEGER,           -- birth time if known
    deleted_ns         INTEGER,           -- NULL while the entry exists
    current_version_id INTEGER            -- references versions(id)
) STRICT;

CREATE UNIQUE INDEX entries_live_path ON entries(path) WHERE deleted_ns IS NULL;
CREATE INDEX entries_path   ON entries(path);
CREATE INDEX entries_parent ON entries(parent_path);
CREATE INDEX entries_inode  ON entries(dev, inode) WHERE deleted_ns IS NULL;
CREATE INDEX entries_tree   ON entries(tree_id);

CREATE TABLE versions (
    id             INTEGER PRIMARY KEY,
    entry_id       INTEGER NOT NULL REFERENCES entries(id),
    seq            INTEGER NOT NULL,      -- 1.. per entry
    valid_from_ns  INTEGER NOT NULL,
    valid_to_ns    INTEGER,               -- NULL for the current version of a live entry
    path           TEXT NOT NULL,
    parent_path    TEXT NOT NULL,
    name           TEXT NOT NULL,
    kind           TEXT NOT NULL,
    size           INTEGER NOT NULL,
    mode           INTEGER NOT NULL,      -- full st_mode
    uid            INTEGER NOT NULL,
    gid            INTEGER NOT NULL,
    nlink          INTEGER NOT NULL,
    dev            INTEGER NOT NULL,
    inode          INTEGER NOT NULL,
    mtime_ns       INTEGER NOT NULL,
    ctime_ns       INTEGER NOT NULL,
    atime_ns       INTEGER NOT NULL,
    btime_ns       INTEGER,
    symlink_target TEXT NOT NULL DEFAULT '',
    flags          INTEGER NOT NULL DEFAULT 0,
    xattrs         TEXT NOT NULL DEFAULT '',   -- JSON {"name":"base64"} or ''
    acl            TEXT NOT NULL DEFAULT '',   -- JSON model.ACL or ''
    hash_algo      TEXT NOT NULL DEFAULT '',
    hash           TEXT NOT NULL DEFAULT '',   -- lowercase hex, '' = none/unknown
    thumb_id       INTEGER REFERENCES thumbnails(id),
    change_mask    INTEGER NOT NULL DEFAULT 0,
    event_id       INTEGER,                    -- references events(id)
    UNIQUE (entry_id, seq)
) STRICT;

CREATE INDEX versions_entry ON versions(entry_id, seq);
CREATE INDEX versions_path  ON versions(path);
CREATE INDEX versions_hash  ON versions(hash, size) WHERE hash <> '';
CREATE INDEX versions_size  ON versions(size);
CREATE INDEX versions_mtime ON versions(mtime_ns);
CREATE INDEX versions_valid ON versions(valid_from_ns);
CREATE INDEX versions_current ON versions(entry_id) WHERE valid_to_ns IS NULL;

CREATE TABLE jobs_done (
    job_id  TEXT PRIMARY KEY,
    done_ns INTEGER NOT NULL
) STRICT, WITHOUT ROWID;

-- Current state of every entry (live and deleted) joined with its current
-- (for deleted entries: last) version. The query engine builds on this view.
CREATE VIEW current AS
SELECT e.id AS entry_id, e.tree_id, t.path AS tree, e.first_seen_ns, e.created_ns, e.deleted_ns,
       CASE WHEN e.deleted_ns IS NULL THEN 'live' ELSE 'deleted' END AS status,
       (SELECT COUNT(*) FROM versions vv WHERE vv.entry_id = e.id) AS versions,
       v.id AS version_id, v.seq, v.valid_from_ns, v.valid_to_ns,
       v.path, v.parent_path, v.name, v.kind, v.size, v.mode, v.uid, v.gid, v.nlink, v.dev, v.inode,
       v.mtime_ns, v.ctime_ns, v.atime_ns, v.btime_ns, v.symlink_target, v.flags, v.xattrs, v.acl,
       v.hash_algo, v.hash, v.thumb_id, v.change_mask, v.event_id
FROM entries e
JOIN versions v ON v.id = e.current_version_id
JOIN trees t ON t.id = e.tree_id;

-- Every version with its entry (for --versions searches and history).
CREATE VIEW all_versions AS
SELECT e.id AS entry_id, e.tree_id, t.path AS tree, e.first_seen_ns, e.created_ns, e.deleted_ns,
       CASE WHEN e.deleted_ns IS NULL THEN 'live' ELSE 'deleted' END AS status,
       (SELECT COUNT(*) FROM versions vv WHERE vv.entry_id = e.id) AS versions,
       v.id AS version_id, v.seq, v.valid_from_ns, v.valid_to_ns,
       v.path, v.parent_path, v.name, v.kind, v.size, v.mode, v.uid, v.gid, v.nlink, v.dev, v.inode,
       v.mtime_ns, v.ctime_ns, v.atime_ns, v.btime_ns, v.symlink_target, v.flags, v.xattrs, v.acl,
       v.hash_algo, v.hash, v.thumb_id, v.change_mask, v.event_id
FROM versions v
JOIN entries e ON e.id = v.entry_id
JOIN trees t ON t.id = e.tree_id;

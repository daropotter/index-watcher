// Package store is the SQLite database of index-watcher (see docs/DESIGN.md
// §8 and migrations/0001_init.sql).
//
// A read-write Store keeps two connection pools to the same file: a single
// write connection used by Begin/Tx (all writes are serialized through it),
// and a read pool exposed as Store.DB for queries. In WAL mode readers never
// block the writer and vice versa.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Errors.
var (
	// ErrSchemaTooNew is returned when the database was written by a newer
	// version of index-watcher.
	ErrSchemaTooNew = errors.New("store: database schema is newer than supported")
	// ErrNotMigrated is returned by OpenReadOnly for a database whose schema
	// is older than this binary (start the indexer to migrate it).
	ErrNotMigrated = errors.New("store: database schema is outdated or missing")
	// ErrNoEntry is returned when an entry id does not refer to a live entry.
	ErrNoEntry = errors.New("store: no such live entry")
	// ErrPathConflict is returned by MovePath when the destination (or a
	// path below it) is occupied by a live entry that is not being moved.
	ErrPathConflict = errors.New("store: destination path is occupied by a live entry")
	// ErrReadOnly is returned by write operations on a read-only store.
	ErrReadOnly = errors.New("store: opened read-only")
)

// Store is an open database.
type Store struct {
	// DB is the read pool. In a read-write Store it is opened with
	// PRAGMA query_only: all writes must go through Begin.
	DB *sql.DB

	wdb *sql.DB // single write connection; nil when read-only
}

type migration struct {
	version int
	name    string
	sql     string
}

func loadMigrations() ([]migration, error) {
	files, err := fs.Glob(migrationsFS, "migrations/*.sql")
	if err != nil {
		return nil, err
	}
	var ms []migration
	for _, f := range files {
		base := path.Base(f)
		num, _, ok := strings.Cut(base, "_")
		if !ok {
			return nil, fmt.Errorf("store: bad migration file name %q", base)
		}
		v, err := strconv.Atoi(num)
		if err != nil || v <= 0 {
			return nil, fmt.Errorf("store: bad migration file name %q", base)
		}
		b, err := migrationsFS.ReadFile(f)
		if err != nil {
			return nil, err
		}
		ms = append(ms, migration{version: v, name: base, sql: string(b)})
	}
	sort.Slice(ms, func(i, j int) bool { return ms[i].version < ms[j].version })
	for i, m := range ms {
		if m.version != i+1 {
			return nil, fmt.Errorf("store: migrations are not numbered consecutively at %s", m.name)
		}
	}
	return ms, nil
}

// SchemaVersion is the schema version this binary writes.
func SchemaVersion() int {
	ms, err := loadMigrations()
	if err != nil {
		return 0
	}
	return len(ms)
}

// dsn builds a modernc.org/sqlite URI DSN. The path is percent-encoded so
// file names containing '?', '#' or '%' are handled; SQLite decodes the URI.
func dsn(p string, params url.Values) string {
	u := url.URL{Scheme: "file", Path: p, RawQuery: params.Encode()}
	if !strings.HasPrefix(p, "/") {
		// Relative path: "file:rel/path" (an opaque URI).
		u = url.URL{Scheme: "file", Opaque: (&url.URL{Path: p}).EscapedPath(), RawQuery: params.Encode()}
	}
	return u.String()
}

func basePragmas() url.Values {
	v := url.Values{}
	v.Add("_pragma", "busy_timeout(5000)")
	v.Add("_pragma", "foreign_keys(1)")
	return v
}

// Open opens the database read-write, creating it (mode 0600) if needed, and
// applies pending migrations. It takes no lock: the caller must hold the
// indexer flock so that only one process writes.
func Open(p string) (*Store, error) {
	if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
		f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil && !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("store: create %s: %w", p, err)
		}
		if f != nil {
			f.Close()
		}
	}

	wp := basePragmas()
	wp.Add("_pragma", "journal_mode(WAL)")
	wp.Add("_pragma", "synchronous(NORMAL)")
	wp.Set("_txlock", "immediate")
	wdb, err := sql.Open("sqlite", dsn(p, wp))
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", p, err)
	}
	wdb.SetMaxOpenConns(1)
	wdb.SetMaxIdleConns(1)
	wdb.SetConnMaxLifetime(0)
	wdb.SetConnMaxIdleTime(0)
	if err := migrate(wdb); err != nil {
		wdb.Close()
		return nil, fmt.Errorf("store: %s: %w", p, err)
	}

	rp := basePragmas()
	rp.Add("_pragma", "query_only(1)")
	rdb, err := sql.Open("sqlite", dsn(p, rp))
	if err != nil {
		wdb.Close()
		return nil, fmt.Errorf("store: open %s: %w", p, err)
	}
	rdb.SetMaxOpenConns(8)
	rdb.SetMaxIdleConns(4)
	if err := rdb.Ping(); err != nil {
		wdb.Close()
		rdb.Close()
		return nil, fmt.Errorf("store: open %s: %w", p, err)
	}
	return &Store{DB: rdb, wdb: wdb}, nil
}

// OpenReadOnly opens an existing database read-only (mode=ro, query_only).
// It does not migrate and fails if the schema version differs from this
// binary's.
func OpenReadOnly(p string) (*Store, error) {
	if _, err := os.Stat(p); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	rp := basePragmas()
	rp.Set("mode", "ro")
	rp.Add("_pragma", "query_only(1)")
	rdb, err := sql.Open("sqlite", dsn(p, rp))
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", p, err)
	}
	rdb.SetMaxOpenConns(4)
	var v int
	if err := rdb.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		rdb.Close()
		return nil, fmt.Errorf("store: open %s: %w", p, err)
	}
	want := SchemaVersion()
	switch {
	case v > want:
		rdb.Close()
		return nil, fmt.Errorf("%w (database v%d, supported v%d)", ErrSchemaTooNew, v, want)
	case v < want:
		rdb.Close()
		return nil, fmt.Errorf("%w (database v%d, expected v%d)", ErrNotMigrated, v, want)
	}
	return &Store{DB: rdb}, nil
}

func migrate(db *sql.DB) error {
	ms, err := loadMigrations()
	if err != nil {
		return err
	}
	ctx := context.Background()
	var cur int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&cur); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}
	if cur > len(ms) {
		return fmt.Errorf("%w (database v%d, supported v%d)", ErrSchemaTooNew, cur, len(ms))
	}
	for _, m := range ms[cur:] {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s: %w", m.name, err)
		}
		// user_version lives in the database header and is transactional.
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", m.version)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s: %w", m.name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("migration %s: %w", m.name, err)
		}
	}
	return nil
}

// Close closes the database.
func (s *Store) Close() error {
	var errs []error
	if s.wdb != nil {
		errs = append(errs, s.wdb.Close())
	}
	if s.DB != nil {
		errs = append(errs, s.DB.Close())
	}
	return errors.Join(errs...)
}

// IsTransient reports whether err is a database-level failure that is not
// caused by the data being written (busy/locked database, I/O error, disk
// full, read-only file, corruption, out of memory). Callers should retry the
// whole transaction later instead of skipping the work.
func IsTransient(err error) bool {
	if err == nil {
		return false
	}
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return false
	}
	switch se.Code() & 0xff {
	case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED, sqlite3.SQLITE_NOMEM,
		sqlite3.SQLITE_READONLY, sqlite3.SQLITE_INTERRUPT, sqlite3.SQLITE_IOERR,
		sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_FULL, sqlite3.SQLITE_CANTOPEN,
		sqlite3.SQLITE_PROTOCOL, sqlite3.SQLITE_NOTADB:
		return true
	}
	return false
}

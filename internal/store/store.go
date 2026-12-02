// Package store persists code graphs in SQLite (WAL mode) with an FTS5
// full-text index over symbols.
//
// Every row is scoped to a module root, so two checkouts of the same module
// (identical import paths) never collide. Within a root, each subgraph is
// identified by its owner (normally a package import path) and is replaced
// atomically: Apply deletes the owner's previous rows and inserts the new
// ones in a single transaction, so readers and crash recovery only ever see
// a whole old or a whole new version.
//
// Writes go through one connection (SQLite allows a single writer); reads
// use a separate pool of query-only connections that see WAL snapshots and
// are never blocked by the writer.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// Store is an open sailor database.
type Store struct {
	path string
	w    *sql.DB // single writer connection
	r    *sql.DB // query-only reader pool

	// beforeCommit, when set, runs inside Apply's transaction after all
	// writes and before COMMIT. Tests use it to crash mid-transaction.
	beforeCommit func()
}

// Open opens (creating if needed) the database at path and brings its
// schema up to date.
func Open(ctx context.Context, path string) (*Store, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("store path %q must be absolute", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create store dir: %w", err)
	}

	w, err := sql.Open("sqlite", dsn(path, false))
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	w.SetMaxOpenConns(1)
	w.SetMaxIdleConns(1)
	w.SetConnMaxLifetime(0)

	if err := migrate(ctx, w); err != nil {
		w.Close()
		return nil, err
	}

	r, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		w.Close()
		return nil, fmt.Errorf("open store readers: %w", err)
	}
	if err := r.PingContext(ctx); err != nil {
		w.Close()
		r.Close()
		return nil, fmt.Errorf("open store readers: %w", err)
	}
	return &Store{path: path, w: w, r: r}, nil
}

// OpenReadOnly opens an existing database for reading only, without
// migrating it. It is for tools that inspect a database a running daemon
// owns; writes return ErrReadOnly. The schema must be exactly the version
// this build writes.
func OpenReadOnly(ctx context.Context, path string) (*Store, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	r, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	var v int
	if err := r.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		r.Close()
		return nil, fmt.Errorf("read schema version: %w", err)
	}
	if v != SchemaVersion {
		r.Close()
		return nil, fmt.Errorf("database schema version %d, this sailor reads %d", v, SchemaVersion)
	}
	return &Store{path: path, r: r}, nil
}

// ErrReadOnly is returned by writes on a store opened with OpenReadOnly.
var ErrReadOnly = errors.New("store is read-only")

func (s *Store) writer() (*sql.DB, error) {
	if s.w == nil {
		return nil, ErrReadOnly
	}
	return s.w, nil
}

// Close closes all connections.
func (s *Store) Close() error {
	if s.w == nil {
		return s.r.Close()
	}
	return errors.Join(s.r.Close(), s.w.Close())
}

// Path returns the database file path.
func (s *Store) Path() string { return s.path }

// dsn builds a modernc.org/sqlite DSN. The "file:" URI form is used with a
// percent-encoded path so that '?' or '#' in the path cannot be mistaken
// for the query string (the plain form splits at the first '?').
//
//   - journal_mode(WAL): readers never block the writer and vice versa.
//   - synchronous(NORMAL): in WAL mode this cannot corrupt the database;
//     a power loss may drop the last committed transactions, which the
//     daemon's startup reconcile re-derives from source anyway.
//   - busy_timeout: wait instead of failing on a locked database.
//   - _txlock=immediate: write transactions take the write lock at BEGIN,
//     avoiding deadlock-prone lock upgrades.
func dsn(path string, readOnly bool) string {
	u := url.URL{Scheme: "file", Path: path}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	if readOnly {
		q.Add("_pragma", "query_only(1)")
	} else {
		q.Set("_txlock", "immediate")
	}
	return u.String() + "?" + q.Encode()
}

// Check runs SQLite's integrity check and the FTS index's own consistency
// check. It returns nil only if both pass.
func (s *Store) Check(ctx context.Context) error {
	w, err := s.writer()
	if err != nil {
		return err
	}
	rows, err := w.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return fmt.Errorf("integrity check: %w", err)
	}
	var problems []string
	for rows.Next() {
		var msg string
		if err := rows.Scan(&msg); err != nil {
			rows.Close()
			return err
		}
		if msg != "ok" {
			problems = append(problems, msg)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("integrity check: %w", err)
	}
	if len(problems) > 0 {
		return fmt.Errorf("integrity check failed: %v", problems)
	}
	if _, err := w.ExecContext(ctx, "INSERT INTO nodes_fts(nodes_fts, rank) VALUES('integrity-check', 1)"); err != nil {
		return fmt.Errorf("fts integrity check: %w", err)
	}
	return nil
}

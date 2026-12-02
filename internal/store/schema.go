package store

import (
	"context"
	"database/sql"
	"fmt"
)

// migrations[i] upgrades the schema from version i to i+1. The current
// version is kept in PRAGMA user_version. Never edit a released
// migration; append a new one.
var migrations = []string{
	// v1: roots, owners, nodes, edges, FTS.
	`
CREATE TABLE roots (
	id          INTEGER PRIMARY KEY,
	path        TEXT NOT NULL UNIQUE,
	module      TEXT NOT NULL DEFAULT '',
	-- Hash of everything that, when changed, invalidates the whole root:
	-- go.mod, go.sum, go.work, and the index options.
	fingerprint TEXT NOT NULL DEFAULT ''
);

-- Content hashes of the .go files in each directory as last indexed. On
-- startup and after missed events these are compared against the disk to
-- find what changed. Kept per directory (not per package) and for every
-- .go file, so files excluded by build tags do not look perpetually new.
CREATE TABLE dirs (
	root_id INTEGER NOT NULL,
	dir     TEXT NOT NULL, -- absolute
	files   TEXT NOT NULL, -- JSON {"name.go": "hash"}
	PRIMARY KEY (root_id, dir)
) WITHOUT ROWID;

CREATE TABLE owners (
	root_id    INTEGER NOT NULL,
	owner      TEXT NOT NULL,
	dir        TEXT NOT NULL DEFAULT '',
	files      TEXT NOT NULL DEFAULT '[]',
	imports    TEXT NOT NULL DEFAULT '[]',
	api_hash   TEXT NOT NULL DEFAULT '',
	indexed_at INTEGER NOT NULL,
	PRIMARY KEY (root_id, owner)
) WITHOUT ROWID;

-- nid is an explicit INTEGER PRIMARY KEY so rowids stay stable across
-- VACUUM: the FTS index refers to nodes by it.
CREATE TABLE nodes (
	nid         INTEGER PRIMARY KEY,
	root_id     INTEGER NOT NULL,
	id          TEXT NOT NULL,
	kind        TEXT NOT NULL,
	name        TEXT NOT NULL,
	package     TEXT NOT NULL DEFAULT '',
	file        TEXT NOT NULL DEFAULT '',
	line        INTEGER NOT NULL DEFAULT 0,
	end_line    INTEGER NOT NULL DEFAULT 0,
	signature   TEXT NOT NULL DEFAULT '',
	doc         TEXT NOT NULL DEFAULT '',
	exported    INTEGER NOT NULL DEFAULT 0,
	body_hash   TEXT NOT NULL DEFAULT '',
	literals    TEXT NOT NULL DEFAULT '',
	method_set  TEXT NOT NULL DEFAULT '',
	search_name TEXT NOT NULL DEFAULT '',
	owner       TEXT NOT NULL,
	rank        REAL NOT NULL DEFAULT 0,
	UNIQUE (root_id, id)
);
CREATE INDEX nodes_owner ON nodes (root_id, owner);
CREATE INDEX nodes_name  ON nodes (root_id, name);
CREATE INDEX nodes_kind  ON nodes (root_id, kind);

-- Interned strings. Edges repeat long IDs and paths hundreds of
-- thousands of times; storing integer references instead keeps the edges
-- table and its indexes small. Unreferenced rows are removed by GC.
CREATE TABLE syms (
	id INTEGER PRIMARY KEY,
	s  TEXT NOT NULL UNIQUE
);

CREATE TABLE edges (
	root_id INTEGER NOT NULL,
	src     INTEGER NOT NULL, -- syms.id
	dst     INTEGER NOT NULL, -- syms.id
	kind    TEXT NOT NULL,
	file    INTEGER NOT NULL, -- syms.id ('' when the edge has no site)
	line    INTEGER NOT NULL DEFAULT 0,
	owner   INTEGER NOT NULL  -- syms.id
);
CREATE INDEX edges_src   ON edges (root_id, src, kind);
CREATE INDEX edges_dst   ON edges (root_id, dst, kind);
CREATE INDEX edges_owner ON edges (root_id, owner);

-- External-content FTS over nodes, kept in sync by triggers so it can
-- never drift from the nodes table inside a transaction. porter stems
-- English words ("deleting" matches "delete").
CREATE VIRTUAL TABLE nodes_fts USING fts5 (
	search_name, signature, doc, package, literals,
	content = 'nodes', content_rowid = 'nid',
	tokenize = 'porter unicode61'
);

CREATE TRIGGER nodes_fts_ai AFTER INSERT ON nodes BEGIN
	INSERT INTO nodes_fts (rowid, search_name, signature, doc, package, literals)
	VALUES (new.nid, new.search_name, new.signature, new.doc, new.package, new.literals);
END;

CREATE TRIGGER nodes_fts_ad AFTER DELETE ON nodes BEGIN
	INSERT INTO nodes_fts (nodes_fts, rowid, search_name, signature, doc, package, literals)
	VALUES ('delete', old.nid, old.search_name, old.signature, old.doc, old.package, old.literals);
END;

CREATE TRIGGER nodes_fts_au AFTER UPDATE OF search_name, signature, doc, package, literals ON nodes BEGIN
	INSERT INTO nodes_fts (nodes_fts, rowid, search_name, signature, doc, package, literals)
	VALUES ('delete', old.nid, old.search_name, old.signature, old.doc, old.package, old.literals);
	INSERT INTO nodes_fts (rowid, search_name, signature, doc, package, literals)
	VALUES (new.nid, new.search_name, new.signature, new.doc, new.package, new.literals);
END;
`,
	// v2: content hash of each stored unit, so re-applying an unchanged
	// subgraph is a no-op. Existing rows get '' and are rewritten once.
	`
ALTER TABLE owners ADD COLUMN graph_hash TEXT NOT NULL DEFAULT '';
`,
}

// SchemaVersion is the schema version this build writes.
var SchemaVersion = len(migrations)

// migrate applies pending migrations, each in its own transaction together
// with the user_version bump, so a crash leaves the schema at a whole
// version. A database newer than this build is refused.
func migrate(ctx context.Context, db *sql.DB) error {
	var v int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if v > len(migrations) {
		return fmt.Errorf("database schema version %d is newer than this sailor (%d); upgrade sailor or delete the database", v, len(migrations))
	}
	for i := v; i < len(migrations); i++ {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("migrate to v%d: %w", i+1, err)
		}
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migrate to v%d: %w", i+1, err)
		}
		// PRAGMA does not accept bound parameters.
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", i+1)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migrate to v%d: set version: %w", i+1, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("migrate to v%d: commit: %w", i+1, err)
		}
	}
	return nil
}

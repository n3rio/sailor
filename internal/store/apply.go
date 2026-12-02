package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/n3rio/sailor/internal/graph"
)

// OwnerMeta is the per-subgraph metadata the daemon needs for incremental
// updates.
type OwnerMeta struct {
	Owner     string
	Dir       string
	Files     []string
	Imports   []string
	APIHash   string
	IndexedAt time.Time
}

// Unit is one subgraph to store, with its metadata.
type Unit struct {
	Meta  OwnerMeta
	Graph graph.Subgraph
	// Detached marks an edges-only subgraph whose endpoints belong to
	// other owners (e.g. computed IMPLEMENTS edges).
	Detached bool
}

// Change is an atomic update to one root: owners to drop and subgraphs to
// (re)place. All of it commits or none of it does.
type Change struct {
	Root   string // absolute module root
	Module string // module path
	// Fingerprint, when non-empty, replaces the root's stored fingerprint.
	Fingerprint string
	Delete      []string
	Units       []Unit
	// Dirs sets the stored file hashes of each listed directory (absolute
	// path -> file name -> hash). A nil or empty map removes the directory.
	Dirs map[string]map[string]string
	// ReplaceDirs drops every stored directory of the root not listed in
	// Dirs (used by full reindexes).
	ReplaceDirs bool
}

// Apply validates and commits ch in a single write transaction. A unit
// identical to the one already stored for its owner is left untouched.
func (s *Store) Apply(ctx context.Context, ch Change) error {
	if err := ch.validate(); err != nil {
		return err
	}
	w, err := s.writer()
	if err != nil {
		return err
	}
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	if err := applyTx(ctx, tx, ch); err != nil {
		tx.Rollback()
		return err
	}
	if s.beforeCommit != nil {
		s.beforeCommit()
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

func (ch Change) validate() error {
	if !filepath.IsAbs(ch.Root) {
		return fmt.Errorf("change root %q must be absolute", ch.Root)
	}
	var errs []error
	seen := map[string]bool{}
	for _, u := range ch.Units {
		if u.Meta.Owner != u.Graph.Owner {
			errs = append(errs, fmt.Errorf("unit meta owner %q != graph owner %q", u.Meta.Owner, u.Graph.Owner))
		}
		if seen[u.Graph.Owner] {
			errs = append(errs, fmt.Errorf("owner %q appears twice in one change", u.Graph.Owner))
		}
		seen[u.Graph.Owner] = true
		var err error
		if u.Detached {
			err = u.Graph.ValidateDetached()
		} else {
			err = u.Graph.Validate()
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("owner %q: %w", u.Graph.Owner, err))
		}
	}
	for dir := range ch.Dirs {
		if !filepath.IsAbs(dir) {
			errs = append(errs, fmt.Errorf("dir %q must be absolute", dir))
		}
	}
	for _, o := range ch.Delete {
		if seen[o] {
			errs = append(errs, fmt.Errorf("owner %q is both deleted and replaced", o))
		}
	}
	return errors.Join(errs...)
}

func applyTx(ctx context.Context, tx *sql.Tx, ch Change) error {
	rootID, err := upsertRoot(ctx, tx, ch.Root, ch.Module)
	if err != nil {
		return err
	}
	if ch.Fingerprint != "" {
		if _, err := tx.ExecContext(ctx, "UPDATE roots SET fingerprint = ? WHERE id = ?", ch.Fingerprint, rootID); err != nil {
			return fmt.Errorf("set fingerprint: %w", err)
		}
	}
	if err := applyDirs(ctx, tx, rootID, ch.Dirs, ch.ReplaceDirs); err != nil {
		return err
	}
	for _, o := range ch.Delete {
		if err := deleteOwner(ctx, tx, rootID, o); err != nil {
			return err
		}
	}
	if len(ch.Units) == 0 {
		return nil
	}

	insNode, err := newBatcher(ctx, tx, `
		INSERT INTO nodes (root_id, id, kind, name, package, file, line, end_line,
			signature, doc, exported, body_hash, literals, method_set, search_name, owner)
		VALUES `, 16, nodeBatch)
	if err != nil {
		return fmt.Errorf("nodes: %w", err)
	}
	defer insNode.close()
	insEdge, err := newBatcher(ctx, tx, `
		INSERT INTO edges (root_id, src, dst, kind, file, line, owner)
		VALUES `, 7, edgeBatch)
	if err != nil {
		return fmt.Errorf("edges: %w", err)
	}
	defer insEdge.close()
	in, err := newInterner(ctx, tx)
	if err != nil {
		return err
	}
	defer in.close()

	now := time.Now().Unix()
	for _, u := range ch.Units {
		owner := u.Graph.Owner
		// An identical unit is already stored: skip it. Its indexed_at
		// keeps recording when its content last changed.
		gh := unitHash(u)
		var stored string
		err := tx.QueryRowContext(ctx, "SELECT graph_hash FROM owners WHERE root_id = ? AND owner = ?",
			rootID, owner).Scan(&stored)
		switch {
		case err == nil && stored == gh:
			continue
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("read owner %s: %w", owner, err)
		}
		if err := deleteOwner(ctx, tx, rootID, owner); err != nil {
			return err
		}
		files, _ := json.Marshal(nonNil(u.Meta.Files))
		imports, _ := json.Marshal(nonNil(u.Meta.Imports))
		indexedAt := now
		if !u.Meta.IndexedAt.IsZero() {
			indexedAt = u.Meta.IndexedAt.Unix()
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO owners (root_id, owner, dir, files, imports, api_hash, indexed_at, graph_hash)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			rootID, owner, u.Meta.Dir, string(files), string(imports), u.Meta.APIHash, indexedAt, gh); err != nil {
			return fmt.Errorf("insert owner %s: %w", owner, err)
		}
		for _, n := range u.Graph.Nodes {
			if err := insNode.add(ctx,
				rootID, n.ID, string(n.Kind), n.Name, n.Package, n.File, n.Line, n.EndLine,
				n.Signature, n.Doc, boolInt(n.Exported), n.BodyHash,
				jsonList(n.Literals), jsonList(n.MethodSet), searchName(n), owner); err != nil {
				return fmt.Errorf("insert nodes (owner %s): %w", owner, err)
			}
		}
		if err := insNode.flush(ctx); err != nil {
			return fmt.Errorf("insert nodes (owner %s): %w", owner, err)
		}
		ownerSym, err := in.id(ctx, owner)
		if err != nil {
			return err
		}
		for _, e := range u.Graph.Edges {
			src, err := in.id(ctx, e.Src)
			if err != nil {
				return err
			}
			dst, err := in.id(ctx, e.Dst)
			if err != nil {
				return err
			}
			file, err := in.id(ctx, e.File)
			if err != nil {
				return err
			}
			if err := insEdge.add(ctx, rootID, src, dst, string(e.Kind), file, e.Line, ownerSym); err != nil {
				return fmt.Errorf("insert edges (owner %s): %w", owner, err)
			}
		}
		if err := insEdge.flush(ctx); err != nil {
			return fmt.Errorf("insert edges (owner %s): %w", owner, err)
		}
	}
	return nil
}

// Rows per multi-row INSERT: 16*nodeBatch and 7*edgeBatch bound values,
// well under SQLite's limit.
const (
	nodeBatch = 100
	edgeBatch = 400
)

func applyDirs(ctx context.Context, tx *sql.Tx, rootID int64, dirs map[string]map[string]string, replace bool) error {
	if replace {
		if _, err := tx.ExecContext(ctx, "DELETE FROM dirs WHERE root_id = ?", rootID); err != nil {
			return fmt.Errorf("clear dirs: %w", err)
		}
	}
	for dir, files := range dirs {
		if len(files) == 0 {
			if _, err := tx.ExecContext(ctx, "DELETE FROM dirs WHERE root_id = ? AND dir = ?", rootID, dir); err != nil {
				return fmt.Errorf("delete dir %s: %w", dir, err)
			}
			continue
		}
		b, _ := json.Marshal(files)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO dirs (root_id, dir, files) VALUES (?, ?, ?)
			ON CONFLICT (root_id, dir) DO UPDATE SET files = excluded.files`,
			rootID, dir, string(b)); err != nil {
			return fmt.Errorf("store dir %s: %w", dir, err)
		}
	}
	return nil
}

func upsertRoot(ctx context.Context, tx *sql.Tx, root, module string) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `
		INSERT INTO roots (path, module) VALUES (?, ?)
		ON CONFLICT (path) DO UPDATE SET module = CASE WHEN excluded.module != '' THEN excluded.module ELSE roots.module END
		RETURNING id`, root, module).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("upsert root %s: %w", root, err)
	}
	return id, nil
}

func deleteOwner(ctx context.Context, tx *sql.Tx, rootID int64, owner string) error {
	for _, q := range []string{
		"DELETE FROM edges WHERE root_id = ? AND owner = (SELECT id FROM syms WHERE s = ?)",
		"DELETE FROM nodes WHERE root_id = ? AND owner = ?",
		"DELETE FROM owners WHERE root_id = ? AND owner = ?",
	} {
		if _, err := tx.ExecContext(ctx, q, rootID, owner); err != nil {
			return fmt.Errorf("delete owner %s: %w", owner, err)
		}
	}
	return nil
}

// interner maps strings to syms ids within one transaction. The cache is
// per transaction so a rolled-back transaction cannot leave stale ids
// behind.
type interner struct {
	cache map[string]int64
	sel   *sql.Stmt
	ins   *sql.Stmt
}

func newInterner(ctx context.Context, tx *sql.Tx) (*interner, error) {
	sel, err := tx.PrepareContext(ctx, "SELECT id FROM syms WHERE s = ?")
	if err != nil {
		return nil, fmt.Errorf("prepare sym select: %w", err)
	}
	ins, err := tx.PrepareContext(ctx, "INSERT INTO syms (s) VALUES (?) RETURNING id")
	if err != nil {
		sel.Close()
		return nil, fmt.Errorf("prepare sym insert: %w", err)
	}
	return &interner{cache: map[string]int64{}, sel: sel, ins: ins}, nil
}

func (in *interner) id(ctx context.Context, s string) (int64, error) {
	if id, ok := in.cache[s]; ok {
		return id, nil
	}
	var id int64
	err := in.sel.QueryRowContext(ctx, s).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = in.ins.QueryRowContext(ctx, s).Scan(&id)
	}
	if err != nil {
		return 0, fmt.Errorf("intern %q: %w", s, err)
	}
	in.cache[s] = id
	return id, nil
}

func (in *interner) close() {
	in.sel.Close()
	in.ins.Close()
}

// GC deletes interned strings no edge references any more. Replacing and
// deleting subgraphs leaves such rows behind; they are harmless but take
// space. Returns the number of rows removed.
func (s *Store) GC(ctx context.Context) (int64, error) {
	w, err := s.writer()
	if err != nil {
		return 0, err
	}
	res, err := w.ExecContext(ctx, `
		DELETE FROM syms WHERE id NOT IN (
			SELECT src FROM edges UNION SELECT dst FROM edges
			UNION SELECT file FROM edges UNION SELECT owner FROM edges)`)
	if err != nil {
		return 0, fmt.Errorf("gc: %w", err)
	}
	return res.RowsAffected()
}

// DeleteRoot removes everything stored for root.
func (s *Store) DeleteRoot(ctx context.Context, root string) error {
	w, err := s.writer()
	if err != nil {
		return err
	}
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback()
	var id int64
	switch err := tx.QueryRowContext(ctx, "SELECT id FROM roots WHERE path = ?", root).Scan(&id); {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("lookup root %s: %w", root, err)
	}
	for _, q := range []string{
		"DELETE FROM edges WHERE root_id = ?",
		"DELETE FROM nodes WHERE root_id = ?",
		"DELETE FROM owners WHERE root_id = ?",
		"DELETE FROM dirs WHERE root_id = ?",
		"DELETE FROM roots WHERE id = ?",
	} {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return fmt.Errorf("delete root %s: %w", root, err)
		}
	}
	return tx.Commit()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// jsonList encodes a string list as a JSON array, or "" when empty (so
// empty lists add nothing to the FTS index).
func jsonList(s []string) string {
	if len(s) == 0 {
		return ""
	}
	b, _ := json.Marshal(s)
	return string(b)
}

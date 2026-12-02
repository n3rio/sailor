package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/n3rio/sailor/internal/graph"
)

// ErrUnknownRoot is returned by reads for a root that was never stored.
var ErrUnknownRoot = errors.New("unknown root")

// Root is a stored module root.
type Root struct {
	ID          int64
	Path        string
	Module      string
	Fingerprint string
}

// Roots lists all stored roots, ordered by path.
func (s *Store) Roots(ctx context.Context) ([]Root, error) {
	rows, err := s.r.QueryContext(ctx, "SELECT id, path, module, fingerprint FROM roots ORDER BY path")
	if err != nil {
		return nil, fmt.Errorf("list roots: %w", err)
	}
	defer rows.Close()
	var out []Root
	for rows.Next() {
		var r Root
		if err := rows.Scan(&r.ID, &r.Path, &r.Module, &r.Fingerprint); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) rootID(ctx context.Context, root string) (int64, error) {
	var id int64
	err := s.r.QueryRowContext(ctx, "SELECT id FROM roots WHERE path = ?", root).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: %s", ErrUnknownRoot, root)
	}
	if err != nil {
		return 0, fmt.Errorf("lookup root %s: %w", root, err)
	}
	return id, nil
}

// Root returns the stored root at path, or false if it was never stored.
func (s *Store) Root(ctx context.Context, path string) (Root, bool, error) {
	var r Root
	err := s.r.QueryRowContext(ctx, "SELECT id, path, module, fingerprint FROM roots WHERE path = ?", path).
		Scan(&r.ID, &r.Path, &r.Module, &r.Fingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return Root{}, false, nil
	}
	if err != nil {
		return Root{}, false, fmt.Errorf("get root %s: %w", path, err)
	}
	return r, true, nil
}

// Dirs returns the stored file hashes of every directory of root.
func (s *Store) Dirs(ctx context.Context, root string) (map[string]map[string]string, error) {
	id, err := s.rootID(ctx, root)
	if err != nil {
		return nil, err
	}
	rows, err := s.r.QueryContext(ctx, "SELECT dir, files FROM dirs WHERE root_id = ?", id)
	if err != nil {
		return nil, fmt.Errorf("list dirs: %w", err)
	}
	defer rows.Close()
	out := map[string]map[string]string{}
	for rows.Next() {
		var dir, files string
		if err := rows.Scan(&dir, &files); err != nil {
			return nil, err
		}
		m := map[string]string{}
		if err := json.Unmarshal([]byte(files), &m); err != nil {
			return nil, fmt.Errorf("dir %s files: %w", dir, err)
		}
		out[dir] = m
	}
	return out, rows.Err()
}

// Owners returns the metadata of every subgraph stored for root, ordered
// by owner.
func (s *Store) Owners(ctx context.Context, root string) ([]OwnerMeta, error) {
	id, err := s.rootID(ctx, root)
	if err != nil {
		return nil, err
	}
	rows, err := s.r.QueryContext(ctx, `
		SELECT owner, dir, files, imports, api_hash, indexed_at
		FROM owners WHERE root_id = ? ORDER BY owner`, id)
	if err != nil {
		return nil, fmt.Errorf("list owners: %w", err)
	}
	defer rows.Close()
	var out []OwnerMeta
	for rows.Next() {
		var m OwnerMeta
		var files, imports string
		var at int64
		if err := rows.Scan(&m.Owner, &m.Dir, &files, &imports, &m.APIHash, &at); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(files), &m.Files); err != nil {
			return nil, fmt.Errorf("owner %s files: %w", m.Owner, err)
		}
		if err := json.Unmarshal([]byte(imports), &m.Imports); err != nil {
			return nil, fmt.Errorf("owner %s imports: %w", m.Owner, err)
		}
		m.IndexedAt = time.Unix(at, 0)
		out = append(out, m)
	}
	return out, rows.Err()
}

const nodeCols = `id, kind, name, package, file, line, end_line, signature, doc,
	exported, body_hash, literals, method_set, owner, rank`

type scanner interface{ Scan(dest ...any) error }

func scanNode(sc scanner, extra ...any) (graph.Node, error) {
	var n graph.Node
	var kind, lits, ms string
	var exported int
	dest := append([]any{&n.ID, &kind, &n.Name, &n.Package, &n.File, &n.Line, &n.EndLine,
		&n.Signature, &n.Doc, &exported, &n.BodyHash, &lits, &ms, &n.Owner, &n.Rank}, extra...)
	if err := sc.Scan(dest...); err != nil {
		return graph.Node{}, err
	}
	n.Kind = graph.NodeKind(kind)
	n.Exported = exported != 0
	if lits != "" {
		if err := json.Unmarshal([]byte(lits), &n.Literals); err != nil {
			return graph.Node{}, fmt.Errorf("node %s literals: %w", n.ID, err)
		}
	}
	if ms != "" {
		if err := json.Unmarshal([]byte(ms), &n.MethodSet); err != nil {
			return graph.Node{}, fmt.Errorf("node %s method set: %w", n.ID, err)
		}
	}
	return n, nil
}

// Node returns the node with the given ID in root.
func (s *Store) Node(ctx context.Context, root, id string) (graph.Node, bool, error) {
	rid, err := s.rootID(ctx, root)
	if err != nil {
		return graph.Node{}, false, err
	}
	row := s.r.QueryRowContext(ctx, "SELECT "+nodeCols+" FROM nodes WHERE root_id = ? AND id = ?", rid, id)
	n, err := scanNode(row)
	if errors.Is(err, sql.ErrNoRows) {
		return graph.Node{}, false, nil
	}
	if err != nil {
		return graph.Node{}, false, fmt.Errorf("get node %s: %w", id, err)
	}
	return n, true, nil
}

// NodesByKind returns all nodes of the given kinds in root, ordered by ID.
func (s *Store) NodesByKind(ctx context.Context, root string, kinds ...graph.NodeKind) ([]graph.Node, error) {
	rid, err := s.rootID(ctx, root)
	if err != nil {
		return nil, err
	}
	if len(kinds) == 0 {
		return nil, nil
	}
	args := []any{rid}
	for _, k := range kinds {
		args = append(args, string(k))
	}
	rows, err := s.r.QueryContext(ctx,
		"SELECT "+nodeCols+" FROM nodes WHERE root_id = ? AND kind IN ("+placeholders(len(kinds))+") ORDER BY id",
		args...)
	if err != nil {
		return nil, fmt.Errorf("nodes by kind: %w", err)
	}
	defer rows.Close()
	var out []graph.Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// EdgeFilter selects edges. Exactly one of Src or Dst must be set. Kinds
// empty means all kinds.
type EdgeFilter struct {
	Src, Dst string
	Kinds    []graph.EdgeKind
	Limit    int // 0 = no limit
}

// Edges returns edges matching f in root, ordered by (src, dst, kind,
// file, line).
func (s *Store) Edges(ctx context.Context, root string, f EdgeFilter) ([]graph.Edge, error) {
	if (f.Src == "") == (f.Dst == "") {
		return nil, errors.New("edge filter needs exactly one of Src or Dst")
	}
	rid, err := s.rootID(ctx, root)
	if err != nil {
		return nil, err
	}
	q := `SELECT s.s, d.s, e.kind, f.s, e.line, o.s
		FROM edges e
		JOIN syms s ON s.id = e.src
		JOIN syms d ON d.id = e.dst
		JOIN syms f ON f.id = e.file
		JOIN syms o ON o.id = e.owner
		WHERE e.root_id = ?`
	args := []any{rid}
	if f.Src != "" {
		q += " AND e.src = (SELECT id FROM syms WHERE s = ?)"
		args = append(args, f.Src)
	} else {
		q += " AND e.dst = (SELECT id FROM syms WHERE s = ?)"
		args = append(args, f.Dst)
	}
	if len(f.Kinds) > 0 {
		q += " AND e.kind IN (" + placeholders(len(f.Kinds)) + ")"
		for _, k := range f.Kinds {
			args = append(args, string(k))
		}
	}
	q += " ORDER BY s.s, d.s, e.kind, f.s, e.line"
	if f.Limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", f.Limit)
	}
	rows, err := s.r.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("edges: %w", err)
	}
	defer rows.Close()
	var out []graph.Edge
	for rows.Next() {
		var e graph.Edge
		var kind string
		if err := rows.Scan(&e.Src, &e.Dst, &kind, &e.File, &e.Line, &e.Owner); err != nil {
			return nil, err
		}
		e.Kind = graph.EdgeKind(kind)
		out = append(out, e)
	}
	return out, rows.Err()
}

// Hit is a full-text search result. Lower Score is a better match (FTS5
// bm25 convention).
type Hit struct {
	Node  graph.Node
	Score float64
}

// SearchFTS runs an FTS5 MATCH expression over root's nodes and returns
// the best matches, weighting all columns equally. The expression is
// passed to FTS5 as-is; callers that accept free text must build it with
// MatchExpr.
func (s *Store) SearchFTS(ctx context.Context, root, match string, limit int) ([]Hit, error) {
	return s.SearchFTSWeighted(ctx, root, match, limit, ColumnWeights{1, 1, 1, 1, 1})
}

// ColumnWeights are bm25 weights of the FTS columns.
type ColumnWeights struct {
	Name, Signature, Doc, Package, Literals float64
}

// SearchFTSWeighted is SearchFTS with per-column bm25 weights. Nodes of
// the skip kinds are never returned (and do not take result slots).
func (s *Store) SearchFTSWeighted(ctx context.Context, root, match string, limit int, w ColumnWeights, skip ...graph.NodeKind) ([]Hit, error) {
	rid, err := s.rootID(ctx, root)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	args := []any{w.Name, w.Signature, w.Doc, w.Package, w.Literals, match, rid}
	skipSQL := ""
	if len(skip) > 0 {
		skipSQL = " AND n.kind NOT IN (" + placeholders(len(skip)) + ")"
		for _, k := range skip {
			args = append(args, string(k))
		}
	}
	args = append(args, limit)
	rows, err := s.r.QueryContext(ctx, `
		SELECT `+prefixed("n.", nodeCols)+`, bm25(nodes_fts, ?, ?, ?, ?, ?) AS score
		FROM nodes_fts JOIN nodes n ON n.nid = nodes_fts.rowid
		WHERE nodes_fts MATCH ? AND n.root_id = ?`+skipSQL+`
		ORDER BY score LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("search %q: %w", match, err)
	}
	defer rows.Close()
	var out []Hit
	for rows.Next() {
		var h Hit
		n, err := scanNode(rows, &h.Score)
		if err != nil {
			return nil, err
		}
		h.Node = n
		out = append(out, h)
	}
	return out, rows.Err()
}

// MatchExpr turns free text into a safe FTS5 expression: each word is
// quoted (so FTS5 operators and punctuation in the input are literal) and
// words are OR'ed, letting bm25 rank documents matching more words
// higher. Returns "" when the text has no searchable words.
func MatchExpr(text string) string {
	var terms []string
	seen := map[string]bool{}
	for _, field := range strings.FieldsFunc(text, func(r rune) bool {
		return !(r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r > 127)
	}) {
		for _, w := range append([]string{field}, SplitIdent(field)...) {
			lw := strings.ToLower(w)
			if lw == "" || seen[lw] {
				continue
			}
			seen[lw] = true
			terms = append(terms, `"`+strings.ReplaceAll(w, `"`, `""`)+`"`)
		}
	}
	return strings.Join(terms, " OR ")
}

// Stats counts what is stored for root.
type Stats struct {
	Owners, Nodes, Edges int
}

// Stats returns row counts for root.
func (s *Store) Stats(ctx context.Context, root string) (Stats, error) {
	rid, err := s.rootID(ctx, root)
	if err != nil {
		return Stats{}, err
	}
	var st Stats
	err = s.r.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM owners WHERE root_id = ?1),
		(SELECT count(*) FROM nodes  WHERE root_id = ?1),
		(SELECT count(*) FROM edges  WHERE root_id = ?1)`, rid).Scan(&st.Owners, &st.Nodes, &st.Edges)
	if err != nil {
		return Stats{}, fmt.Errorf("stats: %w", err)
	}
	return st, nil
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func prefixed(prefix, cols string) string {
	parts := strings.Split(cols, ",")
	for i, p := range parts {
		parts[i] = prefix + strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}

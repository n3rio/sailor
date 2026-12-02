package store

import (
	"context"
	"fmt"
	"math"

	"github.com/n3rio/sailor/internal/graph"
)

// RankGraph returns every node of root (only ID, Kind and File filled) and
// every edge of the given kinds (Owner not filled), for computing
// centrality.
func (s *Store) RankGraph(ctx context.Context, root string, kinds ...graph.EdgeKind) ([]graph.Node, []graph.Edge, error) {
	rid, err := s.rootID(ctx, root)
	if err != nil {
		return nil, nil, err
	}
	rows, err := s.r.QueryContext(ctx, "SELECT id, kind, file FROM nodes WHERE root_id = ?", rid)
	if err != nil {
		return nil, nil, fmt.Errorf("rank nodes: %w", err)
	}
	var nodes []graph.Node
	for rows.Next() {
		var n graph.Node
		var kind string
		if err := rows.Scan(&n.ID, &kind, &n.File); err != nil {
			rows.Close()
			return nil, nil, err
		}
		n.Kind = graph.NodeKind(kind)
		nodes = append(nodes, n)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, err
	}
	rows.Close()
	if len(kinds) == 0 {
		return nodes, nil, nil
	}

	args := []any{rid}
	for _, k := range kinds {
		args = append(args, string(k))
	}
	rows, err = s.r.QueryContext(ctx, `
		SELECT s.s, d.s, e.kind, f.s, e.line
		FROM edges e
		JOIN syms s ON s.id = e.src
		JOIN syms d ON d.id = e.dst
		JOIN syms f ON f.id = e.file
		WHERE e.root_id = ? AND e.kind IN (`+placeholders(len(kinds))+`)`, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("rank edges: %w", err)
	}
	defer rows.Close()
	var edges []graph.Edge
	for rows.Next() {
		var e graph.Edge
		var kind string
		if err := rows.Scan(&e.Src, &e.Dst, &kind, &e.File, &e.Line); err != nil {
			return nil, nil, err
		}
		e.Kind = graph.EdgeKind(kind)
		edges = append(edges, e)
	}
	return nodes, edges, rows.Err()
}

// SetRanks stores ranks for root's nodes in one transaction. Nodes absent
// from ranks get 0. Only rows whose value changes are written.
func (s *Store) SetRanks(ctx context.Context, root string, ranks map[string]float64) error {
	w, err := s.writer()
	if err != nil {
		return err
	}
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback()
	var rid int64
	if err := tx.QueryRowContext(ctx, "SELECT id FROM roots WHERE path = ?", root).Scan(&rid); err != nil {
		return fmt.Errorf("%w: %s", ErrUnknownRoot, root)
	}
	rows, err := tx.QueryContext(ctx, "SELECT nid, id, rank FROM nodes WHERE root_id = ?", rid)
	if err != nil {
		return fmt.Errorf("read ranks: %w", err)
	}
	type upd struct {
		nid  int64
		rank float64
	}
	var updates []upd
	for rows.Next() {
		var nid int64
		var id string
		var old float64
		if err := rows.Scan(&nid, &id, &old); err != nil {
			rows.Close()
			return err
		}
		if nr := ranks[id]; !sameRank(old, nr) {
			updates = append(updates, upd{nid, nr})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	stmt, err := tx.PrepareContext(ctx, "UPDATE nodes SET rank = ? WHERE nid = ?")
	if err != nil {
		return fmt.Errorf("prepare rank update: %w", err)
	}
	defer stmt.Close()
	for _, u := range updates {
		if _, err := stmt.ExecContext(ctx, u.rank, u.nid); err != nil {
			return fmt.Errorf("update rank: %w", err)
		}
	}
	return tx.Commit()
}

// sameRank treats ranks within 0.1% as equal, so recomputations that only
// jitter in the last digits write nothing.
func sameRank(a, b float64) bool {
	if a == b {
		return true
	}
	return math.Abs(a-b) <= 1e-3*math.Max(math.Abs(a), math.Abs(b))
}

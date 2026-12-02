package store

import (
	"context"
	"fmt"

	"github.com/n3rio/sailor/internal/graph"
)

// lookupChunk bounds the IN lists of batched lookups.
const lookupChunk = 500

// NodesByName returns nodes of root with exactly this name, highest rank
// first. limit <= 0 means 50.
func (s *Store) NodesByName(ctx context.Context, root, name string, limit int) ([]graph.Node, error) {
	rid, err := s.rootID(ctx, root)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.r.QueryContext(ctx,
		"SELECT "+nodeCols+" FROM nodes WHERE root_id = ? AND name = ? ORDER BY rank DESC, id LIMIT ?",
		rid, name, limit)
	if err != nil {
		return nil, fmt.Errorf("nodes by name: %w", err)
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

// NodesByID returns the nodes of root with the given IDs. IDs not stored
// (e.g. symbols outside the module) are absent from the map.
func (s *Store) NodesByID(ctx context.Context, root string, ids []string) (map[string]graph.Node, error) {
	rid, err := s.rootID(ctx, root)
	if err != nil {
		return nil, err
	}
	out := make(map[string]graph.Node, len(ids))
	for start := 0; start < len(ids); start += lookupChunk {
		chunk := ids[start:min(start+lookupChunk, len(ids))]
		args := []any{rid}
		for _, id := range chunk {
			args = append(args, id)
		}
		rows, err := s.r.QueryContext(ctx,
			"SELECT "+nodeCols+" FROM nodes WHERE root_id = ? AND id IN ("+placeholders(len(chunk))+")", args...)
		if err != nil {
			return nil, fmt.Errorf("nodes by id: %w", err)
		}
		for rows.Next() {
			n, err := scanNode(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out[n.ID] = n
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// EdgesOf returns the edges of root leaving (outgoing) or entering
// (!outgoing) any of ids, restricted to kinds (empty = all). Edges are
// sorted within each lookup batch only; callers needing an order sort.
func (s *Store) EdgesOf(ctx context.Context, root string, ids []string, outgoing bool, kinds ...graph.EdgeKind) ([]graph.Edge, error) {
	rid, err := s.rootID(ctx, root)
	if err != nil {
		return nil, err
	}
	end := "e.dst"
	if outgoing {
		end = "e.src"
	}
	var out []graph.Edge
	for start := 0; start < len(ids); start += lookupChunk {
		chunk := ids[start:min(start+lookupChunk, len(ids))]
		args := []any{rid}
		for _, id := range chunk {
			args = append(args, id)
		}
		q := `SELECT s.s, d.s, e.kind, f.s, e.line, o.s
			FROM edges e
			JOIN syms s ON s.id = e.src
			JOIN syms d ON d.id = e.dst
			JOIN syms f ON f.id = e.file
			JOIN syms o ON o.id = e.owner
			WHERE e.root_id = ? AND ` + end + ` IN (SELECT id FROM syms WHERE s IN (` + placeholders(len(chunk)) + `))`
		if len(kinds) > 0 {
			q += " AND e.kind IN (" + placeholders(len(kinds)) + ")"
			for _, k := range kinds {
				args = append(args, string(k))
			}
		}
		q += " ORDER BY s.s, d.s, e.kind, f.s, e.line"
		rows, err := s.r.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("edges of: %w", err)
		}
		for rows.Next() {
			var e graph.Edge
			var kind string
			if err := rows.Scan(&e.Src, &e.Dst, &kind, &e.File, &e.Line, &e.Owner); err != nil {
				rows.Close()
				return nil, err
			}
			e.Kind = graph.EdgeKind(kind)
			out = append(out, e)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

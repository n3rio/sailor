package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// batcher buffers rows for one table and inserts them with multi-row
// INSERT statements. Per-row statements dominate write time for large
// subgraphs (tens of thousands of edges); batching amortizes the
// per-statement overhead of database/sql and the SQLite VM.
type batcher struct {
	tx     *sql.Tx
	head   string // "INSERT INTO t (a, b) VALUES "
	cols   int
	rows   int // rows per full batch
	row    string
	full   *sql.Stmt
	buf    []any
	queued int
}

// newBatcher prepares a batch insert of rows rows of cols values each.
// rows*cols must stay below SQLite's variable limit (32766 in the
// modernc build).
func newBatcher(ctx context.Context, tx *sql.Tx, head string, cols, rows int) (*batcher, error) {
	b := &batcher{tx: tx, head: head, cols: cols, rows: rows,
		row: "(" + strings.TrimSuffix(strings.Repeat("?,", cols), ",") + ")"}
	full, err := tx.PrepareContext(ctx, b.sql(rows))
	if err != nil {
		return nil, fmt.Errorf("prepare batch insert: %w", err)
	}
	b.full = full
	b.buf = make([]any, 0, cols*rows)
	return b, nil
}

func (b *batcher) sql(n int) string {
	var sb strings.Builder
	sb.WriteString(b.head)
	for i := 0; i < n; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(b.row)
	}
	return sb.String()
}

// add queues one row; it must have exactly cols values.
func (b *batcher) add(ctx context.Context, vals ...any) error {
	if len(vals) != b.cols {
		return fmt.Errorf("batch insert: got %d values, want %d", len(vals), b.cols)
	}
	b.buf = append(b.buf, vals...)
	b.queued++
	if b.queued == b.rows {
		if _, err := b.full.ExecContext(ctx, b.buf...); err != nil {
			return err
		}
		b.buf, b.queued = b.buf[:0], 0
	}
	return nil
}

// flush inserts any queued rows.
func (b *batcher) flush(ctx context.Context) error {
	if b.queued == 0 {
		return nil
	}
	if _, err := b.tx.ExecContext(ctx, b.sql(b.queued), b.buf...); err != nil {
		return err
	}
	b.buf, b.queued = b.buf[:0], 0
	return nil
}

func (b *batcher) close() { b.full.Close() }

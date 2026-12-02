package syncer

import (
	"context"
	"errors"
	"time"

	"github.com/n3rio/sailor/internal/rank"
	"github.com/n3rio/sailor/internal/store"
)

// Rank recomputes the centrality of every symbol of the root and stores
// it. It reads the whole root's graph, so Run calls it only after edits
// settle.
func (s *Syncer) Rank(ctx context.Context) (time.Duration, error) {
	release, err := s.cfg.Heavy.acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	start := time.Now()
	nodes, edges, err := s.cfg.Store.RankGraph(ctx, s.cfg.Root, rank.EdgeKinds...)
	if errors.Is(err, store.ErrUnknownRoot) {
		return 0, nil // nothing indexed yet
	}
	if err != nil {
		return 0, err
	}
	ranks := rank.Compute(nodes, edges)
	if err := s.cfg.Store.SetRanks(ctx, s.cfg.Root, ranks); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

func (s *Syncer) recordRank(took time.Duration, err error) {
	switch {
	case err == nil:
		s.mu.Lock()
		s.status.Ranked = time.Now()
		s.mu.Unlock()
		s.cfg.Log.Debug("ranked", "took", took)
	case !errors.Is(err, context.Canceled):
		s.cfg.Log.Warn("rank failed; will retry after the next change", "err", err)
	}
}

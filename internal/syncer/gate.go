package syncer

import "context"

// Gate limits how many syncers run memory-heavy work (a full index, a
// rank recompute) at once. Share one Gate among the syncers of a daemon;
// a nil Gate imposes no limit.
type Gate chan struct{}

// NewGate returns a gate admitting n holders at a time.
func NewGate(n int) Gate { return make(Gate, n) }

// acquire waits for a slot and returns its release, or ctx's error.
func (g Gate) acquire(ctx context.Context) (func(), error) {
	if g == nil {
		return func() {}, nil
	}
	select {
	case g <- struct{}{}:
		return func() { <-g }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

package syncer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/n3rio/sailor/internal/index/golang"
	"github.com/n3rio/sailor/internal/scan"
)

func TestGate(t *testing.T) {
	var none Gate
	rel, err := none.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rel() // a nil gate never blocks

	g := NewGate(1)
	rel, err = g.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if _, err := g.acquire(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("second acquire = %v, want deadline exceeded", err)
	}
	rel()
	rel2, err := g.acquire(ctx)
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	rel2()
}

// TestFullIndexWaitsForGate: while another holder has the gate, a full
// index (and a rank) waits; once released, it proceeds.
func TestFullIndexWaitsForGate(t *testing.T) {
	e := newEnv(t)
	g := NewGate(1)
	e.s = New(Config{Root: e.root, Store: e.store, Indexer: golang.New(), Options: e.opts,
		Skipper: scan.NewSkipper([]string{"vendor"}), Log: quiet(), Heavy: g})

	rel, err := g.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := e.s.Reconcile(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Reconcile while gate held = %v, want deadline exceeded", err)
	}
	if _, ok, _ := e.store.Root(ctx, e.root); ok {
		t.Fatal("root indexed while the gate was held")
	}
	rank, cancelRank := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancelRank()
	if _, err := e.s.Rank(rank); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Rank while gate held = %v, want deadline exceeded", err)
	}
	rel()

	if r := e.reconcile(); !r.Full {
		t.Errorf("Reconcile after release: %+v", r)
	}
	if len(g) != 0 {
		t.Errorf("gate still held after Reconcile (%d)", len(g))
	}
	// Incremental syncs do not take the gate.
	rel, _ = g.acquire(ctx)
	defer rel()
	done := make(chan error, 1)
	go func() { _, err := e.s.Reconcile(ctx); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("incremental Reconcile: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("incremental Reconcile blocked on the gate")
	}
}

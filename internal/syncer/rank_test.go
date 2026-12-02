package syncer

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/n3rio/sailor/internal/graph"
	"github.com/n3rio/sailor/internal/watch"
)

func TestRankStoresCentrality(t *testing.T) {
	e := newEnv(t)
	e.reconcile()
	if _, err := e.s.Rank(ctx); err != nil {
		t.Fatal(err)
	}
	nodes, err := e.store.NodesByKind(ctx, e.root, graph.KindFunc, graph.KindMethod, graph.KindType,
		graph.KindInterface, graph.KindVar, graph.KindConst, graph.KindField)
	if err != nil {
		t.Fatal(err)
	}
	sum := 0.0
	var top graph.Node
	for _, n := range nodes {
		if n.Rank <= 0 {
			t.Errorf("%s has rank %v", n.ID, n.Rank)
		}
		sum += n.Rank
		if n.Rank > top.Rank {
			top = n
		}
	}
	if m := sum / float64(len(nodes)); math.Abs(m-1) > 1e-6 {
		t.Errorf("mean rank = %v", m)
	}
	if strings.HasSuffix(top.File, "_test.go") {
		t.Errorf("top-ranked symbol %s is in a test file", top.ID)
	}
	t.Logf("top: %s (%.2f)", top.ID, top.Rank)

	// Ranks survive a sync that rewrites nothing and are kept for skipped units.
	before, _ := e.node(top.ID)
	e.reconcile()
	if after, _ := e.node(top.ID); after.Rank != before.Rank {
		t.Errorf("rank changed without a change: %v -> %v", before.Rank, after.Rank)
	}
}

func TestRankBeforeFirstIndex(t *testing.T) {
	e := newEnv(t)
	if _, err := e.s.Rank(ctx); err != nil {
		t.Errorf("Rank on an unindexed root: %v", err)
	}
}

func TestRunRanksAfterChanges(t *testing.T) {
	e := newEnv(t)
	e.s.cfg.RankDelay = 20 * time.Millisecond
	cctx, cancel := context.WithCancel(ctx)
	batches := make(chan watch.Batch, 1)
	done := make(chan struct{})
	go func() { e.s.Run(cctx, batches, time.Hour); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	waitRanked := func(after time.Time) time.Time {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if r := e.s.Status().Ranked; r.After(after) {
				return r
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("timed out waiting for ranks")
		return time.Time{}
	}
	first := waitRanked(time.Time{})
	n, ok := e.node(pStore + "#NewPG")
	if !ok || n.Rank <= 0 {
		t.Fatalf("after startup: %+v %v", n, ok)
	}

	e.write("errs/more.go", "package errs\n\nfunc Later() {}\n")
	batches <- watch.Batch{Paths: []string{e.p("errs/more.go")}}
	waitRanked(first)
	if n, ok := e.node(mod + "/errs#Later"); !ok || n.Rank <= 0 {
		t.Errorf("new symbol not ranked: %+v %v", n, ok)
	}
}

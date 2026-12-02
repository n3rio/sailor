package golang

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/n3rio/sailor/internal/graph"
	"github.com/n3rio/sailor/internal/index"
)

// TestRealRepo indexes the module at $SAILOR_REAL_REPO and reports size and
// timing. Skipped unless the variable is set:
//
//	SAILOR_REAL_REPO=~/work/some-module go test -run TestRealRepo -v ./internal/index/golang/
func TestRealRepo(t *testing.T) {
	root := os.Getenv("SAILOR_REAL_REPO")
	if root == "" {
		t.Skip("SAILOR_REAL_REPO not set")
	}
	start := time.Now()
	r, err := New().Index(context.Background(), root, index.Options{IncludeTests: true, StringLiterals: true})
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)

	var nodes, edges, symbols int
	kinds := map[graph.EdgeKind]int{}
	var all []graph.Node
	for _, p := range r.Packages {
		if err := p.Graph.Validate(); err != nil {
			t.Errorf("package %s invalid: %v", p.ImportPath, err)
		}
		nodes += len(p.Graph.Nodes)
		edges += len(p.Graph.Edges)
		for _, n := range p.Graph.Nodes {
			if n.Kind.IsSymbol() {
				symbols++
			}
		}
		for _, e := range p.Graph.Edges {
			kinds[e.Kind]++
		}
		all = append(all, p.Graph.Nodes...)
	}
	implStart := time.Now()
	impl := index.ResolveImplements("impl:"+r.ModulePath, all)
	t.Logf("module %s: %d packages, %d nodes (%d symbols), %d edges, %d diagnostics, index %v",
		r.ModulePath, len(r.Packages), nodes, symbols, edges, len(r.Diagnostics), elapsed)
	t.Logf("edges by kind: %v", kinds)
	t.Logf("implements: %d edges in %v", len(impl.Edges), time.Since(implStart))
	for i, d := range r.Diagnostics {
		if i == 10 {
			t.Logf("... %d more diagnostics", len(r.Diagnostics)-10)
			break
		}
		t.Logf("diag: %+v", d)
	}

	if q := os.Getenv("SAILOR_REAL_SYMBOL"); q != "" {
		for _, p := range r.Packages {
			for _, e := range p.Graph.Edges {
				if strings.HasSuffix(e.Src, q) && (e.Kind == graph.EdgeCalls || e.Kind == graph.EdgeFuncValue) {
					t.Logf("%s %s -> %s @%s:%d", e.Kind, e.Src, e.Dst, e.File, e.Line)
				}
				if strings.HasSuffix(e.Dst, q) && (e.Kind == graph.EdgeCalls || e.Kind == graph.EdgeFuncValue) {
					t.Logf("CALLER %s %s -> %s @%s:%d", e.Kind, e.Src, e.Dst, e.File, e.Line)
				}
			}
		}
	}
}

package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"testing"

	"github.com/n3rio/sailor/internal/graph"
)

func TestNodesByNameOrderedByRank(t *testing.T) {
	s := openTemp(t)
	mustApply(t, s, Change{Root: root, Units: []Unit{unit(pkgGraph("m/a", "A")), unit(pkgGraph("m/b", "A"))}})
	if err := s.SetRanks(ctx, root, map[string]float64{"m/b#Server": 5, "m/a#Server": 1}); err != nil {
		t.Fatal(err)
	}
	got, err := s.NodesByName(ctx, root, "Server", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "m/b#Server" || got[0].Rank != 5 || got[1].Rank != 1 {
		t.Errorf("got %+v", got)
	}
	if got, _ := s.NodesByName(ctx, root, "Nope", 0); len(got) != 0 {
		t.Errorf("unknown name: %+v", got)
	}
}

func TestNodesByIDBatches(t *testing.T) {
	s := openTemp(t)
	sg := batchGraph("m/p", lookupChunk+50)
	mustApply(t, s, Change{Root: root, Units: []Unit{unit(sg)}})
	var ids []string
	for _, n := range sg.Nodes {
		ids = append(ids, n.ID)
	}
	ids = append(ids, "fmt#Println") // not stored
	got, err := s.NodesByID(ctx, root, ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(sg.Nodes) {
		t.Errorf("got %d nodes, want %d", len(got), len(sg.Nodes))
	}
	if _, ok := got["fmt#Println"]; ok {
		t.Error("external id returned")
	}
}

func TestEdgesOf(t *testing.T) {
	s := openTemp(t)
	mustApply(t, s, Change{Root: root, Units: []Unit{unit(pkgGraph("m/p", "A"))}})
	out, err := s.EdgesOf(ctx, root, []string{"m/p#RunA"}, true, graph.EdgeCalls)
	if err != nil {
		t.Fatal(err)
	}
	var dsts []string
	for _, e := range out {
		dsts = append(dsts, e.Dst)
	}
	sort.Strings(dsts)
	if !slices.Equal(dsts, []string{"fmt#Println", "m/p#Server.Start"}) {
		t.Errorf("outgoing = %v", dsts)
	}
	in, err := s.EdgesOf(ctx, root, []string{"m/p#Server.Start", "fmt#Println"}, false)
	if err != nil {
		t.Fatal(err)
	}
	// CALLS from RunA to both, HAS_METHOD from Server.
	if len(in) != 3 {
		t.Errorf("incoming = %+v", in)
	}
	if only, _ := s.EdgesOf(ctx, root, []string{"m/p#Server.Start"}, false, graph.EdgeHasMethod); len(only) != 1 || only[0].Src != "m/p#Server" {
		t.Errorf("kind filter: %+v", only)
	}
	// Many ids span several lookup batches.
	many := []string{"m/p#RunA"}
	for i := 0; i < 2*lookupChunk; i++ {
		many = append(many, fmt.Sprintf("x#N%d", i))
	}
	if got, _ := s.EdgesOf(ctx, root, many, true); len(got) != 2 {
		t.Errorf("batched lookup: %d edges", len(got))
	}
}

func TestRankGraphAndSetRanks(t *testing.T) {
	s := openTemp(t)
	mustApply(t, s, Change{Root: root, Units: []Unit{unit(pkgGraph("m/p", "A"))}})
	nodes, edges, err := s.RankGraph(ctx, root, graph.EdgeCalls)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 4 || len(edges) != 2 {
		t.Fatalf("nodes %d edges %d", len(nodes), len(edges))
	}
	for _, e := range edges {
		if e.Kind != graph.EdgeCalls || e.File != "p/p.go" {
			t.Errorf("edge %+v", e)
		}
	}
	if err := s.SetRanks(ctx, root, map[string]float64{"m/p#RunA": 2.5, "m/p#Server": 0.5}); err != nil {
		t.Fatal(err)
	}
	n, _, _ := s.Node(ctx, root, "m/p#RunA")
	if n.Rank != 2.5 {
		t.Errorf("rank = %v", n.Rank)
	}
	// Absent from the map: reset to 0.
	if err := s.SetRanks(ctx, root, map[string]float64{"m/p#RunA": 2.5}); err != nil {
		t.Fatal(err)
	}
	if n, _, _ := s.Node(ctx, root, "m/p#Server"); n.Rank != 0 {
		t.Errorf("absent node rank = %v", n.Rank)
	}
	// Jitter below the threshold writes nothing.
	if err := s.SetRanks(ctx, root, map[string]float64{"m/p#RunA": 2.5001}); err != nil {
		t.Fatal(err)
	}
	if n, _, _ := s.Node(ctx, root, "m/p#RunA"); n.Rank != 2.5 {
		t.Errorf("jitter was written: %v", n.Rank)
	}
	if err := s.SetRanks(ctx, "/nope", nil); !errors.Is(err, ErrUnknownRoot) {
		t.Errorf("unknown root: %v", err)
	}
	// Ranks do not leak into the FTS index or break it.
	if err := s.Check(ctx); err != nil {
		t.Errorf("Check: %v", err)
	}
}

func TestSearchFTSWeighted(t *testing.T) {
	s := openTemp(t)
	owner := "m/p"
	sg := graph.Subgraph{Owner: owner, Nodes: []graph.Node{
		{ID: owner + "#Retry", Kind: graph.KindFunc, Name: "Retry", Package: owner, Owner: owner},
		{ID: owner + "#Send", Kind: graph.KindFunc, Name: "Send", Package: owner, Owner: owner,
			Doc: "Send posts the payload; on failure retry retry retry."},
	}}
	mustApply(t, s, Change{Root: root, Units: []Unit{{Meta: OwnerMeta{Owner: owner}, Graph: sg}}})
	first := func(w ColumnWeights) string {
		hits, err := s.SearchFTSWeighted(ctx, root, MatchExpr("retry"), 5, w)
		if err != nil || len(hits) == 0 {
			t.Fatalf("search: %v %v", hits, err)
		}
		return hits[0].Node.ID
	}
	if got := first(ColumnWeights{Name: 1, Doc: 50}); got != owner+"#Send" {
		t.Errorf("doc-weighted first = %s", got)
	}
	if got := first(ColumnWeights{Name: 50, Doc: 1}); got != owner+"#Retry" {
		t.Errorf("name-weighted first = %s", got)
	}
}

func TestOpenReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	w, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	mustApply(t, w, Change{Root: root, Units: []Unit{unit(pkgGraph("m/p", "A"))}})

	r, err := OpenReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, ok, err := r.Node(ctx, root, "m/p#RunA"); !ok || err != nil {
		t.Errorf("read: %v %v", ok, err)
	}
	if err := r.Apply(ctx, Change{Root: root}); !errors.Is(err, ErrReadOnly) {
		t.Errorf("Apply: %v", err)
	}
	if err := r.SetRanks(ctx, root, nil); !errors.Is(err, ErrReadOnly) {
		t.Errorf("SetRanks: %v", err)
	}
	if _, err := r.GC(ctx); !errors.Is(err, ErrReadOnly) {
		t.Errorf("GC: %v", err)
	}
	if err := r.Check(ctx); !errors.Is(err, ErrReadOnly) {
		t.Errorf("Check: %v", err)
	}

	// The reader sees later commits by the writer.
	mustApply(t, w, Change{Root: root, Units: []Unit{unit(pkgGraph("m/q", "B"))}})
	if _, ok, _ := r.Node(ctx, root, "m/q#RunB"); !ok {
		t.Error("read-only store does not see new commits")
	}
	w.Close()

	if _, err := OpenReadOnly(ctx, filepath.Join(t.TempDir(), "missing.db")); err == nil {
		t.Error("missing file opened")
	}
}

func TestOpenReadOnlySchemaMismatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	w, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.w.Exec("PRAGMA user_version = 1"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if _, err := OpenReadOnly(ctx, path); err == nil {
		t.Error("schema mismatch not detected")
	}
}

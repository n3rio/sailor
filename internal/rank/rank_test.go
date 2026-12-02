package rank

import (
	"math"
	"testing"

	"github.com/n3rio/sailor/internal/graph"
)

func fn(id, file string) graph.Node { return graph.Node{ID: id, Kind: graph.KindFunc, File: file} }

func call(src, dst, file string) graph.Edge {
	return graph.Edge{Src: src, Dst: dst, Kind: graph.EdgeCalls, File: file, Line: 1}
}

func mean(r map[string]float64) float64 {
	s := 0.0
	for _, v := range r {
		s += v
	}
	return s / float64(len(r))
}

func TestEmpty(t *testing.T) {
	if r := Compute(nil, nil); len(r) != 0 {
		t.Errorf("got %v", r)
	}
}

func TestScaledToMeanOne(t *testing.T) {
	nodes := []graph.Node{fn("p#A", "a.go"), fn("p#B", "a.go"), fn("p#C", "a.go"),
		{ID: "pkg:p", Kind: graph.KindPackage}, {ID: "file:p/a.go", Kind: graph.KindFile}}
	edges := []graph.Edge{call("p#A", "p#B", "a.go"), call("p#B", "p#C", "a.go"), call("p#C", "p#A", "a.go"),
		call("p#A", "fmt#Println", "a.go")}
	r := Compute(nodes, edges)
	if len(r) != 3 {
		t.Fatalf("non-symbols ranked: %v", r)
	}
	if m := mean(r); math.Abs(m-1) > 1e-9 {
		t.Errorf("mean = %v", m)
	}
}

func TestHubRanksHighest(t *testing.T) {
	nodes := []graph.Node{fn("p#Hub", "h.go")}
	var edges []graph.Edge
	for _, c := range []string{"p#A", "p#B", "p#C", "p#D"} {
		nodes = append(nodes, fn(c, "c.go"))
		edges = append(edges, call(c, "p#Hub", "c.go"))
	}
	r := Compute(nodes, edges)
	for _, c := range []string{"p#A", "p#B", "p#C", "p#D"} {
		if r["p#Hub"] <= r[c] {
			t.Errorf("hub %v <= %s %v", r["p#Hub"], c, r[c])
		}
	}
}

func TestTestUsesIgnored(t *testing.T) {
	nodes := []graph.Node{fn("p#Used", "u.go"), fn("p#Tested", "t.go"), fn("p#Caller", "c.go"),
		fn("p#TestTested", "t_test.go"), fn("p#TestTested2", "t_test.go")}
	edges := []graph.Edge{
		call("p#Caller", "p#Used", "c.go"),
		call("p#TestTested", "p#Tested", "t_test.go"),
		call("p#TestTested2", "p#Tested", "t_test.go"),
	}
	r := Compute(nodes, edges)
	if r["p#Used"] <= r["p#Tested"] {
		t.Errorf("used by production %v <= used only by tests %v", r["p#Used"], r["p#Tested"])
	}
	if math.Abs(r["p#Tested"]-r["p#Caller"]) > 1e-9 {
		t.Errorf("test-only use gave rank: %v vs baseline %v", r["p#Tested"], r["p#Caller"])
	}
}

// Calls through an interface reach the implementation.
func TestInterfaceDispatch(t *testing.T) {
	nodes := []graph.Node{
		{ID: "p#Store", Kind: graph.KindInterface, File: "s.go"},
		{ID: "p#Store.Delete", Kind: graph.KindMethod, File: "s.go"},
		{ID: "p#PG", Kind: graph.KindType, File: "pg.go"},
		{ID: "p#PG.Delete", Kind: graph.KindMethod, File: "pg.go"},
		{ID: "p#Mem", Kind: graph.KindType, File: "m.go"},
		{ID: "p#Mem.Delete", Kind: graph.KindMethod, File: "m.go"},
		{ID: "p#Orphan", Kind: graph.KindType, File: "o.go"},
		{ID: "p#Orphan.Delete", Kind: graph.KindMethod, File: "o.go"},
		fn("p#Handler", "h.go"), fn("p#Handler2", "h.go"),
	}
	edges := []graph.Edge{
		{Src: "p#Store", Dst: "p#Store.Delete", Kind: graph.EdgeHasMethod},
		{Src: "p#PG", Dst: "p#PG.Delete", Kind: graph.EdgeHasMethod},
		{Src: "p#PG", Dst: "p#Store", Kind: graph.EdgeImplements},
		{Src: "p#Mem", Dst: "p#Store", Kind: graph.EdgeImplements},
		call("p#Handler", "p#Store.Delete", "h.go"),
		call("p#Handler2", "p#Store.Delete", "h.go"),
	}
	r := Compute(nodes, edges)
	if r["p#PG.Delete"] <= r["p#Orphan.Delete"] {
		t.Errorf("implementation %v not above non-implementation %v", r["p#PG.Delete"], r["p#Orphan.Delete"])
	}
	if math.Abs(r["p#PG.Delete"]-r["p#Mem.Delete"]) > 1e-9 {
		t.Errorf("implementations differ: %v vs %v", r["p#PG.Delete"], r["p#Mem.Delete"])
	}
	// Membership: the type of a used method outranks an unused type.
	if r["p#PG"] <= r["p#Orphan"] {
		t.Errorf("type with used method %v <= unused type %v", r["p#PG"], r["p#Orphan"])
	}
}

func TestDeterministic(t *testing.T) {
	nodes := []graph.Node{fn("p#A", "a.go"), fn("p#B", "a.go"), fn("p#C", "a.go")}
	edges := []graph.Edge{call("p#A", "p#B", "a.go"), call("p#A", "p#C", "a.go"), call("p#B", "p#C", "a.go")}
	a, b := Compute(nodes, edges), Compute(nodes, edges)
	for k := range a {
		if a[k] != b[k] {
			t.Errorf("%s: %v != %v", k, a[k], b[k])
		}
	}
	if !(a["p#C"] > a["p#B"] && a["p#B"] > a["p#A"]) {
		t.Errorf("order wrong: %v", a)
	}
}

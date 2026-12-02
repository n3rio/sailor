package index

import (
	"testing"

	"github.com/n3rio/sailor/internal/graph"
)

func TestResolveImplements(t *testing.T) {
	nodes := []graph.Node{
		{ID: "p#Reader", Kind: graph.KindInterface, MethodSet: []string{"Read([]byte)(int,error)"}},
		{ID: "p#ReadCloser", Kind: graph.KindInterface, MethodSet: []string{"Close()(error)", "Read([]byte)(int,error)"}},
		{ID: "p#Any", Kind: graph.KindInterface}, // empty: skipped
		{ID: "p#File", Kind: graph.KindType, File: "f.go", Line: 3, MethodSet: []string{"Close()(error)", "Read([]byte)(int,error)", "Name()(string)"}},
		{ID: "p#Buf", Kind: graph.KindType, MethodSet: []string{"Read([]byte)(int,error)"}},
		{ID: "p#Wrong", Kind: graph.KindType, MethodSet: []string{"Read([]byte)(error)"}},
		{ID: "p#Plain", Kind: graph.KindType},
		{ID: "p#Fn", Kind: graph.KindFunc, MethodSet: []string{"Read([]byte)(int,error)"}}, // not a type
	}
	sg := ResolveImplements("impl:p", nodes)
	if len(sg.Nodes) != 0 {
		t.Errorf("implements subgraph must hold edges only, got %d nodes", len(sg.Nodes))
	}

	got := map[[2]string]bool{}
	for _, e := range sg.Edges {
		if e.Kind != graph.EdgeImplements || e.Owner != "impl:p" {
			t.Errorf("bad edge %+v", e)
		}
		got[[2]string{e.Src, e.Dst}] = true
	}
	want := [][2]string{
		{"p#Buf", "p#Reader"},
		{"p#File", "p#ReadCloser"},
		{"p#File", "p#Reader"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d edges %v, want %v", len(got), sg.Edges, want)
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("missing edge %v", w)
		}
	}
	// Sorted by src then dst.
	if sg.Edges[0].Src != "p#Buf" || sg.Edges[1].Dst != "p#ReadCloser" {
		t.Errorf("edges not sorted: %+v", sg.Edges)
	}
	if sg.Edges[1].File != "f.go" || sg.Edges[1].Line != 3 {
		t.Errorf("edge site not taken from type: %+v", sg.Edges[1])
	}
}

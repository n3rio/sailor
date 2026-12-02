package index

import (
	"sort"

	"github.com/n3rio/sailor/internal/graph"
)

// ResolveImplements computes IMPLEMENTS edges between the given nodes using
// their MethodSet keys, so it works on nodes from different indexing runs
// (or read back from the store) without type-checker objects.
//
// A concrete type (KindType) implements an interface (KindInterface) when
// its MethodSet contains every key of the interface's MethodSet. Interfaces
// with an empty MethodSet (e.g. `any`, or ones the indexer could not
// describe) are skipped: everything would match them.
//
// The returned subgraph has the given owner and contains only edges; its
// endpoints are owned by package subgraphs, so graph.Subgraph.Validate's
// "edge anchored in the subgraph" rule does not apply to it. Edges are
// sorted for stable output.
func ResolveImplements(owner string, nodes []graph.Node) graph.Subgraph {
	type iface struct {
		id   string
		keys []string
	}
	var ifaces []iface
	var types []graph.Node
	for _, n := range nodes {
		switch n.Kind {
		case graph.KindInterface:
			if len(n.MethodSet) > 0 {
				ifaces = append(ifaces, iface{n.ID, n.MethodSet})
			}
		case graph.KindType:
			if len(n.MethodSet) > 0 {
				types = append(types, n)
			}
		}
	}

	out := graph.Subgraph{Owner: owner}
	for _, t := range types {
		have := make(map[string]bool, len(t.MethodSet))
		for _, k := range t.MethodSet {
			have[k] = true
		}
		for _, i := range ifaces {
			if len(i.keys) > len(have) {
				continue
			}
			ok := true
			for _, k := range i.keys {
				if !have[k] {
					ok = false
					break
				}
			}
			if ok {
				out.Edges = append(out.Edges, graph.Edge{
					Src: t.ID, Dst: i.id, Kind: graph.EdgeImplements,
					File: t.File, Line: t.Line, Owner: owner,
				})
			}
		}
	}
	sort.Slice(out.Edges, func(a, b int) bool {
		if out.Edges[a].Src != out.Edges[b].Src {
			return out.Edges[a].Src < out.Edges[b].Src
		}
		return out.Edges[a].Dst < out.Edges[b].Dst
	})
	return out
}

// Package rank computes symbol centrality (PageRank) over a code graph.
//
// A symbol is central when much production code depends on it. Credit
// flows along uses: a caller gives rank to what it calls, references and
// embeds. Two derived flows make Go's indirection count:
//
//   - interface dispatch: an interface method passes its rank on to the
//     same-named methods of the types that implement the interface, so an
//     implementation reached only through an interface is not ranked as
//     unused;
//   - membership: methods and fields pass a little rank to their type, so
//     a type with heavily used methods is itself central.
//
// Uses located in _test.go files are ignored: tests call everything, and
// counting them would make test-heavy code look central. Test functions
// themselves still get a rank (the minimum, from teleportation).
package rank

import (
	"math"
	"strings"

	"github.com/n3rio/sailor/internal/graph"
)

// Edge kinds Compute reads. Callers fetch exactly these from the store.
var EdgeKinds = []graph.EdgeKind{
	graph.EdgeCalls, graph.EdgeFuncValue, graph.EdgeReferences, graph.EdgeEmbeds,
	graph.EdgeImplements, graph.EdgeHasMethod,
}

// Weights of the flows; relative within a source node.
const (
	wCall      = 1.0 // CALLS, FUNC_VALUE
	wReference = 0.5 // REFERENCES
	wEmbed     = 0.5 // EMBEDS
	wDispatch  = 1.0 // interface method -> implementing method
	wMember    = 0.3 // method/field -> its type

	damping = 0.85
	tol     = 1e-9
	maxIter = 200
)

// Compute returns the PageRank of every symbol node (funcs, methods,
// types, interfaces, vars, consts, fields), scaled so the mean is 1.
// Non-symbol nodes and edges to unknown nodes are ignored.
func Compute(nodes []graph.Node, edges []graph.Edge) map[string]float64 {
	idx := map[string]int{}
	var ids []string
	for _, n := range nodes {
		if isSymbol(n.Kind) {
			if _, dup := idx[n.ID]; !dup {
				idx[n.ID] = len(ids)
				ids = append(ids, n.ID)
			}
		}
	}
	n := len(ids)
	if n == 0 {
		return map[string]float64{}
	}

	type arc struct {
		dst int
		w   float64
	}
	out := make([][]arc, n)
	add := func(src, dst string, w float64) {
		s, ok1 := idx[src]
		d, ok2 := idx[dst]
		if !ok1 || !ok2 || s == d {
			return
		}
		out[s] = append(out[s], arc{d, w})
	}

	ifaceMethods := map[string][]string{} // interface ID -> method names
	var impls [][2]string                 // (type, interface)
	for _, e := range edges {
		if isTestFile(e.File) {
			continue
		}
		switch e.Kind {
		case graph.EdgeCalls, graph.EdgeFuncValue:
			add(e.Src, e.Dst, wCall)
		case graph.EdgeReferences:
			add(e.Src, e.Dst, wReference)
		case graph.EdgeEmbeds:
			add(e.Src, e.Dst, wEmbed)
		case graph.EdgeHasMethod:
			if name, ok := strings.CutPrefix(e.Dst, e.Src+"."); ok {
				ifaceMethods[e.Src] = append(ifaceMethods[e.Src], name)
			}
		case graph.EdgeImplements:
			impls = append(impls, [2]string{e.Src, e.Dst})
		}
	}
	for _, ti := range impls {
		for _, m := range ifaceMethods[ti[1]] {
			add(ti[1]+"."+m, ti[0]+"."+m, wDispatch)
		}
	}
	for _, id := range ids {
		if p, err := graph.ParseSymbolID(id); err == nil && p.Type != "" {
			add(id, graph.SymbolID(p.ImportPath, p.Type), wMember)
		}
	}

	// Normalize out-weights.
	sum := make([]float64, n)
	for s, as := range out {
		for _, a := range as {
			sum[s] += a.w
		}
	}

	pr := make([]float64, n)
	next := make([]float64, n)
	for i := range pr {
		pr[i] = 1 / float64(n)
	}
	for iter := 0; iter < maxIter; iter++ {
		dangling := 0.0
		for i := range next {
			next[i] = 0
		}
		for s, as := range out {
			if sum[s] == 0 {
				dangling += pr[s]
				continue
			}
			share := damping * pr[s] / sum[s]
			for _, a := range as {
				next[a.dst] += share * a.w
			}
		}
		base := (1-damping)/float64(n) + damping*dangling/float64(n)
		diff := 0.0
		for i := range next {
			next[i] += base
			diff += math.Abs(next[i] - pr[i])
		}
		pr, next = next, pr
		if diff < tol {
			break
		}
	}

	res := make(map[string]float64, n)
	for i, id := range ids {
		res[id] = pr[i] * float64(n)
	}
	return res
}

func isSymbol(k graph.NodeKind) bool {
	switch k {
	case graph.KindFunc, graph.KindMethod, graph.KindType, graph.KindInterface,
		graph.KindVar, graph.KindConst, graph.KindField:
		return true
	}
	return false
}

func isTestFile(f string) bool { return strings.HasSuffix(f, "_test.go") }

package query

import (
	"context"
	"fmt"
	"sort"

	"github.com/n3rio/sailor/internal/graph"
)

// Hop is a symbol reached from the queried one.
type Hop struct {
	// Node is the reached symbol. Symbols outside the module (e.g.
	// fmt#Println) have only ID set.
	Node  graph.Node
	Depth int
	// Kind, File and Line describe the edge that first reached Node.
	Kind graph.EdgeKind
	File string
	Line int
	// Via is the interface method the call dispatches through, when the
	// caller calls an interface rather than the queried method directly.
	Via string
}

// Walk is the result of a traversal.
type Walk struct {
	From      graph.Node
	Hops      []Hop
	Truncated bool // limit reached
	// Tests counts test symbols reached but not listed (see
	// Engine.IncludeTests).
	Tests int
}

// DefaultLimit caps traversal results.
const DefaultLimit = 200

// Callers returns who calls q (or uses it as a function value), up to
// depth levels (<= 0 means 1). Calls through an interface the method's
// type implements count, with Via set.
func (e *Engine) Callers(ctx context.Context, q string, depth, limit int) (Walk, error) {
	return e.walk(ctx, q, false, callKinds, depth, limit, true)
}

// Callees returns what q calls (or uses as a function value), up to depth
// levels (<= 0 means 1).
func (e *Engine) Callees(ctx context.Context, q string, depth, limit int) (Walk, error) {
	return e.walk(ctx, q, true, callKinds, depth, limit, false)
}

var refKinds = []graph.EdgeKind{graph.EdgeCalls, graph.EdgeFuncValue, graph.EdgeReferences, graph.EdgeEmbeds}

// Refs returns every direct use of q: calls, function values, references
// and embeddings.
func (e *Engine) Refs(ctx context.Context, q string, limit int) (Walk, error) {
	return e.walk(ctx, q, false, refKinds, 1, limit, false)
}

// Impact returns everything that transitively depends on q: its callers,
// referrers and embedders, their dependents, and so on, including calls
// through interfaces. For a type, uses of its methods count as uses of it.
func (e *Engine) Impact(ctx context.Context, q string, limit int) (Walk, error) {
	return e.walk(ctx, q, false, refKinds, 1<<30, limit, true)
}

// Implementers returns the types implementing interface q.
func (e *Engine) Implementers(ctx context.Context, q string) (Walk, error) {
	n, err := e.one(ctx, q)
	if err != nil {
		return Walk{}, err
	}
	if n.Kind != graph.KindInterface {
		return Walk{}, fmt.Errorf("%s is a %s, not an interface", n.ID, n.Kind)
	}
	return e.walkFrom(ctx, n, false, []graph.EdgeKind{graph.EdgeImplements}, 1, 0, false)
}

// Interfaces returns the interfaces type q implements.
func (e *Engine) Interfaces(ctx context.Context, q string) (Walk, error) {
	n, err := e.one(ctx, q)
	if err != nil {
		return Walk{}, err
	}
	if n.Kind != graph.KindType {
		return Walk{}, fmt.Errorf("%s is a %s, not a concrete type", n.ID, n.Kind)
	}
	return e.walkFrom(ctx, n, true, []graph.EdgeKind{graph.EdgeImplements}, 1, 0, false)
}

func (e *Engine) walk(ctx context.Context, q string, outgoing bool, kinds []graph.EdgeKind, depth, limit int, dispatch bool) (Walk, error) {
	n, err := e.one(ctx, q)
	if err != nil {
		return Walk{}, err
	}
	return e.walkFrom(ctx, n, outgoing, kinds, depth, limit, dispatch)
}

// walkFrom is a breadth-first traversal from start. When dispatch is set
// (incoming walks only), a method also stands for the interface methods
// it implements, and a type for its methods.
func (e *Engine) walkFrom(ctx context.Context, start graph.Node, outgoing bool, kinds []graph.EdgeKind, depth, limit int, dispatch bool) (Walk, error) {
	if depth <= 0 {
		depth = 1
	}
	if limit <= 0 {
		limit = DefaultLimit
	}
	w := Walk{From: start}
	hideTests := !e.IncludeTests && !isTest(start)
	seen := map[string]bool{start.ID: true}
	frontier := []string{start.ID}
	// via maps an ID standing in for a frontier symbol (an interface
	// method, or a member of a type) to the Via label of hops through it.
	for d := 1; d <= depth && len(frontier) > 0; d++ {
		targets := frontier
		via := map[string]string{}
		if dispatch && !outgoing {
			extra, err := e.standIns(ctx, frontier, d == 1 && (start.Kind == graph.KindType || start.Kind == graph.KindInterface))
			if err != nil {
				return Walk{}, err
			}
			for id, label := range extra {
				if !seen[id] {
					targets = append(targets, id)
					via[id] = label
				}
			}
		}
		edges, err := e.st.EdgesOf(ctx, e.root, targets, outgoing, kinds...)
		if err != nil {
			return Walk{}, err
		}
		sort.SliceStable(edges, func(i, j int) bool {
			a, b := edges[i], edges[j]
			if a.File != b.File {
				return a.File < b.File
			}
			return a.Line < b.Line
		})
		var next []string
		var hops []Hop
		for _, ed := range edges {
			other, through := ed.Src, ed.Dst
			if outgoing {
				other, through = ed.Dst, ed.Src
			}
			if seen[other] {
				continue
			}
			seen[other] = true
			hops = append(hops, Hop{Node: graph.Node{ID: other}, Depth: d, Kind: ed.Kind,
				File: ed.File, Line: ed.Line, Via: viaLabel(via, through)})
			next = append(next, other)
		}
		ids := make([]string, len(hops))
		for i, h := range hops {
			ids[i] = h.Node.ID
		}
		nodes, err := e.st.NodesByID(ctx, e.root, ids)
		if err != nil {
			return Walk{}, err
		}
		for i := range hops {
			if n, ok := nodes[hops[i].Node.ID]; ok {
				hops[i].Node = n
			}
		}
		sortHops(hops)
		for _, h := range hops {
			if hideTests && isTest(h.Node) {
				w.Tests++
				continue
			}
			if len(w.Hops) == limit {
				w.Truncated = true
				return w, nil
			}
			w.Hops = append(w.Hops, h)
		}
		frontier = next
	}
	return w, nil
}

func viaLabel(via map[string]string, through string) string {
	if l, ok := via[through]; ok {
		return l
	}
	return ""
}

// standIns returns, for frontier symbols, the IDs whose uses also count as
// uses of them: the interface methods a method implements and, when
// members is set (the walk starts at a type or interface), the type's
// methods. Values are Via labels.
func (e *Engine) standIns(ctx context.Context, frontier []string, members bool) (map[string]string, error) {
	out := map[string]string{}
	if members {
		hm, err := e.st.EdgesOf(ctx, e.root, frontier, true, graph.EdgeHasMethod)
		if err != nil {
			return nil, err
		}
		for _, ed := range hm {
			out[ed.Dst] = ed.Dst
		}
	}
	// method T.m -> interfaces I implemented by T -> I.m
	byType := map[string][]string{} // type ID -> method names
	for _, id := range append(frontier, keys(out)...) {
		p, err := graph.ParseSymbolID(id)
		if err != nil || p.Type == "" {
			continue
		}
		t := graph.SymbolID(p.ImportPath, p.Type)
		byType[t] = append(byType[t], p.Name)
	}
	if len(byType) == 0 {
		return out, nil
	}
	impl, err := e.st.EdgesOf(ctx, e.root, keys(byType), true, graph.EdgeImplements)
	if err != nil {
		return nil, err
	}
	var cand []string
	for _, ed := range impl {
		for _, m := range byType[ed.Src] {
			cand = append(cand, ed.Dst+"."+m)
		}
	}
	exist, err := e.st.NodesByID(ctx, e.root, cand)
	if err != nil {
		return nil, err
	}
	for id := range exist {
		out[id] = id
	}
	return out, nil
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// sortHops orders one level: production before tests, then rank, then ID.
func sortHops(h []Hop) {
	sort.SliceStable(h, func(i, j int) bool {
		a, b := h[i].Node, h[j].Node
		if ta, tb := isTest(a), isTest(b); ta != tb {
			return !ta
		}
		if a.Rank != b.Rank {
			return a.Rank > b.Rank
		}
		return a.ID < b.ID
	})
}

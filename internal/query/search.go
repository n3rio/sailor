package query

import (
	"context"
	"math"
	"sort"
	"strings"

	"github.com/n3rio/sailor/internal/graph"
	"github.com/n3rio/sailor/internal/store"
)

// SearchOptions tunes Search.
type SearchOptions struct {
	// Limit is the number of results; <= 0 means 10.
	Limit int
	// Neighbors is how many top callers and callees each result carries;
	// < 0 means none, 0 means 3.
	Neighbors int
}

// Result is one search hit with its immediate context.
type Result struct {
	Node    graph.Node
	Score   float64
	Callers []Site
	Callees []Site
	// Methods are a type's most central methods (types and interfaces only).
	Methods []Site
}

// Site is a related symbol and where the relationship occurs.
type Site struct {
	ID   string
	Kind graph.NodeKind
	File string // site of the call (for Methods: the declaration)
	Line int
	Rank float64
	// Via is the interface method a caller calls, when it reaches the
	// result through an interface.
	Via string
}

// Ranking constants. Relevance (bm25) is multiplied by these factors.
var (
	// columnWeights: a match in the name says much more than one in the
	// package path, which every symbol of the package shares.
	columnWeights = store.ColumnWeights{Name: 10, Signature: 3, Doc: 2, Package: 0.5, Literals: 1}
	kindWeight    = map[graph.NodeKind]float64{
		graph.KindFunc: 1, graph.KindMethod: 1, graph.KindType: 1, graph.KindInterface: 1,
		graph.KindVar: 0.7, graph.KindConst: 0.7, graph.KindField: 0.5, graph.KindPackage: 0.5,
	}
)

const (
	candidates  = 500  // FTS hits re-ranked
	phraseBonus = 1.3  // query words appear in order in the symbol's own name
	testPenalty = 0.2  // symbols in _test.go files, unless the query is about tests
	rankWeight  = 0.25 // strength of centrality: factor 1 + rankWeight*ln(1+rank)
)

// Search finds the symbols best matching free text. Full-text relevance
// is combined with how many query words appear in the symbol's name, the
// symbol's centrality and kind; tests are down-weighted unless the query
// mentions tests. File and module nodes are never returned.
func (e *Engine) Search(ctx context.Context, text string, opts SearchOptions) ([]Result, error) {
	if opts.Limit <= 0 {
		opts.Limit = 10
	}
	if opts.Neighbors == 0 {
		opts.Neighbors = 3
	}
	match := store.MatchExpr(text)
	if match == "" {
		return nil, nil
	}
	hits, err := e.st.SearchFTSWeighted(ctx, e.root, match, candidates, columnWeights,
		graph.KindFile, graph.KindModule)
	if err != nil {
		return nil, err
	}
	words := queryWords(text)
	aboutTests := false
	for _, w := range words {
		if w == "test" || w == "tests" || w == "testing" {
			aboutTests = true
		}
	}

	var res []Result
	for _, h := range hits {
		kw, ok := kindWeight[h.Node.Kind]
		if !ok {
			continue // file, module
		}
		s := -h.Score * kw
		if isTest(h.Node) && !aboutTests {
			s *= testPenalty
		}
		cov, phrase := nameMatch(words, h.Node)
		s *= 0.5 + cov
		if phrase {
			s *= phraseBonus
		}
		s *= 1 + rankWeight*math.Log1p(h.Node.Rank)
		res = append(res, Result{Node: h.Node, Score: s})
	}
	sort.SliceStable(res, func(i, j int) bool {
		if res[i].Score != res[j].Score {
			return res[i].Score > res[j].Score
		}
		return res[i].Node.ID < res[j].Node.ID
	})
	if len(res) > opts.Limit {
		res = res[:opts.Limit]
	}
	if opts.Neighbors > 0 {
		if err := e.addNeighbors(ctx, res, opts.Neighbors); err != nil {
			return nil, err
		}
	}
	return res, nil
}

var callKinds = []graph.EdgeKind{graph.EdgeCalls, graph.EdgeFuncValue}

// addNeighbors fills the top n callers, callees and (for types) methods
// of each result. Callers include calls through the interface methods a
// result implements, with Via set.
func (e *Engine) addNeighbors(ctx context.Context, res []Result, n int) error {
	if len(res) == 0 {
		return nil
	}
	ids := make([]string, len(res))
	for i, r := range res {
		ids[i] = r.Node.ID
	}
	// standFor maps an interface method to the results it dispatches to.
	standFor := map[string][]string{}
	for _, r := range res {
		if r.Node.Kind != graph.KindMethod {
			continue
		}
		si, err := e.standIns(ctx, []string{r.Node.ID}, false)
		if err != nil {
			return err
		}
		for id := range si {
			standFor[id] = append(standFor[id], r.Node.ID)
		}
	}
	in, err := e.st.EdgesOf(ctx, e.root, append(ids, keys(standFor)...), false, callKinds...)
	if err != nil {
		return err
	}
	out, err := e.st.EdgesOf(ctx, e.root, ids, true, callKinds...)
	if err != nil {
		return err
	}
	hm, err := e.st.EdgesOf(ctx, e.root, ids, true, graph.EdgeHasMethod)
	if err != nil {
		return err
	}
	var other []string
	for _, ed := range in {
		other = append(other, ed.Src)
	}
	for _, ed := range out {
		other = append(other, ed.Dst)
	}
	for _, ed := range hm {
		other = append(other, ed.Dst)
	}
	nodes, err := e.st.NodesByID(ctx, e.root, dedup(other))
	if err != nil {
		return err
	}

	// Direct calls first, so a caller that also calls through an
	// interface keeps its direct site.
	var direct, dispatched []graph.Edge
	for _, ed := range in {
		if _, ok := standFor[ed.Dst]; ok {
			dispatched = append(dispatched, ed)
		} else {
			direct = append(direct, ed)
		}
	}
	callers := sites(direct, nodes, func(ed graph.Edge) (string, string) { return ed.Dst, ed.Src })
	seen := map[[2]string]bool{}
	for key, ss := range callers {
		for _, s := range ss {
			seen[[2]string{key, s.ID}] = true
		}
	}
	for _, ed := range dispatched {
		for _, key := range standFor[ed.Dst] {
			if seen[[2]string{key, ed.Src}] {
				continue
			}
			seen[[2]string{key, ed.Src}] = true
			s := Site{ID: ed.Src, File: ed.File, Line: ed.Line, Via: ed.Dst}
			if nd, ok := nodes[ed.Src]; ok {
				s.Kind, s.Rank = nd.Kind, nd.Rank
			}
			callers[key] = append(callers[key], s)
		}
	}
	callees := sites(out, nodes, func(ed graph.Edge) (string, string) { return ed.Src, ed.Dst })
	methods := map[string][]Site{}
	for _, ed := range hm {
		nd, ok := nodes[ed.Dst]
		if !ok {
			continue
		}
		methods[ed.Src] = append(methods[ed.Src], Site{ID: nd.ID, Kind: nd.Kind, File: nd.File, Line: nd.Line, Rank: nd.Rank})
	}
	for i := range res {
		res[i].Callers = top(callers[res[i].Node.ID], n)
		res[i].Callees = top(callees[res[i].Node.ID], n)
		res[i].Methods = topMethods(methods[res[i].Node.ID], nodes, n)
	}
	return nil
}

// sites groups edges by the result they belong to (key) into Sites for
// the other end, one per distinct symbol (first site kept).
func sites(edges []graph.Edge, nodes map[string]graph.Node, ends func(graph.Edge) (key, other string)) map[string][]Site {
	out := map[string][]Site{}
	seen := map[[2]string]bool{}
	for _, ed := range edges {
		key, other := ends(ed)
		if seen[[2]string{key, other}] {
			continue
		}
		seen[[2]string{key, other}] = true
		s := Site{ID: other, File: ed.File, Line: ed.Line}
		if n, ok := nodes[other]; ok {
			s.Kind, s.Rank = n.Kind, n.Rank
		}
		out[key] = append(out[key], s)
	}
	return out
}

// top returns the n best sites: production before tests, then by rank.
func top(s []Site, n int) []Site {
	sort.SliceStable(s, func(i, j int) bool {
		ti, tj := strings.HasSuffix(s[i].File, "_test.go"), strings.HasSuffix(s[j].File, "_test.go")
		if ti != tj {
			return !ti
		}
		if s[i].Rank != s[j].Rank {
			return s[i].Rank > s[j].Rank
		}
		return s[i].ID < s[j].ID
	})
	if len(s) > n {
		s = s[:n]
	}
	return s
}

// topMethods returns a type's n best methods: exported (its API) before
// unexported helpers, then as top orders them. Helpers would otherwise
// lead, since the type's own methods calling them raises their rank.
func topMethods(s []Site, nodes map[string]graph.Node, n int) []Site {
	s = top(s, len(s))
	sort.SliceStable(s, func(i, j int) bool { return nodes[s[i].ID].Exported && !nodes[s[j].ID].Exported })
	if len(s) > n {
		s = s[:n]
	}
	return s
}

// queryWords splits text into lowercase words, including the parts of
// identifiers ("HandleStoreDelete" -> handlestoredelete, handle, store,
// delete).
func queryWords(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, f := range strings.FieldsFunc(text, func(r rune) bool {
		return !(r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r > 127)
	}) {
		parts := store.SplitIdent(f)
		if len(parts) <= 1 {
			parts = []string{f}
		}
		for _, p := range parts {
			p = strings.ToLower(p)
			if len(p) >= 2 && !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return out
}

// nameMatch scores how well the symbol's name covers the query words: a
// word in the symbol's own name counts 1 (stemMatch if only its stem
// matches), a word only in its type's name (for members) counts half that;
// the result is the mean over query words. phrase reports whether all query words
// (at least two) appear in order and adjacent in the own name, as "store
// delete" does in HandleStoreDelete.
func nameMatch(words []string, n graph.Node) (cov float64, phrase bool) {
	if len(words) == 0 {
		return 0, false
	}
	own := lowerWords(n.Name)
	var outer []string
	if p, err := graph.ParseSymbolID(n.ID); err == nil && p.Type != "" {
		outer = lowerWords(p.Type)
	}
	if n.Kind == graph.KindPackage {
		own = lowerWords(n.Package[strings.LastIndexByte(n.Package, '/')+1:])
	}
	sum := 0.0
	for _, w := range words {
		if m := matchIn(own, w); m > 0 {
			sum += m
		} else {
			sum += 0.5 * matchIn(outer, w)
		}
	}
	return sum / float64(len(words)), len(words) >= 2 && inOrder(own, words)
}

// stemMatch is the credit for a word matched only through its stem
// ("deletion" for "delete"): less than the exact word the user typed.
const stemMatch = 0.8

// matchIn returns 1 if w is in list, stemMatch if a word sharing its stem
// is, else 0.
func matchIn(list []string, w string) float64 {
	best := 0.0
	for _, x := range list {
		if x == w {
			return 1
		}
		if similar(w, x) {
			best = stemMatch
		}
	}
	return best
}

func lowerWords(s string) []string {
	ws := store.SplitIdent(s)
	for i := range ws {
		ws[i] = strings.ToLower(ws[i])
	}
	return ws
}

// inOrder reports whether words occur consecutively in name.
func inOrder(name, words []string) bool {
	for i := 0; i+len(words) <= len(name); i++ {
		ok := true
		for j, w := range words {
			if !similar(w, name[i+j]) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// similar matches words sharing a stem: "deleting"/"delete",
// "stores"/"store", "retries"/"retry".
func similar(a, b string) bool {
	if a == b {
		return true
	}
	short := min(len(a), len(b))
	if short < 3 {
		return false
	}
	p := 0
	for p < short && a[p] == b[p] {
		p++
	}
	return p == short || (p >= 4 && float64(p) >= 0.75*float64(short))
}

func dedup(s []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range s {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

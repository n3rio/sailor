// Package query answers questions about one indexed module root: concept
// search, symbol lookup, call and reference navigation, interface
// satisfaction, change impact, package dependencies, and a ranked
// overview (repomap). It reads only through the store, so it works the
// same in the daemon and against a read-only database.
package query

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/n3rio/sailor/internal/graph"
	"github.com/n3rio/sailor/internal/store"
)

// Engine queries one root.
type Engine struct {
	st   *store.Store
	root string
	// IncludeTests makes traversals list symbols declared in _test.go
	// files. By default they are only counted (Walk.Tests), unless the
	// traversal starts at a test.
	IncludeTests bool
}

// New returns an engine over root in st.
func New(st *store.Store, root string) *Engine { return &Engine{st: st, root: root} }

// Module returns the module path of the root, or "" if it is not indexed.
func (e *Engine) Module(ctx context.Context) (string, error) {
	r, _, err := e.st.Root(ctx, e.root)
	return r.Module, err
}

// ErrNotFound means no symbol matched.
var ErrNotFound = errors.New("no such symbol")

// Symbol resolves q to nodes. q is a full ID ("pkg#Name", "pkg#Type.Member",
// "pkg:path"), a qualified name ("Type.Member" or "pkgname.Name"), or a
// bare name. Several nodes are returned when a name is ambiguous, most
// central first.
func (e *Engine) Symbol(ctx context.Context, q string) ([]graph.Node, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, fmt.Errorf("%w: empty query", ErrNotFound)
	}
	if strings.Contains(q, "#") || strings.HasPrefix(q, "pkg:") || strings.HasPrefix(q, "file:") || strings.HasPrefix(q, "mod:") {
		n, ok, err := e.st.Node(ctx, e.root, q)
		if err != nil {
			return nil, err
		}
		if !ok {
			// A module-relative ID as printed by the formatters.
			if mod, err := e.Module(ctx); err == nil && mod != "" {
				if full := expandID(q, mod); full != q {
					n, ok, err = e.st.Node(ctx, e.root, full)
					if err != nil {
						return nil, err
					}
				}
			}
		}
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, q)
		}
		return []graph.Node{n}, nil
	}
	qual, name := "", q
	if i := strings.LastIndexByte(q, '.'); i > 0 && i < len(q)-1 {
		qual, name = q[:i], q[i+1:]
	}
	nodes, err := e.st.NodesByName(ctx, e.root, name, 200)
	if err != nil {
		return nil, err
	}
	if qual != "" {
		var keep []graph.Node
		for _, n := range nodes {
			p, err := graph.ParseSymbolID(n.ID)
			if err != nil {
				continue
			}
			pkgName := p.ImportPath[strings.LastIndexByte(p.ImportPath, '/')+1:]
			if p.Type == qual || (p.Type == "" && pkgName == qual) {
				keep = append(keep, n)
			}
		}
		nodes = keep
	}
	if len(nodes) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, q)
	}
	return nodes, nil
}

// expandID is the inverse of ShortID.
func expandID(id, mod string) string {
	for _, p := range []string{"pkg:", "file:", ""} {
		if rest, ok := strings.CutPrefix(id, p); ok && (p != "" || !strings.Contains(id, ":")) {
			if strings.HasPrefix(rest, "#") {
				return p + mod + rest
			}
			if !strings.HasPrefix(rest, mod) {
				return p + mod + "/" + rest
			}
			return id
		}
	}
	return id
}

// one resolves q to exactly one node, failing on ambiguity with the
// candidates listed.
func (e *Engine) one(ctx context.Context, q string) (graph.Node, error) {
	nodes, err := e.Symbol(ctx, q)
	if err != nil {
		return graph.Node{}, err
	}
	if len(nodes) > 1 {
		var ids []string
		for i, n := range nodes {
			if i == 10 {
				ids = append(ids, fmt.Sprintf("... %d more", len(nodes)-10))
				break
			}
			ids = append(ids, n.ID)
		}
		return graph.Node{}, &AmbiguousError{Query: q, Candidates: ids}
	}
	return nodes[0], nil
}

// AmbiguousError lists the symbols a name could mean.
type AmbiguousError struct {
	Query      string
	Candidates []string
}

func (a *AmbiguousError) Error() string {
	return fmt.Sprintf("%q is ambiguous; use one of: %s", a.Query, strings.Join(a.Candidates, ", "))
}

// isTest reports whether n is declared in a _test.go file.
func isTest(n graph.Node) bool { return strings.HasSuffix(n.File, "_test.go") }

// byRank sorts nodes by production code first, then rank, then ID.
func byRank(nodes []graph.Node) {
	sort.SliceStable(nodes, func(i, j int) bool {
		a, b := nodes[i], nodes[j]
		if ta, tb := isTest(a), isTest(b); ta != tb {
			return !ta
		}
		if a.Rank != b.Rank {
			return a.Rank > b.Rank
		}
		return a.ID < b.ID
	})
}

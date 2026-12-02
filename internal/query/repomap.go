package query

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/n3rio/sailor/internal/graph"
)

// RepomapOptions tunes Repomap.
type RepomapOptions struct {
	// Budget is the approximate size of the output in tokens (1 token ~ 4
	// bytes); <= 0 means 2000.
	Budget int
	// Prefix limits the map to packages whose import path, or path
	// relative to the module, starts with it.
	Prefix string
}

// Repomap renders a ranked overview of the module: the most central
// exported funcs, methods and types, grouped by package with each
// package's doc line, cut to fit the budget. Symbols are chosen globally
// by rank, so a small budget shows only the core of the module.
func (e *Engine) Repomap(ctx context.Context, opts RepomapOptions) (string, error) {
	if opts.Budget <= 0 {
		opts.Budget = 2000
	}
	r, ok, err := e.st.Root(ctx, e.root)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("%w: root %s is not indexed", ErrNotFound, e.root)
	}
	mod := r.Module
	inScope := func(pkg string) bool {
		if opts.Prefix == "" {
			return true
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(pkg, mod), "/")
		return strings.HasPrefix(pkg, opts.Prefix) || strings.HasPrefix(rel, opts.Prefix)
	}

	pkgNodes, err := e.st.NodesByKind(ctx, e.root, graph.KindPackage)
	if err != nil {
		return "", err
	}
	docs := map[string]string{}
	for _, p := range pkgNodes {
		docs[p.Package] = firstLine(p.Doc)
	}
	syms, err := e.st.NodesByKind(ctx, e.root, graph.KindFunc, graph.KindMethod, graph.KindType, graph.KindInterface)
	if err != nil {
		return "", err
	}
	var pool []graph.Node
	for _, n := range syms {
		if n.Exported && !isTest(n) && inScope(n.Package) {
			pool = append(pool, n)
		}
	}
	byRank(pool)

	budget := opts.Budget * 4 // bytes
	used := len(header(mod, opts.Prefix))
	chosen := map[string][]graph.Node{}
	score := map[string]float64{}
	misses := 0
	for _, n := range pool {
		cost := len(symLine(n))
		if _, ok := chosen[n.Package]; !ok {
			cost += len(pkgLine(n.Package, mod, docs[n.Package]))
		}
		if used+cost > budget {
			if misses++; misses > 50 {
				break
			}
			continue
		}
		used += cost
		chosen[n.Package] = append(chosen[n.Package], n)
		score[n.Package] += n.Rank
	}

	order := keys(chosen)
	sort.SliceStable(order, func(i, j int) bool { return score[order[i]] > score[order[j]] })
	var b strings.Builder
	b.WriteString(header(mod, opts.Prefix))
	for _, p := range order {
		b.WriteString(pkgLine(p, mod, docs[p]))
		for _, n := range chosen[p] {
			b.WriteString(symLine(n))
		}
	}
	return b.String(), nil
}

func header(mod, prefix string) string {
	if prefix != "" {
		return fmt.Sprintf("module %s (packages under %s), most central symbols first\n", mod, prefix)
	}
	return fmt.Sprintf("module %s, most central symbols first\n", mod)
}

func pkgLine(pkg, mod, doc string) string {
	rel := strings.TrimPrefix(strings.TrimPrefix(pkg, mod), "/")
	if rel == "" {
		rel = "."
	}
	if doc != "" {
		return fmt.Sprintf("\n%s  // %s\n", rel, doc)
	}
	return fmt.Sprintf("\n%s\n", rel)
}

func symLine(n graph.Node) string {
	sig := n.Signature
	if sig == "" {
		sig = string(n.Kind) + " " + n.Name
	}
	return fmt.Sprintf("  %s  %s:%d\n", sig, n.File, n.Line)
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

// Package golang indexes Go modules with go list and go/types, producing
// compiler-accurate subgraphs: every reference is resolved to the object
// the type checker says it denotes, never matched by name.
package golang

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"

	"golang.org/x/mod/modfile"

	"github.com/n3rio/sailor/internal/graph"
	"github.com/n3rio/sailor/internal/index"
)

// Indexer is the Go implementation of index.Indexer.
type Indexer struct {
	// Env is the environment for the go command. Nil means the current
	// process environment.
	Env []string
}

var _ index.Indexer = (*Indexer)(nil)

// New returns a Go indexer using the process environment.
func New() *Indexer { return &Indexer{} }

// Index implements index.Indexer.
func (ix *Indexer) Index(ctx context.Context, root string, opts index.Options) (*index.Result, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve root %s: %w", root, err)
	}
	modData, err := os.ReadFile(filepath.Join(absRoot, "go.mod"))
	if err != nil {
		return nil, fmt.Errorf("read go.mod: %w", err)
	}
	modPath := modfile.ModulePath(modData)
	if modPath == "" {
		return nil, fmt.Errorf("go.mod in %s has no module path", absRoot)
	}

	selected, diags, err := ix.load(ctx, absRoot, modPath, opts.Patterns, opts.IncludeTests)
	if err != nil {
		return nil, fmt.Errorf("load packages in %s: %w", absRoot, err)
	}

	res := &index.Result{
		ModulePath: modPath,
		Root:       absRoot,
		Module: graph.Subgraph{
			Owner: index.ModuleOwner(modPath),
			Nodes: []graph.Node{{
				ID: graph.ModuleID(modPath), Kind: graph.KindModule,
				Name: modPath, Owner: index.ModuleOwner(modPath),
			}},
		},
	}

	res.Diagnostics = diags

	out := make([]index.Package, len(selected))
	pkgDiags := make([][]index.Diagnostic, len(selected))
	var wg sync.WaitGroup
	sem := make(chan struct{}, runtime.GOMAXPROCS(0))
	for i, p := range selected {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			b := newBuilder(p, absRoot, modPath, opts)
			out[i] = b.build()
			pkgDiags[i] = b.diags
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	for _, d := range pkgDiags {
		res.Diagnostics = append(res.Diagnostics, d...)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ImportPath < out[b].ImportPath })
	res.Packages = out
	sort.SliceStable(res.Diagnostics, func(a, b int) bool {
		if res.Diagnostics[a].Package != res.Diagnostics[b].Package {
			return res.Diagnostics[a].Package < res.Diagnostics[b].Package
		}
		return res.Diagnostics[a].Pos < res.Diagnostics[b].Pos
	})
	if len(out) == 0 && len(res.Diagnostics) == 0 {
		return nil, errors.New("no packages found")
	}
	return res, nil
}

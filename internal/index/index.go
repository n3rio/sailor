// Package index defines the contract between the daemon and language
// indexers. An indexer turns a module on disk into per-package subgraphs
// plus the metadata the daemon needs for incremental updates.
package index

import (
	"context"

	"github.com/n3rio/sailor/internal/graph"
)

// Options control a single indexing run.
type Options struct {
	// Patterns restricts the run to these packages (import paths or
	// go-style patterns such as "./internal/..."). Empty means the whole
	// module ("./...").
	Patterns []string
	// IncludeTests indexes _test.go files: in-package tests are merged into
	// their package, external tests (package foo_test) become their own
	// package.
	IncludeTests bool
	// StringLiterals records string literals from declaration bodies on
	// each symbol node, for full-text search.
	StringLiterals bool
}

// Indexer indexes one module root.
type Indexer interface {
	// Index loads and indexes the module at root. It returns an error only
	// when nothing useful could be produced (e.g. root is not a module);
	// per-package problems such as type errors are reported in
	// Result.Diagnostics alongside a partial graph.
	Index(ctx context.Context, root string, opts Options) (*Result, error)
}

// Result is the output of one indexing run.
type Result struct {
	// ModulePath is the main module's path.
	ModulePath string
	// Root is the absolute module root directory.
	Root string
	// Module is the subgraph owning the module node (owner ModuleOwner).
	Module graph.Subgraph
	// Packages holds one entry per indexed package, sorted by import path.
	Packages []Package
	// Diagnostics are non-fatal problems found while indexing.
	Diagnostics []Diagnostic
}

// Package is one indexed package: its subgraph plus the metadata needed to
// route file changes and decide what else must be reindexed.
type Package struct {
	ImportPath string
	// Dir is the absolute package directory.
	Dir string
	// Files are absolute paths of the source files indexed for this package.
	Files []string
	// Imports are the import paths this package imports, sorted.
	Imports []string
	// APIHash fingerprints the package's exported API. When a reindex
	// leaves it unchanged, dependents do not need reindexing.
	APIHash string
	// Graph is the package's subgraph (owner = ImportPath).
	Graph graph.Subgraph
}

// Diagnostic is a non-fatal indexing problem.
type Diagnostic struct {
	Package string `json:"package"`
	Pos     string `json:"pos,omitempty"` // file:line:col, if known
	Kind    string `json:"kind"`          // "list", "parse", "type", "unknown"
	Message string `json:"message"`
}

// ModuleOwner returns the owner key of a module's own subgraph.
func ModuleOwner(modulePath string) string { return graph.ModuleID(modulePath) }

package query

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// PackageDeps is a package's place in the module's import graph.
type PackageDeps struct {
	Path string
	// Imports are the packages it imports (module and external), sorted.
	Imports []string
	// ImportedBy are the module packages importing it, sorted. External
	// test packages (path_test) are included.
	ImportedBy []string
}

// Packages resolves q (an import path, "pkg:<path>", a module-relative
// path like "internal/workers", or a unique last element) and returns its
// imports and importers.
func (e *Engine) Packages(ctx context.Context, q string) (PackageDeps, error) {
	owners, err := e.st.Owners(ctx, e.root)
	if err != nil {
		return PackageDeps{}, err
	}
	var pkgs []string
	imports := map[string][]string{}
	for _, o := range owners {
		if strings.Contains(o.Owner, ":") { // mod:, impl:
			continue
		}
		pkgs = append(pkgs, o.Owner)
		imports[o.Owner] = o.Imports
	}
	path, err := resolvePackage(strings.TrimPrefix(strings.TrimSpace(q), "pkg:"), pkgs)
	if err != nil {
		return PackageDeps{}, err
	}
	d := PackageDeps{Path: path, Imports: slices.Clone(imports[path])}
	sort.Strings(d.Imports)
	for _, p := range pkgs {
		if p != path && slices.Contains(imports[p], path) {
			d.ImportedBy = append(d.ImportedBy, p)
		}
	}
	sort.Strings(d.ImportedBy)
	return d, nil
}

func resolvePackage(q string, pkgs []string) (string, error) {
	if q == "" {
		return "", fmt.Errorf("%w: empty package", ErrNotFound)
	}
	if slices.Contains(pkgs, q) {
		return q, nil
	}
	var cand []string
	for _, p := range pkgs {
		if strings.HasSuffix(p, "/"+q) {
			cand = append(cand, p)
		}
	}
	switch len(cand) {
	case 0:
		return "", fmt.Errorf("%w: package %s", ErrNotFound, q)
	case 1:
		return cand[0], nil
	}
	sort.Strings(cand)
	return "", &AmbiguousError{Query: q, Candidates: cand}
}

package golang

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"

	"golang.org/x/tools/go/gcexportdata"
	"golang.org/x/tools/go/packages"

	"github.com/n3rio/sailor/internal/index"
)

// The loader replaces packages.Load. go/packages without NeedDeps asks
// `go list -export` for export data of every package it returns, which
// compiles the packages being indexed (and their test variants) even
// though they are then type-checked from source anyway. On a real module
// that compile is most of an incremental update.
//
// Instead:
//  1. One `go list` without -export lists every module package (the
//     import graph) and marks which ones the patterns match (Match).
//  2. The packages to type-check from source are the matched ones, their
//     external test packages, and every module package they transitively
//     import (those without function bodies). Module packages are edited
//     under the daemon, so their export data is often not in the build
//     cache, and producing it means compiling them. Checking them from
//     source also means no export data ever refers to a package
//     type-checked here.
//  3. One `go list -export` fetches export data only for the direct
//     imports outside the module. They do not change while the daemon
//     runs, so they come straight from the build cache.
//  4. The set is type-checked in dependency order, in parallel.
//
// A matched package with tests is checked once, with its _test.go files
// (a superset of its API), and that variant is what its importers and
// its external test package see. Go forbids test imports that lead back
// to the package, so this never creates a cycle in valid code.

// listPkg is the subset of `go list -json` output the loader reads.
type listPkg struct {
	ImportPath   string
	Name         string
	Dir          string
	Match        []string
	GoFiles      []string
	CgoFiles     []string
	TestGoFiles  []string
	XTestGoFiles []string
	Imports      []string
	TestImports  []string
	XTestImports []string
	ImportMap    map[string]string
	Module       *struct{ Path, GoVersion string }
	Error        *struct{ Pos, Err string }
	Export       string
}

const listFields = "ImportPath,Name,Dir,Match,GoFiles,CgoFiles,TestGoFiles,XTestGoFiles," +
	"Imports,TestImports,XTestImports,ImportMap,Module,Error"

// unit is one package to type-check from source.
type unit struct {
	path    string // types.Package path
	id      string
	lp      *listPkg
	files   []string // absolute
	imports []string // resolved import paths
	emit    bool     // indexed (vs. only needed by an emitted unit)
	xtest   bool

	done  chan struct{}
	types *types.Package
	pkg   *packages.Package
	diags []index.Diagnostic
}

// load lists, parses and type-checks the packages matched by patterns in
// the module at root.
func (ix *Indexer) load(ctx context.Context, root, modPath string, patterns []string, tests bool) ([]*packages.Package, []index.Diagnostic, error) {
	listed, err := ix.goList(ctx, root, append([]string{"-json=" + listFields, "./..."}, patterns...))
	if err != nil {
		return nil, nil, err
	}

	var diags []index.Diagnostic
	mod := map[string]*listPkg{}
	var matched []*listPkg
	for _, p := range listed {
		if p.Module != nil && p.Module.Path != modPath {
			continue
		}
		if p.Module != nil {
			mod[p.ImportPath] = p
		}
		if !matches(p, patterns) {
			continue
		}
		if p.Error != nil {
			diags = append(diags, index.Diagnostic{
				Package: p.ImportPath, Pos: p.Error.Pos, Kind: "list", Message: p.Error.Err,
			})
		}
		if p.Module != nil && len(p.GoFiles)+len(p.CgoFiles)+len(p.TestGoFiles)+len(p.XTestGoFiles) > 0 {
			matched = append(matched, p)
		}
	}

	units := plan(mod, matched, tests)
	external := externalImports(units)
	fset := token.NewFileSet()
	imported, importErrs, err := ix.importExport(ctx, root, fset, external)
	if err != nil {
		return nil, nil, err
	}
	checkUnits(ctx, fset, units, imported, importErrs, modPath)
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	var out []*packages.Package
	for _, u := range units {
		if !u.emit {
			continue
		}
		diags = append(diags, u.diags...)
		if u.pkg != nil && len(u.pkg.Syntax) > 0 {
			out = append(out, u.pkg)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].PkgPath < out[b].PkgPath })
	return out, diags, nil
}

// matches reports whether p was matched by patterns; nil patterns means
// the whole module.
func matches(p *listPkg, patterns []string) bool {
	if len(patterns) == 0 {
		return slices.Contains(p.Match, "./...")
	}
	for _, m := range p.Match {
		if slices.Contains(patterns, m) {
			return true
		}
	}
	return false
}

// plan returns the units to type-check, keyed by path, in no particular
// order.
func plan(mod map[string]*listPkg, matched []*listPkg, tests bool) map[string]*unit {
	units := map[string]*unit{}
	for _, p := range matched {
		u := &unit{path: p.ImportPath, id: p.ImportPath, lp: p, emit: true}
		u.files = join(p.Dir, p.GoFiles, p.CgoFiles)
		u.imports = resolve(p, p.Imports)
		if tests && len(p.TestGoFiles) > 0 {
			u.id = fmt.Sprintf("%s [%s.test]", p.ImportPath, p.ImportPath)
			u.files = append(u.files, join(p.Dir, p.TestGoFiles)...)
			u.imports = union(u.imports, resolve(p, p.TestImports))
		}
		units[u.path] = u
		if tests && len(p.XTestGoFiles) > 0 {
			x := &unit{
				path: p.ImportPath + "_test", id: fmt.Sprintf("%s_test [%s.test]", p.ImportPath, p.ImportPath),
				lp: p, emit: true, xtest: true,
				files: join(p.Dir, p.XTestGoFiles), imports: resolve(p, p.XTestImports),
			}
			units[x.path] = x
		}
	}

	queue := make([]*unit, 0, len(units))
	for _, u := range units {
		queue = append(queue, u)
	}
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		for _, imp := range u.imports {
			if _, ok := units[imp]; ok {
				continue
			}
			lp := mod[imp]
			if lp == nil {
				continue
			}
			d := &unit{
				path: imp, id: imp, lp: lp,
				files: join(lp.Dir, lp.GoFiles, lp.CgoFiles), imports: resolve(lp, lp.Imports),
			}
			units[imp] = d
			queue = append(queue, d)
		}
	}
	return units
}

// externalImports returns the imports of units that must come from
// export data, sorted.
func externalImports(units map[string]*unit) []string {
	set := map[string]bool{}
	for _, u := range units {
		for _, imp := range u.imports {
			if _, ok := units[imp]; !ok && imp != "unsafe" && imp != "C" {
				set[imp] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// importExport loads export data for paths into a shared map. Paths whose
// export data is unavailable are returned in errs.
func (ix *Indexer) importExport(ctx context.Context, root string, fset *token.FileSet, paths []string) (map[string]*types.Package, map[string]error, error) {
	imported := map[string]*types.Package{}
	errs := map[string]error{}
	if len(paths) == 0 {
		return imported, errs, nil
	}
	listed, err := ix.goList(ctx, root, append([]string{"-export", "-json=ImportPath,Export,Error"}, paths...))
	if err != nil {
		return nil, nil, err
	}
	for _, p := range listed {
		if p.Export == "" {
			msg := "no export data"
			if p.Error != nil {
				msg = p.Error.Err
			}
			errs[p.ImportPath] = errors.New(msg)
			continue
		}
		if tp := imported[p.ImportPath]; tp != nil && tp.Complete() {
			continue // already complete; Read must not be called again
		}
		if err := readExport(fset, imported, p.ImportPath, p.Export); err != nil {
			errs[p.ImportPath] = err
		}
	}
	return imported, errs, nil
}

func readExport(fset *token.FileSet, imported map[string]*types.Package, path, file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	r, err := gcexportdata.NewReader(f)
	if err != nil {
		return fmt.Errorf("reading export data for %s: %w", path, err)
	}
	_, err = gcexportdata.Read(r, fset, imported, path)
	return err
}

// checkUnits parses and type-checks every unit, each as soon as its unit
// dependencies are done.
func checkUnits(ctx context.Context, fset *token.FileSet, units map[string]*unit, imported map[string]*types.Package, importErrs map[string]error, modPath string) {
	cyclic := cycleEdges(units)
	for _, u := range units {
		u.done = make(chan struct{})
	}
	sizes := types.SizesFor("gc", runtime.GOARCH)
	cpu := make(chan struct{}, runtime.GOMAXPROCS(0))
	var wg sync.WaitGroup
	for _, u := range units {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(u.done)
			syntax := parseFiles(fset, u)
			for _, imp := range u.imports {
				if d, ok := units[imp]; ok && !cyclic[[2]string{u.path, imp}] {
					select {
					case <-d.done:
					case <-ctx.Done():
						return
					}
				}
			}
			select {
			case cpu <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-cpu }()
			checkUnit(fset, u, syntax, units, cyclic, imported, importErrs, modPath, sizes)
		}()
	}
	wg.Wait()
}

// cycleEdges returns the unit import edges that close a cycle. Waiting on
// them would deadlock; the importer reports them as errors instead.
func cycleEdges(units map[string]*unit) map[[2]string]bool {
	cyc := map[[2]string]bool{}
	state := map[string]int{}
	paths := make([]string, 0, len(units))
	for p := range units {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var visit func(p string)
	visit = func(p string) {
		state[p] = 1
		for _, imp := range units[p].imports {
			if _, ok := units[imp]; !ok {
				continue
			}
			switch state[imp] {
			case 0:
				visit(imp)
			case 1:
				cyc[[2]string{p, imp}] = true
			}
		}
		state[p] = 2
	}
	for _, p := range paths {
		if state[p] == 0 {
			visit(p)
		}
	}
	return cyc
}

func parseFiles(fset *token.FileSet, u *unit) []*ast.File {
	var syntax []*ast.File
	for _, name := range u.files {
		src, err := os.ReadFile(name)
		if err != nil {
			if u.emit {
				u.diags = append(u.diags, index.Diagnostic{Package: u.path, Pos: name, Kind: "parse", Message: err.Error()})
			}
			continue
		}
		mode := parser.ParseComments | parser.SkipObjectResolution
		f, err := parser.ParseFile(fset, name, src, mode)
		if err != nil && u.emit {
			var list scanner.ErrorList
			if errors.As(err, &list) {
				for _, e := range list {
					u.diags = append(u.diags, index.Diagnostic{Package: u.path, Pos: e.Pos.String(), Kind: "parse", Message: e.Msg})
				}
			} else {
				u.diags = append(u.diags, index.Diagnostic{Package: u.path, Pos: name, Kind: "parse", Message: err.Error()})
			}
		}
		if f != nil {
			syntax = append(syntax, f)
		}
	}
	return syntax
}

func checkUnit(fset *token.FileSet, u *unit, syntax []*ast.File, units map[string]*unit, cyclic map[[2]string]bool,
	imported map[string]*types.Package, importErrs map[string]error, modPath string, sizes types.Sizes) {
	name := u.lp.Name
	if u.xtest || name == "" {
		if len(syntax) > 0 {
			name = syntax[0].Name.Name
		}
	}
	tpkg := types.NewPackage(u.path, name)
	u.types = tpkg

	var info *types.Info
	if u.emit {
		info = &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	}
	conf := &types.Config{
		Importer: importerFunc(func(path string) (*types.Package, error) {
			if path == "unsafe" {
				return types.Unsafe, nil
			}
			if d, ok := units[path]; ok {
				if cyclic[[2]string{u.path, path}] || d.types == nil {
					return nil, fmt.Errorf("import cycle through %s", path)
				}
				return d.types, nil
			}
			if err := importErrs[path]; err != nil {
				return nil, err
			}
			if p := imported[path]; p != nil {
				return p, nil
			}
			return nil, fmt.Errorf("no export data for %s", path)
		}),
		IgnoreFuncBodies: !u.emit,
		FakeImportC:      len(u.lp.CgoFiles) > 0,
		Sizes:            sizes,
		Error: func(err error) {
			if !u.emit {
				return
			}
			var te types.Error
			if errors.As(err, &te) {
				u.diags = append(u.diags, index.Diagnostic{
					Package: u.path, Pos: te.Fset.Position(te.Pos).String(), Kind: "type", Message: te.Msg,
				})
				return
			}
			u.diags = append(u.diags, index.Diagnostic{Package: u.path, Pos: "-", Kind: "type", Message: err.Error()})
		},
	}
	if u.lp.Module != nil && u.lp.Module.GoVersion != "" {
		conf.GoVersion = "go" + u.lp.Module.GoVersion
	}
	// Errors are reported through conf.Error; the returned one is the first.
	_ = types.NewChecker(conf, fset, tpkg, info).Files(syntax)

	if !u.emit {
		return
	}
	imports := map[string]*packages.Package{}
	for _, imp := range u.imports {
		if imp != "C" {
			imports[imp] = &packages.Package{ID: imp, PkgPath: imp}
		}
	}
	var mod *packages.Module
	if u.lp.Module != nil {
		mod = &packages.Module{Path: u.lp.Module.Path, GoVersion: u.lp.Module.GoVersion}
	} else {
		mod = &packages.Module{Path: modPath}
	}
	u.pkg = &packages.Package{
		ID: u.id, Name: name, PkgPath: u.path, Dir: u.lp.Dir,
		GoFiles: u.files, CompiledGoFiles: u.files,
		Imports: imports, Module: mod,
		Fset: fset, Syntax: syntax, Types: tpkg, TypesInfo: info,
	}
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

// goList runs `go list -e` with args in root and decodes the JSON stream.
func (ix *Indexer) goList(ctx context.Context, root string, args []string) ([]*listPkg, error) {
	cmd := exec.CommandContext(ctx, "go", append([]string{"list", "-e"}, args...)...)
	cmd.Dir = root
	cmd.Env = ix.Env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("go list in %s: %w: %s", root, err, strings.TrimSpace(stderr.String()))
	}
	var out []*listPkg
	dec := json.NewDecoder(&stdout)
	for {
		p := new(listPkg)
		if err := dec.Decode(p); err == io.EOF {
			break
		} else if err != nil {
			return nil, fmt.Errorf("decode go list output: %w", err)
		}
		out = append(out, p)
	}
	return out, nil
}

// resolve maps source import paths of p through its ImportMap.
func resolve(p *listPkg, paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, s := range paths {
		if r, ok := p.ImportMap[s]; ok {
			s = r
		}
		out = append(out, s)
	}
	return out
}

func union(a, b []string) []string {
	out := append([]string(nil), a...)
	for _, s := range b {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func join(dir string, lists ...[]string) []string {
	var out []string
	for _, l := range lists {
		for _, f := range l {
			out = append(out, filepath.Join(dir, f))
		}
	}
	return out
}

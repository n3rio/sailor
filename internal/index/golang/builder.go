package golang

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"

	"github.com/n3rio/sailor/internal/graph"
	"github.com/n3rio/sailor/internal/index"
)

// builder turns one type-checked package into a subgraph.
type builder struct {
	pkg     *packages.Package
	root    string
	modPath string
	opts    index.Options
	path    string // import path == subgraph owner

	sg       graph.Subgraph
	nodeIdx  map[string]int // node id -> index in sg.Nodes
	edgeSeen map[edgeKey]bool
	diags    []index.Diagnostic
	files    []string

	// callIdents marks identifiers in call position (the function part of
	// a call expression), so uses of funcs can be split into CALLS and
	// FUNC_VALUE.
	callIdents map[*ast.Ident]bool
	// fieldOwner maps struct field objects to the ID of the named type
	// that declares them. Filled lazily per declaring package.
	fieldOwner   map[*types.Var]string
	fieldIndexed map[*types.Package]bool

	initCount int
	// cur is the source of the file currently being processed.
	cur     []byte
	curFile *token.File
	curRel  string
}

type edgeKey struct {
	src, dst string
	kind     graph.EdgeKind
	file     string
	line     int
}

func newBuilder(p *packages.Package, root, modPath string, opts index.Options) *builder {
	return &builder{
		pkg:          p,
		root:         root,
		modPath:      modPath,
		opts:         opts,
		path:         p.PkgPath,
		sg:           graph.Subgraph{Owner: p.PkgPath},
		nodeIdx:      map[string]int{},
		edgeSeen:     map[edgeKey]bool{},
		callIdents:   map[*ast.Ident]bool{},
		fieldOwner:   map[*types.Var]string{},
		fieldIndexed: map[*types.Package]bool{},
	}
}

func (b *builder) build() index.Package {
	pkgID := graph.PackageID(b.path)
	pkgNode := graph.Node{
		ID: pkgID, Kind: graph.KindPackage, Name: b.pkg.Name, Package: b.path,
		File: b.rel(b.pkg.Dir), Owner: b.path,
	}
	for _, f := range b.pkg.Syntax {
		if f.Doc != nil && pkgNode.Doc == "" {
			pkgNode.Doc = strings.TrimSpace(f.Doc.Text())
		}
	}
	b.addNode(pkgNode)
	if b.pkg.Module != nil {
		b.addEdge(graph.ModuleID(b.pkg.Module.Path), pkgID, graph.EdgeContains, "", 0)
	}

	imports := make([]string, 0, len(b.pkg.Imports))
	for imp := range b.pkg.Imports {
		imports = append(imports, imp)
	}
	sort.Strings(imports)
	for _, imp := range imports {
		b.addEdge(pkgID, graph.PackageID(imp), graph.EdgeImports, "", 0)
	}

	for _, f := range b.pkg.Syntax {
		b.buildFile(f)
	}

	b.sortGraph()
	return index.Package{
		ImportPath: b.path,
		Dir:        b.pkg.Dir,
		Files:      b.files,
		Imports:    imports,
		APIHash:    apiHash(b.pkg.Types),
		Graph:      b.sg,
	}
}

func (b *builder) buildFile(f *ast.File) {
	tf := b.pkg.Fset.File(f.Pos())
	if tf == nil {
		return
	}
	name := tf.Name()
	rel := b.rel(name)
	if strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		// Generated outside the module (e.g. cgo output in the build cache).
		return
	}
	src, err := os.ReadFile(name)
	if err != nil {
		b.diag("", "unknown", fmt.Sprintf("read %s: %v", name, err))
		return
	}
	b.cur, b.curFile, b.curRel = src, tf, rel
	b.files = append(b.files, name)

	fileID := graph.FileID(b.path, filepath.Base(name))
	b.addNode(graph.Node{
		ID: fileID, Kind: graph.KindFile, Name: filepath.Base(name),
		Package: b.path, File: rel, Owner: b.path,
	})
	b.addEdge(graph.PackageID(b.path), fileID, graph.EdgeContains, "", 0)

	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			b.funcDecl(fileID, d)
		case *ast.GenDecl:
			b.genDecl(fileID, d)
		}
	}
}

// addNode adds n unless a node with the same ID exists (possible only in
// code with redeclaration errors), in which case it records a diagnostic.
func (b *builder) addNode(n graph.Node) bool {
	if _, dup := b.nodeIdx[n.ID]; dup {
		b.diag(n.File, "unknown", fmt.Sprintf("duplicate symbol %s skipped", n.ID))
		return false
	}
	b.nodeIdx[n.ID] = len(b.sg.Nodes)
	b.sg.Nodes = append(b.sg.Nodes, n)
	return true
}

func (b *builder) addEdge(src, dst string, kind graph.EdgeKind, file string, line int) {
	k := edgeKey{src, dst, kind, file, line}
	if b.edgeSeen[k] {
		return
	}
	b.edgeSeen[k] = true
	b.sg.Edges = append(b.sg.Edges, graph.Edge{
		Src: src, Dst: dst, Kind: kind, File: file, Line: line, Owner: b.path,
	})
}

func (b *builder) diag(pos, kind, msg string) {
	b.diags = append(b.diags, index.Diagnostic{Package: b.path, Pos: pos, Kind: kind, Message: msg})
}

func (b *builder) sortGraph() {
	sort.Slice(b.sg.Nodes, func(i, j int) bool { return b.sg.Nodes[i].ID < b.sg.Nodes[j].ID })
	sort.Slice(b.sg.Edges, func(i, j int) bool {
		x, y := b.sg.Edges[i], b.sg.Edges[j]
		switch {
		case x.Src != y.Src:
			return x.Src < y.Src
		case x.Dst != y.Dst:
			return x.Dst < y.Dst
		case x.Kind != y.Kind:
			return x.Kind < y.Kind
		case x.File != y.File:
			return x.File < y.File
		default:
			return x.Line < y.Line
		}
	})
	b.nodeIdx = nil
}

// rel returns p relative to the module root.
func (b *builder) rel(p string) string {
	r, err := filepath.Rel(b.root, p)
	if err != nil {
		return p
	}
	return filepath.ToSlash(r)
}

func (b *builder) line(pos token.Pos) int {
	return b.pkg.Fset.Position(pos).Line
}

// hash fingerprints the source text of node n in the current file.
func (b *builder) hash(n ast.Node) string {
	start, end := b.curFile.Offset(n.Pos()), b.curFile.Offset(n.End())
	if start < 0 || end > len(b.cur) || start > end {
		return ""
	}
	sum := sha256.Sum256(b.cur[start:end])
	return hex.EncodeToString(sum[:8])
}

// qual prints types from this package unqualified and others by package
// name, for readable signatures.
func (b *builder) qual(p *types.Package) string {
	if p == nil || p == b.pkg.Types {
		return ""
	}
	return p.Name()
}

func docText(groups ...*ast.CommentGroup) string {
	for _, g := range groups {
		if g != nil {
			if t := strings.TrimSpace(g.Text()); t != "" {
				return t
			}
		}
	}
	return ""
}

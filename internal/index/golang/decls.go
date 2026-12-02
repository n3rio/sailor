package golang

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"

	"github.com/n3rio/sailor/internal/graph"
)

func (b *builder) funcDecl(fileID string, fd *ast.FuncDecl) {
	name := fd.Name.Name
	if name == "_" {
		return
	}
	obj, _ := b.pkg.TypesInfo.Defs[fd.Name].(*types.Func)

	var id, typeName string
	kind := graph.KindFunc
	switch {
	case fd.Recv != nil:
		kind = graph.KindMethod
		typeName = astRecvName(fd)
		if obj != nil {
			if n := namedName(obj.Type().(*types.Signature).Recv().Type()); n != "" {
				typeName = n
			}
		}
		if typeName == "" {
			return
		}
		id = graph.MemberID(b.path, typeName, name)
	case name == "init":
		// A package may declare many init functions.
		b.initCount++
		id = graph.SymbolID(b.path, fmt.Sprintf("init~%d", b.initCount))
	default:
		id = graph.SymbolID(b.path, name)
	}

	n := graph.Node{
		ID: id, Kind: kind, Name: name, Package: b.path, File: b.curRel,
		Line: b.line(fd.Pos()), EndLine: b.line(fd.End()),
		Doc: docText(fd.Doc), Exported: token.IsExported(name),
		BodyHash: b.hash(fd), Owner: b.path,
	}
	if obj != nil {
		n.Signature = types.ObjectString(obj, b.qual)
	}
	// The receiver is not walked: HAS_METHOD already links it.
	n.Literals = b.walk(id, fd.Type, fd.Body)
	if !b.addNode(n) {
		return
	}
	b.addEdge(fileID, id, graph.EdgeDefines, "", 0)
	if typeName != "" {
		b.addEdge(graph.SymbolID(b.path, typeName), id, graph.EdgeHasMethod, "", 0)
	}
}

func (b *builder) genDecl(fileID string, gd *ast.GenDecl) {
	single := len(gd.Specs) == 1
	for _, spec := range gd.Specs {
		switch s := spec.(type) {
		case *ast.TypeSpec:
			var outer *ast.CommentGroup
			if single {
				outer = gd.Doc
			}
			b.typeSpec(fileID, s, outer)
		case *ast.ValueSpec:
			var outer *ast.CommentGroup
			if single {
				outer = gd.Doc
			}
			b.valueSpec(fileID, gd.Tok, s, outer)
		}
	}
}

func (b *builder) typeSpec(fileID string, ts *ast.TypeSpec, outerDoc *ast.CommentGroup) {
	if ts.Name.Name == "_" {
		return
	}
	tn, _ := b.pkg.TypesInfo.Defs[ts.Name].(*types.TypeName)
	id := graph.SymbolID(b.path, ts.Name.Name)
	kind := graph.KindType
	if tn != nil && !tn.IsAlias() {
		if _, ok := tn.Type().Underlying().(*types.Interface); ok {
			kind = graph.KindInterface
		}
	}

	n := graph.Node{
		ID: id, Kind: kind, Name: ts.Name.Name, Package: b.path, File: b.curRel,
		Line: b.line(ts.Pos()), EndLine: b.line(ts.End()),
		Doc: docText(ts.Doc, outerDoc), Exported: token.IsExported(ts.Name.Name),
		BodyHash: b.hash(ts), Owner: b.path,
	}
	if tn != nil {
		n.Signature = b.typeSignature(tn)
		n.MethodSet = methodSet(tn)
	}
	if !b.addNode(n) {
		return
	}
	b.addEdge(fileID, id, graph.EdgeDefines, "", 0)
	b.walk(id, ts.TypeParams)

	switch t := ts.Type.(type) {
	case *ast.StructType:
		b.structFields(fileID, id, ts.Name.Name, t)
	case *ast.InterfaceType:
		b.interfaceMethods(fileID, id, ts.Name.Name, t)
	default:
		b.walk(id, ts.Type)
	}

	// Embedded types, from the type checker rather than syntax so that
	// pointer, generic and qualified forms are all handled.
	if tn == nil || tn.IsAlias() {
		return
	}
	switch u := tn.Type().Underlying().(type) {
	case *types.Struct:
		for i := range u.NumFields() {
			if f := u.Field(i); f.Embedded() {
				if dst, ok := typeID(f.Type()); ok {
					b.addEdge(id, dst, graph.EdgeEmbeds, b.curRel, b.line(f.Pos()))
				}
			}
		}
	case *types.Interface:
		for i := range u.NumEmbeddeds() {
			if dst, ok := typeID(u.EmbeddedType(i)); ok {
				b.addEdge(id, dst, graph.EdgeEmbeds, b.curRel, b.line(ts.Pos()))
			}
		}
	}
}

func (b *builder) structFields(fileID, typeID, typeName string, st *ast.StructType) {
	for _, field := range st.Fields.List {
		idents := field.Names
		if len(idents) == 0 {
			if e := embeddedIdent(field.Type); e != nil {
				idents = []*ast.Ident{e}
			}
		}
		for _, ident := range idents {
			if ident.Name == "_" {
				continue
			}
			v, _ := b.pkg.TypesInfo.Defs[ident].(*types.Var)
			id := graph.MemberID(b.path, typeName, ident.Name)
			n := graph.Node{
				ID: id, Kind: graph.KindField, Name: ident.Name, Package: b.path,
				File: b.curRel, Line: b.line(ident.Pos()), EndLine: b.line(field.End()),
				Doc: docText(field.Doc, field.Comment), Exported: token.IsExported(ident.Name),
				BodyHash: b.hash(field), Owner: b.path,
			}
			if v != nil {
				n.Signature = types.ObjectString(v, b.qual)
				b.fieldOwner[v] = typeID
			}
			if !b.addNode(n) {
				continue
			}
			b.addEdge(typeID, id, graph.EdgeContains, "", 0)
			b.walk(id, field.Type)
		}
	}
}

func (b *builder) interfaceMethods(fileID, ifaceID, typeName string, it *ast.InterfaceType) {
	for _, m := range it.Methods.List {
		if len(m.Names) == 0 {
			// Embedded interface or type-set term: references only; the
			// EMBEDS edge comes from the type checker.
			b.walk(ifaceID, m.Type)
			continue
		}
		for _, ident := range m.Names {
			fn, _ := b.pkg.TypesInfo.Defs[ident].(*types.Func)
			id := graph.MemberID(b.path, typeName, ident.Name)
			n := graph.Node{
				ID: id, Kind: graph.KindMethod, Name: ident.Name, Package: b.path,
				File: b.curRel, Line: b.line(ident.Pos()), EndLine: b.line(m.End()),
				Doc: docText(m.Doc, m.Comment), Exported: token.IsExported(ident.Name),
				BodyHash: b.hash(m), Owner: b.path,
			}
			if fn != nil {
				n.Signature = types.ObjectString(fn, b.qual)
			}
			if !b.addNode(n) {
				continue
			}
			b.addEdge(ifaceID, id, graph.EdgeHasMethod, "", 0)
			b.walk(id, m.Type)
		}
	}
}

func (b *builder) valueSpec(fileID string, tok token.Token, vs *ast.ValueSpec, outerDoc *ast.CommentGroup) {
	kind := graph.KindVar
	if tok == token.CONST {
		kind = graph.KindConst
	}
	// References in the spec are attributed to its first named identifier,
	// or to the package for blank-only specs such as interface assertions
	// (var _ I = (*T)(nil)).
	src := graph.PackageID(b.path)
	var nodes []graph.Node
	for _, ident := range vs.Names {
		if ident.Name == "_" {
			continue
		}
		id := graph.SymbolID(b.path, ident.Name)
		if len(nodes) == 0 {
			src = id
		}
		n := graph.Node{
			ID: id, Kind: kind, Name: ident.Name, Package: b.path, File: b.curRel,
			Line: b.line(ident.Pos()), EndLine: b.line(vs.End()),
			Doc: docText(vs.Doc, outerDoc, vs.Comment), Exported: token.IsExported(ident.Name),
			BodyHash: b.hash(vs), Owner: b.path,
		}
		if obj := b.pkg.TypesInfo.Defs[ident]; obj != nil {
			n.Signature = types.ObjectString(obj, b.qual)
		}
		nodes = append(nodes, n)
	}

	nodesExpr := make([]ast.Node, 0, 1+len(vs.Values))
	if vs.Type != nil {
		nodesExpr = append(nodesExpr, vs.Type)
	}
	for _, v := range vs.Values {
		nodesExpr = append(nodesExpr, v)
	}
	lits := b.walk(src, nodesExpr...)

	for i, n := range nodes {
		if i == 0 {
			n.Literals = lits
		}
		if b.addNode(n) {
			b.addEdge(fileID, n.ID, graph.EdgeDefines, "", 0)
		}
	}
}

// typeSignature renders a short header for a type: "type Stack[T any]
// struct", "type Repository interface", "type ID string", "type A = B".
func (b *builder) typeSignature(tn *types.TypeName) string {
	if a, ok := tn.Type().(*types.Alias); ok {
		return "type " + tn.Name() + " = " + types.TypeString(a.Rhs(), b.qual)
	}
	named, ok := tn.Type().(*types.Named)
	if !ok {
		return "type " + tn.Name()
	}
	sig := "type " + tn.Name()
	if tps := named.TypeParams(); tps.Len() > 0 {
		sig += "["
		for i := range tps.Len() {
			if i > 0 {
				sig += ", "
			}
			tp := tps.At(i)
			sig += tp.Obj().Name() + " " + types.TypeString(tp.Constraint(), b.qual)
		}
		sig += "]"
	}
	switch u := named.Underlying().(type) {
	case *types.Struct:
		return sig + " struct"
	case *types.Interface:
		return sig + " interface"
	default:
		return sig + " " + types.TypeString(u, b.qual)
	}
}

// astRecvName returns the receiver base type name from syntax, used when
// the type checker could not resolve the receiver (broken code).
func astRecvName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return ""
	}
	return baseIdentName(fd.Recv.List[0].Type)
}

func baseIdentName(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return baseIdentName(t.X)
	case *ast.ParenExpr:
		return baseIdentName(t.X)
	case *ast.IndexExpr:
		return baseIdentName(t.X)
	case *ast.IndexListExpr:
		return baseIdentName(t.X)
	}
	return ""
}

// embeddedIdent returns the identifier naming an embedded field: T, *T,
// pkg.T, T[X] all yield the T identifier.
func embeddedIdent(e ast.Expr) *ast.Ident {
	switch t := e.(type) {
	case *ast.Ident:
		return t
	case *ast.StarExpr:
		return embeddedIdent(t.X)
	case *ast.SelectorExpr:
		return t.Sel
	case *ast.IndexExpr:
		return embeddedIdent(t.X)
	case *ast.IndexListExpr:
		return embeddedIdent(t.X)
	}
	return nil
}

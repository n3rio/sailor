package golang

import (
	"go/ast"
	"go/token"
	"go/types"
	"reflect"
	"strconv"
	"strings"
	"unicode"

	"github.com/n3rio/sailor/internal/graph"
)

const (
	maxLiterals   = 64
	maxLiteralLen = 200
)

// walk records an edge from src to every package-level object referenced
// in nodes, and returns the string literals found (when enabled).
//
// Function literals are walked as part of their enclosing declaration, so
// calls made inside closures are attributed to the declaring function.
func (b *builder) walk(src string, nodes ...ast.Node) []string {
	var lits []string
	seenLit := map[string]bool{}
	for _, root := range nodes {
		if isNil(root) {
			continue
		}
		ast.Inspect(root, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CallExpr:
				if id := calleeIdent(x.Fun); id != nil {
					b.callIdents[id] = true
				}
			case *ast.Ident:
				b.ident(src, x)
			case *ast.BasicLit:
				if b.opts.StringLiterals && x.Kind == token.STRING && len(lits) < maxLiterals {
					if s, err := strconv.Unquote(x.Value); err == nil {
						s = strings.TrimSpace(s)
						if len(s) > maxLiteralLen {
							s = s[:maxLiteralLen]
						}
						if hasAlnum(s) && !seenLit[s] {
							seenLit[s] = true
							lits = append(lits, s)
						}
					}
				}
			}
			return true
		})
	}
	return lits
}

func (b *builder) ident(src string, id *ast.Ident) {
	obj := b.pkg.TypesInfo.Uses[id]
	if obj == nil {
		return
	}
	dst, ok := b.objectID(obj)
	if !ok {
		return
	}
	kind := graph.EdgeReferences
	if _, isFunc := obj.(*types.Func); isFunc {
		kind = graph.EdgeFuncValue
		if b.callIdents[id] {
			kind = graph.EdgeCalls
		}
	}
	b.addEdge(src, dst, kind, b.curRel, b.line(id.Pos()))
}

// objectID maps a type-checker object to its graph node ID. It returns
// false for objects that have no node: locals, labels, package names,
// builtins, universe types, and type parameters.
func (b *builder) objectID(obj types.Object) (string, bool) {
	switch o := obj.(type) {
	case *types.Func:
		o = o.Origin()
		sig, _ := o.Type().(*types.Signature)
		if sig != nil && sig.Recv() != nil {
			tname := namedName(sig.Recv().Type())
			if tname == "" {
				// Method of an unnamed interface literal.
				return "", false
			}
			return graph.MemberID(pkgPath(o.Pkg()), tname, o.Name()), true
		}
		if o.Pkg() == nil {
			return "", false
		}
		return graph.SymbolID(o.Pkg().Path(), o.Name()), true

	case *types.Var:
		if o.IsField() {
			o = o.Origin()
			owner, ok := b.ownerOfField(o)
			if !ok {
				return "", false
			}
			// owner is the type's symbol ID (<path>#<Type>); members append .<Name>.
			return owner + "." + o.Name(), true
		}
		if !isPackageLevel(o) {
			return "", false
		}
		return graph.SymbolID(o.Pkg().Path(), o.Name()), true

	case *types.Const:
		if !isPackageLevel(o) {
			return "", false
		}
		return graph.SymbolID(o.Pkg().Path(), o.Name()), true

	case *types.TypeName:
		if _, isParam := o.Type().(*types.TypeParam); isParam {
			return "", false
		}
		if !isPackageLevel(o) {
			return "", false
		}
		return graph.SymbolID(o.Pkg().Path(), o.Name()), true
	}
	return "", false
}

// ownerOfField returns the ID of the named type declaring field v. Fields
// of anonymous (unnamed) struct types have no owner and are skipped.
func (b *builder) ownerOfField(v *types.Var) (string, bool) {
	if id, ok := b.fieldOwner[v]; ok {
		return id, true
	}
	p := v.Pkg()
	if p == nil || b.fieldIndexed[p] {
		return "", false
	}
	b.fieldIndexed[p] = true
	scope := p.Scope()
	for _, name := range scope.Names() {
		tn, ok := scope.Lookup(name).(*types.TypeName)
		if !ok || tn.IsAlias() {
			continue
		}
		st, ok := tn.Type().Underlying().(*types.Struct)
		if !ok {
			continue
		}
		owner := graph.SymbolID(p.Path(), tn.Name())
		for i := range st.NumFields() {
			b.fieldOwner[st.Field(i)] = owner
		}
	}
	id, ok := b.fieldOwner[v]
	return id, ok
}

func isPackageLevel(o types.Object) bool {
	return o.Pkg() != nil && o.Parent() == o.Pkg().Scope()
}

func pkgPath(p *types.Package) string {
	if p == nil {
		return "builtin" // e.g. the Error method of the universe error type
	}
	return p.Path()
}

// namedName returns the name of the named type t denotes, looking through
// aliases, one pointer, and generic instantiation.
func namedName(t types.Type) string {
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	if n, ok := t.(*types.Named); ok {
		return n.Origin().Obj().Name()
	}
	return ""
}

// typeID returns the node ID of the named type t denotes.
func typeID(t types.Type) (string, bool) {
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	n, ok := t.(*types.Named)
	if !ok {
		return "", false
	}
	obj := n.Origin().Obj()
	if obj.Pkg() == nil {
		return "", false // universe type such as error
	}
	return graph.SymbolID(obj.Pkg().Path(), obj.Name()), true
}

// calleeIdent returns the identifier naming the function in a call's Fun
// expression: f, pkg.F, x.M, F[T], (f). Nil for calls of expressions.
func calleeIdent(e ast.Expr) *ast.Ident {
	switch f := e.(type) {
	case *ast.Ident:
		return f
	case *ast.SelectorExpr:
		return f.Sel
	case *ast.ParenExpr:
		return calleeIdent(f.X)
	case *ast.IndexExpr:
		return calleeIdent(f.X)
	case *ast.IndexListExpr:
		return calleeIdent(f.X)
	}
	return nil
}

// hasAlnum reports whether s contains a letter or digit; punctuation-only
// literals such as ")" or ", " are noise for search.
func hasAlnum(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// isNil reports whether n is nil, including typed nils such as a nil
// *ast.BlockStmt for a function without a body.
func isNil(n ast.Node) bool {
	if n == nil {
		return true
	}
	v := reflect.ValueOf(n)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

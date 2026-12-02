package golang

import (
	"crypto/sha256"
	"encoding/hex"
	"go/types"
	"sort"
	"strings"
)

// fullQual qualifies every type by its full import path, so keys are
// unambiguous across packages.
func fullQual(p *types.Package) string { return p.Path() }

// methodKey renders a method as "Name(params)(results)" with parameter
// names dropped (an implementation may name parameters differently from
// the interface). Unexported names are prefixed with their package path:
// only types in that package can satisfy them.
func methodKey(fn *types.Func) string {
	sig := fn.Type().(*types.Signature)
	name := fn.Name()
	if !fn.Exported() && fn.Pkg() != nil {
		name = fn.Pkg().Path() + "." + name
	}
	return name + "(" + tupleKey(sig.Params(), sig.Variadic()) + ")(" + tupleKey(sig.Results(), false) + ")"
}

func tupleKey(t *types.Tuple, variadic bool) string {
	parts := make([]string, t.Len())
	for i := range t.Len() {
		typ := t.At(i).Type()
		if variadic && i == t.Len()-1 {
			if s, ok := typ.(*types.Slice); ok {
				parts[i] = "..." + types.TypeString(s.Elem(), fullQual)
				continue
			}
		}
		parts[i] = types.TypeString(typ, fullQual)
	}
	return strings.Join(parts, ",")
}

// methodSet returns the method keys for a named type: the required methods
// of an interface, or the full method set of *T (which includes T's value
// methods and promoted ones) for a concrete type. Generic types, aliases
// and constraint interfaces return nil and are left out of IMPLEMENTS.
func methodSet(tn *types.TypeName) []string {
	if tn.IsAlias() {
		return nil
	}
	named, ok := tn.Type().(*types.Named)
	if !ok || named.TypeParams().Len() > 0 {
		return nil
	}
	var keys []string
	if it, ok := named.Underlying().(*types.Interface); ok {
		if !it.IsMethodSet() {
			return nil
		}
		for i := range it.NumMethods() {
			keys = append(keys, methodKey(it.Method(i)))
		}
	} else {
		if _, isPtr := named.Underlying().(*types.Pointer); isPtr {
			return nil
		}
		ms := types.NewMethodSet(types.NewPointer(named))
		for i := range ms.Len() {
			if fn, ok := ms.At(i).Obj().(*types.Func); ok {
				keys = append(keys, methodKey(fn))
			}
		}
	}
	sort.Strings(keys)
	return keys
}

// apiHash fingerprints a package's exported API: every exported
// package-level object with its full type, plus the exported methods of
// exported named types. If it is unchanged after a reindex, dependents'
// view of the package is unchanged.
func apiHash(p *types.Package) string {
	if p == nil {
		return ""
	}
	var lines []string
	scope := p.Scope()
	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		if !obj.Exported() {
			continue
		}
		lines = append(lines, types.ObjectString(obj, fullQual))
		if tn, ok := obj.(*types.TypeName); ok && !tn.IsAlias() {
			if named, ok := tn.Type().(*types.Named); ok {
				for i := range named.NumMethods() {
					if m := named.Method(i); m.Exported() {
						lines = append(lines, types.ObjectString(m, fullQual))
					}
				}
			}
		}
	}
	sort.Strings(lines)
	h := sha256.New()
	for _, l := range lines {
		h.Write([]byte(l))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

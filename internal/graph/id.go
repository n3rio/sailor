package graph

import (
	"fmt"
	"strings"
)

// Node ID formats.
//
// Container nodes carry a kind prefix so they never collide with each other
// (a module path is usually also the path of its root package):
//
//	mod:<module path>
//	pkg:<import path>
//	file:<import path>/<file name>
//
// Symbols use '#' to separate the import path from the in-package name.
// Import paths may contain dots (gopkg.in/yaml.v3), so '.' cannot be the
// separator if IDs are to be parsed back:
//
//	<import path>#<Name>             package-level func, type, var, const
//	<import path>#<Type>.<Member>    method or field
//
// Pointer vs value receivers are deliberately not part of the ID: Go forbids
// a method name on both T and *T, so <Type>.<Method> is already unique, and
// the ID stays stable when a receiver changes between T and *T. Go also
// forbids a field and a method with the same name on one type.

// ModuleID returns the node ID of a module.
func ModuleID(modulePath string) string { return "mod:" + modulePath }

// PackageID returns the node ID of a package.
func PackageID(importPath string) string { return "pkg:" + importPath }

// FileID returns the node ID of a source file within a package.
func FileID(importPath, fileName string) string {
	return "file:" + importPath + "/" + fileName
}

// SymbolID returns the ID of a package-level symbol.
func SymbolID(importPath, name string) string {
	return importPath + "#" + name
}

// MemberID returns the ID of a method or field of a named type.
func MemberID(importPath, typeName, member string) string {
	return importPath + "#" + typeName + "." + member
}

// ParsedSymbolID is a symbol ID split into its parts. Type is empty for
// package-level symbols.
type ParsedSymbolID struct {
	ImportPath string
	Type       string
	Name       string
}

// ParseSymbolID splits a symbol ID produced by SymbolID or MemberID.
func ParseSymbolID(id string) (ParsedSymbolID, error) {
	hash := strings.LastIndexByte(id, '#')
	if hash <= 0 || hash == len(id)-1 {
		return ParsedSymbolID{}, fmt.Errorf("invalid symbol id %q: want <importpath>#<name>", id)
	}
	p := ParsedSymbolID{ImportPath: id[:hash]}
	rest := id[hash+1:]
	if dot := strings.IndexByte(rest, '.'); dot != -1 {
		p.Type, p.Name = rest[:dot], rest[dot+1:]
		if p.Type == "" || p.Name == "" || strings.Contains(p.Name, ".") {
			return ParsedSymbolID{}, fmt.Errorf("invalid symbol id %q: want <importpath>#<Type>.<Member>", id)
		}
		return p, nil
	}
	p.Name = rest
	return p, nil
}

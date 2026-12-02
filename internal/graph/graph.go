// Package graph defines sailor's language-neutral code graph model: nodes,
// edges, and the per-owner subgraph that is the unit of replacement in the
// store. Language indexers produce Subgraphs; the store and query layers
// consume them without knowing which language they came from.
package graph

import (
	"errors"
	"fmt"
)

// NodeKind classifies a node.
type NodeKind string

const (
	KindModule  NodeKind = "module"
	KindPackage NodeKind = "package"
	KindFile    NodeKind = "file"

	// Symbol kinds.
	KindFunc      NodeKind = "func"
	KindMethod    NodeKind = "method"
	KindType      NodeKind = "type"
	KindInterface NodeKind = "interface"
	KindVar       NodeKind = "var"
	KindConst     NodeKind = "const"
	KindField     NodeKind = "field"
)

var nodeKinds = map[NodeKind]bool{
	KindModule: true, KindPackage: true, KindFile: true,
	KindFunc: true, KindMethod: true, KindType: true, KindInterface: true,
	KindVar: true, KindConst: true, KindField: true,
}

// Valid reports whether k is a known node kind.
func (k NodeKind) Valid() bool { return nodeKinds[k] }

// IsSymbol reports whether k is a code symbol (as opposed to a container
// such as a module, package, or file).
func (k NodeKind) IsSymbol() bool {
	switch k {
	case KindModule, KindPackage, KindFile:
		return false
	}
	return k.Valid()
}

// EdgeKind classifies an edge.
type EdgeKind string

const (
	// EdgeContains links a container to what it holds: module->package,
	// package->file, type->field.
	EdgeContains EdgeKind = "CONTAINS"
	// EdgeImports links package->package.
	EdgeImports EdgeKind = "IMPORTS"
	// EdgeDefines links file->symbol declared in it.
	EdgeDefines EdgeKind = "DEFINES"
	// EdgeReferences is any use of a symbol that is not a call or a
	// function value (type usage, variable read, etc.).
	EdgeReferences EdgeKind = "REFERENCES"
	// EdgeCalls is a statically resolved call.
	EdgeCalls EdgeKind = "CALLS"
	// EdgeImplements links a concrete type to an interface it satisfies.
	EdgeImplements EdgeKind = "IMPLEMENTS"
	// EdgeEmbeds links a type to a type embedded in it.
	EdgeEmbeds EdgeKind = "EMBEDS"
	// EdgeHasMethod links a type or interface to its declared methods.
	EdgeHasMethod EdgeKind = "HAS_METHOD"
	// EdgeFuncValue is a function or method used as a value without being
	// called (e.g. registered as a handler). Treated as a caller for
	// reachability so such functions are not reported as dead code.
	EdgeFuncValue EdgeKind = "FUNC_VALUE"
)

var edgeKinds = map[EdgeKind]bool{
	EdgeContains: true, EdgeImports: true, EdgeDefines: true,
	EdgeReferences: true, EdgeCalls: true, EdgeImplements: true,
	EdgeEmbeds: true, EdgeHasMethod: true, EdgeFuncValue: true,
}

// Valid reports whether k is a known edge kind.
func (k EdgeKind) Valid() bool { return edgeKinds[k] }

// Node is a vertex in the code graph.
type Node struct {
	ID        string   `json:"id"`
	Kind      NodeKind `json:"kind"`
	Name      string   `json:"name"`
	Package   string   `json:"package,omitempty"` // import path; empty for modules
	File      string   `json:"file,omitempty"`    // path relative to the module root
	Line      int      `json:"line,omitempty"`
	EndLine   int      `json:"endLine,omitempty"`
	Signature string   `json:"signature,omitempty"`
	Doc       string   `json:"doc,omitempty"`
	Exported  bool     `json:"exported,omitempty"`
	BodyHash  string   `json:"bodyHash,omitempty"`
	// Literals holds string literals found in the symbol's body, used for
	// full-text search. Filled only when string literal indexing is on.
	Literals []string `json:"literals,omitempty"`
	// MethodSet holds language-specific method keys used to compute
	// IMPLEMENTS edges without type-checker objects: for an interface, the
	// methods it requires; for a concrete type, the methods it has
	// (including promoted ones). Two nodes match when the type's set
	// contains every key of the interface's set.
	MethodSet []string `json:"methodSet,omitempty"`
	Owner     string   `json:"owner"`
	// Rank is the node's centrality (PageRank scaled so the average
	// symbol is 1). Computed by the store over the whole root, never by
	// an indexer; 0 until first computed.
	Rank float64 `json:"rank,omitempty"`
}

// Edge is a directed relationship between two nodes. Src and Dst are node
// IDs; Dst may refer to a node owned by a different subgraph.
type Edge struct {
	Src   string   `json:"src"`
	Dst   string   `json:"dst"`
	Kind  EdgeKind `json:"kind"`
	File  string   `json:"file,omitempty"` // site of the relationship, if any
	Line  int      `json:"line,omitempty"`
	Owner string   `json:"owner"`
}

// Subgraph is every node and edge owned by one owner (normally a package).
// The store replaces a whole subgraph atomically.
type Subgraph struct {
	Owner string `json:"owner"`
	Nodes []Node `json:"nodes"`
	Edges []Edge `json:"edges"`
}

// Validate checks the subgraph's internal consistency: known kinds, a
// single owner, unique node IDs, and every edge anchored to at least one
// node of this subgraph. It returns all problems found, joined.
func (s *Subgraph) Validate() error {
	var errs []error
	if s.Owner == "" {
		errs = append(errs, errors.New("subgraph has empty owner"))
	}
	ids := make(map[string]bool, len(s.Nodes))
	for i, n := range s.Nodes {
		switch {
		case n.ID == "":
			errs = append(errs, fmt.Errorf("node[%d]: empty id", i))
		case ids[n.ID]:
			errs = append(errs, fmt.Errorf("node %q: duplicate id", n.ID))
		}
		ids[n.ID] = true
		if !n.Kind.Valid() {
			errs = append(errs, fmt.Errorf("node %q: unknown kind %q", n.ID, n.Kind))
		}
		if n.Owner != s.Owner {
			errs = append(errs, fmt.Errorf("node %q: owner %q, subgraph owner %q", n.ID, n.Owner, s.Owner))
		}
	}
	for i, e := range s.Edges {
		if e.Src == "" || e.Dst == "" {
			errs = append(errs, fmt.Errorf("edge[%d]: empty endpoint (src=%q dst=%q)", i, e.Src, e.Dst))
		}
		if !e.Kind.Valid() {
			errs = append(errs, fmt.Errorf("edge[%d] %s->%s: unknown kind %q", i, e.Src, e.Dst, e.Kind))
		}
		if e.Owner != s.Owner {
			errs = append(errs, fmt.Errorf("edge[%d] %s->%s: owner %q, subgraph owner %q", i, e.Src, e.Dst, e.Owner, s.Owner))
		}
		if e.Src != "" && e.Dst != "" && !ids[e.Src] && !ids[e.Dst] {
			errs = append(errs, fmt.Errorf("edge[%d] %s->%s: neither endpoint is in the subgraph", i, e.Src, e.Dst))
		}
	}
	return errors.Join(errs...)
}

// ValidateDetached checks an edges-only subgraph whose endpoints are owned
// by other subgraphs (e.g. computed IMPLEMENTS edges): a non-empty owner,
// no nodes, known edge kinds, non-empty endpoints, and a single owner. The
// "anchored in the subgraph" rule of Validate does not apply.
func (s *Subgraph) ValidateDetached() error {
	var errs []error
	if s.Owner == "" {
		errs = append(errs, errors.New("subgraph has empty owner"))
	}
	if len(s.Nodes) > 0 {
		errs = append(errs, fmt.Errorf("detached subgraph has %d nodes, want none", len(s.Nodes)))
	}
	for i, e := range s.Edges {
		if e.Src == "" || e.Dst == "" {
			errs = append(errs, fmt.Errorf("edge[%d]: empty endpoint (src=%q dst=%q)", i, e.Src, e.Dst))
		}
		if !e.Kind.Valid() {
			errs = append(errs, fmt.Errorf("edge[%d] %s->%s: unknown kind %q", i, e.Src, e.Dst, e.Kind))
		}
		if e.Owner != s.Owner {
			errs = append(errs, fmt.Errorf("edge[%d] %s->%s: owner %q, subgraph owner %q", i, e.Src, e.Dst, e.Owner, s.Owner))
		}
	}
	return errors.Join(errs...)
}

// Package api is sailord's query API: newline-delimited JSON requests and
// responses over a unix socket. Each request line is a Request; the
// daemon answers it with one Response line. A connection may carry many
// requests, answered in order.
//
// Requests name a directory (Params.Dir); the daemon answers for the
// indexed module root containing it. Results are the query package's
// types, wrapped with the root and module path so clients can format
// them.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/n3rio/sailor/internal/graph"
	"github.com/n3rio/sailor/internal/query"
)

// ProtocolVersion changes when requests or results change incompatibly.
// Clients compare it with Status.Protocol.
const ProtocolVersion = 2

// MaxLine bounds one request or response line.
const MaxLine = 16 << 20

// Methods.
const (
	MethodStatus  = "status"
	MethodSearch  = "search"
	MethodSymbol  = "symbol"
	MethodCallers = "callers"
	MethodCallees = "callees"
	MethodRefs    = "refs"
	MethodImpls   = "impls"
	MethodIfaces  = "ifaces"
	MethodImpact  = "impact"
	MethodDeps    = "deps"
	MethodRDeps   = "rdeps"
	MethodRepomap = "repomap"
)

// Request is one call.
type Request struct {
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// Params are the arguments of every method; each uses a subset.
type Params struct {
	// Dir is a directory inside the module to query (absolute).
	Dir string `json:"dir"`
	// Query is the search text, symbol, interface, type or package.
	Query  string `json:"query,omitempty"`
	Limit  int    `json:"limit,omitempty"`  // search results, traversal hops
	Depth  int    `json:"depth,omitempty"`  // callers, callees
	Budget int    `json:"budget,omitempty"` // repomap tokens
	Prefix string `json:"prefix,omitempty"` // repomap package prefix
	// Tests lists test symbols in traversals instead of only counting them.
	Tests bool `json:"tests,omitempty"`
}

// Response answers one Request.
type Response struct {
	ID     int64           `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

// Error codes.
const (
	CodeBadRequest  = "bad_request"
	CodeNotIndexed  = "not_indexed"
	CodeNotFound    = "not_found"
	CodeAmbiguous   = "ambiguous"
	CodeInternal    = "internal"
	CodeUnavailable = "unavailable" // client side: daemon not reachable
)

// Error is a failed call.
type Error struct {
	Code       string   `json:"code"`
	Message    string   `json:"message"`
	Candidates []string `json:"candidates,omitempty"` // CodeAmbiguous
}

func (e *Error) Error() string { return e.Message }

// IsCode reports whether err is an *Error with the given code.
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

// toError classifies a query error.
func toError(err error) *Error {
	var amb *query.AmbiguousError
	switch {
	case errors.As(err, &amb):
		return &Error{Code: CodeAmbiguous, Message: err.Error(), Candidates: amb.Candidates}
	case errors.Is(err, query.ErrNotFound):
		return &Error{Code: CodeNotFound, Message: err.Error()}
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Code: CodeInternal, Message: err.Error()}
}

func badRequest(format string, args ...any) *Error {
	return &Error{Code: CodeBadRequest, Message: fmt.Sprintf(format, args...)}
}

// Scoped is a query result with the root it was answered from.
type Scoped[T any] struct {
	Root   string `json:"root"`
	Module string `json:"module"`
	Data   T      `json:"data"`
}

// Result types per method.
type (
	SearchResult  = Scoped[[]query.Result]
	SymbolResult  = Scoped[[]graph.Node]
	WalkResult    = Scoped[query.Walk]
	DepsResult    = Scoped[query.PackageDeps]
	RepomapResult = Scoped[string]
)

// Status describes the daemon.
type Status struct {
	Version  string       `json:"version"`
	Protocol int          `json:"protocol"`
	Started  time.Time    `json:"started"`
	Roots    []RootStatus `json:"roots"`
}

// RootStatus describes one configured root.
type RootStatus struct {
	Path      string    `json:"path"`
	Module    string    `json:"module,omitempty"`
	Indexed   bool      `json:"indexed"`
	Syncing   bool      `json:"syncing"`
	LastSync  time.Time `json:"last_sync,omitzero"`
	Ranked    time.Time `json:"ranked,omitzero"`
	Syncs     int       `json:"syncs"`
	LastError string    `json:"last_error,omitempty"`
	Nodes     int       `json:"nodes"`
	Edges     int       `json:"edges"`
}

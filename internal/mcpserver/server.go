// Package mcpserver is `sailor mcp`: an MCP server whose tools answer
// code-navigation questions from a running sailord. It holds no index of
// its own; every tool call is one API request to the daemon.
//
// Tools answer for the module containing Dir (the directory the agent
// started sailor in), or for an explicit path argument. Results are
// compact text sized for an agent's context: counts are capped and long
// output is cut with a note.
package mcpserver

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/n3rio/sailor/internal/api"
	"github.com/n3rio/sailor/internal/query"
)

// Caps on what one tool call returns.
const (
	defaultSearch  = 10
	maxSearch      = 30
	defaultHops    = 50
	maxHops        = 200
	maxDepth       = 5
	defaultBudget  = 2000
	maxBudget      = 8000
	MaxOutputBytes = 40000
)

// Config configures the server.
type Config struct {
	Client *api.Client
	// Dir is the directory relative paths resolve against and the module
	// queried when a tool gets no path (absolute).
	Dir     string
	Version string
}

const instructions = `sailor indexes Go code into a graph: symbols (funcs, methods, types, fields, vars) and how they connect (calls, references, interface implementations, imports).

For Go code, prefer these tools over grep/rg/find:
- "where is the code that does X?" -> search (by concept, not exact text)
- "who calls X / what does X call?" -> callers / callees (follow interface dispatch)
- "what breaks if I change X?" -> impact
- "what implements this interface?" -> implementations
- orientation in an unfamiliar repo -> repomap

Symbols can be bare names (HandleStoreDelete), Type.Method, pkg.Name, or the IDs the tools print (internal/workers#StoreDeleteHandler.HandleStoreDelete). If a name is ambiguous the error lists the IDs to retry with. Results give file:line; read those lines rather than whole files. Traversals list production code and only count test symbols; pass include_tests to list them.`

// New returns the server with every tool registered.
func New(cfg Config) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "sailor", Version: cfg.Version},
		&mcp.ServerOptions{Instructions: instructions, Capabilities: &mcp.ServerCapabilities{}})
	h := &handlers{cfg: cfg}
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true}

	mcp.AddTool(s, &mcp.Tool{Name: "search", Annotations: ro, Description: "Find Go code by concept: describe what it does in a few words " +
		`("verify webhook signature", "retry with backoff", "delete store"). Use this instead of grep/rg to locate functionality. ` +
		"Returns ranked symbols with signature, doc, file:line, and their top callers and callees."}, h.search)
	mcp.AddTool(s, &mcp.Tool{Name: "symbol", Annotations: ro, Description: "Show a Go symbol: kind, signature, doc comment, file:line range, " +
		"string literals it uses. Lists all candidates if the name is ambiguous."}, h.symbol)
	mcp.AddTool(s, &mcp.Tool{Name: "callers", Annotations: ro, Description: "Who calls a Go function or method, including calls through interfaces " +
		"(marked via) and function values. depth > 1 follows callers of callers. Use instead of grepping for the name."}, h.walk(api.MethodCallers))
	mcp.AddTool(s, &mcp.Tool{Name: "callees", Annotations: ro, Description: "What a Go function or method calls, with call sites. " +
		"depth > 1 follows further."}, h.walk(api.MethodCallees))
	mcp.AddTool(s, &mcp.Tool{Name: "refs", Annotations: ro, Description: "Every direct use of a Go symbol (calls, references, embeddings) " +
		"with file:line. Works for types, fields, vars and consts, not just functions."}, h.refs)
	mcp.AddTool(s, &mcp.Tool{Name: "implementations", Annotations: ro, Description: "Types that implement a Go interface " +
		"(including through embedding)."}, h.named(api.MethodImpls))
	mcp.AddTool(s, &mcp.Tool{Name: "interfaces", Annotations: ro, Description: "Interfaces a Go type implements."}, h.named(api.MethodIfaces))
	mcp.AddTool(s, &mcp.Tool{Name: "impact", Annotations: ro, Description: "Everything that transitively depends on a Go symbol: what could " +
		"break if you change its signature or behavior. Follows calls, references and interface dispatch."}, h.impact)
	mcp.AddTool(s, &mcp.Tool{Name: "packages", Annotations: ro, Description: "A Go package's imports and the module packages that import it."}, h.packages)
	mcp.AddTool(s, &mcp.Tool{Name: "repomap", Annotations: ro, Description: "Overview of the module: its most central symbols grouped by package, " +
		"within a token budget. Start here in an unfamiliar repo; prefix narrows to a package subtree."}, h.repomap)
	mcp.AddTool(s, &mcp.Tool{Name: "status", Annotations: ro, Description: "Which modules sailor indexes and whether their index is current."}, h.status)
	return s
}

// Tool inputs. Path is optional everywhere: a file or directory inside
// the module to query, absolute or relative to the working directory.
type (
	searchIn struct {
		Query string `json:"query" jsonschema:"what the code does, in a few words"`
		Limit int    `json:"limit,omitempty" jsonschema:"number of results (default 10, max 30)"`
		Path  string `json:"path,omitempty" jsonschema:"file or directory inside the module to search (default: working directory)"`
	}
	symbolIn struct {
		Name string `json:"name" jsonschema:"symbol name, Type.Method, pkg.Name, or an ID printed by another tool"`
		Path string `json:"path,omitempty" jsonschema:"file or directory inside the module (default: working directory)"`
	}
	walkIn struct {
		Symbol string `json:"symbol" jsonschema:"function or method: name, Type.Method, or an ID printed by another tool"`
		Depth  int    `json:"depth,omitempty" jsonschema:"levels to follow (default 1, max 5)"`
		Limit  int    `json:"limit,omitempty" jsonschema:"maximum results (default 50, max 200)"`
		Path   string `json:"path,omitempty" jsonschema:"file or directory inside the module (default: working directory)"`
		Tests  bool   `json:"include_tests,omitempty" jsonschema:"also list symbols in _test.go files (default: only counted)"`
	}
	refsIn struct {
		Symbol string `json:"symbol" jsonschema:"any symbol: name, Type.Member, pkg.Name, or an ID printed by another tool"`
		Limit  int    `json:"limit,omitempty" jsonschema:"maximum results (default 50, max 200)"`
		Path   string `json:"path,omitempty" jsonschema:"file or directory inside the module (default: working directory)"`
		Tests  bool   `json:"include_tests,omitempty" jsonschema:"also list symbols in _test.go files (default: only counted)"`
	}
	namedIn struct {
		Name  string `json:"name" jsonschema:"interface (for implementations) or type (for interfaces): name or ID"`
		Path  string `json:"path,omitempty" jsonschema:"file or directory inside the module (default: working directory)"`
		Tests bool   `json:"include_tests,omitempty" jsonschema:"also list symbols in _test.go files (default: only counted)"`
	}
	packageIn struct {
		Package string `json:"package" jsonschema:"package import path, or its path relative to the module (internal/store)"`
		Path    string `json:"path,omitempty" jsonschema:"file or directory inside the module (default: working directory)"`
	}
	repomapIn struct {
		Budget int    `json:"budget,omitempty" jsonschema:"approximate size in tokens (default 2000, max 8000)"`
		Prefix string `json:"prefix,omitempty" jsonschema:"only packages under this path, relative to the module (internal/store)"`
		Path   string `json:"path,omitempty" jsonschema:"file or directory inside the module (default: working directory)"`
	}
	statusIn struct{}
)

type handlers struct{ cfg Config }

// dir resolves a tool's path argument.
func (h *handlers) dir(path string) string {
	switch {
	case path == "":
		return h.cfg.Dir
	case filepath.IsAbs(path):
		return filepath.Clean(path)
	}
	return filepath.Join(h.cfg.Dir, path)
}

// text wraps output as a tool result, cutting it at MaxOutputBytes.
func text(s string) *mcp.CallToolResult {
	if len(s) > MaxOutputBytes {
		cut := strings.LastIndexByte(s[:MaxOutputBytes], '\n')
		if cut <= 0 {
			cut = MaxOutputBytes
		}
		s = s[:cut] + fmt.Sprintf("\n... output cut at %d bytes; narrow the query (lower limit/depth/budget, or a prefix)\n", MaxOutputBytes)
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

// clamp returns v, or def when v <= 0, capped at max.
func clamp(v, def, max int) int {
	if v <= 0 {
		return def
	}
	return min(v, max)
}

func (h *handlers) call(ctx context.Context, method string, p api.Params) (*mcp.CallToolResult, any, error) {
	out, _, err := h.cfg.Client.Text(ctx, method, p)
	if err != nil {
		return nil, nil, err
	}
	return text(out), nil, nil
}

func (h *handlers) search(ctx context.Context, _ *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, any, error) {
	return h.call(ctx, api.MethodSearch, api.Params{Dir: h.dir(in.Path), Query: in.Query, Limit: clamp(in.Limit, defaultSearch, maxSearch)})
}

func (h *handlers) symbol(ctx context.Context, _ *mcp.CallToolRequest, in symbolIn) (*mcp.CallToolResult, any, error) {
	return h.call(ctx, api.MethodSymbol, api.Params{Dir: h.dir(in.Path), Query: in.Name})
}

func (h *handlers) walk(method string) mcp.ToolHandlerFor[walkIn, any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in walkIn) (*mcp.CallToolResult, any, error) {
		return h.call(ctx, method, api.Params{Dir: h.dir(in.Path), Query: in.Symbol,
			Depth: clamp(in.Depth, 1, maxDepth), Limit: clamp(in.Limit, defaultHops, maxHops), Tests: in.Tests})
	}
}

func (h *handlers) refs(ctx context.Context, _ *mcp.CallToolRequest, in refsIn) (*mcp.CallToolResult, any, error) {
	return h.call(ctx, api.MethodRefs, api.Params{Dir: h.dir(in.Path), Query: in.Symbol, Limit: clamp(in.Limit, defaultHops, maxHops), Tests: in.Tests})
}

func (h *handlers) impact(ctx context.Context, _ *mcp.CallToolRequest, in refsIn) (*mcp.CallToolResult, any, error) {
	return h.call(ctx, api.MethodImpact, api.Params{Dir: h.dir(in.Path), Query: in.Symbol, Limit: clamp(in.Limit, defaultHops, maxHops), Tests: in.Tests})
}

func (h *handlers) named(method string) mcp.ToolHandlerFor[namedIn, any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in namedIn) (*mcp.CallToolResult, any, error) {
		return h.call(ctx, method, api.Params{Dir: h.dir(in.Path), Query: in.Name, Tests: in.Tests})
	}
}

func (h *handlers) packages(ctx context.Context, _ *mcp.CallToolRequest, in packageIn) (*mcp.CallToolResult, any, error) {
	var r api.DepsResult
	if err := h.cfg.Client.Call(ctx, api.MethodDeps, api.Params{Dir: h.dir(in.Path), Query: in.Package}, &r); err != nil {
		return nil, nil, err
	}
	return text(query.FormatDeps(r.Data, r.Module, true, true)), nil, nil
}

func (h *handlers) repomap(ctx context.Context, _ *mcp.CallToolRequest, in repomapIn) (*mcp.CallToolResult, any, error) {
	return h.call(ctx, api.MethodRepomap, api.Params{Dir: h.dir(in.Path), Prefix: in.Prefix, Budget: clamp(in.Budget, defaultBudget, maxBudget)})
}

func (h *handlers) status(ctx context.Context, _ *mcp.CallToolRequest, _ statusIn) (*mcp.CallToolResult, any, error) {
	st, err := h.cfg.Client.Status(ctx)
	if err != nil {
		return nil, nil, err
	}
	return text(api.FormatStatus(st, time.Now())), nil, nil
}

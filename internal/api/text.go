package api

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/n3rio/sailor/internal/query"
)

// QueryMethods are the methods Text renders, in help order.
var QueryMethods = []string{
	MethodSearch, MethodSymbol, MethodCallers, MethodCallees, MethodRefs, MethodImpls,
	MethodIfaces, MethodImpact, MethodDeps, MethodRDeps, MethodRepomap,
}

// Text calls a query method and renders its result as the text the CLI
// and the MCP tools show. It also returns the decoded result, for JSON
// output.
func (c *Client) Text(ctx context.Context, method string, p Params) (string, any, error) {
	walk := func(title string) (string, any, error) {
		var r WalkResult
		if err := c.Call(ctx, method, p, &r); err != nil {
			return "", nil, err
		}
		return query.FormatWalk(r.Data, title, r.Module), r, nil
	}
	switch method {
	case MethodSearch:
		var r SearchResult
		if err := c.Call(ctx, method, p, &r); err != nil {
			return "", nil, err
		}
		if len(r.Data) == 0 {
			return fmt.Sprintf("no symbols match %q\n", p.Query), r, nil
		}
		return query.FormatResults(r.Data, r.Module), r, nil
	case MethodSymbol:
		var r SymbolResult
		if err := c.Call(ctx, method, p, &r); err != nil {
			return "", nil, err
		}
		if len(r.Data) == 1 {
			return query.FormatNode(r.Data[0], r.Module), r, nil
		}
		return fmt.Sprintf("%d symbols named %q:\n%s", len(r.Data), p.Query, query.FormatNodes(r.Data, r.Module)), r, nil
	case MethodCallers:
		return walk("callers of")
	case MethodCallees:
		return walk("callees of")
	case MethodRefs:
		return walk("uses of")
	case MethodImpls:
		return walk("implementations of")
	case MethodIfaces:
		return walk("interfaces implemented by")
	case MethodImpact:
		return walk("impact of changing")
	case MethodDeps, MethodRDeps:
		var r DepsResult
		if err := c.Call(ctx, method, p, &r); err != nil {
			return "", nil, err
		}
		return query.FormatDeps(r.Data, r.Module, method == MethodDeps, method == MethodRDeps), r, nil
	case MethodRepomap:
		var r RepomapResult
		if err := c.Call(ctx, method, p, &r); err != nil {
			return "", nil, err
		}
		return r.Data, r, nil
	}
	return "", nil, badRequest("unknown method %q", method)
}

// FormatStatus renders a daemon status.
func FormatStatus(s Status, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "sailord %s, up %s, protocol %d\n", s.Version, now.Sub(s.Started).Round(time.Second), s.Protocol)
	if len(s.Roots) == 0 {
		b.WriteString("no roots configured\n")
	}
	for _, r := range s.Roots {
		state := "indexed"
		switch {
		case !r.Indexed:
			state = "not indexed yet"
		case r.Syncing:
			state = "syncing"
		}
		fmt.Fprintf(&b, "%s  %s  [%s]\n", r.Path, r.Module, state)
		if r.Indexed {
			fmt.Fprintf(&b, "  %d nodes, %d edges, %d syncs", r.Nodes, r.Edges, r.Syncs)
			if !r.LastSync.IsZero() {
				fmt.Fprintf(&b, ", last sync %s ago", now.Sub(r.LastSync).Round(time.Second))
			}
			if !r.Ranked.IsZero() {
				fmt.Fprintf(&b, ", ranked %s ago", now.Sub(r.Ranked).Round(time.Second))
			}
			b.WriteString("\n")
		}
		if r.LastError != "" {
			fmt.Fprintf(&b, "  last error: %s\n", r.LastError)
		}
	}
	return b.String()
}

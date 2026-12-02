package query

import (
	"fmt"
	"strings"

	"github.com/n3rio/sailor/internal/graph"
)

// Text rendering for people and agents. IDs are shown relative to the
// module ("internal/workers#Handler.Run"); Symbol accepts them back.

// ShortID strips the module path from an ID.
func ShortID(id, mod string) string {
	for _, p := range []string{"pkg:", "file:", ""} {
		if rest, ok := strings.CutPrefix(id, p+mod+"/"); ok && mod != "" {
			return p + rest
		}
		if rest, ok := strings.CutPrefix(id, p+mod+"#"); ok && mod != "" {
			return p + "#" + rest
		}
	}
	return id
}

// FormatResults renders search results.
func FormatResults(rs []Result, mod string) string {
	if len(rs) == 0 {
		return "no results\n"
	}
	var b strings.Builder
	for i, r := range rs {
		n := r.Node
		fmt.Fprintf(&b, "%d. %s %s  %s\n", i+1, n.Kind, ShortID(n.ID, mod), loc(n))
		if n.Signature != "" {
			fmt.Fprintf(&b, "   %s\n", n.Signature)
		}
		if d := firstLine(n.Doc); d != "" {
			fmt.Fprintf(&b, "   // %s\n", d)
		}
		if len(r.Methods) > 0 {
			fmt.Fprintf(&b, "   methods: %s\n", siteList(r.Methods, mod))
		}
		if len(r.Callers) > 0 {
			fmt.Fprintf(&b, "   called by: %s\n", siteList(r.Callers, mod))
		}
		if len(r.Callees) > 0 {
			fmt.Fprintf(&b, "   calls: %s\n", siteList(r.Callees, mod))
		}
	}
	return b.String()
}

func siteList(ss []Site, mod string) string {
	parts := make([]string, len(ss))
	for i, s := range ss {
		parts[i] = fmt.Sprintf("%s (%s:%d)", ShortID(s.ID, mod), s.File, s.Line)
		if s.Via != "" {
			parts[i] = fmt.Sprintf("%s (%s:%d, via %s)", ShortID(s.ID, mod), s.File, s.Line, ShortID(s.Via, mod))
		}
	}
	return strings.Join(parts, ", ")
}

func loc(n graph.Node) string {
	switch {
	case n.File == "":
		return ""
	case n.EndLine > n.Line:
		return fmt.Sprintf("%s:%d-%d", n.File, n.Line, n.EndLine)
	case n.Line > 0:
		return fmt.Sprintf("%s:%d", n.File, n.Line)
	}
	return n.File
}

// FormatNode renders one symbol in full.
func FormatNode(n graph.Node, mod string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s  %s\n", n.Kind, ShortID(n.ID, mod), loc(n))
	if n.Signature != "" {
		fmt.Fprintf(&b, "  %s\n", n.Signature)
	}
	if n.Doc != "" {
		for _, l := range strings.Split(n.Doc, "\n") {
			fmt.Fprintf(&b, "  // %s\n", l)
		}
	}
	fmt.Fprintf(&b, "  rank %.2f", n.Rank)
	if n.Exported {
		b.WriteString(", exported")
	}
	if isTest(n) {
		b.WriteString(", test")
	}
	b.WriteString("\n")
	if len(n.Literals) > 0 {
		lits := n.Literals
		more := ""
		if len(lits) > 5 {
			lits, more = lits[:5], fmt.Sprintf(" (+%d more)", len(n.Literals)-5)
		}
		fmt.Fprintf(&b, "  strings: %q%s\n", lits, more)
	}
	return b.String()
}

// FormatNodes renders several candidate symbols, one line each.
func FormatNodes(ns []graph.Node, mod string) string {
	var b strings.Builder
	for _, n := range ns {
		fmt.Fprintf(&b, "%s %s  %s\n", n.Kind, ShortID(n.ID, mod), loc(n))
	}
	return b.String()
}

// FormatWalk renders a traversal under title ("callers of", ...).
func FormatWalk(w Walk, title, mod string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s (%d)\n", title, ShortID(w.From.ID, mod), len(w.Hops))
	for _, h := range w.Hops {
		indent := strings.Repeat("  ", h.Depth)
		kind := string(h.Node.Kind)
		if kind == "" {
			kind = "external"
		}
		fmt.Fprintf(&b, "%s%s %s", indent, kind, ShortID(h.Node.ID, mod))
		if h.File != "" {
			fmt.Fprintf(&b, "  at %s:%d", h.File, h.Line)
		}
		if h.Kind != graph.EdgeCalls && h.Kind != graph.EdgeImplements {
			fmt.Fprintf(&b, "  [%s]", h.Kind)
		}
		if h.Via != "" {
			fmt.Fprintf(&b, "  via %s", ShortID(h.Via, mod))
		}
		b.WriteString("\n")
	}
	if w.Tests > 0 {
		fmt.Fprintf(&b, "(+%d test symbols not listed; list them with -tests (CLI) or include_tests (MCP))\n", w.Tests)
	}
	if w.Truncated {
		b.WriteString("(truncated; raise the limit for more)\n")
	}
	return b.String()
}

// FormatDeps renders a package's imports and importers.
func FormatDeps(d PackageDeps, mod string, imports, importers bool) string {
	var b strings.Builder
	rel := func(p string) string {
		if r, ok := strings.CutPrefix(p, mod+"/"); ok {
			return r
		}
		return p
	}
	if imports {
		fmt.Fprintf(&b, "%s imports (%d):\n", rel(d.Path), len(d.Imports))
		for _, p := range d.Imports {
			fmt.Fprintf(&b, "  %s\n", rel(p))
		}
	}
	if importers {
		fmt.Fprintf(&b, "%s is imported by (%d):\n", rel(d.Path), len(d.ImportedBy))
		for _, p := range d.ImportedBy {
			fmt.Fprintf(&b, "  %s\n", rel(p))
		}
	}
	return b.String()
}

package store

import (
	"strings"
	"unicode"

	"github.com/n3rio/sailor/internal/graph"
)

// SplitIdent splits an identifier into its words: camelCase, PascalCase,
// acronyms and digit runs ("HTTPServer" -> HTTP Server, "parseJSON2Map" ->
// parse JSON 2 Map). Underscores and other non-alphanumerics separate words
// and are dropped.
func SplitIdent(s string) []string {
	var words []string
	rs := []rune(s)
	start := -1
	flush := func(end int) {
		if start >= 0 && end > start {
			words = append(words, string(rs[start:end]))
		}
		start = -1
	}
	for i, r := range rs {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush(i)
			continue
		}
		if start < 0 {
			start = i
			continue
		}
		prev := rs[i-1]
		switch {
		case unicode.IsDigit(r) != unicode.IsDigit(prev):
			// letter<->digit boundary
			flush(i)
			start = i
		case unicode.IsUpper(r) && unicode.IsLower(prev):
			// fooBar: boundary before B
			flush(i)
			start = i
		case unicode.IsLower(r) && unicode.IsUpper(prev) && i-1 > start:
			// HTTPServer: boundary before the S of "Server"
			flush(i - 1)
			start = i - 1
		}
	}
	flush(len(rs))
	return words
}

// searchName builds the FTS name column for a node: the raw name (so exact
// identifier queries match), its split words, and for members the split
// words of the owning type (so "store delete handler" finds methods of
// StoreDeleteHandler).
func searchName(n graph.Node) string {
	parts := []string{n.Name}
	parts = append(parts, SplitIdent(n.Name)...)
	if n.Kind == graph.KindMethod || n.Kind == graph.KindField {
		if p, err := graph.ParseSymbolID(n.ID); err == nil && p.Type != "" {
			parts = append(parts, p.Type)
			parts = append(parts, SplitIdent(p.Type)...)
		}
	}
	return strings.Join(parts, " ")
}

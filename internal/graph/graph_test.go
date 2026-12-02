package graph

import (
	"strings"
	"testing"
)

func TestIDs(t *testing.T) {
	tests := []struct {
		got, want string
	}{
		{ModuleID("github.com/x/y"), "mod:github.com/x/y"},
		{PackageID("github.com/x/y/internal/z"), "pkg:github.com/x/y/internal/z"},
		{FileID("github.com/x/y/internal/z", "z.go"), "file:github.com/x/y/internal/z/z.go"},
		{SymbolID("github.com/x/y/internal/z", "Run"), "github.com/x/y/internal/z#Run"},
		{MemberID("github.com/x/y/internal/z", "Server", "Start"), "github.com/x/y/internal/z#Server.Start"},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("got %q, want %q", tt.got, tt.want)
		}
	}
}

func TestParseSymbolID(t *testing.T) {
	tests := []struct {
		id   string
		want ParsedSymbolID
	}{
		{"github.com/x/y#Run", ParsedSymbolID{ImportPath: "github.com/x/y", Name: "Run"}},
		{"github.com/x/y#Server.Start", ParsedSymbolID{ImportPath: "github.com/x/y", Type: "Server", Name: "Start"}},
		// Dots in the import path must not be mistaken for the member separator.
		{"gopkg.in/yaml.v3#Node.Decode", ParsedSymbolID{ImportPath: "gopkg.in/yaml.v3", Type: "Node", Name: "Decode"}},
		{"gopkg.in/yaml.v3#Marshal", ParsedSymbolID{ImportPath: "gopkg.in/yaml.v3", Name: "Marshal"}},
		{"main#main", ParsedSymbolID{ImportPath: "main", Name: "main"}},
	}
	for _, tt := range tests {
		got, err := ParseSymbolID(tt.id)
		if err != nil {
			t.Errorf("ParseSymbolID(%q): unexpected error: %v", tt.id, err)
			continue
		}
		if got != tt.want {
			t.Errorf("ParseSymbolID(%q) = %+v, want %+v", tt.id, got, tt.want)
		}
	}
}

func TestParseSymbolIDRoundTrip(t *testing.T) {
	for _, id := range []string{
		SymbolID("gopkg.in/yaml.v3", "Unmarshal"),
		MemberID("github.com/a/b.c/d", "T", "M"),
	} {
		p, err := ParseSymbolID(id)
		if err != nil {
			t.Fatalf("ParseSymbolID(%q): %v", id, err)
		}
		var back string
		if p.Type == "" {
			back = SymbolID(p.ImportPath, p.Name)
		} else {
			back = MemberID(p.ImportPath, p.Type, p.Name)
		}
		if back != id {
			t.Errorf("round trip %q -> %q", id, back)
		}
	}
}

func TestParseSymbolIDInvalid(t *testing.T) {
	for _, id := range []string{
		"",
		"noHash",
		"#Name",
		"github.com/x/y#",
		"github.com/x/y#.Start",
		"github.com/x/y#Server.",
		"github.com/x/y#A.B.C",
	} {
		if _, err := ParseSymbolID(id); err == nil {
			t.Errorf("ParseSymbolID(%q): expected error, got nil", id)
		}
	}
}

func TestKinds(t *testing.T) {
	if !KindMethod.IsSymbol() || !KindField.IsSymbol() {
		t.Error("method and field should be symbols")
	}
	if KindPackage.IsSymbol() || KindFile.IsSymbol() || KindModule.IsSymbol() {
		t.Error("containers should not be symbols")
	}
	if NodeKind("bogus").Valid() || NodeKind("bogus").IsSymbol() {
		t.Error("unknown node kind reported valid")
	}
	if !EdgeFuncValue.Valid() || EdgeKind("bogus").Valid() {
		t.Error("edge kind validity wrong")
	}
}

func validSubgraph() Subgraph {
	const owner = "github.com/x/y"
	return Subgraph{
		Owner: owner,
		Nodes: []Node{
			{ID: PackageID(owner), Kind: KindPackage, Name: "y", Package: owner, Owner: owner},
			{ID: SymbolID(owner, "Run"), Kind: KindFunc, Name: "Run", Package: owner, Owner: owner},
		},
		Edges: []Edge{
			{Src: SymbolID(owner, "Run"), Dst: SymbolID("github.com/other", "Helper"), Kind: EdgeCalls, Owner: owner},
			// Edge into the subgraph from outside it (module CONTAINS package).
			{Src: ModuleID("github.com/x/y"), Dst: PackageID(owner), Kind: EdgeContains, Owner: owner},
		},
	}
}

func TestSubgraphValidateOK(t *testing.T) {
	s := validSubgraph()
	if err := s.Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSubgraphValidateErrors(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Subgraph)
		wantErr string
	}{
		{"empty owner", func(s *Subgraph) { s.Owner = ""; s.Nodes = nil; s.Edges = nil }, "empty owner"},
		{"empty node id", func(s *Subgraph) { s.Nodes[1].ID = "" }, "empty id"},
		{"duplicate node", func(s *Subgraph) { s.Nodes[1].ID = s.Nodes[0].ID }, "duplicate id"},
		{"bad node kind", func(s *Subgraph) { s.Nodes[1].Kind = "bogus" }, "unknown kind"},
		{"foreign node owner", func(s *Subgraph) { s.Nodes[1].Owner = "other" }, "owner \"other\""},
		{"bad edge kind", func(s *Subgraph) { s.Edges[0].Kind = "bogus" }, "unknown kind"},
		{"foreign edge owner", func(s *Subgraph) { s.Edges[0].Owner = "other" }, "owner \"other\""},
		{"empty endpoint", func(s *Subgraph) { s.Edges[0].Dst = "" }, "empty endpoint"},
		{"dangling edge", func(s *Subgraph) { s.Edges[0].Src = "a#X"; s.Edges[0].Dst = "b#Y" }, "neither endpoint"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := validSubgraph()
			tt.mutate(&s)
			err := s.Validate()
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error %q does not contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestSubgraphValidateDetached(t *testing.T) {
	ok := Subgraph{Owner: "impl:m", Edges: []Edge{
		{Src: "a#T", Dst: "b#I", Kind: EdgeImplements, Owner: "impl:m"},
	}}
	if err := ok.ValidateDetached(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The same subgraph fails Validate: neither endpoint is in it.
	if err := ok.Validate(); err == nil {
		t.Error("Validate should reject a detached subgraph")
	}

	tests := []struct {
		name    string
		mutate  func(*Subgraph)
		wantErr string
	}{
		{"empty owner", func(s *Subgraph) { s.Owner = ""; s.Edges = nil }, "empty owner"},
		{"has nodes", func(s *Subgraph) { s.Nodes = []Node{{ID: "x", Kind: KindFunc, Owner: "impl:m"}} }, "want none"},
		{"empty endpoint", func(s *Subgraph) { s.Edges[0].Src = "" }, "empty endpoint"},
		{"bad kind", func(s *Subgraph) { s.Edges[0].Kind = "bogus" }, "unknown kind"},
		{"foreign owner", func(s *Subgraph) { s.Edges[0].Owner = "other" }, "owner \"other\""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := Subgraph{Owner: ok.Owner, Edges: append([]Edge(nil), ok.Edges...)}
			tt.mutate(&s)
			err := s.ValidateDetached()
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error %v does not contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestSubgraphValidateReportsAll(t *testing.T) {
	s := validSubgraph()
	s.Nodes[1].Kind = "bogus"
	s.Edges[0].Kind = "bogus"
	err := s.Validate()
	if err == nil || strings.Count(err.Error(), "unknown kind") != 2 {
		t.Fatalf("expected both problems reported, got: %v", err)
	}
}

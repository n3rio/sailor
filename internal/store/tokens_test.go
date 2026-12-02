package store

import (
	"reflect"
	"testing"

	"github.com/n3rio/sailor/internal/graph"
)

func TestSplitIdent(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{"HandleStoreDelete", []string{"Handle", "Store", "Delete"}},
		{"handleStoreDelete", []string{"handle", "Store", "Delete"}},
		{"HTTPServer", []string{"HTTP", "Server"}},
		{"parseJSON2Map", []string{"parse", "JSON", "2", "Map"}},
		{"store_delete_handler", []string{"store", "delete", "handler"}},
		{"ID", []string{"ID"}},
		{"x", []string{"x"}},
		{"init~1", []string{"init", "1"}},
		{"", nil},
		{"__", nil},
		{"ÜberGroß", []string{"Über", "Groß"}},
	}
	for _, tt := range tests {
		if got := SplitIdent(tt.in); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("SplitIdent(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestSearchName(t *testing.T) {
	fn := graph.Node{ID: "m/p#parseHTTP", Kind: graph.KindFunc, Name: "parseHTTP"}
	if got := searchName(fn); got != "parseHTTP parse HTTP" {
		t.Errorf("func: %q", got)
	}
	m := graph.Node{ID: "m/p#StoreDeleteHandler.Run", Kind: graph.KindMethod, Name: "Run"}
	if got := searchName(m); got != "Run Run StoreDeleteHandler Store Delete Handler" {
		t.Errorf("method: %q", got)
	}
	// Non-symbol IDs must not break it.
	p := graph.Node{ID: "pkg:m/p", Kind: graph.KindPackage, Name: "p"}
	if got := searchName(p); got != "p p" {
		t.Errorf("package: %q", got)
	}
}

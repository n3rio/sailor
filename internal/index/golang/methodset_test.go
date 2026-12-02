package golang

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"reflect"
	"testing"
)

// check type-checks a single-file package from source.
func check(t *testing.T, src string) *types.Package {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	conf := types.Config{Importer: importer.Default()}
	pkg, err := conf.Check("example.com/p", fset, []*ast.File{f}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return pkg
}

func lookupType(t *testing.T, p *types.Package, name string) *types.TypeName {
	t.Helper()
	tn, ok := p.Scope().Lookup(name).(*types.TypeName)
	if !ok {
		t.Fatalf("type %s not found", name)
	}
	return tn
}

func TestMethodSetKeys(t *testing.T) {
	p := check(t, `package p

type Logger interface {
	Logf(format string, args ...any)
	flush() error
}

type L struct{}

func (L) Logf(f string, a ...any) {}
func (*L) flush() error           { return nil }

type Num interface{ ~int | ~float64 }

type G[T any] struct{}

func (G[T]) M() {}

type A = L

type P *L
`)
	got := methodSet(lookupType(t, p, "Logger"))
	want := []string{"Logf(string,...any)()", "example.com/p.flush()(error)"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("interface keys = %v, want %v", got, want)
	}
	// Parameter names differ from the interface; keys must still match.
	if got := methodSet(lookupType(t, p, "L")); !reflect.DeepEqual(got, want) {
		t.Errorf("concrete keys = %v, want %v", got, want)
	}
	for _, name := range []string{"Num", "G", "A", "P"} {
		if ms := methodSet(lookupType(t, p, name)); ms != nil {
			t.Errorf("%s: expected nil method set, got %v", name, ms)
		}
	}
}

func TestAPIHash(t *testing.T) {
	base := `package p

func Exported() int { return 1 }
func hidden() int   { return 2 }

type T struct{ X int }

func (T) M() {}
`
	h1 := apiHash(check(t, base))
	if h1 == "" || h1 != apiHash(check(t, base)) {
		t.Fatalf("hash not stable: %q", h1)
	}
	tests := []struct {
		name    string
		src     string
		changed bool
	}{
		{"unexported func changed", `package p

func Exported() int { return 1 }
func hidden() string { return "" }

type T struct{ X int }

func (T) M() {}
`, false},
		{"exported signature changed", `package p

func Exported() string { return "" }
func hidden() int      { return 2 }

type T struct{ X int }

func (T) M() {}
`, true},
		{"exported method added", `package p

func Exported() int { return 1 }
func hidden() int   { return 2 }

type T struct{ X int }

func (T) M() {}
func (T) N() {}
`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := apiHash(check(t, tt.src)) != h1; got != tt.changed {
				t.Errorf("changed = %v, want %v", got, tt.changed)
			}
		})
	}
	if apiHash(nil) != "" {
		t.Error("nil package should hash to empty")
	}
}

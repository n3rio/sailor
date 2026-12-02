package golang

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/n3rio/sailor/internal/index"
)

// writeModule creates a module in a temp dir from path -> content.
func writeModule(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func pkgPaths(r *index.Result) []string {
	var out []string
	for _, p := range r.Packages {
		out = append(out, p.ImportPath)
	}
	return out
}

// Indexing a subset must give exactly the same packages as a full index,
// including when a package outside the subset (worker) sits on the import
// path between two packages in it (cmd/app -> worker -> store).
func TestSubsetMatchesFull(t *testing.T) {
	f := full(t)
	sub, err := New().Index(context.Background(), basicDir, index.Options{
		IncludeTests: true, StringLiterals: true, Patterns: []string{"./store", "./cmd/app"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{app, store, store + "_test"}
	if got := pkgPaths(sub); !reflect.DeepEqual(got, want) {
		t.Fatalf("packages = %v, want %v", got, want)
	}
	byPath := map[string]index.Package{}
	for _, p := range f.Packages {
		byPath[p.ImportPath] = p
	}
	for _, p := range sub.Packages {
		if !reflect.DeepEqual(p, byPath[p.ImportPath]) {
			t.Errorf("%s differs between subset and full index", p.ImportPath)
		}
	}
	if len(sub.Diagnostics) != 0 {
		t.Errorf("diagnostics: %v", sub.Diagnostics)
	}
}

func TestPlan(t *testing.T) {
	lp := func(path string, imports ...string) *listPkg {
		return &listPkg{ImportPath: path, Name: filepath.Base(path), Dir: "/m/" + path, GoFiles: []string{"x.go"}, Imports: imports}
	}
	a := lp("m/a", "fmt")
	a.TestGoFiles = []string{"a_test.go"}
	a.TestImports = []string{"testing", "m/d"}
	a.XTestGoFiles = []string{"x_test.go"}
	a.XTestImports = []string{"m/a", "m/b"}
	b := lp("m/b", "m/a")        // on the path c -> b -> a
	c := lp("m/c", "m/b", "m/d") // matched
	d := lp("m/d", "strings")    // module dependency: still from source
	e := lp("m/e", "m/a")        // nothing matched imports it
	mod := map[string]*listPkg{"m/a": a, "m/b": b, "m/c": c, "m/d": d, "m/e": e}

	units := plan(mod, []*listPkg{a, c}, true)
	var got []string
	for p, u := range units {
		got = append(got, p+map[bool]string{true: "+", false: "-"}[u.emit])
	}
	sort.Strings(got)
	if want := []string{"m/a+", "m/a_test+", "m/b-", "m/c+", "m/d-"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("units = %v, want %v", got, want)
	}
	ua := units["m/a"]
	if ua.id != "m/a [m/a.test]" || len(ua.files) != 2 || !slices.Contains(ua.imports, "m/d") {
		t.Errorf("test variant of m/a = %+v", ua)
	}
	if x := units["m/a_test"]; !x.xtest || !reflect.DeepEqual(x.imports, []string{"m/a", "m/b"}) {
		t.Errorf("xtest unit = %+v", x)
	}
	if got, want := externalImports(units), []string{"fmt", "strings", "testing"}; !reflect.DeepEqual(got, want) {
		t.Errorf("externalImports = %v, want %v", got, want)
	}

	// Without tests there are no test variants or xtest units.
	units = plan(mod, []*listPkg{a, c}, false)
	if _, ok := units["m/a_test"]; ok || len(units["m/a"].files) != 1 {
		t.Errorf("tests off: units = %v", units)
	}
}

func TestPlanImportMap(t *testing.T) {
	p := &listPkg{ImportPath: "m/a", Imports: []string{"vendor/x"}, ImportMap: map[string]string{"x": "vendor/x"}}
	if got := resolve(p, []string{"x", "y"}); !reflect.DeepEqual(got, []string{"vendor/x", "y"}) {
		t.Errorf("resolve = %v", got)
	}
}

func TestImportCycleDoesNotHang(t *testing.T) {
	root := writeModule(t, map[string]string{
		"go.mod": "module example.com/cyc\n\ngo 1.22\n",
		"a/a.go": "package a\n\nimport \"example.com/cyc/b\"\n\nfunc A() { b.B() }\n",
		"b/b.go": "package b\n\nimport \"example.com/cyc/a\"\n\nfunc B() { a.A() }\n",
		"c/c.go": "package c\n\nfunc C() {}\n",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := New().Index(ctx, root, index.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pkgPaths(res), "example.com/cyc/c") {
		t.Errorf("packages = %v", pkgPaths(res))
	}
	found := false
	for _, d := range res.Diagnostics {
		if strings.Contains(d.Message, "cycle") {
			found = true
		}
	}
	if !found {
		t.Errorf("no cycle diagnostic in %v", res.Diagnostics)
	}
}

func TestUnknownImportIsDiagnosed(t *testing.T) {
	root := writeModule(t, map[string]string{
		"go.mod": "module example.com/miss\n\ngo 1.22\n",
		"a/a.go": "package a\n\nimport \"example.com/nowhere/x\"\n\nfunc A() { x.X() }\n\nfunc Local() {}\n",
	})
	res, err := New().Index(context.Background(), root, index.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Diagnostics) == 0 {
		t.Fatal("expected a diagnostic for the missing import")
	}
	v := newView(res)
	v.node(t, "example.com/miss/a#Local")
}

// Files with import "C" are type-checked with a fake C package, so their
// Go declarations are indexed without running cgo.
func TestCgoFiles(t *testing.T) {
	root := writeModule(t, map[string]string{
		"go.mod": "module example.com/cg\n\ngo 1.22\n",
		"p/c.go": "package p\n\n// int twice(int x) { return 2*x; }\nimport \"C\"\n\nfunc Twice(x int) int { return int(C.twice(C.int(x))) }\n",
		"p/p.go": "package p\n\nfunc Plain() int { return Twice(1) }\n",
	})
	ctx := context.Background()
	listed, err := New().goList(ctx, root, []string{"-json=CgoFiles", "./p"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := New().Index(ctx, root, index.Options{})
	if err != nil {
		t.Fatal(err)
	}
	v := newView(res)
	v.node(t, "example.com/cg/p#Plain")
	if len(listed) == 1 && len(listed[0].CgoFiles) > 0 {
		v.node(t, "example.com/cg/p#Twice")
		for _, d := range res.Diagnostics {
			if d.Kind == "type" {
				t.Errorf("unexpected type error: %+v", d)
			}
		}
	} else {
		t.Log("cgo disabled in this environment; only checked the plain file")
	}
}

func TestPatternMatchingNothing(t *testing.T) {
	res, err := New().Index(context.Background(), basicDir, index.Options{Patterns: []string{"./nope"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Packages) != 0 || len(res.Diagnostics) != 1 || res.Diagnostics[0].Kind != "list" {
		t.Errorf("packages %v, diagnostics %+v", pkgPaths(res), res.Diagnostics)
	}
}

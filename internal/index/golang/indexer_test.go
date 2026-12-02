package golang

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/n3rio/sailor/internal/graph"
	"github.com/n3rio/sailor/internal/index"
)

const (
	basicDir  = "../../../testdata/fixtures/basic"
	brokenDir = "../../../testdata/fixtures/broken"

	app     = "example.com/basic/cmd/app"
	errsP   = "example.com/basic/errs"
	generic = "example.com/basic/generic"
	store   = "example.com/basic/store"
	worker  = "example.com/basic/worker"
)

// Loading is the slow part (it runs the go command), so each option set
// is indexed once and shared by the tests that read it.
var (
	fullOnce sync.Once
	fullRes  *index.Result
	fullErr  error
)

func full(t *testing.T) *index.Result {
	t.Helper()
	fullOnce.Do(func() {
		fullRes, fullErr = New().Index(context.Background(), basicDir,
			index.Options{IncludeTests: true, StringLiterals: true})
	})
	if fullErr != nil {
		t.Fatalf("Index: %v", fullErr)
	}
	return fullRes
}

// view is a lookup helper over a Result.
type view struct {
	nodes map[string]graph.Node
	edges []graph.Edge
}

func newView(r *index.Result) view {
	v := view{nodes: map[string]graph.Node{}}
	for _, n := range r.Module.Nodes {
		v.nodes[n.ID] = n
	}
	for _, p := range r.Packages {
		for _, n := range p.Graph.Nodes {
			v.nodes[n.ID] = n
		}
		v.edges = append(v.edges, p.Graph.Edges...)
	}
	return v
}

func (v view) node(t *testing.T, id string) graph.Node {
	t.Helper()
	n, ok := v.nodes[id]
	if !ok {
		t.Fatalf("node %s not found", id)
	}
	return n
}

func (v view) has(src, dst string, kind graph.EdgeKind) bool {
	for _, e := range v.edges {
		if e.Src == src && e.Dst == dst && e.Kind == kind {
			return true
		}
	}
	return false
}

// targets returns the distinct destinations of src's edges of one kind.
func (v view) targets(src string, kind graph.EdgeKind) []string {
	set := map[string]bool{}
	for _, e := range v.edges {
		if e.Src == src && e.Kind == kind {
			set[e.Dst] = true
		}
	}
	out := make([]string, 0, len(set))
	for d := range set {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

func mustHave(t *testing.T, v view, src, dst string, kind graph.EdgeKind) {
	t.Helper()
	if !v.has(src, dst, kind) {
		t.Errorf("missing edge %s -[%s]-> %s", src, kind, dst)
	}
}

func TestPackagesWithTests(t *testing.T) {
	r := full(t)
	if r.ModulePath != "example.com/basic" {
		t.Errorf("ModulePath = %q", r.ModulePath)
	}
	var got []string
	for _, p := range r.Packages {
		got = append(got, p.ImportPath)
	}
	want := []string{app, errsP, generic, store, store + "_test", worker}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("packages = %v, want %v", got, want)
	}
	if len(r.Diagnostics) != 0 {
		t.Errorf("unexpected diagnostics: %+v", r.Diagnostics)
	}
}

func TestSubgraphsValid(t *testing.T) {
	r := full(t)
	if err := r.Module.Validate(); err != nil {
		t.Errorf("module subgraph: %v", err)
	}
	for _, p := range r.Packages {
		if err := p.Graph.Validate(); err != nil {
			t.Errorf("package %s: %v", p.ImportPath, err)
		}
		if p.Graph.Owner != p.ImportPath {
			t.Errorf("package %s: owner %q", p.ImportPath, p.Graph.Owner)
		}
	}
}

// The codemap failure: a name matcher linked err.Error() to every Error
// method in sight and missed interface calls. With go/types the call set
// is exact.
func TestCallsResolvedNotNameMatched(t *testing.T) {
	v := newView(full(t))
	got := v.targets(worker+"#Handler.HandleStoreDelete", graph.EdgeCalls)
	want := []string{
		"builtin#error.Error",
		errsP + "#Permanent",
		generic + "#Map",
		store + "#Repository.HardDelete",
		store + "#Repository.ListDeletionEligible",
		worker + "#Handler.purge",
		"log#Printf",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("HandleStoreDelete calls:\n got %v\nwant %v", got, want)
	}
}

func TestFuncValueIsNotACall(t *testing.T) {
	v := newView(full(t))
	hsd := worker + "#Handler.HandleStoreDelete"
	mustHave(t, v, app+"#main", hsd, graph.EdgeFuncValue)
	if v.has(app+"#main", hsd, graph.EdgeCalls) {
		t.Error("method value registered as handler reported as a call")
	}
	// The in-package test does call it directly.
	mustHave(t, v, worker+"#TestHandleStoreDelete", hsd, graph.EdgeCalls)
}

func TestEmbeddingAndPromotion(t *testing.T) {
	v := newView(full(t))
	mustHave(t, v, store+"#PGRepo", store+"#Base", graph.EdgeEmbeds)
	mustHave(t, v, app+"#main", store+"#Base.Describe", graph.EdgeCalls)
	if ms := v.node(t, store+"#PGRepo").MethodSet; !slices.Contains(ms, "Describe()(string)") {
		t.Errorf("PGRepo method set lacks promoted Describe: %v", ms)
	}
	// The embedded field is a field node named after the type.
	if f := v.node(t, store+"#PGRepo.Base"); f.Kind != graph.KindField {
		t.Errorf("embedded field kind = %s", f.Kind)
	}
}

func TestGenerics(t *testing.T) {
	v := newView(full(t))
	purge := worker + "#Handler.purge"
	mustHave(t, v, purge, generic+"#Stack.Push", graph.EdgeCalls)
	mustHave(t, v, purge, generic+"#Stack.Pop", graph.EdgeCalls)
	mustHave(t, v, purge, generic+"#Stack", graph.EdgeReferences)
	st := v.node(t, generic+"#Stack")
	if st.Signature != "type Stack[T any] struct" {
		t.Errorf("Stack signature = %q", st.Signature)
	}
	if st.MethodSet != nil {
		t.Errorf("generic type should have no method set, got %v", st.MethodSet)
	}
	if s := v.node(t, generic+"#Map").Signature; s != "func Map[T, U any](in []T, f func(T) U) []U" {
		t.Errorf("Map signature = %q", s)
	}
}

func TestImplements(t *testing.T) {
	r := full(t)
	var nodes []graph.Node
	for _, p := range r.Packages {
		nodes = append(nodes, p.Graph.Nodes...)
	}
	sg := index.ResolveImplements("impl:test", nodes)
	var got []string
	for _, e := range sg.Edges {
		got = append(got, e.Src+" -> "+e.Dst)
	}
	want := []string{
		store + "#MemRepo -> " + store + "#Repository",
		store + "#PGRepo -> " + store + "#Repository",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("implements:\n got %v\nwant %v", got, want)
	}
}

func TestStructureEdges(t *testing.T) {
	v := newView(full(t))
	mustHave(t, v, graph.ModuleID("example.com/basic"), graph.PackageID(store), graph.EdgeContains)
	mustHave(t, v, graph.PackageID(store), graph.FileID(store, "store.go"), graph.EdgeContains)
	mustHave(t, v, graph.FileID(store, "store.go"), store+"#NewPG", graph.EdgeDefines)
	mustHave(t, v, graph.PackageID(worker), graph.PackageID(store), graph.EdgeImports)
	mustHave(t, v, store+"#Repository", store+"#Repository.HardDelete", graph.EdgeHasMethod)
	mustHave(t, v, store+"#PGRepo", store+"#PGRepo.HardDelete", graph.EdgeHasMethod)
	mustHave(t, v, store+"#PGRepo", store+"#PGRepo.DSN", graph.EdgeContains)
	if k := v.node(t, store+"#Repository").Kind; k != graph.KindInterface {
		t.Errorf("Repository kind = %s", k)
	}
	if k := v.node(t, store+"#MaxBatch").Kind; k != graph.KindConst {
		t.Errorf("MaxBatch kind = %s", k)
	}
	if k := v.node(t, store+"#DefaultTable").Kind; k != graph.KindVar {
		t.Errorf("DefaultTable kind = %s", k)
	}
}

func TestFieldReferences(t *testing.T) {
	v := newView(full(t))
	mustHave(t, v, worker+"#Handler.HandleStoreDelete", worker+"#Handler.Repo", graph.EdgeReferences)
	// Field of a type from another package, via a composite literal key.
	mustHave(t, v, worker+"#TestHandleStoreDelete", store+"#MemRepo.IDs", graph.EdgeReferences)
	// Field type reference is attributed to the field.
	mustHave(t, v, worker+"#Handler.Repo", store+"#Repository", graph.EdgeReferences)
}

func TestInitAndBlankVars(t *testing.T) {
	v := newView(full(t))
	for _, id := range []string{app + "#init~1", app + "#init~2"} {
		if n := v.node(t, id); n.Name != "init" || n.Kind != graph.KindFunc {
			t.Errorf("%s: name=%q kind=%s", id, n.Name, n.Kind)
		}
		mustHave(t, v, id, app+"#register", graph.EdgeCalls)
	}
	// var _ store.Repository = (*store.PGRepo)(nil)
	pkg := graph.PackageID(app)
	mustHave(t, v, pkg, store+"#Repository", graph.EdgeReferences)
	mustHave(t, v, pkg, store+"#PGRepo", graph.EdgeReferences)
	if _, ok := v.nodes[app+"#_"]; ok {
		t.Error("blank identifier indexed as a symbol")
	}
}

func TestExternalTestPackage(t *testing.T) {
	v := newView(full(t))
	xt := store + "_test"
	if n := v.node(t, graph.PackageID(xt)); n.Name != "store_test" {
		t.Errorf("xtest package name = %q", n.Name)
	}
	mustHave(t, v, xt+"#TestNewPG", store+"#NewPG", graph.EdgeCalls)
	mustHave(t, v, xt+"#TestNewPG", store+"#Base.Describe", graph.EdgeCalls)
}

func lineOf(t *testing.T, file, prefix string) int {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for i, l := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(l, prefix) {
			return i + 1
		}
	}
	t.Fatalf("%q not found in %s", prefix, file)
	return 0
}

func TestNodeDetails(t *testing.T) {
	v := newView(full(t))
	n := v.node(t, store+"#NewPG")
	if n.Signature != "func NewPG(dsn string) *PGRepo" {
		t.Errorf("signature = %q", n.Signature)
	}
	if n.Doc != "NewPG builds a PGRepo for the default table." {
		t.Errorf("doc = %q", n.Doc)
	}
	if n.File != "store/store.go" {
		t.Errorf("file = %q", n.File)
	}
	if want := lineOf(t, filepath.Join(basicDir, "store/store.go"), "func NewPG"); n.Line != want {
		t.Errorf("line = %d, want %d", n.Line, want)
	}
	if n.EndLine <= n.Line {
		t.Errorf("end line %d <= line %d", n.EndLine, n.Line)
	}
	if !n.Exported || n.Package != store || len(n.BodyHash) != 16 {
		t.Errorf("exported=%v package=%q hash=%q", n.Exported, n.Package, n.BodyHash)
	}
	if v.node(t, worker+"#Handler.purge").Exported {
		t.Error("purge reported exported")
	}
	if s := v.node(t, store+"#PGRepo.HardDelete").Signature; s != "func (*PGRepo).HardDelete(id string) error" {
		t.Errorf("method signature = %q", s)
	}
	if s := v.node(t, worker+"#Handler.Repo").Signature; s != "field Repo store.Repository" {
		t.Errorf("field signature = %q", s)
	}
	if d := v.node(t, graph.PackageID(store)).Doc; d != "Package store is the persistence layer of the fixture." {
		t.Errorf("package doc = %q", d)
	}
}

func TestStringLiterals(t *testing.T) {
	v := newView(full(t))
	lits := v.node(t, store+"#PGRepo.ListDeletionEligible").Literals
	if !slices.Contains(lits, "SELECT id FROM stores WHERE deletion_scheduled_at <= now()") {
		t.Errorf("SQL literal missing: %v", lits)
	}
	// "repo(" kept, punctuation-only ")" dropped.
	if got := v.node(t, store+"#Base.Describe").Literals; !reflect.DeepEqual(got, []string{"repo("}) {
		t.Errorf("Describe literals = %v", got)
	}
}

func TestWithoutTestsOrLiterals(t *testing.T) {
	r, err := New().Index(context.Background(), basicDir, index.Options{})
	if err != nil {
		t.Fatal(err)
	}
	v := newView(r)
	for _, p := range r.Packages {
		if strings.HasSuffix(p.ImportPath, "_test") {
			t.Errorf("external test package %s indexed with tests off", p.ImportPath)
		}
	}
	if _, ok := v.nodes[worker+"#TestHandleStoreDelete"]; ok {
		t.Error("test function indexed with tests off")
	}
	for id, n := range v.nodes {
		if len(n.Literals) > 0 {
			t.Errorf("%s has literals with literal indexing off", id)
		}
	}
}

func TestPatterns(t *testing.T) {
	r, err := New().Index(context.Background(), basicDir, index.Options{Patterns: []string{"./store"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Packages) != 1 || r.Packages[0].ImportPath != store {
		var got []string
		for _, p := range r.Packages {
			got = append(got, p.ImportPath)
		}
		t.Fatalf("packages = %v, want [%s]", got, store)
	}
	p := r.Packages[0]
	if len(p.Files) != 1 || filepath.Base(p.Files[0]) != "store.go" || !filepath.IsAbs(p.Files[0]) {
		t.Errorf("files = %v", p.Files)
	}
	if !reflect.DeepEqual(p.Imports, []string{"fmt"}) {
		t.Errorf("imports = %v", p.Imports)
	}
}

func TestDeterministic(t *testing.T) {
	a := full(t)
	b, err := New().Index(context.Background(), basicDir, index.Options{IncludeTests: true, StringLiterals: true})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a.Packages, b.Packages) {
		t.Error("two runs over the same code produced different output")
	}
}

func TestBrokenCodeGivesPartialGraph(t *testing.T) {
	r, err := New().Index(context.Background(), brokenDir, index.Options{})
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	var typeErr bool
	for _, d := range r.Diagnostics {
		if d.Kind == "type" && strings.Contains(d.Message, "undefinedThing") {
			typeErr = true
		}
	}
	if !typeErr {
		t.Errorf("type error not reported: %+v", r.Diagnostics)
	}
	v := newView(r)
	const b = "example.com/broken"
	for _, id := range []string{b + "#Good", b + "#Bad", b + "#helper"} {
		v.node(t, id)
	}
	mustHave(t, v, b+"#Good", b+"#helper", graph.EdgeCalls)
	mustHave(t, v, b+"#Bad", b+"#Good", graph.EdgeCalls)
}

// copyFixture copies the basic fixture to a temp dir so tests can edit it.
func copyFixture(t *testing.T) string {
	t.Helper()
	dst := t.TempDir()
	err := filepath.WalkDir(basicDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(basicDir, p)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

func pkgByPath(t *testing.T, r *index.Result, path string) index.Package {
	t.Helper()
	for _, p := range r.Packages {
		if p.ImportPath == path {
			return p
		}
	}
	t.Fatalf("package %s not found", path)
	return index.Package{}
}

// Body edits change the symbol's hash but not the package API hash; API
// edits change the API hash. Phase 4 relies on this to limit reindexing.
func TestHashes(t *testing.T) {
	dir := copyFixture(t)
	ix := New()
	index1, err := ix.Index(context.Background(), dir, index.Options{Patterns: []string{"./store"}})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "store", "store.go")
	edit := func(old, new string) {
		t.Helper()
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), old) {
			t.Fatalf("%q not in fixture", old)
		}
		if err := os.WriteFile(file, []byte(strings.Replace(string(data), old, new, 1)), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	edit(`return "repo(" + b.Table + ")"`, `return "repository(" + b.Table + ")"`)
	index2, err := ix.Index(context.Background(), dir, index.Options{Patterns: []string{"./store"}})
	if err != nil {
		t.Fatal(err)
	}
	p1, p2 := pkgByPath(t, index1, store), pkgByPath(t, index2, store)
	if p1.APIHash != p2.APIHash {
		t.Error("body-only edit changed the API hash")
	}
	h := func(p index.Package, id string) string {
		for _, n := range p.Graph.Nodes {
			if n.ID == id {
				return n.BodyHash
			}
		}
		t.Fatalf("%s not found", id)
		return ""
	}
	if h(p1, store+"#Base.Describe") == h(p2, store+"#Base.Describe") {
		t.Error("edited function kept its body hash")
	}
	if h(p1, store+"#NewPG") != h(p2, store+"#NewPG") {
		t.Error("unedited function changed its body hash")
	}

	edit("// NewPG builds", "// Extra is new API.\nfunc Extra() {}\n\n// NewPG builds")
	index3, err := ix.Index(context.Background(), dir, index.Options{Patterns: []string{"./store"}})
	if err != nil {
		t.Fatal(err)
	}
	if pkgByPath(t, index3, store).APIHash == p2.APIHash {
		t.Error("adding an exported func did not change the API hash")
	}
}

func TestIndexErrors(t *testing.T) {
	if _, err := New().Index(context.Background(), t.TempDir(), index.Options{}); err == nil ||
		!strings.Contains(err.Error(), "go.mod") {
		t.Errorf("no go.mod: err = %v", err)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("go 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := New().Index(context.Background(), dir, index.Options{}); err == nil ||
		!strings.Contains(err.Error(), "no module path") {
		t.Errorf("no module path: err = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := New().Index(ctx, basicDir, index.Options{}); err == nil {
		t.Error("canceled context: expected error")
	}
}

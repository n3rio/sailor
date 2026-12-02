package query

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/n3rio/sailor/internal/graph"
	"github.com/n3rio/sailor/internal/index"
	"github.com/n3rio/sailor/internal/index/golang"
	"github.com/n3rio/sailor/internal/scan"
	"github.com/n3rio/sailor/internal/store"
	"github.com/n3rio/sailor/internal/syncer"
)

const (
	mod     = "example.com/basic"
	pStore  = mod + "/store"
	pWorker = mod + "/worker"
	pApp    = mod + "/cmd/app"
)

var ctx = context.Background()

var (
	fixOnce sync.Once
	fixEng  *Engine
	fixErr  error
)

// engine indexes the basic fixture once through the real syncer (so
// IMPLEMENTS edges and ranks are what the daemon produces) and returns an
// engine over it.
func engine(t *testing.T) *Engine {
	t.Helper()
	fixOnce.Do(func() {
		dir, err := os.MkdirTemp("", "sailor-query-test")
		if err != nil {
			fixErr = err
			return
		}
		root, err := filepath.Abs("../../testdata/fixtures/basic")
		if err != nil {
			fixErr = err
			return
		}
		st, err := store.Open(ctx, filepath.Join(dir, "s.db"))
		if err != nil {
			fixErr = err
			return
		}
		sy := syncer.New(syncer.Config{Root: root, Store: st, Indexer: golang.New(),
			Options: index.Options{IncludeTests: true, StringLiterals: true},
			Skipper: scan.NewSkipper([]string{"vendor"})})
		if _, fixErr = sy.Reconcile(ctx); fixErr != nil {
			return
		}
		if _, fixErr = sy.Rank(ctx); fixErr != nil {
			return
		}
		fixEng = New(st, root)
	})
	if fixErr != nil {
		t.Fatal(fixErr)
	}
	return fixEng
}

func ids(ns []graph.Node) []string {
	var out []string
	for _, n := range ns {
		out = append(out, n.ID)
	}
	return out
}

func hopIDs(w Walk) []string {
	var out []string
	for _, h := range w.Hops {
		out = append(out, h.Node.ID)
	}
	return out
}

func TestSymbol(t *testing.T) {
	e := engine(t)
	cases := []struct {
		q    string
		want []string
	}{
		{pStore + "#NewPG", []string{pStore + "#NewPG"}},
		{"store#NewPG", []string{pStore + "#NewPG"}},                   // module-relative
		{"pkg:store", []string{"pkg:" + pStore}},                       // module-relative package
		{"NewPG", []string{pStore + "#NewPG"}},                         // bare name
		{"store.NewPG", []string{pStore + "#NewPG"}},                   // package-qualified
		{"PGRepo.HardDelete", []string{pStore + "#PGRepo.HardDelete"}}, // type-qualified
	}
	for _, c := range cases {
		got, err := e.Symbol(ctx, c.q)
		if err != nil {
			t.Errorf("%q: %v", c.q, err)
			continue
		}
		if !slices.Equal(ids(got), c.want) {
			t.Errorf("%q = %v, want %v", c.q, ids(got), c.want)
		}
	}
	// Ambiguous: every HardDelete, most central first.
	got, err := e.Symbol(ctx, "HardDelete")
	if err != nil || len(got) != 3 {
		t.Fatalf("HardDelete: %v %v", ids(got), err)
	}
	for i := 1; i < len(got); i++ {
		if got[i-1].Rank < got[i].Rank {
			t.Errorf("not ordered by rank: %v", ids(got))
		}
	}
	if _, err := e.Callers(ctx, "HardDelete", 1, 0); !errors.As(err, new(*AmbiguousError)) {
		t.Errorf("ambiguous traversal: %v", err)
	}
	for _, q := range []string{"Nope", "store#Nope", "", "nope.NewPG"} {
		if _, err := e.Symbol(ctx, q); !errors.Is(err, ErrNotFound) {
			t.Errorf("%q: err = %v, want ErrNotFound", q, err)
		}
	}
}

func TestSearch(t *testing.T) {
	e := engine(t)
	rs, err := e.Search(ctx, "store delete", SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) == 0 || rs[0].Node.ID != pWorker+"#Handler.HandleStoreDelete" {
		t.Fatalf("top = %v", resultIDs(rs))
	}
	top := rs[0]
	if !slices.Contains(siteIDs(top.Callers), pApp+"#main") {
		t.Errorf("callers %v lack main (function value)", siteIDs(top.Callers))
	}
	if len(top.Callees) != 3 {
		t.Errorf("callees = %v, want 3", siteIDs(top.Callees))
	}
	pos := func(rs []Result, id string) int {
		for i, r := range rs {
			if r.Node.ID == id {
				return i
			}
		}
		return -1
	}
	testFn := pWorker + "#TestHandleStoreDelete"
	if p := pos(rs, testFn); p >= 0 && p < pos(rs, pWorker+"#Handler.HandleStoreDelete") {
		t.Errorf("test ranked above the code it tests: %v", resultIDs(rs))
	}
	// Asking about tests lifts the penalty.
	rs, _ = e.Search(ctx, "test store delete", SearchOptions{})
	if len(rs) == 0 || rs[0].Node.ID != testFn {
		t.Errorf("test query top = %v", resultIDs(rs))
	}
	// File and module nodes never appear.
	for _, q := range []string{"store", "worker", "basic"} {
		rs, _ := e.Search(ctx, q, SearchOptions{Limit: 50})
		for _, r := range rs {
			if r.Node.Kind == graph.KindFile || r.Node.Kind == graph.KindModule {
				t.Errorf("%q returned %s", q, r.Node.ID)
			}
		}
	}
	// Doc and string literals are searchable; neighbors can be disabled.
	rs, _ = e.Search(ctx, "rate-limited upstream", SearchOptions{Neighbors: -1})
	if len(rs) == 0 || rs[0].Node.ID != mod+"/errs#ThrottleError" || rs[0].Callers != nil {
		t.Errorf("doc search = %v", resultIDs(rs))
	}
	if rs, _ := e.Search(ctx, "...", SearchOptions{}); rs != nil {
		t.Errorf("empty query = %v", resultIDs(rs))
	}
	if rs, _ := e.Search(ctx, "store", SearchOptions{Limit: 2}); len(rs) != 2 {
		t.Errorf("limit: %d results", len(rs))
	}
}

func resultIDs(rs []Result) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.Node.ID)
	}
	return out
}

func siteIDs(ss []Site) []string {
	var out []string
	for _, s := range ss {
		out = append(out, s.ID)
	}
	return out
}

func TestCallersThroughInterface(t *testing.T) {
	e := engine(t)
	w, err := e.Callers(ctx, "PGRepo.HardDelete", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(w.Hops) != 1 || w.Hops[0].Node.ID != pWorker+"#Handler.HandleStoreDelete" ||
		w.Hops[0].Via != pStore+"#Repository.HardDelete" || w.Hops[0].Line == 0 {
		t.Fatalf("callers = %+v", w.Hops)
	}
	// Depth 2 reaches main (function value) and the test; the test is
	// only counted by default.
	w, err = e.Callers(ctx, "PGRepo.HardDelete", 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{pWorker + "#Handler.HandleStoreDelete", pApp + "#main"}
	if !slices.Equal(hopIDs(w), want) || w.Tests != 1 {
		t.Errorf("depth 2 = %v (tests %d), want %v (tests 1)", hopIDs(w), w.Tests, want)
	}
	if w.Hops[1].Depth != 2 || w.Hops[1].Kind != graph.EdgeFuncValue {
		t.Errorf("main hop = %+v", w.Hops[1])
	}
	withTests := withTests(e)
	w, _ = withTests.Callers(ctx, "PGRepo.HardDelete", 2, 0)
	if want := append(want, pWorker+"#TestHandleStoreDelete"); !slices.Equal(hopIDs(w), want) || w.Tests != 0 {
		t.Errorf("with tests = %v (tests %d), want %v", hopIDs(w), w.Tests, want)
	}
	// Limit truncates.
	w, _ = withTests.Callers(ctx, "PGRepo.HardDelete", 2, 2)
	if len(w.Hops) != 2 || !w.Truncated {
		t.Errorf("limit: %d hops, truncated %v", len(w.Hops), w.Truncated)
	}
}

// withTests returns a copy of e that lists test symbols.
func withTests(e *Engine) *Engine {
	c := *e
	c.IncludeTests = true
	return &c
}

func TestWalkFromTestListsTests(t *testing.T) {
	// Starting at a test, test symbols are what the caller asked about.
	w, err := engine(t).Callees(ctx, pWorker+"#TestHandleStoreDelete", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if w.Tests != 0 || !slices.Contains(hopIDs(w), pWorker+"#Handler.HandleStoreDelete") {
		t.Errorf("callees of test = %v (tests %d)", hopIDs(w), w.Tests)
	}
}

func TestSearchNeighbors(t *testing.T) {
	e := engine(t)
	// Callers through an interface: HandleStoreDelete calls
	// Repository.HardDelete, which dispatches to PGRepo.HardDelete.
	rs, err := e.Search(ctx, "hard delete", SearchOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var pg *Result
	for i := range rs {
		if rs[i].Node.ID == pStore+"#PGRepo.HardDelete" {
			pg = &rs[i]
		}
	}
	if pg == nil {
		t.Fatalf("PGRepo.HardDelete not found: %v", resultIDs(rs))
	}
	var via string
	for _, s := range pg.Callers {
		if s.ID == pWorker+"#Handler.HandleStoreDelete" {
			via = s.Via
		}
	}
	if via != pStore+"#Repository.HardDelete" {
		t.Errorf("PGRepo.HardDelete callers = %+v, want HandleStoreDelete via Repository.HardDelete", pg.Callers)
	}

	// A type lists its methods.
	rs, err = e.Search(ctx, "PGRepo", SearchOptions{Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) == 0 || rs[0].Node.ID != pStore+"#PGRepo" {
		t.Fatalf("top = %v", resultIDs(rs))
	}
	m := siteIDs(rs[0].Methods)
	if len(m) == 0 || len(m) > 3 || !slices.Contains(m, pStore+"#PGRepo.HardDelete") {
		t.Errorf("PGRepo methods = %v", m)
	}
	for i := 1; i < len(rs[0].Methods); i++ {
		prev, cur := rs[0].Methods[i-1].ID, rs[0].Methods[i].ID
		if !isExportedName(prev) && isExportedName(cur) {
			t.Errorf("unexported %s listed before exported %s", prev, cur)
		}
	}
	if out := FormatResults(rs[:1], mod); !strings.Contains(out, "methods: store#PGRepo.") {
		t.Errorf("FormatResults lacks methods:\n%s", out)
	}
}

func TestCallees(t *testing.T) {
	e := engine(t)
	w, err := e.Callees(ctx, pWorker+"#Handler.HandleStoreDelete", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := hopIDs(w)
	for _, id := range []string{pStore + "#Repository.ListDeletionEligible", pStore + "#Repository.HardDelete",
		mod + "/generic#Map", mod + "/errs#Permanent", pWorker + "#Handler.purge", "log#Printf"} {
		if !slices.Contains(got, id) {
			t.Errorf("callees %v lack %s", got, id)
		}
	}
	for _, h := range w.Hops {
		if h.Node.ID == "log#Printf" && h.Node.Kind != "" {
			t.Errorf("external callee has details: %+v", h.Node)
		}
	}
}

func TestRefs(t *testing.T) {
	e := engine(t)
	w, err := e.Refs(ctx, pStore+"#MaxBatch", 0)
	if err != nil {
		t.Fatal(err)
	}
	// store/store.go:39-40 and worker/worker.go:23.
	want := []string{pStore + "#PGRepo.ListDeletionEligible", pWorker + "#Handler.HandleStoreDelete"}
	if !slices.Equal(sorted(hopIDs(w)), want) {
		t.Errorf("refs = %v, want %v", hopIDs(w), want)
	}
	for _, h := range w.Hops {
		if h.Kind != graph.EdgeReferences {
			t.Errorf("hop %s kind %s", h.Node.ID, h.Kind)
		}
	}
}

func TestImplementersAndInterfaces(t *testing.T) {
	e := engine(t)
	w, err := e.Implementers(ctx, "Repository")
	if err != nil {
		t.Fatal(err)
	}
	if got := hopIDs(w); !slices.Equal(sorted(got), []string{pStore + "#MemRepo", pStore + "#PGRepo"}) {
		t.Errorf("implementers = %v", got)
	}
	w, err = e.Interfaces(ctx, "PGRepo")
	if err != nil {
		t.Fatal(err)
	}
	if got := hopIDs(w); !slices.Equal(got, []string{pStore + "#Repository"}) {
		t.Errorf("interfaces = %v", got)
	}
	if _, err := e.Implementers(ctx, "PGRepo"); err == nil {
		t.Error("implementers of a concrete type")
	}
	if _, err := e.Interfaces(ctx, "Repository"); err == nil {
		t.Error("interfaces of an interface")
	}
}

func sorted(s []string) []string { s = slices.Clone(s); slices.Sort(s); return s }

func TestImpact(t *testing.T) {
	e := engine(t)
	// Changing PGRepo affects its uses, its methods' callers through the
	// interface, and on up to main.
	w, err := e.Impact(ctx, "PGRepo", 0)
	if err != nil {
		t.Fatal(err)
	}
	got := hopIDs(w)
	for _, id := range []string{pStore + "#NewPG", pApp + "#main", pWorker + "#Handler.HandleStoreDelete"} {
		if !slices.Contains(got, id) {
			t.Errorf("impact %v lacks %s", got, id)
		}
	}
	for i := 1; i < len(w.Hops); i++ {
		if w.Hops[i].Depth < w.Hops[i-1].Depth {
			t.Errorf("hops not in depth order: %+v", w.Hops)
		}
	}
	// A leaf nobody uses has no impact.
	w, err = e.Impact(ctx, pApp+"#main", 0)
	if err != nil || len(w.Hops) != 0 {
		t.Errorf("impact of main = %v, %v", hopIDs(w), err)
	}
}

func TestPackages(t *testing.T) {
	e := engine(t)
	d, err := e.Packages(ctx, "store")
	if err != nil {
		t.Fatal(err)
	}
	if d.Path != pStore || !slices.Equal(d.Imports, []string{"fmt"}) {
		t.Errorf("deps = %+v", d)
	}
	if want := []string{pApp, pStore + "_test", pWorker}; !slices.Equal(d.ImportedBy, want) {
		t.Errorf("imported by = %v, want %v", d.ImportedBy, want)
	}
	for _, q := range []string{"pkg:" + pWorker, pWorker, "worker"} {
		if d, err := e.Packages(ctx, q); err != nil || d.Path != pWorker {
			t.Errorf("%q: %+v %v", q, d, err)
		}
	}
	if _, err := e.Packages(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown package: %v", err)
	}
}

func TestResolvePackageAmbiguous(t *testing.T) {
	_, err := resolvePackage("util", []string{"m/a/util", "m/b/util"})
	if !errors.As(err, new(*AmbiguousError)) {
		t.Errorf("err = %v", err)
	}
}

func TestRepomap(t *testing.T) {
	e := engine(t)
	full, err := e.Repomap(ctx, RepomapOptions{Budget: 10000})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"module example.com/basic", "store  // ", "func NewPG(dsn string) *PGRepo  store/store.go:"} {
		if !strings.Contains(full, s) {
			t.Errorf("repomap lacks %q:\n%s", s, full)
		}
	}
	if strings.Contains(full, "_test.go") || strings.Contains(full, "purge") {
		t.Errorf("repomap has tests or unexported symbols:\n%s", full)
	}
	small, _ := e.Repomap(ctx, RepomapOptions{Budget: 60})
	if len(small) > 60*4 || len(small) >= len(full) {
		t.Errorf("budget not respected: %d bytes (full %d)", len(small), len(full))
	}
	scoped, _ := e.Repomap(ctx, RepomapOptions{Budget: 10000, Prefix: "errs"})
	if strings.Contains(scoped, "NewPG") || !strings.Contains(scoped, "Permanent") {
		t.Errorf("prefix not applied:\n%s", scoped)
	}
}

func TestShortAndExpandID(t *testing.T) {
	for _, id := range []string{pStore + "#NewPG", pStore + "#PGRepo.HardDelete", "pkg:" + pStore,
		"file:" + pStore + "/store.go", mod + "#Root"} {
		short := ShortID(id, mod)
		if short == id {
			t.Errorf("ShortID(%q) unchanged", id)
		}
		if back := expandID(short, mod); back != id {
			t.Errorf("expandID(%q) = %q, want %q", short, back, id)
		}
	}
	if got := ShortID("fmt#Println", mod); got != "fmt#Println" {
		t.Errorf("external id shortened: %q", got)
	}
}

func TestFormatters(t *testing.T) {
	e := engine(t)
	rs, _ := e.Search(ctx, "store delete", SearchOptions{Limit: 1})
	out := FormatResults(rs, mod)
	for _, s := range []string{"1. method worker#Handler.HandleStoreDelete  worker/worker.go:", "called by:", "calls:"} {
		if !strings.Contains(out, s) {
			t.Errorf("FormatResults lacks %q:\n%s", s, out)
		}
	}
	w, _ := e.Callers(ctx, "PGRepo.HardDelete", 2, 0)
	out = FormatWalk(w, "callers of", mod)
	for _, s := range []string{"callers of store#PGRepo.HardDelete (2)", "via store#Repository.HardDelete", "[FUNC_VALUE]",
		"(+1 test symbols not listed; list them with -tests"} {
		if !strings.Contains(out, s) {
			t.Errorf("FormatWalk lacks %q:\n%s", s, out)
		}
	}
	n, _ := e.Symbol(ctx, "NewPG")
	if out := FormatNode(n[0], mod); !strings.Contains(out, "// NewPG builds a PGRepo") || !strings.Contains(out, "exported") {
		t.Errorf("FormatNode:\n%s", out)
	}
	if FormatResults(nil, mod) != "no results\n" {
		t.Error("empty results")
	}
}

func isExportedName(id string) bool {
	p, err := graph.ParseSymbolID(id)
	return err == nil && p.Name != "" && p.Name[0] >= 'A' && p.Name[0] <= 'Z'
}

func TestTopMethodsExportedFirst(t *testing.T) {
	nodes := map[string]graph.Node{
		"p#T.helper": {ID: "p#T.helper", Rank: 9},
		"p#T.Run":    {ID: "p#T.Run", Rank: 1, Exported: true},
		"p#T.Stop":   {ID: "p#T.Stop", Rank: 2, Exported: true},
	}
	var s []Site
	for id, n := range nodes {
		s = append(s, Site{ID: id, Rank: n.Rank})
	}
	got := siteIDs(topMethods(s, nodes, 2))
	if !slices.Equal(got, []string{"p#T.Stop", "p#T.Run"}) {
		t.Errorf("topMethods = %v", got)
	}
}

package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/n3rio/sailor/internal/graph"
	"github.com/n3rio/sailor/internal/index"
	"github.com/n3rio/sailor/internal/index/golang"
)

var ctx = context.Background()

func openTemp(t *testing.T) *Store {
	t.Helper()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "sailor.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

const root = "/work/mod"

// pkgGraph builds a small valid package subgraph. tag varies symbol names
// so tests can tell versions apart.
func pkgGraph(owner, tag string) graph.Subgraph {
	fn := graph.SymbolID(owner, "Run"+tag)
	typ := graph.SymbolID(owner, "Server")
	m := graph.MemberID(owner, "Server", "Start")
	return graph.Subgraph{
		Owner: owner,
		Nodes: []graph.Node{
			{ID: graph.PackageID(owner), Kind: graph.KindPackage, Name: "p", Package: owner, Owner: owner},
			{ID: fn, Kind: graph.KindFunc, Name: "Run" + tag, Package: owner, File: "p/p.go", Line: 3, EndLine: 9,
				Signature: "func Run" + tag + "()", Doc: "Run" + tag + " deletes expired sessions.", Exported: true,
				BodyHash: "abc", Literals: []string{"DELETE FROM sessions"}, Owner: owner},
			{ID: typ, Kind: graph.KindType, Name: "Server", Package: owner, MethodSet: []string{"Start()()"}, Owner: owner},
			{ID: m, Kind: graph.KindMethod, Name: "Start", Package: owner, Owner: owner},
		},
		Edges: []graph.Edge{
			{Src: fn, Dst: m, Kind: graph.EdgeCalls, File: "p/p.go", Line: 5, Owner: owner},
			{Src: fn, Dst: "fmt#Println", Kind: graph.EdgeCalls, File: "p/p.go", Line: 6, Owner: owner},
			{Src: typ, Dst: m, Kind: graph.EdgeHasMethod, Owner: owner},
		},
	}
}

func unit(sg graph.Subgraph) Unit {
	return Unit{Meta: OwnerMeta{Owner: sg.Owner, Dir: "/work/mod/p", Files: []string{"/work/mod/p/p.go"},
		Imports: []string{"fmt"}, APIHash: "h1"}, Graph: sg}
}

func mustApply(t *testing.T, s *Store, ch Change) {
	t.Helper()
	if err := s.Apply(ctx, ch); err != nil {
		t.Fatalf("Apply: %v", err)
	}
}

func stats(t *testing.T, s *Store, r string) Stats {
	t.Helper()
	st, err := s.Stats(ctx, r)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	return st
}

func TestMigrations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	var v int
	if err := s.w.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != SchemaVersion {
		t.Fatalf("user_version = %d, %v; want %d", v, err, SchemaVersion)
	}
	var mode string
	if err := s.r.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("journal_mode = %q, %v", mode, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopening an up-to-date database is a no-op.
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	// A database from a newer sailor is refused.
	if _, err := s.w.Exec("PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := Open(ctx, path); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("expected newer-schema error, got %v", err)
	}
}

func TestOpenErrors(t *testing.T) {
	if _, err := Open(ctx, "relative.db"); err == nil {
		t.Error("relative path accepted")
	}
	// Parent "directory" is a file.
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, filepath.Join(f, "s.db")); err == nil {
		t.Error("open under a file accepted")
	}
}

// '?' and '#' in the path must not be parsed as a query or fragment.
func TestOpenSpecialCharsInPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a?b#c d%20")
	path := filepath.Join(dir, "s.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	mustApply(t, s, Change{Root: root, Units: []Unit{unit(pkgGraph("m/p", "A"))}})
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database not created at the literal path: %v", err)
	}
}

func TestApplyAndRead(t *testing.T) {
	s := openTemp(t)
	sg := pkgGraph("m/p", "A")
	mustApply(t, s, Change{Root: root, Module: "m", Units: []Unit{unit(sg)}})

	roots, err := s.Roots(ctx)
	if err != nil || len(roots) != 1 || roots[0].Path != root || roots[0].Module != "m" {
		t.Fatalf("roots = %+v, %v", roots, err)
	}

	// Every node round-trips exactly.
	for _, want := range sg.Nodes {
		got, ok, err := s.Node(ctx, root, want.ID)
		if err != nil || !ok {
			t.Fatalf("Node(%s): ok=%v err=%v", want.ID, ok, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("node round trip:\n got %+v\nwant %+v", got, want)
		}
	}
	if _, ok, err := s.Node(ctx, root, "m/p#Nope"); ok || err != nil {
		t.Errorf("missing node: ok=%v err=%v", ok, err)
	}

	calls, err := s.Edges(ctx, root, EdgeFilter{Src: "m/p#RunA", Kinds: []graph.EdgeKind{graph.EdgeCalls}})
	if err != nil || len(calls) != 2 {
		t.Fatalf("calls = %+v, %v", calls, err)
	}
	if calls[0].Dst != "fmt#Println" || calls[0].Line != 6 || calls[0].Owner != "m/p" {
		t.Errorf("edge order/fields: %+v", calls[0])
	}
	in, err := s.Edges(ctx, root, EdgeFilter{Dst: "m/p#Server.Start"})
	if err != nil || len(in) != 2 {
		t.Errorf("incoming = %+v, %v", in, err)
	}
	if lim, _ := s.Edges(ctx, root, EdgeFilter{Dst: "m/p#Server.Start", Limit: 1}); len(lim) != 1 {
		t.Errorf("limit ignored: %d edges", len(lim))
	}
	if _, err := s.Edges(ctx, root, EdgeFilter{}); err == nil {
		t.Error("empty filter accepted")
	}
	if _, err := s.Edges(ctx, root, EdgeFilter{Src: "a", Dst: "b"}); err == nil {
		t.Error("filter with both src and dst accepted")
	}

	types, err := s.NodesByKind(ctx, root, graph.KindType, graph.KindMethod)
	if err != nil || len(types) != 2 {
		t.Errorf("NodesByKind = %d, %v", len(types), err)
	}

	owners, err := s.Owners(ctx, root)
	if err != nil || len(owners) != 1 {
		t.Fatalf("owners = %+v, %v", owners, err)
	}
	o := owners[0]
	if o.Owner != "m/p" || o.Dir != "/work/mod/p" || o.APIHash != "h1" ||
		!reflect.DeepEqual(o.Files, []string{"/work/mod/p/p.go"}) || !reflect.DeepEqual(o.Imports, []string{"fmt"}) ||
		time.Since(o.IndexedAt) > time.Minute {
		t.Errorf("owner meta = %+v", o)
	}

	if st := stats(t, s, root); st != (Stats{Owners: 1, Nodes: 4, Edges: 3}) {
		t.Errorf("stats = %+v", st)
	}
	if err := s.Check(ctx); err != nil {
		t.Errorf("Check: %v", err)
	}
}

func TestUnknownRoot(t *testing.T) {
	s := openTemp(t)
	if _, err := s.Owners(ctx, "/nope"); !errors.Is(err, ErrUnknownRoot) {
		t.Errorf("Owners: %v", err)
	}
	if _, _, err := s.Node(ctx, "/nope", "x"); !errors.Is(err, ErrUnknownRoot) {
		t.Errorf("Node: %v", err)
	}
	if _, err := s.SearchFTS(ctx, "/nope", `"x"`, 5); !errors.Is(err, ErrUnknownRoot) {
		t.Errorf("SearchFTS: %v", err)
	}
}

func TestReplaceIsIdempotentAndClean(t *testing.T) {
	s := openTemp(t)
	ch := Change{Root: root, Units: []Unit{unit(pkgGraph("m/p", "A"))}}
	mustApply(t, s, ch)
	first := stats(t, s, root)
	mustApply(t, s, ch)
	if got := stats(t, s, root); got != first {
		t.Errorf("reapply changed counts: %+v -> %+v", first, got)
	}

	// A new version replaces the old one completely.
	mustApply(t, s, Change{Root: root, Units: []Unit{unit(pkgGraph("m/p", "B"))}})
	if _, ok, _ := s.Node(ctx, root, "m/p#RunA"); ok {
		t.Error("old node survived replace")
	}
	if _, ok, _ := s.Node(ctx, root, "m/p#RunB"); !ok {
		t.Error("new node missing")
	}
	if e, _ := s.Edges(ctx, root, EdgeFilter{Src: "m/p#RunA"}); len(e) != 0 {
		t.Errorf("old edges survived: %+v", e)
	}
	if h, _ := s.SearchFTS(ctx, root, `"RunA"`, 5); len(h) != 0 {
		t.Errorf("old node still in FTS: %+v", h)
	}
	if err := s.Check(ctx); err != nil {
		t.Errorf("Check: %v", err)
	}
}

func TestDirsAndFingerprint(t *testing.T) {
	s := openTemp(t)
	if _, ok, err := s.Root(ctx, root); ok || err != nil {
		t.Fatalf("Root before any write: ok=%v err=%v", ok, err)
	}
	mustApply(t, s, Change{Root: root, Module: "m", Fingerprint: "fp1", Dirs: map[string]map[string]string{
		"/work/mod/a": {"a.go": "h1", "a_test.go": "h2"},
		"/work/mod/b": {"b.go": "h3"},
	}})
	r, ok, err := s.Root(ctx, root)
	if err != nil || !ok || r.Fingerprint != "fp1" || r.Module != "m" {
		t.Fatalf("Root = %+v ok=%v err=%v", r, ok, err)
	}
	dirs, err := s.Dirs(ctx, root)
	if err != nil || len(dirs) != 2 || dirs["/work/mod/a"]["a_test.go"] != "h2" {
		t.Fatalf("Dirs = %v, %v", dirs, err)
	}

	// Partial update: change a, remove b; fingerprint untouched when empty.
	mustApply(t, s, Change{Root: root, Dirs: map[string]map[string]string{
		"/work/mod/a": {"a.go": "h9"},
		"/work/mod/b": nil,
	}})
	dirs, _ = s.Dirs(ctx, root)
	if len(dirs) != 1 || !reflect.DeepEqual(dirs["/work/mod/a"], map[string]string{"a.go": "h9"}) {
		t.Errorf("after partial update: %v", dirs)
	}
	if r, _, _ := s.Root(ctx, root); r.Fingerprint != "fp1" || r.Module != "m" {
		t.Errorf("empty fingerprint/module overwrote stored values: %+v", r)
	}

	// ReplaceDirs drops directories not listed.
	mustApply(t, s, Change{Root: root, ReplaceDirs: true, Fingerprint: "fp2",
		Dirs: map[string]map[string]string{"/work/mod/c": {"c.go": "h4"}}})
	dirs, _ = s.Dirs(ctx, root)
	if len(dirs) != 1 || dirs["/work/mod/c"] == nil {
		t.Errorf("after replace: %v", dirs)
	}
	if r, _, _ := s.Root(ctx, root); r.Fingerprint != "fp2" {
		t.Errorf("fingerprint = %q", r.Fingerprint)
	}
	if roots, _ := s.Roots(ctx); len(roots) != 1 || roots[0].Fingerprint != "fp2" {
		t.Errorf("Roots = %+v", roots)
	}

	if err := s.Apply(ctx, Change{Root: root, Dirs: map[string]map[string]string{"rel": {"x.go": "h"}}}); err == nil {
		t.Error("relative dir accepted")
	}
	if err := s.DeleteRoot(ctx, root); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.r.QueryRow("SELECT count(*) FROM dirs").Scan(&n); err != nil || n != 0 {
		t.Errorf("dirs left after DeleteRoot: %d, %v", n, err)
	}
}

func TestGC(t *testing.T) {
	s := openTemp(t)
	mustApply(t, s, Change{Root: root, Units: []Unit{unit(pkgGraph("m/p", "A"))}})
	if n, err := s.GC(ctx); err != nil || n != 0 {
		t.Fatalf("GC on fresh data removed %d (err %v), want 0", n, err)
	}
	// Replacing A with B orphans the "m/p#RunA" string.
	mustApply(t, s, Change{Root: root, Units: []Unit{unit(pkgGraph("m/p", "B"))}})
	n, err := s.GC(ctx)
	if err != nil || n != 1 {
		t.Fatalf("GC removed %d (err %v), want 1", n, err)
	}
	// Still-referenced strings survive: edges read back intact.
	e, err := s.Edges(ctx, root, EdgeFilter{Src: "m/p#RunB"})
	if err != nil || len(e) != 2 || e[0].File != "p/p.go" || e[0].Owner != "m/p" {
		t.Fatalf("edges after GC = %+v, %v", e, err)
	}
	var syms int
	if err := s.r.QueryRow("SELECT count(*) FROM syms WHERE s = 'm/p#RunA'").Scan(&syms); err != nil || syms != 0 {
		t.Errorf("orphan string still present: %d, %v", syms, err)
	}
	if err := s.Check(ctx); err != nil {
		t.Errorf("Check: %v", err)
	}
}

func TestDeleteOwnerAndRoot(t *testing.T) {
	s := openTemp(t)
	mustApply(t, s, Change{Root: root, Units: []Unit{unit(pkgGraph("m/p", "A")), unit(pkgGraph("m/q", "A"))}})
	mustApply(t, s, Change{Root: root, Delete: []string{"m/p"}})
	if st := stats(t, s, root); st != (Stats{Owners: 1, Nodes: 4, Edges: 3}) {
		t.Errorf("after delete: %+v", st)
	}
	if err := s.DeleteRoot(ctx, root); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stats(ctx, root); !errors.Is(err, ErrUnknownRoot) {
		t.Errorf("root still present: %v", err)
	}
	if err := s.DeleteRoot(ctx, "/never/stored"); err != nil {
		t.Errorf("deleting unknown root: %v", err)
	}
	if err := s.Check(ctx); err != nil {
		t.Errorf("Check: %v", err)
	}
}

// Two checkouts of the same module have identical IDs; they must not
// collide.
func TestRootsAreIsolated(t *testing.T) {
	s := openTemp(t)
	sg := pkgGraph("m/p", "A")
	mustApply(t, s, Change{Root: "/a/mod", Units: []Unit{unit(sg)}})
	mustApply(t, s, Change{Root: "/b/mod", Units: []Unit{unit(pkgGraph("m/p", "B"))}})
	if _, ok, _ := s.Node(ctx, "/a/mod", "m/p#RunA"); !ok {
		t.Error("root a lost its node")
	}
	if _, ok, _ := s.Node(ctx, "/a/mod", "m/p#RunB"); ok {
		t.Error("root b's node visible in root a")
	}
	if h, _ := s.SearchFTS(ctx, "/b/mod", `"RunA"`, 5); len(h) != 0 {
		t.Error("search leaked across roots")
	}
}

func TestApplyIsAtomic(t *testing.T) {
	s := openTemp(t)
	mustApply(t, s, Change{Root: root, Units: []Unit{unit(pkgGraph("m/p", "A"))}})
	before := stats(t, s, root)

	// Second unit reuses a node ID owned by the first: the UNIQUE
	// constraint fails mid-transaction and nothing may be written.
	good := pkgGraph("m/q", "A")
	clash := pkgGraph("m/r", "A")
	clash.Nodes[1].ID = graph.SymbolID("m/q", "RunA")
	clash.Edges = clash.Edges[2:] // keep it valid: drop edges from the renamed node
	err := s.Apply(ctx, Change{Root: root, Units: []Unit{unit(good), unit(clash)}})
	if err == nil {
		t.Fatal("expected unique-constraint error")
	}
	if got := stats(t, s, root); got != before {
		t.Errorf("partial write after failed Apply: %+v -> %+v", before, got)
	}
	if _, ok, _ := s.Node(ctx, root, "m/q#RunA"); ok {
		t.Error("node from failed change is visible")
	}
}

func TestApplyValidation(t *testing.T) {
	s := openTemp(t)
	bad := pkgGraph("m/p", "A")
	bad.Nodes[1].Kind = "bogus"
	mismatch := unit(pkgGraph("m/q", "A"))
	mismatch.Meta.Owner = "other"
	tests := []struct {
		name    string
		ch      Change
		wantErr string
	}{
		{"relative root", Change{Root: "rel"}, "absolute"},
		{"invalid graph", Change{Root: root, Units: []Unit{unit(bad)}}, "unknown kind"},
		{"owner mismatch", Change{Root: root, Units: []Unit{mismatch}}, "meta owner"},
		{"duplicate owner", Change{Root: root, Units: []Unit{unit(pkgGraph("m/p", "A")), unit(pkgGraph("m/p", "B"))}}, "twice"},
		{"delete and replace", Change{Root: root, Delete: []string{"m/p"}, Units: []Unit{unit(pkgGraph("m/p", "A"))}}, "both deleted"},
		{"detached with nodes", Change{Root: root, Units: []Unit{{Meta: OwnerMeta{Owner: "m/p"}, Graph: pkgGraph("m/p", "A"), Detached: true}}}, "want none"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := s.Apply(ctx, tt.ch)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error %v does not contain %q", err, tt.wantErr)
			}
		})
	}
	if roots, _ := s.Roots(ctx); len(roots) != 0 {
		t.Errorf("rejected changes wrote roots: %+v", roots)
	}
}

func TestDetachedUnit(t *testing.T) {
	s := openTemp(t)
	impl := graph.Subgraph{Owner: "impl:m", Edges: []graph.Edge{
		{Src: "m/p#Server", Dst: "m/q#Starter", Kind: graph.EdgeImplements, Owner: "impl:m"},
	}}
	mustApply(t, s, Change{Root: root, Units: []Unit{
		unit(pkgGraph("m/p", "A")),
		{Meta: OwnerMeta{Owner: "impl:m"}, Graph: impl, Detached: true},
	}})
	e, err := s.Edges(ctx, root, EdgeFilter{Src: "m/p#Server", Kinds: []graph.EdgeKind{graph.EdgeImplements}})
	if err != nil || len(e) != 1 || e[0].Owner != "impl:m" {
		t.Fatalf("implements edges = %+v, %v", e, err)
	}
	// Replacing the package leaves the detached edges alone.
	mustApply(t, s, Change{Root: root, Units: []Unit{unit(pkgGraph("m/p", "B"))}})
	if e, _ := s.Edges(ctx, root, EdgeFilter{Src: "m/p#Server", Kinds: []graph.EdgeKind{graph.EdgeImplements}}); len(e) != 1 {
		t.Errorf("detached edges lost on package replace: %+v", e)
	}
}

func TestSearchFTS(t *testing.T) {
	s := openTemp(t)
	owner := "m/workers"
	h := graph.SymbolID(owner, "StoreDeleteHandler")
	sg := graph.Subgraph{Owner: owner, Nodes: []graph.Node{
		{ID: h, Kind: graph.KindType, Name: "StoreDeleteHandler", Package: owner, Owner: owner},
		{ID: graph.MemberID(owner, "StoreDeleteHandler", "HandleStoreDelete"), Kind: graph.KindMethod,
			Name: "HandleStoreDelete", Package: owner, Owner: owner,
			Doc:      "HandleStoreDelete finds stores whose deletion is due and purges them.",
			Literals: []string{"SELECT id FROM stores WHERE deletion_scheduled_at <= now()"}},
		{ID: graph.SymbolID(owner, "parseHTTPResponse"), Kind: graph.KindFunc, Name: "parseHTTPResponse", Package: owner, Owner: owner},
		{ID: graph.SymbolID(owner, "Unrelated"), Kind: graph.KindFunc, Name: "Unrelated", Package: owner, Owner: owner, Doc: "Nothing to see."},
	}}
	mustApply(t, s, Change{Root: root, Units: []Unit{{Meta: OwnerMeta{Owner: owner}, Graph: sg}}})

	top := func(text string) []string {
		t.Helper()
		hits, err := s.SearchFTS(ctx, root, MatchExpr(text), 10)
		if err != nil {
			t.Fatalf("search %q: %v", text, err)
		}
		var ids []string
		for _, h := range hits {
			ids = append(ids, h.Node.ID)
		}
		return ids
	}
	hsd := graph.MemberID(owner, "StoreDeleteHandler", "HandleStoreDelete")
	tests := []struct {
		query, wantFirst string
	}{
		{"store delete", hsd},                                         // split identifier words, doc
		{"HandleStoreDelete", hsd},                                    // exact identifier
		{"deleting stores", hsd},                                      // porter stemming
		{"deletion_scheduled_at", hsd},                                // string literal
		{"http response", graph.SymbolID(owner, "parseHTTPResponse")}, // acronym split
	}
	for _, tt := range tests {
		ids := top(tt.query)
		if len(ids) == 0 || ids[0] != tt.wantFirst {
			t.Errorf("search %q: got %v, want %s first", tt.query, ids, tt.wantFirst)
		}
	}
	// Methods are findable by their type's words.
	if ids := top("handler"); len(ids) < 2 {
		t.Errorf("type words not indexed on members: %v", ids)
	}
	// Hostile input must not be an FTS syntax error.
	for _, q := range []string{`foo(" OR bar*`, `NEAR(a b)`, `"unterminated`, `-x +y ^z`, `col:term`} {
		if _, err := s.SearchFTS(ctx, root, MatchExpr(q), 5); err != nil {
			t.Errorf("MatchExpr(%q) produced invalid FTS: %v", q, err)
		}
	}
	if MatchExpr("  ...  ") != "" {
		t.Error("punctuation-only text should give empty expression")
	}
}

func TestMatchExpr(t *testing.T) {
	tests := []struct{ in, want string }{
		{"store delete", `"store" OR "delete"`},
		{"HandleStoreDelete", `"HandleStoreDelete" OR "Handle" OR "Store" OR "Delete"`},
		{`a"b`, `"a" OR "b"`},
		{"Store store", `"Store"`},
	}
	for _, tt := range tests {
		if got := MatchExpr(tt.in); got != tt.want {
			t.Errorf("MatchExpr(%q) = %s, want %s", tt.in, got, tt.want)
		}
	}
}

// The real indexer's output for the fixture must survive a store round
// trip unchanged.
func TestFixtureRoundTrip(t *testing.T) {
	res, err := golang.New().Index(ctx, "../../testdata/fixtures/basic", index.Options{IncludeTests: true, StringLiterals: true})
	if err != nil {
		t.Fatal(err)
	}
	s := openTemp(t)
	ch := Change{Root: res.Root, Module: res.ModulePath,
		Units: []Unit{{Meta: OwnerMeta{Owner: res.Module.Owner}, Graph: res.Module}}}
	var nodes, edges int
	for _, p := range res.Packages {
		ch.Units = append(ch.Units, Unit{
			Meta:  OwnerMeta{Owner: p.ImportPath, Dir: p.Dir, Files: p.Files, Imports: p.Imports, APIHash: p.APIHash},
			Graph: p.Graph,
		})
		nodes += len(p.Graph.Nodes)
		edges += len(p.Graph.Edges)
	}
	mustApply(t, s, ch)

	if st := stats(t, s, res.Root); st.Nodes != nodes+1 || st.Edges != edges || st.Owners != len(res.Packages)+1 {
		t.Errorf("stats %+v, want nodes=%d edges=%d owners=%d", st, nodes+1, edges, len(res.Packages)+1)
	}
	for _, p := range res.Packages {
		for _, want := range p.Graph.Nodes {
			got, ok, err := s.Node(ctx, res.Root, want.ID)
			if err != nil || !ok {
				t.Fatalf("Node(%s): ok=%v err=%v", want.ID, ok, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("round trip %s:\n got %+v\nwant %+v", want.ID, got, want)
			}
		}
	}
	hits, err := s.SearchFTS(ctx, res.Root, MatchExpr("store deletion eligible"), 3)
	if err != nil || len(hits) == 0 || !strings.Contains(hits[0].Node.ID, "ListDeletionEligible") {
		t.Errorf("fixture search: %+v, %v", hits, err)
	}
	if err := s.Check(ctx); err != nil {
		t.Errorf("Check: %v", err)
	}
}

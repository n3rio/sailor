package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/n3rio/sailor/internal/graph"
)

// batchGraph returns a valid subgraph with n funcs and 4n edges, enough to
// span several insert batches with a partial last one.
func batchGraph(owner string, n int) graph.Subgraph {
	sg := graph.Subgraph{Owner: owner, Nodes: []graph.Node{
		{ID: graph.PackageID(owner), Kind: graph.KindPackage, Name: "p", Package: owner, Owner: owner},
	}}
	for i := 0; i < n; i++ {
		id := graph.SymbolID(owner, fmt.Sprintf("F%d", i))
		sg.Nodes = append(sg.Nodes, graph.Node{ID: id, Kind: graph.KindFunc, Name: fmt.Sprintf("F%d", i),
			Package: owner, File: "p/p.go", Line: i + 1, Owner: owner})
		for j := 0; j < 4; j++ {
			sg.Edges = append(sg.Edges, graph.Edge{Src: id, Dst: fmt.Sprintf("dep#G%d", (i+j)%97),
				Kind: graph.EdgeCalls, File: "p/p.go", Line: i + j, Owner: owner})
		}
	}
	return sg
}

func TestBatchedInsertRoundTrip(t *testing.T) {
	for _, n := range []int{1, nodeBatch - 1, nodeBatch, 3*nodeBatch + 7} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			s := openTemp(t)
			sg := batchGraph("m/p", n)
			mustApply(t, s, Change{Root: root, Units: []Unit{unit(sg)}})
			st := stats(t, s, root)
			if st.Nodes != len(sg.Nodes) || st.Edges != len(sg.Edges) {
				t.Fatalf("stats %+v, want %d nodes %d edges", st, len(sg.Nodes), len(sg.Edges))
			}
			last := sg.Nodes[len(sg.Nodes)-1]
			got, ok, err := s.Node(ctx, root, last.ID)
			if err != nil || !ok || got.Line != last.Line {
				t.Errorf("last node = %+v, %v, %v", got, ok, err)
			}
			edges, err := s.Edges(ctx, root, EdgeFilter{Src: last.ID})
			if err != nil {
				t.Fatal(err)
			}
			if len(edges) != 4 {
				t.Errorf("edges of last node = %d, want 4", len(edges))
			}
			if err := s.Check(ctx); err != nil {
				t.Errorf("Check: %v", err)
			}
		})
	}
}

func TestBatcherWrongArity(t *testing.T) {
	s := openTemp(t)
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	b, err := newBatcher(ctx, tx, "INSERT INTO syms (s) VALUES ", 1, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	if err := b.add(ctx, "a", "b"); err == nil {
		t.Error("expected arity error")
	}
}

// A failing row inside a batch fails the whole Apply, and nothing of it
// is committed.
func TestBatchErrorRollsBack(t *testing.T) {
	s := openTemp(t)
	mustApply(t, s, Change{Root: root, Units: []Unit{unit(pkgGraph("m/a", "A"))}})
	before := stats(t, s, root)
	// m/b declares a node ID already owned by m/a: UNIQUE(root_id, id).
	dup := batchGraph("m/b", 2*nodeBatch)
	dup.Nodes = append(dup.Nodes, graph.Node{ID: graph.SymbolID("m/a", "RunA"), Kind: graph.KindFunc, Name: "RunA", Owner: "m/b"})
	if err := s.Apply(ctx, Change{Root: root, Units: []Unit{unit(dup)}}); err == nil {
		t.Fatal("expected unique violation")
	}
	if got := stats(t, s, root); got != before {
		t.Errorf("stats after failed apply %+v, want %+v", got, before)
	}
}

func TestUnitHash(t *testing.T) {
	base := unit(pkgGraph("m/p", "A"))
	h := unitHash(base)
	if unitHash(unit(pkgGraph("m/p", "A"))) != h {
		t.Fatal("hash is not deterministic")
	}
	withTime := base
	withTime.Meta.IndexedAt = time.Unix(123, 0)
	if unitHash(withTime) != h {
		t.Error("IndexedAt must not affect the hash")
	}
	mutations := map[string]func(u *Unit){
		"detached":   func(u *Unit) { u.Detached = true },
		"dir":        func(u *Unit) { u.Meta.Dir = "/x" },
		"files":      func(u *Unit) { u.Meta.Files = append(u.Meta.Files, "/x.go") },
		"imports":    func(u *Unit) { u.Meta.Imports = nil },
		"api hash":   func(u *Unit) { u.Meta.APIHash = "h2" },
		"node line":  func(u *Unit) { u.Graph.Nodes[1].Line++ },
		"node doc":   func(u *Unit) { u.Graph.Nodes[1].Doc += "." },
		"literals":   func(u *Unit) { u.Graph.Nodes[1].Literals = nil },
		"method set": func(u *Unit) { u.Graph.Nodes[2].MethodSet = []string{"Stop()()"} },
		"exported":   func(u *Unit) { u.Graph.Nodes[1].Exported = false },
		"edge line":  func(u *Unit) { u.Graph.Edges[0].Line++ },
		"edge kind":  func(u *Unit) { u.Graph.Edges[0].Kind = graph.EdgeReferences },
		"edge drop":  func(u *Unit) { u.Graph.Edges = u.Graph.Edges[1:] },
		// Moving a byte across a field boundary must change the hash.
		"boundary": func(u *Unit) {
			u.Graph.Nodes[1].Signature += u.Graph.Nodes[1].Doc[:1]
			u.Graph.Nodes[1].Doc = u.Graph.Nodes[1].Doc[1:]
		},
	}
	for name, mut := range mutations {
		u := unit(pkgGraph("m/p", "A"))
		mut(&u)
		if unitHash(u) == h {
			t.Errorf("%s: hash unchanged", name)
		}
	}
}

func ownerRow(t *testing.T, s *Store, owner string) (indexedAt int64, hash string) {
	t.Helper()
	err := s.w.QueryRow("SELECT indexed_at, graph_hash FROM owners WHERE owner = ?", owner).Scan(&indexedAt, &hash)
	if err != nil {
		t.Fatal(err)
	}
	return indexedAt, hash
}

func TestUnchangedUnitIsSkipped(t *testing.T) {
	s := openTemp(t)
	u := unit(pkgGraph("m/p", "A"))
	u.Meta.IndexedAt = time.Unix(1000, 0)
	mustApply(t, s, Change{Root: root, Units: []Unit{u}})
	at, h := ownerRow(t, s, "m/p")
	if at != 1000 || h != unitHash(u) {
		t.Fatalf("owner row = %d %q", at, h)
	}
	var maxNid int64
	s.w.QueryRow("SELECT max(nid) FROM nodes").Scan(&maxNid)

	// Same content: nothing is rewritten (nids and indexed_at unchanged).
	u.Meta.IndexedAt = time.Unix(2000, 0)
	mustApply(t, s, Change{Root: root, Units: []Unit{u}})
	var maxNid2 int64
	s.w.QueryRow("SELECT max(nid) FROM nodes").Scan(&maxNid2)
	if at2, _ := ownerRow(t, s, "m/p"); at2 != 1000 || maxNid2 != maxNid {
		t.Errorf("unchanged unit was rewritten: indexed_at %d, max nid %d -> %d", at2, maxNid, maxNid2)
	}

	// Changed content is written.
	v := unit(pkgGraph("m/p", "B"))
	v.Meta.IndexedAt = time.Unix(3000, 0)
	mustApply(t, s, Change{Root: root, Units: []Unit{v}})
	if at3, h3 := ownerRow(t, s, "m/p"); at3 != 3000 || h3 != unitHash(v) {
		t.Errorf("changed unit not written: %d %q", at3, h3)
	}
	if _, ok, _ := s.Node(ctx, root, "m/p#RunB"); !ok {
		t.Error("new node missing")
	}

	// After a delete, the same content is stored again.
	mustApply(t, s, Change{Root: root, Delete: []string{"m/p"}})
	mustApply(t, s, Change{Root: root, Units: []Unit{v}})
	if st := stats(t, s, root); st.Owners != 1 || st.Nodes != len(v.Graph.Nodes) {
		t.Errorf("stats after delete+reapply: %+v", st)
	}
}

// A database at schema v1 is upgraded in place; its owners have no hash
// yet and are rewritten on their next Apply.
func TestMigrateV1ToV2(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	db, err := sql.Open("sqlite", dsn(path, false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(migrations[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA user_version = 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO roots (id, path) VALUES (1, ?);
		INSERT INTO owners (root_id, owner, indexed_at) VALUES (1, 'm/p', 5)`, root); err != nil {
		t.Fatal(err)
	}
	db.Close()

	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	at, h := ownerRow(t, s, "m/p")
	if at != 5 || h != "" {
		t.Fatalf("migrated owner row = %d %q", at, h)
	}
	u := unit(pkgGraph("m/p", "A"))
	mustApply(t, s, Change{Root: root, Units: []Unit{u}})
	if _, h := ownerRow(t, s, "m/p"); h != unitHash(u) {
		t.Errorf("hash after first apply = %q", h)
	}
	owners, err := s.Owners(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, o := range owners {
		names = append(names, o.Owner)
	}
	sort.Strings(names)
	if !reflect.DeepEqual(names, []string{"m/p"}) {
		t.Errorf("owners = %v", names)
	}
}

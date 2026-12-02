package syncer

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/n3rio/sailor/internal/graph"
	"github.com/n3rio/sailor/internal/index"
	"github.com/n3rio/sailor/internal/index/golang"
	"github.com/n3rio/sailor/internal/scan"
	"github.com/n3rio/sailor/internal/store"
	"github.com/n3rio/sailor/internal/watch"
)

const (
	fixture = "../../testdata/fixtures/basic"
	mod     = "example.com/basic"
	pStore  = mod + "/store"
)

var ctx = context.Background()

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// env is a copy of the fixture with a store and a syncer.
type env struct {
	t     *testing.T
	root  string
	db    string
	store *store.Store
	s     *Syncer
	opts  index.Options
}

func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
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
}

func newEnv(t *testing.T) *env {
	t.Helper()
	root := filepath.Join(t.TempDir(), "basic")
	copyDir(t, fixture, root)
	e := &env{t: t, root: root, db: filepath.Join(t.TempDir(), "s.db"),
		opts: index.Options{IncludeTests: true, StringLiterals: true}}
	e.open()
	return e
}

func (e *env) open() {
	e.t.Helper()
	st, err := store.Open(ctx, e.db)
	if err != nil {
		e.t.Fatal(err)
	}
	e.store = st
	e.s = New(Config{Root: e.root, Store: st, Indexer: golang.New(), Options: e.opts,
		Skipper: scan.NewSkipper([]string{"vendor"}), Log: quiet()})
	e.t.Cleanup(func() { st.Close() })
}

func (e *env) reconcile() Report {
	e.t.Helper()
	r, err := e.s.Reconcile(ctx)
	if err != nil {
		e.t.Fatalf("Reconcile: %v", err)
	}
	return r
}

func (e *env) changed(rel ...string) Report {
	e.t.Helper()
	var paths []string
	for _, r := range rel {
		paths = append(paths, e.p(r))
	}
	r, err := e.s.Changed(ctx, paths)
	if err != nil {
		e.t.Fatalf("Changed: %v", err)
	}
	return r
}

func (e *env) p(rel string) string { return filepath.Join(e.root, rel) }

func (e *env) write(rel, content string) {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Dir(e.p(rel)), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(e.p(rel), []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) edit(rel, old, new string) {
	e.t.Helper()
	data, err := os.ReadFile(e.p(rel))
	if err != nil {
		e.t.Fatal(err)
	}
	if !strings.Contains(string(data), old) {
		e.t.Fatalf("%q not in %s", old, rel)
	}
	e.write(rel, strings.Replace(string(data), old, new, 1))
}

func (e *env) node(id string) (graph.Node, bool) {
	e.t.Helper()
	n, ok, err := e.store.Node(ctx, e.root, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return n, ok
}

func (e *env) owners() []string {
	e.t.Helper()
	os, err := e.store.Owners(ctx, e.root)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, o := range os {
		out = append(out, o.Owner)
	}
	return out
}

func (e *env) implements(src string) []string {
	e.t.Helper()
	es, err := e.store.Edges(ctx, e.root, store.EdgeFilter{Src: src, Kinds: []graph.EdgeKind{graph.EdgeImplements}})
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, x := range es {
		out = append(out, x.Dst)
	}
	return out
}

func TestInitialFullThenNoop(t *testing.T) {
	e := newEnv(t)
	r := e.reconcile()
	if !r.Full || len(r.Written) != 7 || len(r.Deleted) != 0 {
		t.Fatalf("first reconcile = %+v", r)
	}
	want := []string{mod + "/cmd/app", mod + "/errs", mod + "/generic", pStore, pStore + "_test", mod + "/worker", ImplOwner, "mod:" + mod}
	if got := e.owners(); !slices.Equal(got, want) {
		t.Errorf("owners = %v, want %v", got, want)
	}
	if got := e.implements(pStore + "#PGRepo"); !slices.Equal(got, []string{pStore + "#Repository"}) {
		t.Errorf("implements = %v", got)
	}
	dirs, _ := e.store.Dirs(ctx, e.root)
	if len(dirs) != 5 {
		t.Errorf("stored dirs = %d, want 5", len(dirs))
	}

	// Nothing changed: no work.
	r = e.reconcile()
	if r.Full || r.Changed() || r.Rounds != 0 {
		t.Errorf("second reconcile did work: %+v", r)
	}
	// A save with identical content is not a change.
	e.edit("store/store.go", "package store", "package store")
	if r := e.changed("store/store.go"); r.Changed() || r.Rounds != 0 {
		t.Errorf("identical save did work: %+v", r)
	}
	if err := e.store.Check(ctx); err != nil {
		t.Errorf("Check: %v", err)
	}
}

func TestBodyEditReindexesOnlyThatPackage(t *testing.T) {
	e := newEnv(t)
	e.reconcile()
	e.edit("store/store.go", `return "repo(" + b.Table + ")"`, `return "repository(" + b.Table + ")"`)
	r := e.changed("store/store.go")
	// store_test lives in the same directory, so it is reloaded too.
	if !slices.Equal(r.Written, []string{pStore, pStore + "_test"}) || r.Rounds != 1 {
		t.Fatalf("report = %+v", r)
	}
	n, _ := e.node(pStore + "#Base.Describe")
	if !slices.Equal(n.Literals, []string{"repository("}) {
		t.Errorf("literals not updated: %v", n.Literals)
	}
}

func TestAPIChangeCascadesToImporters(t *testing.T) {
	e := newEnv(t)
	e.reconcile()
	e.edit("store/store.go", "// NewPG builds", "// Extra is new API.\nfunc Extra() {}\n\n// NewPG builds")
	r := e.changed("store/store.go")
	want := []string{mod + "/cmd/app", pStore, pStore + "_test", mod + "/worker"}
	if !slices.Equal(r.Written, want) || r.Rounds != 2 {
		t.Fatalf("report = %+v, want written %v in 2 rounds", r, want)
	}
	if _, ok := e.node(pStore + "#Extra"); !ok {
		t.Error("new function missing")
	}
}

func TestNewAndDeletedPackage(t *testing.T) {
	e := newEnv(t)
	e.reconcile()
	e.write("extra/extra.go", "package extra\n\n// Hello greets.\nfunc Hello() string { return \"hi\" }\n")
	r := e.changed("extra")
	if !slices.Equal(r.Written, []string{mod + "/extra"}) {
		t.Fatalf("new package report = %+v", r)
	}
	if _, ok := e.node(mod + "/extra#Hello"); !ok {
		t.Fatal("new package not indexed")
	}
	if err := os.RemoveAll(e.p("extra")); err != nil {
		t.Fatal(err)
	}
	r = e.changed("extra")
	if !slices.Equal(r.Deleted, []string{mod + "/extra"}) {
		t.Fatalf("delete report = %+v", r)
	}
	if _, ok := e.node(mod + "/extra#Hello"); ok {
		t.Error("deleted package still stored")
	}
	if dirs, _ := e.store.Dirs(ctx, e.root); dirs[e.p("extra")] != nil {
		t.Error("deleted dir still stored")
	}
}

func TestDeletedImportCascades(t *testing.T) {
	e := newEnv(t)
	e.reconcile()
	// worker imports generic; deleting generic breaks worker, which must
	// be reindexed (now with type errors) rather than left pointing at a
	// package that no longer exists.
	if err := os.RemoveAll(e.p("generic")); err != nil {
		t.Fatal(err)
	}
	r := e.changed("generic")
	if !slices.Contains(r.Deleted, mod+"/generic") || !slices.Contains(r.Written, mod+"/worker") {
		t.Fatalf("report = %+v", r)
	}
}

func TestBrokenSaveKeepsOldGraph(t *testing.T) {
	e := newEnv(t)
	e.reconcile()
	e.write("store/store.go", "this is not go at all {{{")
	r := e.changed("store/store.go")
	if !slices.Contains(r.Retry, e.p("store")) {
		t.Fatalf("broken dir not marked for retry: %+v", r)
	}
	if _, ok := e.node(pStore + "#NewPG"); !ok {
		t.Fatal("old graph lost on a broken save")
	}
	// Still broken: the next reconcile retries it (not recorded as indexed).
	if r := e.reconcile(); !slices.Contains(r.Retry, e.p("store")) {
		t.Errorf("broken dir not retried on reconcile: %+v", r)
	}
	// Restored to the original: matches what is stored, nothing to do.
	copyDir(t, filepath.Join(fixture, "store"), e.p("store"))
	r = e.changed("store/store.go")
	if r.Changed() || len(r.Retry) != 0 {
		t.Fatalf("after restore: %+v", r)
	}
	if _, ok := e.node(pStore + "#NewPG"); !ok {
		t.Fatal("graph lost after restore")
	}

	// Broken again, then fixed with different code: indexed normally.
	e.write("store/store.go", "package store\n\nfunc oops( {")
	if r := e.changed("store/store.go"); !slices.Contains(r.Retry, e.p("store")) {
		t.Fatalf("second break not retried: %+v", r)
	}
	copyDir(t, filepath.Join(fixture, "store"), e.p("store"))
	e.edit("store/store.go", "// NewPG builds", "// Fixed is new.\nfunc Fixed() {}\n\n// NewPG builds")
	r = e.changed("store/store.go")
	if len(r.Retry) != 0 || !slices.Contains(r.Written, pStore) {
		t.Fatalf("after fix: %+v", r)
	}
	if _, ok := e.node(pStore + "#Fixed"); !ok {
		t.Error("fixed code not indexed")
	}
	if r := e.reconcile(); r.Changed() || len(r.Retry) != 0 {
		t.Errorf("not settled after fix: %+v", r)
	}
}

func TestRestartPicksUpOfflineChanges(t *testing.T) {
	e := newEnv(t)
	e.reconcile()
	e.store.Close()

	// While "down": edit one package, add one, delete one.
	e.edit("errs/errs.go", `"permanent: "`, `"permanent error: "`)
	e.write("extra/extra.go", "package extra\n\nfunc Hello() {}\n")
	if err := os.Remove(e.p("store/store_test.go")); err != nil {
		t.Fatal(err)
	}

	e.open()
	r := e.reconcile()
	if r.Full {
		t.Fatalf("restart did a full reindex: %+v", r)
	}
	if !slices.Equal(r.Written, []string{mod + "/errs", mod + "/extra", pStore}) ||
		!slices.Equal(r.Deleted, []string{pStore + "_test"}) {
		t.Fatalf("report = %+v", r)
	}
	if r := e.reconcile(); r.Changed() {
		t.Errorf("not settled: %+v", r)
	}
}

func TestModuleFileChangeForcesFull(t *testing.T) {
	e := newEnv(t)
	e.reconcile()
	e.edit("go.mod", "go 1.22", "go 1.22\n\n// touched")
	if r := e.changed("go.mod"); !r.Full {
		t.Fatalf("go.mod change not full: %+v", r)
	}
	if r := e.reconcile(); r.Full || r.Changed() {
		t.Errorf("not settled: %+v", r)
	}
}

func TestOptionsChangeForcesFull(t *testing.T) {
	e := newEnv(t)
	e.reconcile()
	e.store.Close()
	e.opts.IncludeTests = false
	e.open()
	r := e.reconcile()
	if !r.Full || !slices.Contains(r.Deleted, pStore+"_test") {
		t.Fatalf("options change: %+v", r)
	}
	if _, ok := e.node(mod + "/worker#TestHandleStoreDelete"); ok {
		t.Error("test function survived turning tests off")
	}
}

func TestBuildTagOnlyDirSettles(t *testing.T) {
	e := newEnv(t)
	e.write("tools/tools.go", "//go:build ignore\n\npackage tools\n")
	e.reconcile()
	if r := e.reconcile(); r.Changed() || len(r.Retry) != 0 || r.Rounds != 0 {
		t.Errorf("build-tag-only dir never settles: %+v", r)
	}
}

func TestImplementsFollowChanges(t *testing.T) {
	e := newEnv(t)
	e.reconcile()
	e.write("store/file_repo.go", `package store

// FileRepo stores deletions in a file.
type FileRepo struct{}

func (FileRepo) ListDeletionEligible(limit int) ([]string, error) { return nil, nil }
func (FileRepo) HardDelete(id string) error                       { return nil }
`)
	e.changed("store/file_repo.go")
	if got := e.implements(pStore + "#FileRepo"); !slices.Equal(got, []string{pStore + "#Repository"}) {
		t.Fatalf("new implementation not linked: %v", got)
	}
	if err := os.Remove(e.p("store/file_repo.go")); err != nil {
		t.Fatal(err)
	}
	e.changed("store/file_repo.go")
	if got := e.implements(pStore + "#FileRepo"); len(got) != 0 {
		t.Errorf("stale implements edges: %v", got)
	}
}

func TestStatus(t *testing.T) {
	e := newEnv(t)
	e.s.record(e.s.Reconcile(ctx))
	st := e.s.Status()
	if st.Root != e.root || st.Syncs != 1 || st.LastError != "" || !st.LastReport.Full || st.LastSync.IsZero() {
		t.Errorf("status = %+v", st)
	}
	e.s.record(Report{}, context.DeadlineExceeded)
	if st := e.s.Status(); st.LastError == "" || !st.LastReport.Full {
		t.Errorf("error not recorded or last good report lost: %+v", st)
	}
}

// End to end: real watcher feeding Run. Measures edit-to-graph latency.
func TestRunWithWatcher(t *testing.T) {
	e := newEnv(t)
	w, err := watch.New(e.root, scan.NewSkipper([]string{"vendor"}), 50*time.Millisecond, quiet())
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	batches := make(chan watch.Batch, 8)
	done := make(chan struct{}, 2)
	go func() { w.Run(cctx, batches); done <- struct{}{} }()
	go func() { e.s.Run(cctx, batches, time.Hour); done <- struct{}{} }()
	t.Cleanup(func() { cancel(); <-done; <-done })

	waitFor := func(what string, cond func() bool) time.Duration {
		t.Helper()
		start := time.Now()
		for time.Since(start) < 15*time.Second {
			if cond() {
				return time.Since(start)
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", what)
		return 0
	}
	has := func(id string) bool {
		_, ok, err := e.store.Node(ctx, e.root, id)
		return err == nil && ok // the root does not exist until the first index
	}
	waitFor("initial index", func() bool { return has(pStore + "#NewPG") })

	e.write("errs/more.go", "package errs\n\n// Fatal is new.\nfunc Fatal() {}\n")
	lat := waitFor("new function", func() bool { return has(mod + "/errs#Fatal") })
	t.Logf("edit -> graph latency: %v", lat)
	if lat > 3*time.Second {
		t.Errorf("latency %v too high", lat)
	}
}

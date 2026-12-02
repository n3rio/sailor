package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/n3rio/sailor/internal/index"
	"github.com/n3rio/sailor/internal/index/golang"
)

// TestRealRepo indexes and stores the module at $SAILOR_REAL_REPO and
// reports write time, database size, and sample searches. Skipped unless
// the variable is set:
//
//	SAILOR_REAL_REPO=~/work/some-module go test -run TestRealRepo -v ./internal/store/
func TestRealRepo(t *testing.T) {
	repo := os.Getenv("SAILOR_REAL_REPO")
	if repo == "" {
		t.Skip("SAILOR_REAL_REPO not set")
	}
	res, err := golang.New().Index(ctx, repo, index.Options{IncludeTests: true, StringLiterals: true})
	if err != nil {
		t.Fatal(err)
	}
	ch := Change{Root: res.Root, Module: res.ModulePath,
		Units: []Unit{{Meta: OwnerMeta{Owner: res.Module.Owner}, Graph: res.Module}}}
	for _, p := range res.Packages {
		ch.Units = append(ch.Units, Unit{
			Meta:  OwnerMeta{Owner: p.ImportPath, Dir: p.Dir, Files: p.Files, Imports: p.Imports, APIHash: p.APIHash},
			Graph: p.Graph,
		})
	}
	dbPath := filepath.Join(t.TempDir(), "sailor.db")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	start := time.Now()
	if err := s.Apply(ctx, ch); err != nil {
		t.Fatal(err)
	}
	full := time.Since(start)

	// Reindex of one mid-sized package, the common incremental case.
	var one Change
	for _, u := range ch.Units {
		if len(u.Graph.Nodes) > 100 && len(u.Graph.Nodes) < 1000 {
			one = Change{Root: res.Root, Units: []Unit{u}}
			break
		}
	}
	start = time.Now()
	if err := s.Apply(ctx, one); err != nil {
		t.Fatal(err)
	}
	single := time.Since(start)

	if _, err := s.w.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("SAILOR_DBSTAT") != "" {
		rows, err := s.w.Query("SELECT name, sum(pgsize) FROM dbstat GROUP BY name ORDER BY 2 DESC")
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var name string
			var size int64
			rows.Scan(&name, &size)
			t.Logf("dbstat %-28s %7.1f MB", name, float64(size)/1e6)
		}
		rows.Close()
	}
	st, _ := s.Stats(ctx, res.Root)
	t.Logf("stored %+v: full write %v, one package (%s, %d nodes) %v, db %.1f MB",
		st, full, one.Units[0].Graph.Owner, len(one.Units[0].Graph.Nodes), single, float64(fi.Size())/1e6)

	for _, q := range []string{"store delete", "webhook retry", "outbox", "sale price clearance", "shopify rate limit"} {
		start := time.Now()
		hits, err := s.SearchFTS(ctx, res.Root, MatchExpr(q), 5)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("search %q (%v):", q, time.Since(start))
		for _, h := range hits {
			t.Logf("    %-8s %s  [%s:%d]", h.Node.Kind, h.Node.ID, h.Node.File, h.Node.Line)
		}
	}
	start = time.Now()
	if err := s.Check(ctx); err != nil {
		t.Errorf("Check: %v", err)
	}
	t.Logf("integrity check %v", time.Since(start))
}

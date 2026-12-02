// Package apitest runs an API server over the indexed basic fixture, for
// testing clients of the daemon (the CLI and the MCP server).
package apitest

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/n3rio/sailor/internal/api"
	"github.com/n3rio/sailor/internal/index"
	"github.com/n3rio/sailor/internal/index/golang"
	"github.com/n3rio/sailor/internal/scan"
	"github.com/n3rio/sailor/internal/store"
	"github.com/n3rio/sailor/internal/syncer"
)

// Module is the basic fixture's module path.
const Module = "example.com/basic"

var (
	once    sync.Once
	fxStore *store.Store
	fxRoot  string
	fxErr   error
)

// Root returns the absolute path of the basic fixture.
func Root() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "testdata", "fixtures", "basic")
}

func fixture() (*store.Store, string, error) {
	once.Do(func() {
		ctx := context.Background()
		dir, err := os.MkdirTemp("", "sailor-apitest")
		if err != nil {
			fxErr = err
			return
		}
		if fxRoot, fxErr = filepath.Abs(Root()); fxErr != nil {
			return
		}
		if fxStore, fxErr = store.Open(ctx, filepath.Join(dir, "s.db")); fxErr != nil {
			return
		}
		sy := syncer.New(syncer.Config{Root: fxRoot, Store: fxStore, Indexer: golang.New(),
			Options: index.Options{IncludeTests: true, StringLiterals: true},
			Skipper: scan.NewSkipper([]string{"vendor"}), Log: quiet()})
		if _, fxErr = sy.Reconcile(ctx); fxErr != nil {
			return
		}
		_, fxErr = sy.Rank(ctx)
	})
	return fxStore, fxRoot, fxErr
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// SocketPath returns a fresh socket path short enough for the unix
// socket limit.
func SocketPath(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "s.sock")
}

// Serve starts an API server for the fixture (indexed once per test
// binary) and returns its socket and the fixture root. The server stops
// when the test ends.
func Serve(t testing.TB) (socket, root string) {
	t.Helper()
	st, root, err := fixture()
	if err != nil {
		t.Fatal(err)
	}
	socket = SocketPath(t)
	ln, err := api.Listen(socket)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	srv := &api.Server{Store: st, Roots: []string{root}, Version: "test", Log: quiet()}
	go func() { srv.Serve(ctx, ln); close(done) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("api server did not stop")
		}
	})
	return socket, root
}

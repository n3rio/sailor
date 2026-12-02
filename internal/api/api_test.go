package api

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/n3rio/sailor/internal/index"
	"github.com/n3rio/sailor/internal/index/golang"
	"github.com/n3rio/sailor/internal/scan"
	"github.com/n3rio/sailor/internal/store"
	"github.com/n3rio/sailor/internal/syncer"
)

const mod = "example.com/basic"

var ctx = context.Background()

var (
	fixOnce  sync.Once
	fixStore *store.Store
	fixRoot  string
	fixErr   error
)

// fixture indexes the basic fixture once and returns its store and root.
func fixture(t *testing.T) (*store.Store, string) {
	t.Helper()
	fixOnce.Do(func() {
		dir, err := os.MkdirTemp("", "sailor-api-test")
		if err != nil {
			fixErr = err
			return
		}
		if fixRoot, fixErr = filepath.Abs("../../testdata/fixtures/basic"); fixErr != nil {
			return
		}
		if fixStore, fixErr = store.Open(ctx, filepath.Join(dir, "s.db")); fixErr != nil {
			return
		}
		sy := syncer.New(syncer.Config{Root: fixRoot, Store: fixStore, Indexer: golang.New(),
			Options: index.Options{IncludeTests: true, StringLiterals: true},
			Skipper: scan.NewSkipper([]string{"vendor"}), Log: quiet()})
		if _, fixErr = sy.Reconcile(ctx); fixErr != nil {
			return
		}
		_, fixErr = sy.Rank(ctx)
	})
	if fixErr != nil {
		t.Fatal(fixErr)
	}
	return fixStore, fixRoot
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// socketPath returns a short socket path (unix sockets are limited to
// 108 bytes, and t.TempDir paths can be long).
func socketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "s.sock")
}

// serve starts a server and returns a client and a stop function that
// waits for Serve to return.
func serve(t *testing.T, srv *Server) (*Client, func()) {
	t.Helper()
	sock := socketPath(t)
	ln, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	if srv.Log == nil {
		srv.Log = quiet()
	}
	sctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { srv.Serve(sctx, ln); close(done) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("Serve did not return")
			}
		})
	}
	t.Cleanup(stop)
	return NewClient(sock), stop
}

func fixtureServer(t *testing.T) (*Client, string) {
	st, root := fixture(t)
	c, _ := serve(t, &Server{Store: st, Roots: []string{root}, Version: "test"})
	return c, root
}

func TestMethods(t *testing.T) {
	c, root := fixtureServer(t)
	dir := filepath.Join(root, "worker") // any directory inside the root

	var sr SearchResult
	if err := c.Call(ctx, MethodSearch, Params{Dir: dir, Query: "store delete", Limit: 3}, &sr); err != nil {
		t.Fatal(err)
	}
	if sr.Root != root || sr.Module != mod || len(sr.Data) != 3 || sr.Data[0].Node.ID != mod+"/worker#Handler.HandleStoreDelete" {
		t.Errorf("search = %+v", sr)
	}
	if len(sr.Data[0].Callers) == 0 {
		t.Error("search results lack callers")
	}

	var sym SymbolResult
	if err := c.Call(ctx, MethodSymbol, Params{Dir: dir, Query: "HardDelete"}, &sym); err != nil || len(sym.Data) != 3 {
		t.Errorf("symbol = %+v, %v", sym, err)
	}

	walks := []struct {
		method, q string
		want      string
	}{
		{MethodCallers, "PGRepo.HardDelete", mod + "/worker#Handler.HandleStoreDelete"},
		{MethodCallees, "worker#Handler.HandleStoreDelete", mod + "/worker#Handler.purge"},
		{MethodRefs, "MaxBatch", mod + "/worker#Handler.HandleStoreDelete"},
		{MethodImpls, "Repository", mod + "/store#PGRepo"},
		{MethodIfaces, "PGRepo", mod + "/store#Repository"},
		{MethodImpact, "PGRepo", mod + "/cmd/app#main"},
	}
	for _, w := range walks {
		var wr WalkResult
		if err := c.Call(ctx, w.method, Params{Dir: dir, Query: w.q, Depth: 2}, &wr); err != nil {
			t.Errorf("%s: %v", w.method, err)
			continue
		}
		var ids []string
		for _, h := range wr.Data.Hops {
			ids = append(ids, h.Node.ID)
		}
		if !slices.Contains(ids, w.want) {
			t.Errorf("%s %s = %v, want %s", w.method, w.q, ids, w.want)
		}
	}

	var dr DepsResult
	if err := c.Call(ctx, MethodRDeps, Params{Dir: dir, Query: "store"}, &dr); err != nil || len(dr.Data.ImportedBy) != 3 {
		t.Errorf("rdeps = %+v, %v", dr, err)
	}
	var rm RepomapResult
	if err := c.Call(ctx, MethodRepomap, Params{Dir: root, Budget: 300}, &rm); err != nil || !strings.HasPrefix(rm.Data, "module "+mod) {
		t.Errorf("repomap = %+v, %v", rm, err)
	}
}

func TestErrors(t *testing.T) {
	st, root := fixture(t)
	pending := t.TempDir() // configured but never indexed
	c, _ := serve(t, &Server{Store: st, Roots: []string{root, pending}})
	cases := []struct {
		method string
		p      Params
		code   string
	}{
		{MethodSearch, Params{Dir: t.TempDir(), Query: "x"}, CodeNotIndexed},
		{MethodSearch, Params{Dir: pending, Query: "x"}, CodeNotIndexed},
		{MethodSymbol, Params{Dir: root, Query: "Nope"}, CodeNotFound},
		{MethodCallers, Params{Dir: root, Query: "HardDelete"}, CodeAmbiguous},
		{MethodSearch, Params{Dir: root}, CodeBadRequest},
		{MethodSearch, Params{Dir: "relative", Query: "x"}, CodeBadRequest},
		{MethodImpls, Params{Dir: root, Query: "PGRepo"}, CodeInternal}, // not an interface
		{"bogus", Params{Dir: root}, CodeBadRequest},
	}
	for _, tc := range cases {
		err := c.Call(ctx, tc.method, tc.p, nil)
		if !IsCode(err, tc.code) {
			t.Errorf("%s %+v: err = %v, want code %s", tc.method, tc.p, err, tc.code)
		}
	}
	err := c.Call(ctx, MethodCallers, Params{Dir: root, Query: "HardDelete"}, nil)
	if e, ok := err.(*Error); !ok || len(e.Candidates) != 3 {
		t.Errorf("ambiguous candidates: %+v", err)
	}
}

func TestMalformedRequest(t *testing.T) {
	c, _ := fixtureServer(t)
	conn, err := net.Dial("unix", c.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	r := bufio.NewReader(conn)
	for _, line := range []string{"not json\n", `{"id":7,"method":"search","params":"nope"}` + "\n"} {
		if _, err := io.WriteString(conn, line); err != nil {
			t.Fatal(err)
		}
		var resp Response
		b, err := r.ReadBytes('\n')
		if err != nil || json.Unmarshal(b, &resp) != nil || resp.Error == nil || resp.Error.Code != CodeBadRequest {
			t.Errorf("%q -> %s, %v", line, b, err)
		}
	}
	// The connection survives bad requests.
	if _, err := io.WriteString(conn, `{"id":9,"method":"status"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	var resp Response
	b, _ := r.ReadBytes('\n')
	if json.Unmarshal(b, &resp) != nil || resp.ID != 9 || resp.Error != nil {
		t.Errorf("status after bad requests: %s", b)
	}
}

func TestReadLineLimit(t *testing.T) {
	big := strings.Repeat("x", MaxLine+1) + "\n"
	if _, err := readLine(bufio.NewReader(strings.NewReader(big))); err != errLineTooLong {
		t.Errorf("err = %v", err)
	}
	got, err := readLine(bufio.NewReader(strings.NewReader("abc")))
	if err != nil || string(got) != "abc" {
		t.Errorf("unterminated last line: %q %v", got, err)
	}
}

func TestStatus(t *testing.T) {
	st, root := fixture(t)
	c, _ := serve(t, &Server{Store: st, Roots: []string{root}, Version: "v9",
		Statuses: func() []syncer.Status {
			return []syncer.Status{{Root: root, Syncs: 4, Syncing: true}}
		}})
	s, err := c.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s.Version != "v9" || s.Protocol != ProtocolVersion || s.Started.IsZero() || len(s.Roots) != 1 {
		t.Fatalf("status = %+v", s)
	}
	r := s.Roots[0]
	if !r.Indexed || r.Module != mod || r.Nodes == 0 || r.Edges == 0 || r.Syncs != 4 || !r.Syncing {
		t.Errorf("root status = %+v", r)
	}
}

func TestConcurrentClients(t *testing.T) {
	c, root := fixtureServer(t)
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var sr SearchResult
			if err := c.Call(ctx, MethodSearch, Params{Dir: root, Query: "repository"}, &sr); err != nil {
				errs <- err
			} else if len(sr.Data) == 0 {
				errs <- io.ErrUnexpectedEOF
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestListen(t *testing.T) {
	sock := socketPath(t)
	ln, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(sock)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("socket mode %v, %v", fi.Mode(), err)
	}
	// Simulate a crash: the socket file is left behind.
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close()
	if _, err := os.Stat(sock); err != nil {
		t.Fatal("stale socket not left behind")
	}
	ln, err = Listen(sock)
	if err != nil {
		t.Fatalf("Listen over a stale socket: %v", err)
	}
	ln.Close()
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Errorf("socket not removed on close: %v", err)
	}

	// A regular file is never removed.
	if err := os.WriteFile(sock, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(sock); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Errorf("Listen over a file: %v", err)
	}
	if b, _ := os.ReadFile(sock); string(b) != "keep" {
		t.Error("file was touched")
	}
}

func TestShutdown(t *testing.T) {
	st, root := fixture(t)
	c, stop := serve(t, &Server{Store: st, Roots: []string{root}, ShutdownGrace: time.Second})
	// An idle open connection must not block shutdown.
	idle, err := net.Dial("unix", c.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	if err := c.Call(ctx, MethodStatus, nil, nil); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	stop()
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("shutdown took %v", d)
	}
	if _, err := os.Stat(c.Socket); !os.IsNotExist(err) {
		t.Errorf("socket left after shutdown: %v", err)
	}
	if err := c.Call(ctx, MethodStatus, nil, nil); !IsCode(err, CodeUnavailable) {
		t.Errorf("call after shutdown: %v", err)
	}
}

func TestClientUnavailable(t *testing.T) {
	c := NewClient(filepath.Join(t.TempDir(), "none.sock"))
	err := c.Call(ctx, MethodStatus, nil, nil)
	if !IsCode(err, CodeUnavailable) || !strings.Contains(err.Error(), "sailord is not running") {
		t.Errorf("err = %v", err)
	}
}

func TestClientContextCancel(t *testing.T) {
	// A server that accepts but never answers.
	sock := socketPath(t)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	cctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if err := NewClient(sock).Call(cctx, MethodStatus, nil, nil); err != context.DeadlineExceeded {
		t.Errorf("err = %v", err)
	}
}

func TestTestsParam(t *testing.T) {
	c, root := fixtureServer(t)
	q := Params{Dir: root, Query: "PGRepo.HardDelete", Depth: 2}
	var def, all WalkResult
	if err := c.Call(ctx, MethodCallers, q, &def); err != nil {
		t.Fatal(err)
	}
	q.Tests = true
	if err := c.Call(ctx, MethodCallers, q, &all); err != nil {
		t.Fatal(err)
	}
	if def.Data.Tests != 1 || all.Data.Tests != 0 || len(all.Data.Hops) != len(def.Data.Hops)+1 {
		t.Errorf("default %d hops (+%d tests), with tests %d hops (+%d)",
			len(def.Data.Hops), def.Data.Tests, len(all.Data.Hops), all.Data.Tests)
	}
}

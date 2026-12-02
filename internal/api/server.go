package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/n3rio/sailor/internal/query"
	"github.com/n3rio/sailor/internal/store"
	"github.com/n3rio/sailor/internal/syncer"
)

// Server answers API requests from the store.
type Server struct {
	Store *store.Store
	// Roots are the configured module roots (absolute, clean).
	Roots []string
	// Statuses reports the syncers' state; may be nil.
	Statuses func() []syncer.Status
	Version  string
	Log      *slog.Logger
	// ShutdownGrace is how long in-flight requests may run after the
	// context is cancelled; 0 means 5s.
	ShutdownGrace time.Duration

	started time.Time
	mu      sync.Mutex
	conns   map[net.Conn]bool
}

// Listen creates the unix socket at path, readable and writable only by
// the current user. An existing socket file is removed first: callers
// must hold the daemon lock, so it can only be left over from a crash.
// Any other file at path is an error.
func Listen(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create socket dir: %w", err)
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("remove stale socket: %w", err)
		}
	}
	// The umask makes the socket 0600 from creation, with no window in
	// which other users could connect. It is process-wide, so Listen must
	// run before other goroutines create files (the daemon calls it
	// before starting syncers).
	old := syscall.Umask(0o177)
	ln, err := net.Listen("unix", path)
	syscall.Umask(old)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", path, err)
	}
	return ln, nil
}

// Serve accepts connections on ln until ctx is done, then stops
// accepting, lets in-flight requests finish (up to ShutdownGrace), and
// closes ln (which removes the socket file).
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	if s.Log == nil {
		s.Log = slog.Default()
	}
	grace := s.ShutdownGrace
	if grace <= 0 {
		grace = 5 * time.Second
	}
	s.started = time.Now()
	s.mu.Lock()
	s.conns = map[net.Conn]bool{}
	s.mu.Unlock()

	// Requests run under reqCtx, which outlives ctx by the grace period.
	reqCtx, cancelReqs := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelReqs()

	var wg sync.WaitGroup
	stop := context.AfterFunc(ctx, func() {
		ln.Close()
		s.mu.Lock()
		for c := range s.conns {
			// Unblock connections waiting for their next request; a
			// request being handled still gets to write its response.
			c.SetReadDeadline(time.Now())
		}
		s.mu.Unlock()
		time.AfterFunc(grace, cancelReqs)
	})
	defer stop()

	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			if errors.Is(err, net.ErrClosed) {
				break
			}
			s.Log.Warn("accept failed", "err", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		s.mu.Lock()
		if ctx.Err() != nil {
			s.mu.Unlock()
			c.Close()
			break
		}
		s.conns[c] = true
		s.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.serveConn(reqCtx, ctx, c)
			s.mu.Lock()
			delete(s.conns, c)
			s.mu.Unlock()
		}()
	}
	wg.Wait()
	return nil
}

func (s *Server) serveConn(reqCtx, lifeCtx context.Context, c net.Conn) {
	defer c.Close()
	r := bufio.NewReaderSize(c, 64<<10)
	enc := json.NewEncoder(c)
	for {
		if lifeCtx.Err() != nil {
			return
		}
		line, err := readLine(r)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrDeadlineExceeded) {
				s.Log.Debug("connection read failed", "err", err)
				if errors.Is(err, errLineTooLong) {
					enc.Encode(Response{Error: badRequest("request larger than %d bytes", MaxLine)})
				}
			}
			return
		}
		resp := s.handle(reqCtx, line)
		c.SetWriteDeadline(time.Now().Add(30 * time.Second))
		if err := enc.Encode(resp); err != nil {
			s.Log.Debug("connection write failed", "err", err)
			return
		}
	}
}

var errLineTooLong = errors.New("line too long")

// readLine reads one newline-terminated line of at most MaxLine bytes.
func readLine(r *bufio.Reader) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		buf = append(buf, chunk...)
		if len(buf) > MaxLine {
			return nil, errLineTooLong
		}
		switch {
		case err == nil:
			return buf, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF) && len(buf) > 0:
			return buf, nil
		default:
			return nil, err
		}
	}
}

func (s *Server) handle(ctx context.Context, line []byte) Response {
	var req Request
	if err := json.Unmarshal(line, &req); err != nil {
		return Response{Error: badRequest("malformed request: %v", err)}
	}
	result, err := s.call(ctx, req)
	if err != nil {
		return Response{ID: req.ID, Error: toError(err)}
	}
	b, err := json.Marshal(result)
	if err != nil {
		return Response{ID: req.ID, Error: &Error{Code: CodeInternal, Message: err.Error()}}
	}
	return Response{ID: req.ID, Result: b}
}

func (s *Server) call(ctx context.Context, req Request) (any, error) {
	if req.Method == MethodStatus {
		return s.status(ctx), nil
	}
	var p Params
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, badRequest("malformed params: %v", err)
		}
	}
	root, mod, err := s.resolve(ctx, p.Dir)
	if err != nil {
		return nil, err
	}
	e := query.New(s.Store, root)
	e.IncludeTests = p.Tests
	needQuery := func() error {
		if strings.TrimSpace(p.Query) == "" {
			return badRequest("%s needs a query", req.Method)
		}
		return nil
	}
	walk := func(f func() (query.Walk, error)) (any, error) {
		if err := needQuery(); err != nil {
			return nil, err
		}
		w, err := f()
		if err != nil {
			return nil, err
		}
		return WalkResult{Root: root, Module: mod, Data: w}, nil
	}

	switch req.Method {
	case MethodSearch:
		if err := needQuery(); err != nil {
			return nil, err
		}
		rs, err := e.Search(ctx, p.Query, query.SearchOptions{Limit: p.Limit})
		if err != nil {
			return nil, err
		}
		return SearchResult{Root: root, Module: mod, Data: rs}, nil
	case MethodSymbol:
		if err := needQuery(); err != nil {
			return nil, err
		}
		ns, err := e.Symbol(ctx, p.Query)
		if err != nil {
			return nil, err
		}
		return SymbolResult{Root: root, Module: mod, Data: ns}, nil
	case MethodCallers:
		return walk(func() (query.Walk, error) { return e.Callers(ctx, p.Query, p.Depth, p.Limit) })
	case MethodCallees:
		return walk(func() (query.Walk, error) { return e.Callees(ctx, p.Query, p.Depth, p.Limit) })
	case MethodRefs:
		return walk(func() (query.Walk, error) { return e.Refs(ctx, p.Query, p.Limit) })
	case MethodImpls:
		return walk(func() (query.Walk, error) { return e.Implementers(ctx, p.Query) })
	case MethodIfaces:
		return walk(func() (query.Walk, error) { return e.Interfaces(ctx, p.Query) })
	case MethodImpact:
		return walk(func() (query.Walk, error) { return e.Impact(ctx, p.Query, p.Limit) })
	case MethodDeps, MethodRDeps:
		if err := needQuery(); err != nil {
			return nil, err
		}
		d, err := e.Packages(ctx, p.Query)
		if err != nil {
			return nil, err
		}
		return DepsResult{Root: root, Module: mod, Data: d}, nil
	case MethodRepomap:
		text, err := e.Repomap(ctx, query.RepomapOptions{Budget: p.Budget, Prefix: p.Prefix})
		if err != nil {
			return nil, err
		}
		return RepomapResult{Root: root, Module: mod, Data: text}, nil
	}
	return nil, badRequest("unknown method %q", req.Method)
}

// resolve picks the configured root containing dir (the deepest, for
// nested modules) and checks it has been indexed.
func (s *Server) resolve(ctx context.Context, dir string) (root, mod string, err error) {
	if dir == "" || !filepath.IsAbs(dir) {
		return "", "", badRequest("dir %q must be an absolute path", dir)
	}
	cands := []string{filepath.Clean(dir)}
	if real, err := filepath.EvalSymlinks(dir); err == nil && real != cands[0] {
		cands = append(cands, real)
	}
	for _, r := range s.Roots {
		for _, c := range cands {
			if (c == r || strings.HasPrefix(c, r+string(filepath.Separator))) && len(r) > len(root) {
				root = r
			}
		}
	}
	if root == "" {
		return "", "", &Error{Code: CodeNotIndexed, Message: fmt.Sprintf(
			"%s is not inside a module sailor indexes (roots: %s); add its module root to \"roots\" in the sailor config",
			dir, strings.Join(s.Roots, ", "))}
	}
	r, ok, err := s.Store.Root(ctx, root)
	if err != nil {
		return "", "", err
	}
	if !ok {
		return "", "", &Error{Code: CodeNotIndexed, Message: fmt.Sprintf("%s is still being indexed; try again shortly", root)}
	}
	return root, r.Module, nil
}

func (s *Server) status(ctx context.Context) Status {
	st := Status{Version: s.Version, Protocol: ProtocolVersion, Started: s.started}
	byRoot := map[string]syncer.Status{}
	if s.Statuses != nil {
		for _, ss := range s.Statuses() {
			byRoot[ss.Root] = ss
		}
	}
	for _, r := range s.Roots {
		rs := RootStatus{Path: r}
		if ss, ok := byRoot[r]; ok {
			rs.Syncing, rs.LastSync, rs.Ranked, rs.Syncs, rs.LastError = ss.Syncing, ss.LastSync, ss.Ranked, ss.Syncs, ss.LastError
		}
		if sr, ok, err := s.Store.Root(ctx, r); err == nil && ok {
			rs.Indexed, rs.Module = true, sr.Module
			if stats, err := s.Store.Stats(ctx, r); err == nil {
				rs.Nodes, rs.Edges = stats.Nodes, stats.Edges
			}
		}
		st.Roots = append(st.Roots, rs)
	}
	return st
}

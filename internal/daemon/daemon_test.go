package daemon

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/n3rio/sailor/internal/api"
	"github.com/n3rio/sailor/internal/config"
	"github.com/n3rio/sailor/internal/store"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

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

func testConfig(t *testing.T, roots ...string) config.Config {
	t.Helper()
	dir := t.TempDir()
	c := config.Default(config.Env{Home: dir, UID: 1})
	c.Roots = roots
	c.DBPath = filepath.Join(dir, "data", "sailor.db")
	c.SocketPath = shortSocket(t)
	c.DebounceMS = 50
	return c
}

// shortSocket returns a per-test socket path short enough for the unix
// socket limit (t.TempDir paths can be long).
func shortSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "s.sock")
}

func start(t *testing.T, d *Daemon) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- d.Run(ctx) }()
	return func() error {
		cancel()
		select {
		case err := <-errc:
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("daemon did not shut down")
			return nil
		}
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestDaemonIndexesAndFollowsEdits(t *testing.T) {
	root := filepath.Join(t.TempDir(), "basic")
	copyDir(t, "../../testdata/fixtures/basic", root)
	cfg := testConfig(t, root)
	d := New(cfg, quiet())
	stop := start(t, d)

	ctx := context.Background()
	has := func(id string) bool {
		d.mu.Lock()
		st := d.store
		d.mu.Unlock()
		if st == nil {
			return false
		}
		_, ok, err := st.Node(ctx, root, id)
		return err == nil && ok
	}
	waitFor(t, "initial index", func() bool { return has("example.com/basic/store#NewPG") })

	if err := os.WriteFile(filepath.Join(root, "errs", "more.go"), []byte("package errs\n\nfunc Later() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "edit picked up", func() bool { return has("example.com/basic/errs#Later") })

	// Status is recorded just after the commit that made the node visible.
	waitFor(t, "status update", func() bool {
		st := d.Statuses()
		return len(st) == 1 && st[0].Syncs >= 2
	})
	if st := d.Statuses(); st[0].Root != root || st[0].LastError != "" {
		t.Errorf("statuses = %+v", st)
	}
	if err := stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// The database is closed cleanly and reopenable.
	s, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Check(ctx); err != nil {
		t.Errorf("Check after shutdown: %v", err)
	}
}

func TestSecondDaemonIsLockedOut(t *testing.T) {
	cfg := testConfig(t)
	stop := start(t, New(cfg, quiet()))
	defer stop()

	// Wait for the first daemon to take the lock.
	waitFor(t, "lock file", func() bool {
		_, err := os.Stat(cfg.DBPath + ".lock")
		return err == nil
	})
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := New(cfg, quiet()).Run(ctx); !errors.Is(err, ErrLocked) {
		t.Fatalf("second daemon: err = %v, want ErrLocked", err)
	}
}

func TestLockReleasedOnStop(t *testing.T) {
	cfg := testConfig(t)
	d := New(cfg, quiet())
	stop := start(t, d)
	// Stop only once startup has finished; cancelling mid-Open is a
	// startup failure, not a shutdown.
	waitFor(t, "store open", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.store != nil
	})
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	stop2 := start(t, New(cfg, quiet()))
	time.Sleep(200 * time.Millisecond)
	if err := stop2(); err != nil {
		t.Fatalf("restart after stop: %v", err)
	}
}

func TestDaemonServesAPI(t *testing.T) {
	root := filepath.Join(t.TempDir(), "basic")
	copyDir(t, "../../testdata/fixtures/basic", root)
	cfg := testConfig(t, root)
	stop := start(t, New(cfg, quiet()))
	ctx := context.Background()
	c := api.NewClient(cfg.SocketPath)

	var sr api.SearchResult
	waitFor(t, "search answered", func() bool {
		return c.Call(ctx, api.MethodSearch, api.Params{Dir: filepath.Join(root, "worker"), Query: "store delete"}, &sr) == nil
	})
	if len(sr.Data) == 0 || sr.Data[0].Node.ID != "example.com/basic/worker#Handler.HandleStoreDelete" {
		t.Errorf("search = %+v", sr.Data)
	}
	st, err := c.Status(ctx)
	if err != nil || len(st.Roots) != 1 || st.Roots[0].Path != root || !st.Roots[0].Indexed {
		t.Errorf("status = %+v, %v", st, err)
	}

	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cfg.SocketPath); !os.IsNotExist(err) {
		t.Errorf("socket left after shutdown: %v", err)
	}
	if err := c.Call(ctx, api.MethodStatus, nil, nil); !api.IsCode(err, api.CodeUnavailable) {
		t.Errorf("call after shutdown: %v", err)
	}
}

func TestDaemonReplacesStaleSocket(t *testing.T) {
	cfg := testConfig(t)
	// A socket file left by a crashed daemon.
	ln, err := api.Listen(cfg.SocketPath)
	if err != nil {
		t.Fatal(err)
	}
	ln.(interface{ SetUnlinkOnClose(bool) }).SetUnlinkOnClose(false)
	ln.Close()

	stop := start(t, New(cfg, quiet()))
	c := api.NewClient(cfg.SocketPath)
	waitFor(t, "daemon answering", func() bool { return c.Call(context.Background(), api.MethodStatus, nil, nil) == nil })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestMissingRootIsWaitedFor(t *testing.T) {
	old := RootPollInterval
	RootPollInterval = 50 * time.Millisecond
	t.Cleanup(func() { RootPollInterval = old })

	present := filepath.Join(t.TempDir(), "basic")
	copyDir(t, "../../testdata/fixtures/basic", present)
	later := filepath.Join(t.TempDir(), "later") // a worktree not created yet
	cfg := testConfig(t, present, later)
	d := New(cfg, quiet())
	stop := start(t, d)
	defer stop()

	ctx := context.Background()
	c := api.NewClient(cfg.SocketPath)
	statusOf := func(root string) api.RootStatus {
		st, err := c.Status(ctx)
		if err != nil {
			return api.RootStatus{}
		}
		for _, r := range st.Roots {
			if r.Path == root {
				return r
			}
		}
		return api.RootStatus{}
	}
	// The present root is indexed despite the missing one.
	waitFor(t, "present root indexed", func() bool { return statusOf(present).Indexed })
	if r := statusOf(later); r.Indexed || !strings.Contains(r.LastError, "waiting for root") {
		t.Errorf("missing root status = %+v", r)
	}

	// The root appears: it gets indexed without a restart.
	copyDir(t, "../../testdata/fixtures/basic", later)
	waitFor(t, "late root indexed", func() bool { return statusOf(later).Indexed })
	if r := statusOf(later); r.LastError != "" {
		t.Errorf("late root status = %+v", r)
	}
}

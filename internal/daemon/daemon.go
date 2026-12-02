// Package daemon wires sailord together: one store, and for every
// configured root a watcher feeding a syncer.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/n3rio/sailor/internal/api"
	"github.com/n3rio/sailor/internal/buildinfo"
	"github.com/n3rio/sailor/internal/config"
	"github.com/n3rio/sailor/internal/index"
	"github.com/n3rio/sailor/internal/index/golang"
	"github.com/n3rio/sailor/internal/scan"
	"github.com/n3rio/sailor/internal/store"
	"github.com/n3rio/sailor/internal/syncer"
	"github.com/n3rio/sailor/internal/watch"
)

// Daemon is a running sailord.
type Daemon struct {
	cfg config.Config
	log *slog.Logger

	mu      sync.Mutex
	store   *store.Store
	syncers map[string]*syncer.Syncer // by root, once started
	waiting map[string]string         // root -> why it is not usable yet
	heavy   syncer.Gate               // one full index or rank at a time
}

// New returns a daemon for cfg. Nothing starts until Run.
func New(cfg config.Config, log *slog.Logger) *Daemon {
	return &Daemon{cfg: cfg, log: log, syncers: map[string]*syncer.Syncer{}, waiting: map[string]string{}, heavy: syncer.NewGate(1)}
}

// ErrLocked means another sailord holds the database.
var ErrLocked = errors.New("database is in use by another sailord")

// Run locks and opens the database, serves the query API on the socket,
// starts syncing every root, and blocks until ctx is done. Shutdown stops
// the API (in-flight requests get a grace period) and waits for
// in-flight syncs to stop.
func (d *Daemon) Run(ctx context.Context) error {
	unlock, err := lock(d.cfg.DBPath + ".lock")
	if err != nil {
		return err
	}
	defer unlock()

	st, err := store.Open(ctx, d.cfg.DBPath)
	if err != nil {
		return err
	}
	defer st.Close()
	d.mu.Lock()
	d.store = st
	d.mu.Unlock()

	// Listen before any syncer runs: Listen sets the process umask briefly.
	ln, err := api.Listen(d.cfg.SocketPath)
	if err != nil {
		return err
	}
	var roots []string
	for _, r := range d.cfg.Roots {
		roots = append(roots, filepath.Clean(r))
	}
	srv := &api.Server{Store: st, Roots: roots, Statuses: d.Statuses, Version: buildinfo.String(), Log: d.log}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		srv.Serve(ctx, ln)
	}()

	if len(d.cfg.Roots) == 0 {
		d.log.Warn("no roots configured; add module directories to \"roots\" in the config file")
	}

	for _, root := range roots {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.runRoot(ctx, st, root)
		}()
	}
	d.log.Info("sailord running", "roots", len(d.cfg.Roots), "db", d.cfg.DBPath, "socket", d.cfg.SocketPath)
	<-ctx.Done()
	d.log.Info("shutting down")
	wg.Wait()
	return nil
}

// RootPollInterval is how often a root that is not usable yet (missing,
// or without a go.mod) is checked again.
var RootPollInterval = 30 * time.Second

// runRoot waits until root is usable, then watches and syncs it until ctx
// is done. While it waits, Statuses reports why.
func (d *Daemon) runRoot(ctx context.Context, st *store.Store, root string) {
	log := d.log.With("root", root)
	for {
		err := config.CheckRoot(root)
		if err == nil {
			break
		}
		d.mu.Lock()
		first := d.waiting[root] == ""
		d.waiting[root] = err.Error()
		d.mu.Unlock()
		if first {
			log.Warn("root not usable; will check again", "err", err, "every", RootPollInterval)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(RootPollInterval):
		}
	}
	d.mu.Lock()
	wasWaiting := d.waiting[root] != ""
	delete(d.waiting, root)
	d.mu.Unlock()
	if wasWaiting {
		log.Info("root is usable now; indexing")
	}

	skip := scan.NewSkipper(d.cfg.ExcludeDirs)
	opts := index.Options{IncludeTests: d.cfg.IncludeTests, StringLiterals: d.cfg.IndexStringLiterals}
	sy := syncer.New(syncer.Config{
		Root: root, Store: st, Indexer: golang.New(), Options: opts, Skipper: skip, Log: d.log, Heavy: d.heavy,
	})
	d.mu.Lock()
	d.syncers[root] = sy
	d.mu.Unlock()

	var wg sync.WaitGroup
	batches := make(chan watch.Batch, 16)
	w, err := watch.New(root, skip, d.cfg.Debounce(), log)
	if err != nil {
		// Keep serving this root from periodic rescans only.
		log.Error("cannot watch root; relying on periodic rescans", "err", err)
	} else {
		if n := w.AddFailures(); n > 0 {
			log.Warn("some directories are not watched (inotify limit?); raise fs.inotify.max_user_watches",
				"unwatched", n)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := w.Run(ctx, batches); err != nil {
				log.Error("watcher stopped; relying on periodic rescans", "err", err)
			}
		}()
	}
	sy.Run(ctx, batches, d.cfg.RescanInterval())
	wg.Wait()
}

// Statuses returns the status of every configured root, in config order.
// A root still waiting to become usable has no syncs and its reason as
// LastError.
func (d *Daemon) Statuses() []syncer.Status {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []syncer.Status
	for _, r := range d.cfg.Roots {
		root := filepath.Clean(r)
		switch {
		case d.syncers[root] != nil:
			out = append(out, d.syncers[root].Status())
		case d.waiting[root] != "":
			out = append(out, syncer.Status{Root: root, LastError: "waiting for root: " + d.waiting[root]})
		}
	}
	return out
}

// lock takes an exclusive, non-blocking flock on path. The lock is
// released when the process exits, even on a crash, so a stale lock file
// never blocks a restart.
func lock(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create lock dir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w: %s", ErrLocked, path)
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

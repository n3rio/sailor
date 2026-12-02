// Package watch turns filesystem events under a module root into
// debounced batches of changed paths.
//
// inotify watches are per directory, so every module directory is added
// at start and new directories are added as they appear. Events are
// coalesced: a batch is emitted once no event has arrived for the debounce
// period, or at most maxDelay after the first event of the batch, so a
// long burst (git checkout, code generation) cannot starve updates.
//
// Lost events are possible (queue overflow, watch limits); they are
// reported as a Rescan batch, and callers should also rescan periodically.
package watch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/n3rio/sailor/internal/scan"
)

// Batch is a set of changed paths. Rescan means events may have been lost
// and the whole root must be compared against the store.
type Batch struct {
	Paths  []string
	Rescan bool
}

// Watcher watches one module root.
type Watcher struct {
	root     string
	skip     scan.Skipper
	debounce time.Duration
	maxDelay time.Duration
	log      *slog.Logger
	fs       *fsnotify.Watcher

	// addFailures counts directories that could not be watched (e.g. the
	// inotify watch limit was hit). Non-zero means only periodic rescans
	// will notice changes there.
	addFailures int
}

// New creates a watcher and adds watches for every module directory.
func New(root string, skip scan.Skipper, debounce time.Duration, log *slog.Logger) (*Watcher, error) {
	fw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("create watcher: %w", err)
	}
	maxDelay := 10 * debounce
	if maxDelay < 2*time.Second {
		maxDelay = 2 * time.Second
	}
	w := &Watcher{root: root, skip: skip, debounce: debounce, maxDelay: maxDelay, log: log, fs: fw}
	if err := w.addTree(root); err != nil {
		fw.Close()
		return nil, err
	}
	return w, nil
}

// AddFailures reports how many directories could not be watched.
func (w *Watcher) AddFailures() int { return w.addFailures }

// Close releases the inotify watches.
func (w *Watcher) Close() error { return w.fs.Close() }

func (w *Watcher) addTree(dir string) error {
	dirs, err := scan.Dirs(dir, w.skip)
	if err != nil {
		if dir != w.root && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("list dirs under %s: %w", dir, err)
	}
	for _, d := range dirs {
		if d != w.root && !w.skip.Within(w.root, d) {
			continue
		}
		if err := w.fs.Add(d); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue // removed meanwhile
			}
			w.addFailures++
			w.log.Warn("cannot watch directory; changes there are found only by periodic rescans",
				"dir", d, "err", err)
		}
	}
	return nil
}

// relevant reports whether an event can affect the graph, and whether its
// path is a newly created directory that must be watched.
func (w *Watcher) relevant(ev fsnotify.Event) (keep, newDir bool) {
	if ev.Op == fsnotify.Chmod {
		return false, false
	}
	name := filepath.Base(ev.Name)
	switch {
	case scan.IsGoFile(name):
		return true, false
	case filepath.Dir(ev.Name) == w.root && (name == "go.mod" || name == "go.sum" || name == "go.work" || name == "go.work.sum"):
		return true, false
	}
	if ev.Has(fsnotify.Create) {
		if fi, err := os.Lstat(ev.Name); err == nil && fi.IsDir() {
			return w.skip.Within(w.root, ev.Name), true
		}
		return false, false
	}
	// A removed or renamed path that is not a Go file may have been a
	// directory; it can no longer be stat'ed, so let the consumer check
	// it against what is stored.
	if ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename) {
		return w.skip.Within(w.root, ev.Name), false
	}
	return false, false
}

// Run emits batches on out until ctx is done. It closes the fsnotify
// watcher on return.
func (w *Watcher) Run(ctx context.Context, out chan<- Batch) error {
	defer w.fs.Close()
	pending := map[string]bool{}
	rescan := false
	var first time.Time
	timer := time.NewTimer(time.Hour)
	timer.Stop()

	emit := func() error {
		b := Batch{Rescan: rescan}
		for p := range pending {
			b.Paths = append(b.Paths, p)
		}
		sort.Strings(b.Paths)
		pending = map[string]bool{}
		rescan = false
		first = time.Time{}
		select {
		case out <- b:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	arm := func() {
		now := time.Now()
		if first.IsZero() {
			first = now
		}
		wait := w.debounce
		if deadline := first.Add(w.maxDelay); now.Add(wait).After(deadline) {
			wait = time.Until(deadline)
		}
		if wait < 0 {
			wait = 0
		}
		timer.Reset(wait)
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-w.fs.Events:
			if !ok {
				return errors.New("watcher closed")
			}
			keep, newDir := w.relevant(ev)
			if newDir && keep {
				// Files may have been written before the watch existed, so
				// the new directory itself is reported as changed.
				if err := w.addTree(ev.Name); err != nil {
					w.log.Warn("watch new directory", "dir", ev.Name, "err", err)
					rescan = true
				}
			}
			if keep {
				pending[ev.Name] = true
				arm()
			}
		case err, ok := <-w.fs.Errors:
			if !ok {
				return errors.New("watcher closed")
			}
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				w.log.Warn("filesystem event queue overflowed; scheduling full rescan")
			} else {
				w.log.Warn("watcher error; scheduling full rescan", "err", err)
			}
			rescan = true
			arm()
		case <-timer.C:
			if len(pending) > 0 || rescan {
				if err := emit(); err != nil {
					return nil
				}
			}
		}
	}
}

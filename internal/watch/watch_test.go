package watch

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/n3rio/sailor/internal/scan"
)

const debounce = 50 * time.Millisecond

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

type harness struct {
	t    *testing.T
	root string
	out  chan Batch
	w    *Watcher
}

func start(t *testing.T, setup func(root string)) *harness {
	t.Helper()
	root := t.TempDir()
	write(t, filepath.Join(root, "go.mod"), "module m\n")
	write(t, filepath.Join(root, "a", "a.go"), "package a")
	if setup != nil {
		setup(root)
	}
	w, err := New(root, scan.NewSkipper([]string{"vendor"}), debounce, quiet())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan Batch, 16)
	done := make(chan struct{})
	go func() { w.Run(ctx, out); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return &harness{t: t, root: root, out: out, w: w}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// next waits for a batch, failing after timeout.
func (h *harness) next(timeout time.Duration) Batch {
	h.t.Helper()
	select {
	case b := <-h.out:
		return b
	case <-time.After(timeout):
		h.t.Fatal("no batch")
		return Batch{}
	}
}

// none asserts no batch arrives within d.
func (h *harness) none(d time.Duration) {
	h.t.Helper()
	select {
	case b := <-h.out:
		h.t.Fatalf("unexpected batch %+v", b)
	case <-time.After(d):
	}
}

func (h *harness) p(rel string) string { return filepath.Join(h.root, rel) }

func TestGoFileEditsAreBatched(t *testing.T) {
	h := start(t, nil)
	for i := range 5 {
		write(t, h.p("a/a.go"), "package a // "+string(rune('0'+i)))
		time.Sleep(5 * time.Millisecond)
	}
	write(t, h.p("a/b.go"), "package a")
	b := h.next(2 * time.Second)
	if b.Rescan || !slices.Equal(b.Paths, []string{h.p("a/a.go"), h.p("a/b.go")}) {
		t.Fatalf("batch = %+v", b)
	}
	h.none(3 * debounce)
}

func TestIrrelevantFilesIgnored(t *testing.T) {
	h := start(t, func(root string) {
		write(t, filepath.Join(root, "vendor", "v", "v.go"), "package v")
	})
	write(t, h.p("a/README.md"), "docs")
	write(t, h.p("a/_skip.go"), "package a")
	write(t, h.p("a/.swp.go"), "x")
	write(t, h.p("vendor/v/v.go"), "package v // edit")
	if err := os.Chmod(h.p("a/a.go"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.none(4 * debounce)
}

func TestModuleFiles(t *testing.T) {
	h := start(t, nil)
	write(t, h.p("go.mod"), "module m\n\ngo 1.22\n")
	write(t, h.p("a/go.sum"), "not the root go.sum") // ignored: not at root
	b := h.next(2 * time.Second)
	if !slices.Equal(b.Paths, []string{h.p("go.mod")}) {
		t.Fatalf("batch = %+v", b)
	}
}

func TestNewDirectoryIsWatched(t *testing.T) {
	h := start(t, nil)
	// mkdir -p with files written immediately: the files may land before
	// the watch exists, so the directory itself must be reported.
	write(t, h.p("b/c/c.go"), "package c")
	b := h.next(2 * time.Second)
	if !slices.Contains(b.Paths, h.p("b")) {
		t.Fatalf("new directory not reported: %+v", b)
	}
	// Later edits inside the new tree are seen through the new watches.
	time.Sleep(2 * debounce)
	write(t, h.p("b/c/c.go"), "package c // edit")
	b = h.next(2 * time.Second)
	if !slices.Contains(b.Paths, h.p("b/c/c.go")) {
		t.Fatalf("edit in new dir not seen: %+v", b)
	}
}

func TestRemovedDirectoryReported(t *testing.T) {
	h := start(t, nil)
	if err := os.RemoveAll(h.p("a")); err != nil {
		t.Fatal(err)
	}
	b := h.next(2 * time.Second)
	if !slices.Contains(b.Paths, h.p("a")) || !slices.Contains(b.Paths, h.p("a/a.go")) {
		t.Fatalf("removal not reported: %+v", b)
	}
}

func TestSkippedNewDirectories(t *testing.T) {
	h := start(t, nil)
	write(t, h.p(".cache/x.go"), "package x")
	write(t, h.p("testdata/x.go"), "package x")
	write(t, h.p("nested/go.mod"), "module nested\n")
	write(t, h.p("nested/n.go"), "package n")
	h.none(4 * debounce)
}

// A continuous stream of events must still produce batches (maxDelay).
func TestMaxDelayUnderConstantEvents(t *testing.T) {
	h := start(t, nil)
	stop := time.After(h.w.maxDelay + time.Second)
	got := make(chan Batch, 1)
	go func() {
		select {
		case b := <-h.out:
			got <- b
		case <-time.After(h.w.maxDelay + 2*time.Second):
		}
	}()
loop:
	for i := 0; ; i++ {
		select {
		case <-stop:
			break loop
		default:
		}
		write(t, h.p("a/a.go"), "package a // "+time.Now().String())
		time.Sleep(debounce / 5)
	}
	select {
	case b := <-got:
		if len(b.Paths) == 0 {
			t.Fatalf("empty batch %+v", b)
		}
	default:
		t.Fatal("constant events starved the batcher")
	}
}

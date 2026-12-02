// Package syncer keeps the stored graph of one module root in sync with
// the files on disk.
//
// Change detection is by content hash per directory, never by mtime. On
// startup (and on every rescan) all directories are compared with what was
// stored, so changes made while the daemon was down are picked up. Between
// rescans, watcher batches narrow the comparison to the touched
// directories.
//
// Only directories whose content changed are reindexed. When a package's
// exported API changes (or it disappears), the packages importing it are
// reindexed too, repeatedly until nothing more changes.
//
// A package that fails to load (e.g. a file saved mid-edit that no longer
// parses) keeps its previous graph, and its directory is not marked as
// indexed, so it is retried on the next change or rescan.
package syncer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/n3rio/sailor/internal/graph"
	"github.com/n3rio/sailor/internal/index"
	"github.com/n3rio/sailor/internal/scan"
	"github.com/n3rio/sailor/internal/store"
	"github.com/n3rio/sailor/internal/watch"
)

// IndexFormat is part of every root's fingerprint. Bump it whenever the
// indexer's output changes so existing databases are fully reindexed.
const IndexFormat = "1"

// ImplOwner owns the computed IMPLEMENTS edges of a root.
const ImplOwner = "impl:"

const (
	maxCascadeRounds = 8
	gcEvery          = 32 // updates between string GCs
)

// moduleFiles invalidate the whole root when they change.
var moduleFiles = []string{"go.mod", "go.sum", "go.work", "go.work.sum"}

// Config configures a Syncer.
type Config struct {
	Root    string // absolute module root
	Store   *store.Store
	Indexer index.Indexer
	Options index.Options
	Skipper scan.Skipper
	Log     *slog.Logger
	// RankDelay is how long Run waits after the last changing sync before
	// recomputing symbol ranks. 0 means DefaultRankDelay.
	RankDelay time.Duration
	// Heavy, when set, is held during full indexes and rank recomputes,
	// so syncers sharing it do not all build a whole module's graph in
	// memory at once.
	Heavy Gate
}

// DefaultRankDelay batches rank recomputation over bursts of edits.
const DefaultRankDelay = 2 * time.Second

// Syncer syncs one root. Its update methods must be called from a single
// goroutine (Run does this); Status is safe to call from anywhere.
type Syncer struct {
	cfg     Config
	updates int

	mu     sync.Mutex
	status Status
}

// New returns a Syncer for cfg.
func New(cfg Config) *Syncer {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	cfg.Log = cfg.Log.With("root", cfg.Root)
	return &Syncer{cfg: cfg}
}

// Report describes one sync.
type Report struct {
	Full        bool
	ChangedDirs int
	Written     []string // owners (re)written, sorted
	Deleted     []string // owners removed, sorted
	Retry       []string // dirs that failed to load and will be retried
	Rounds      int      // reindex rounds including cascades
	Diagnostics []index.Diagnostic
	Took        time.Duration
}

// Changed reports whether the sync modified the stored graph.
func (r Report) Changed() bool { return len(r.Written) > 0 || len(r.Deleted) > 0 }

// Status is the syncer's latest state, for monitoring.
type Status struct {
	Root       string
	LastSync   time.Time
	LastReport Report
	LastError  string
	Syncs      int
	// Ranked is when symbol ranks were last recomputed.
	Ranked time.Time
	// Syncing is true while Run is applying a change; queries meanwhile
	// see the state before it.
	Syncing bool
}

func (s *Syncer) begin() {
	s.mu.Lock()
	s.status.Syncing = true
	s.mu.Unlock()
}

// Status returns a snapshot of the syncer's state.
func (s *Syncer) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.status
	st.Root = s.cfg.Root
	return st
}

// record stores a sync outcome in the status and logs it. It reports
// whether the sync changed the store.
func (s *Syncer) record(r Report, err error) bool {
	s.mu.Lock()
	s.status.Syncing = false
	s.status.LastSync = time.Now()
	s.status.Syncs++
	if err != nil {
		s.status.LastError = err.Error()
	} else {
		s.status.LastError = ""
		s.status.LastReport = r
	}
	s.mu.Unlock()

	switch {
	case err != nil && !errors.Is(err, context.Canceled):
		s.cfg.Log.Error("sync failed; will retry on next change or rescan", "err", err)
	case r.Changed() || len(r.Retry) > 0:
		s.cfg.Log.Info("synced",
			"full", r.Full, "dirs", r.ChangedDirs, "written", len(r.Written), "deleted", len(r.Deleted),
			"rounds", r.Rounds, "retry", len(r.Retry), "diagnostics", len(r.Diagnostics), "took", r.Took)
	}
	return err == nil && r.Changed()
}

// Run reconciles once, then applies watcher batches and periodic rescans
// until ctx is done or batches is closed. Symbol ranks are recomputed
// after startup and once syncs that changed the store have been quiet for
// RankDelay.
func (s *Syncer) Run(ctx context.Context, batches <-chan watch.Batch, rescanEvery time.Duration) error {
	delay := s.cfg.RankDelay
	if delay <= 0 {
		delay = DefaultRankDelay
	}
	rankTimer := time.NewTimer(0) // rank once after the startup reconcile
	defer rankTimer.Stop()
	schedule := func(changed bool) {
		if changed {
			rankTimer.Reset(delay)
		}
	}
	s.begin()
	s.record(s.Reconcile(ctx))
	var tick <-chan time.Time
	if rescanEvery > 0 {
		t := time.NewTicker(rescanEvery)
		defer t.Stop()
		tick = t.C
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case b, ok := <-batches:
			if !ok {
				return nil
			}
			s.begin()
			if b.Rescan {
				schedule(s.record(s.Reconcile(ctx)))
			} else {
				schedule(s.record(s.Changed(ctx, b.Paths)))
			}
		case <-tick:
			s.begin()
			schedule(s.record(s.Reconcile(ctx)))
		case <-rankTimer.C:
			s.recordRank(s.Rank(ctx))
		}
	}
}

// Reconcile compares the whole root with the store and fixes differences.
// A changed fingerprint (go.mod, go.sum, options, indexer version) or a
// root never stored before triggers a full reindex.
func (s *Syncer) Reconcile(ctx context.Context) (Report, error) {
	fp, err := s.fingerprint()
	if err != nil {
		return Report{}, err
	}
	r, ok, err := s.cfg.Store.Root(ctx, s.cfg.Root)
	if err != nil {
		return Report{}, err
	}
	if !ok || r.Fingerprint != fp {
		return s.full(ctx, fp)
	}
	disk, err := scan.Tree(s.cfg.Root, s.cfg.Skipper)
	if err != nil {
		return Report{}, fmt.Errorf("scan %s: %w", s.cfg.Root, err)
	}
	stored, err := s.cfg.Store.Dirs(ctx, s.cfg.Root)
	if err != nil {
		return Report{}, err
	}
	changed := map[string]map[string]string{}
	for d, files := range disk {
		if !scan.Equal(files, stored[d]) {
			changed[d] = files
		}
	}
	for d := range stored {
		if _, ok := disk[d]; !ok {
			changed[d] = map[string]string{}
		}
	}
	return s.update(ctx, changed)
}

// Changed syncs the directories affected by the given changed paths (Go
// files, directories, or module files).
func (s *Syncer) Changed(ctx context.Context, paths []string) (Report, error) {
	root := s.cfg.Root
	stored, err := s.cfg.Store.Dirs(ctx, root)
	if errors.Is(err, store.ErrUnknownRoot) {
		return s.Reconcile(ctx)
	}
	if err != nil {
		return Report{}, err
	}
	dirs := map[string]bool{}
	for _, p := range paths {
		base := filepath.Base(p)
		if filepath.Dir(p) == root && isModuleFile(base) {
			return s.Reconcile(ctx)
		}
		if scan.IsGoFile(base) {
			dirs[filepath.Dir(p)] = true
			continue
		}
		// A directory was created, removed, or renamed: it and everything
		// stored or present below it may have changed.
		dirs[p] = true
		prefix := p + string(filepath.Separator)
		for d := range stored {
			if strings.HasPrefix(d, prefix) {
				dirs[d] = true
			}
		}
		if s.cfg.Skipper.Within(root, p) {
			if sub, err := scan.Tree(p, s.cfg.Skipper); err == nil {
				for d := range sub {
					dirs[d] = true
				}
			}
		}
	}
	changed := map[string]map[string]string{}
	for d := range dirs {
		cur := map[string]string{}
		if s.cfg.Skipper.Within(root, d) {
			if cur, err = scan.Dir(d); err != nil {
				return Report{}, fmt.Errorf("scan %s: %w", d, err)
			}
		}
		if !scan.Equal(cur, stored[d]) {
			changed[d] = cur
		}
	}
	return s.update(ctx, changed)
}

func isModuleFile(name string) bool {
	for _, m := range moduleFiles {
		if name == m {
			return true
		}
	}
	return false
}

// pattern returns the go package pattern for dir.
func (s *Syncer) pattern(dir string) string {
	rel, err := filepath.Rel(s.cfg.Root, dir)
	if err != nil || rel == "." {
		return "."
	}
	return "./" + filepath.ToSlash(rel)
}

// run is the state of one sync in progress.
type run struct {
	report  Report
	meta    map[string]store.OwnerMeta // stored owners before this sync
	byDir   map[string][]string        // stored owners by directory
	written map[string]index.Package
	deleted map[string]bool
	module  string
	// moduleGraph is the module subgraph from the last whole-module load.
	moduleGraph *graph.Subgraph
}

func (s *Syncer) loadOwners(ctx context.Context) (*run, error) {
	owners, err := s.cfg.Store.Owners(ctx, s.cfg.Root)
	if err != nil && !errors.Is(err, store.ErrUnknownRoot) {
		return nil, err
	}
	r := &run{
		meta:    map[string]store.OwnerMeta{},
		byDir:   map[string][]string{},
		written: map[string]index.Package{},
		deleted: map[string]bool{},
	}
	for _, o := range owners {
		r.meta[o.Owner] = o
		if o.Dir != "" {
			r.byDir[o.Dir] = append(r.byDir[o.Dir], o.Owner)
		}
	}
	return r, nil
}

// index loads the given patterns (nil = whole module) and records the
// packages that loaded cleanly. It returns the directories that produced
// a package, and the directories that failed to load: those with parse or
// package-listing errors, whose packages are dropped so the previous graph
// is kept. Type errors alone do not fail a directory; the partial graph is
// still accurate for everything that type-checked.
func (s *Syncer) index(ctx context.Context, r *run, patterns []string) (loaded, failed map[string]bool, err error) {
	opts := s.cfg.Options
	opts.Patterns = patterns
	res, err := s.cfg.Indexer.Index(ctx, s.cfg.Root, opts)
	if err != nil {
		return nil, nil, err
	}
	r.report.Rounds++
	r.report.Diagnostics = append(r.report.Diagnostics, res.Diagnostics...)
	r.module = res.ModulePath
	if patterns == nil {
		mg := res.Module
		r.moduleGraph = &mg
	}

	pkgDir := map[string]string{}
	for _, p := range res.Packages {
		pkgDir[p.ImportPath] = p.Dir
	}
	failed = map[string]bool{}
	for _, d := range res.Diagnostics {
		if d.Kind != "parse" && d.Kind != "list" {
			continue
		}
		if strings.Contains(d.Message, "build constraints exclude all Go files") {
			continue // nothing to index there; not a failure
		}
		if dir, ok := pkgDir[d.Package]; ok {
			failed[dir] = true
		}
		if dir := s.diagDir(d.Pos); dir != "" {
			failed[dir] = true
		}
	}
	loaded = map[string]bool{}
	for _, p := range res.Packages {
		if failed[p.Dir] {
			continue
		}
		r.written[p.ImportPath] = p
		loaded[p.Dir] = true
	}
	return loaded, failed, nil
}

// diagDir returns the directory of the file a diagnostic position points
// at ("file:line:col", absolute or relative to the root), or "".
func (s *Syncer) diagDir(pos string) string {
	file, _, ok := strings.Cut(pos, ":")
	if !ok || file == "" || file == "-" || !strings.HasSuffix(file, ".go") {
		return ""
	}
	if !filepath.IsAbs(file) {
		file = filepath.Join(s.cfg.Root, file)
	}
	return filepath.Dir(file)
}

func (s *Syncer) update(ctx context.Context, changed map[string]map[string]string) (Report, error) {
	start := time.Now()
	if len(changed) == 0 {
		return Report{}, nil
	}
	r, err := s.loadOwners(ctx)
	if err != nil {
		return Report{}, err
	}
	r.report.ChangedDirs = len(changed)

	var patterns []string
	for d, files := range changed {
		if len(files) > 0 {
			patterns = append(patterns, s.pattern(d))
		}
	}
	sort.Strings(patterns)
	loaded, failed := map[string]bool{}, map[string]bool{}
	if len(patterns) > 0 {
		if loaded, failed, err = s.index(ctx, r, patterns); err != nil {
			return Report{}, err
		}
	}

	dirUpdates := map[string]map[string]string{}
	for d, files := range changed {
		switch {
		case len(files) == 0:
			// No Go files left: every package of the directory is gone.
			for _, o := range r.byDir[d] {
				r.deleted[o] = true
			}
			dirUpdates[d] = nil
		case loaded[d]:
			for _, o := range r.byDir[d] {
				if _, ok := r.written[o]; !ok {
					r.deleted[o] = true // e.g. external test package removed
				}
			}
			dirUpdates[d] = files
		case failed[d]:
			// Failed to load: keep the old graph, retry later.
			r.report.Retry = append(r.report.Retry, d)
		default:
			// Nothing to index (e.g. all files excluded by build tags).
			for _, o := range r.byDir[d] {
				r.deleted[o] = true
			}
			dirUpdates[d] = files
		}
	}

	if err := s.cascade(ctx, r); err != nil {
		return Report{}, err
	}
	ch := store.Change{Root: s.cfg.Root, Module: r.module, Dirs: dirUpdates}
	if err := s.commit(ctx, r, ch, nil); err != nil {
		return Report{}, err
	}
	r.report.Took = time.Since(start)
	return r.report, nil
}

func (s *Syncer) full(ctx context.Context, fp string) (Report, error) {
	release, err := s.cfg.Heavy.acquire(ctx)
	if err != nil {
		return Report{}, err
	}
	defer release()
	start := time.Now()
	r, err := s.loadOwners(ctx)
	if err != nil {
		return Report{}, err
	}
	r.report.Full = true
	disk, err := scan.Tree(s.cfg.Root, s.cfg.Skipper)
	if err != nil {
		return Report{}, fmt.Errorf("scan %s: %w", s.cfg.Root, err)
	}
	r.report.ChangedDirs = len(disk)

	loaded, failed, err := s.index(ctx, r, nil)
	if err != nil {
		return Report{}, err
	}

	dirUpdates := map[string]map[string]string{}
	keepDir := map[string]bool{}
	for d, files := range disk {
		if !loaded[d] && failed[d] {
			r.report.Retry = append(r.report.Retry, d)
			keepDir[d] = true
			continue
		}
		dirUpdates[d] = files
	}
	moduleOwner := r.moduleGraph.Owner
	for o, m := range r.meta {
		if _, ok := r.written[o]; ok || o == moduleOwner || o == ImplOwner || keepDir[m.Dir] {
			continue
		}
		r.deleted[o] = true
	}

	ch := store.Change{Root: s.cfg.Root, Module: r.module, Fingerprint: fp,
		Dirs: dirUpdates, ReplaceDirs: true}
	if err := s.commit(ctx, r, ch, r.moduleGraph); err != nil {
		return Report{}, err
	}
	r.report.Took = time.Since(start)
	return r.report, nil
}

// cascade reindexes importers of packages whose API changed, until no
// API changes or the round limit is reached.
func (s *Syncer) cascade(ctx context.Context, r *run) error {
	changedAPI := map[string]bool{}
	for path, p := range r.written {
		if m, ok := r.meta[path]; !ok || m.APIHash != p.APIHash {
			changedAPI[path] = true
		}
	}
	for o := range r.deleted {
		changedAPI[o] = true
	}
	for round := 0; len(changedAPI) > 0; round++ {
		if round == maxCascadeRounds {
			s.cfg.Log.Warn("cascade round limit reached; remaining importers sync on next change",
				"limit", maxCascadeRounds)
			return nil
		}
		dirs := map[string]bool{}
		for o, m := range r.meta {
			if _, done := r.written[o]; done || r.deleted[o] || m.Dir == "" {
				continue
			}
			for _, imp := range m.Imports {
				if changedAPI[imp] {
					dirs[m.Dir] = true
					break
				}
			}
		}
		if len(dirs) == 0 {
			return nil
		}
		var patterns []string
		for d := range dirs {
			patterns = append(patterns, s.pattern(d))
		}
		sort.Strings(patterns)
		before := make(map[string]bool, len(r.written))
		for p := range r.written {
			before[p] = true
		}
		if _, _, err := s.index(ctx, r, patterns); err != nil {
			return err
		}
		next := map[string]bool{}
		for path, p := range r.written {
			if before[path] {
				continue
			}
			if m, ok := r.meta[path]; !ok || m.APIHash != p.APIHash {
				next[path] = true
			}
		}
		changedAPI = next
	}
	return nil
}

// commit writes the run's packages and deletions, then recomputes the
// root's IMPLEMENTS edges.
func (s *Syncer) commit(ctx context.Context, r *run, ch store.Change, module *graph.Subgraph) error {
	if module != nil {
		ch.Units = append(ch.Units, store.Unit{Meta: store.OwnerMeta{Owner: module.Owner}, Graph: *module})
		r.report.Written = append(r.report.Written, module.Owner)
	}
	for path, p := range r.written {
		ch.Units = append(ch.Units, store.Unit{
			Meta:  store.OwnerMeta{Owner: path, Dir: p.Dir, Files: p.Files, Imports: p.Imports, APIHash: p.APIHash},
			Graph: p.Graph,
		})
		r.report.Written = append(r.report.Written, path)
	}
	for o := range r.deleted {
		ch.Delete = append(ch.Delete, o)
		r.report.Deleted = append(r.report.Deleted, o)
	}
	sort.Strings(ch.Delete)
	sort.Strings(r.report.Written)
	sort.Strings(r.report.Deleted)
	sort.Strings(r.report.Retry)

	if err := s.cfg.Store.Apply(ctx, ch); err != nil {
		return err
	}
	if r.report.Changed() {
		if err := s.recomputeImplements(ctx); err != nil {
			return err
		}
	}
	s.updates++
	if r.report.Full || s.updates%gcEvery == 0 {
		if _, err := s.cfg.Store.GC(ctx); err != nil {
			s.cfg.Log.Warn("string gc failed", "err", err)
		}
	}
	return nil
}

func (s *Syncer) recomputeImplements(ctx context.Context) error {
	nodes, err := s.cfg.Store.NodesByKind(ctx, s.cfg.Root, graph.KindType, graph.KindInterface)
	if err != nil {
		return err
	}
	sg := index.ResolveImplements(ImplOwner, nodes)
	return s.cfg.Store.Apply(ctx, store.Change{Root: s.cfg.Root, Units: []store.Unit{
		{Meta: store.OwnerMeta{Owner: ImplOwner}, Graph: sg, Detached: true},
	}})
}

// fingerprint hashes everything that invalidates the whole root.
func (s *Syncer) fingerprint() (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "format=%s tests=%v literals=%v\n", IndexFormat, s.cfg.Options.IncludeTests, s.cfg.Options.StringLiterals)
	for _, name := range moduleFiles {
		data, err := os.ReadFile(filepath.Join(s.cfg.Root, name))
		switch {
		case errors.Is(err, os.ErrNotExist):
			fmt.Fprintf(h, "%s: absent\n", name)
		case err != nil:
			return "", fmt.Errorf("read %s: %w", name, err)
		default:
			fmt.Fprintf(h, "%s: %d\n", name, len(data))
			h.Write(data)
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:16]), nil
}

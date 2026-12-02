// Package config loads and validates sailor's configuration.
//
// The config file is JSON, by default at $XDG_CONFIG_HOME/sailor/config.json
// (falling back to ~/.config/sailor/config.json). A missing file is not an
// error: defaults are used. Unknown fields are rejected so typos surface
// instead of being silently ignored.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Config is the full sailor configuration.
type Config struct {
	// Roots are the Go module root directories to watch and index.
	Roots []string `json:"roots"`
	// DBPath is the SQLite database file.
	DBPath string `json:"db_path"`
	// SocketPath is the unix socket the daemon serves its API on.
	SocketPath string `json:"socket_path"`
	// DebounceMS is how long to wait after the last file event before
	// reindexing, in milliseconds.
	DebounceMS int `json:"debounce_ms"`
	// ExcludeDirs are directory base names never watched or indexed.
	ExcludeDirs []string `json:"exclude_dirs"`
	// IncludeTests indexes _test.go files.
	IncludeTests bool `json:"include_tests"`
	// IndexStringLiterals adds string literals from function bodies to the
	// full-text search index.
	IndexStringLiterals bool `json:"index_string_literals"`
	// Annotate enables the agent-written annotate tool.
	Annotate bool `json:"annotate"`
	// RescanIntervalS is how often every root is fully compared against
	// the store, in seconds, as a safety net for lost file events. 0
	// disables periodic rescans.
	RescanIntervalS int `json:"rescan_interval_s"`
}

// RescanInterval returns RescanIntervalS as a duration.
func (c Config) RescanInterval() time.Duration {
	return time.Duration(c.RescanIntervalS) * time.Second
}

// Debounce returns DebounceMS as a duration.
func (c Config) Debounce() time.Duration {
	return time.Duration(c.DebounceMS) * time.Millisecond
}

// Env is the subset of the environment used to compute default paths.
// Tests pass their own; production uses FromOS.
type Env struct {
	Home          string
	XDGConfigHome string
	XDGDataHome   string
	XDGRuntimeDir string
	UID           int
}

// FromOS reads Env from the process environment.
func FromOS() (Env, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Env{}, fmt.Errorf("resolve home dir: %w", err)
	}
	return Env{
		Home:          home,
		XDGConfigHome: os.Getenv("XDG_CONFIG_HOME"),
		XDGDataHome:   os.Getenv("XDG_DATA_HOME"),
		XDGRuntimeDir: os.Getenv("XDG_RUNTIME_DIR"),
		UID:           os.Getuid(),
	}, nil
}

// DefaultPath returns the default config file location.
func DefaultPath(env Env) string {
	base := env.XDGConfigHome
	if base == "" {
		base = filepath.Join(env.Home, ".config")
	}
	return filepath.Join(base, "sailor", "config.json")
}

// Default returns the configuration used when no file is present.
func Default(env Env) Config {
	dataBase := env.XDGDataHome
	if dataBase == "" {
		dataBase = filepath.Join(env.Home, ".local", "share")
	}
	socket := filepath.Join(os.TempDir(), fmt.Sprintf("sailor-%d.sock", env.UID))
	if env.XDGRuntimeDir != "" {
		socket = filepath.Join(env.XDGRuntimeDir, "sailor.sock")
	}
	return Config{
		Roots:               nil,
		DBPath:              filepath.Join(dataBase, "sailor", "sailor.db"),
		SocketPath:          socket,
		DebounceMS:          300,
		ExcludeDirs:         []string{".git", "vendor", "node_modules", "testdata"},
		IncludeTests:        true,
		IndexStringLiterals: true,
		Annotate:            false,
		RescanIntervalS:     600,
	}
}

// Load reads the config file at path over the defaults, expands '~' in
// paths, and validates the result. If path does not exist the defaults are
// validated and returned.
func Load(path string, env Env) (Config, error) {
	cfg := Default(env)
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// Defaults only.
	case err != nil:
		return Config{}, fmt.Errorf("read config %s: %w", path, err)
	default:
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&cfg); err != nil {
			return Config{}, fmt.Errorf("parse config %s: %w", path, err)
		}
	}

	for i, r := range cfg.Roots {
		cfg.Roots[i] = expandHome(r, env.Home)
	}
	cfg.DBPath = expandHome(cfg.DBPath, env.Home)
	cfg.SocketPath = expandHome(cfg.SocketPath, env.Home)

	if err := cfg.Validate(); err != nil {
		return Config{}, fmt.Errorf("invalid config %s: %w", path, err)
	}
	return cfg, nil
}

// Validate checks the configuration, returning every problem found.
// CheckRoot reports whether root is currently usable: an existing
// directory with a go.mod. Validate does not check this, so a root that
// is missing for now (a deleted worktree, an unmounted disk) does not
// stop the daemon; the daemon calls CheckRoot and waits for the root.
func CheckRoot(root string) error {
	info, err := os.Stat(root)
	if err != nil {
		return fmt.Errorf("root %q: %w", root, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("root %q: not a directory", root)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		return fmt.Errorf("root %q: no go.mod found", root)
	}
	return nil
}

// maxSocketPath is the longest unix socket path Linux accepts: sun_path
// is 108 bytes including the terminating NUL.
const maxSocketPath = 107

func (c Config) Validate() error {
	var errs []error
	seen := map[string]bool{}
	for _, r := range c.Roots {
		if !filepath.IsAbs(r) {
			errs = append(errs, fmt.Errorf("root %q: must be an absolute path", r))
			continue
		}
		clean := filepath.Clean(r)
		if seen[clean] {
			errs = append(errs, fmt.Errorf("root %q: listed more than once", r))
		}
		seen[clean] = true
	}
	if c.DBPath == "" || !filepath.IsAbs(c.DBPath) {
		errs = append(errs, fmt.Errorf("db_path %q: must be an absolute path", c.DBPath))
	}
	if c.SocketPath == "" || !filepath.IsAbs(c.SocketPath) {
		errs = append(errs, fmt.Errorf("socket_path %q: must be an absolute path", c.SocketPath))
	} else if len(c.SocketPath) > maxSocketPath {
		errs = append(errs, fmt.Errorf("socket_path %q: longer than %d bytes (unix socket limit)", c.SocketPath, maxSocketPath))
	}
	if c.DebounceMS <= 0 {
		errs = append(errs, fmt.Errorf("debounce_ms %d: must be > 0", c.DebounceMS))
	}
	if c.RescanIntervalS < 0 {
		errs = append(errs, fmt.Errorf("rescan_interval_s %d: must be >= 0", c.RescanIntervalS))
	}
	for _, d := range c.ExcludeDirs {
		if d == "" || strings.ContainsRune(d, filepath.Separator) {
			errs = append(errs, fmt.Errorf("exclude_dirs entry %q: must be a directory base name", d))
		}
	}
	return errors.Join(errs...)
}

func expandHome(p, home string) string {
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}

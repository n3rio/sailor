package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newModuleDir creates a directory containing a go.mod and returns its path.
func newModuleDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func testEnv(t *testing.T) Env {
	t.Helper()
	return Env{Home: t.TempDir(), UID: 1000}
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDefaultPath(t *testing.T) {
	if got := DefaultPath(Env{Home: "/h"}); got != "/h/.config/sailor/config.json" {
		t.Errorf("got %q", got)
	}
	if got := DefaultPath(Env{Home: "/h", XDGConfigHome: "/xdg"}); got != "/xdg/sailor/config.json" {
		t.Errorf("got %q", got)
	}
}

func TestDefault(t *testing.T) {
	c := Default(Env{Home: "/h", UID: 42})
	if c.DBPath != "/h/.local/share/sailor/sailor.db" {
		t.Errorf("DBPath = %q", c.DBPath)
	}
	if want := filepath.Join(os.TempDir(), "sailor-42.sock"); c.SocketPath != want {
		t.Errorf("SocketPath = %q, want %q", c.SocketPath, want)
	}
	if c.Debounce() != 300*time.Millisecond {
		t.Errorf("Debounce = %v", c.Debounce())
	}
	if c.Annotate {
		t.Error("annotate should default off")
	}
	if c.RescanInterval() != 10*time.Minute {
		t.Errorf("RescanInterval = %v", c.RescanInterval())
	}

	x := Default(Env{Home: "/h", XDGDataHome: "/data", XDGRuntimeDir: "/run/user/42"})
	if x.DBPath != "/data/sailor/sailor.db" || x.SocketPath != "/run/user/42/sailor.sock" {
		t.Errorf("XDG paths not honored: %+v", x)
	}
}

func TestLoadMissingFileUsesDefaults(t *testing.T) {
	env := testEnv(t)
	c, err := Load(filepath.Join(t.TempDir(), "nope.json"), env)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(c.Roots) != 0 || c.DebounceMS != 300 {
		t.Errorf("unexpected config: %+v", c)
	}
}

func TestLoadOverridesAndExpandsHome(t *testing.T) {
	env := testEnv(t)
	root := filepath.Join(env.Home, "proj")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := writeConfig(t, `{
		"roots": ["~/proj"],
		"db_path": "~/db/sailor.db",
		"debounce_ms": 50,
		"annotate": true
	}`)
	c, err := Load(p, env)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(c.Roots) != 1 || c.Roots[0] != root {
		t.Errorf("Roots = %v, want [%s]", c.Roots, root)
	}
	if c.DBPath != filepath.Join(env.Home, "db", "sailor.db") {
		t.Errorf("DBPath = %q", c.DBPath)
	}
	if c.DebounceMS != 50 || !c.Annotate {
		t.Errorf("overrides not applied: %+v", c)
	}
	// Untouched fields keep their defaults.
	if !c.IncludeTests || len(c.ExcludeDirs) == 0 {
		t.Errorf("defaults lost: %+v", c)
	}
}

func TestLoadErrors(t *testing.T) {
	mod := newModuleDir(t)
	tests := []struct {
		name, body, wantErr string
	}{
		{"malformed json", `{`, "parse config"},
		{"unknown field", `{"rootz": []}`, "unknown field"},
		{"relative root", `{"roots": ["rel/path"]}`, "must be an absolute path"},
		{"duplicate root", `{"roots": ["` + mod + `", "` + mod + `/"]}`, "more than once"},
		{"zero debounce", `{"debounce_ms": 0}`, "debounce_ms"},
		{"relative db", `{"db_path": "db.sqlite"}`, "db_path"},
		{"empty socket", `{"socket_path": ""}`, "socket_path"},
		{"long socket", `{"socket_path": "/` + strings.Repeat("s", 107) + `"}`, "unix socket limit"},
		{"exclude with slash", `{"exclude_dirs": ["a/b"]}`, "base name"},
		{"negative rescan", `{"rescan_interval_s": -1}`, "rescan_interval_s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tt.body), testEnv(t))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error %q does not contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadUnreadableFile(t *testing.T) {
	// A directory at the config path is readable as a path but not as a file.
	if _, err := Load(t.TempDir(), testEnv(t)); err == nil || !strings.Contains(err.Error(), "read config") {
		t.Fatalf("expected read error, got %v", err)
	}
}

func TestValidateReportsAll(t *testing.T) {
	c := Default(Env{Home: "/h"})
	c.DebounceMS = 0
	c.DBPath = "relative"
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "debounce_ms") || !strings.Contains(err.Error(), "db_path") {
		t.Fatalf("expected both problems, got %v", err)
	}
}

func TestMissingRootLoads(t *testing.T) {
	// A root that does not exist (yet) is not a config error; the daemon
	// waits for it.
	c, err := Load(writeConfig(t, `{"roots": ["/definitely/not/here"]}`), testEnv(t))
	if err != nil || len(c.Roots) != 1 {
		t.Fatalf("Load = %+v, %v", c.Roots, err)
	}
}

func TestCheckRoot(t *testing.T) {
	plain := t.TempDir() // no go.mod
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckRoot(newModuleDir(t)); err != nil {
		t.Errorf("module dir: %v", err)
	}
	for _, tc := range []struct{ root, want string }{
		{"/definitely/not/here", "no such file"},
		{file, "not a directory"},
		{plain, "no go.mod"},
	} {
		if err := CheckRoot(tc.root); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("CheckRoot(%s) = %v, want %q", tc.root, err, tc.want)
		}
	}
}

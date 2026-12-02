package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/n3rio/sailor/internal/api"
	"github.com/n3rio/sailor/internal/config"
	"github.com/n3rio/sailor/internal/query"
)

// common are the flags every daemon-backed command takes.
type common struct {
	config, socket, dir string
	json                bool
}

func (c *common) register(fs *flag.FlagSet) {
	fs.StringVar(&c.config, "config", "", "config file (default: the standard location)")
	fs.StringVar(&c.socket, "socket", "", "daemon socket (default: socket_path from the config)")
	fs.StringVar(&c.dir, "dir", "", "directory inside the module to query (default: current directory)")
	fs.BoolVar(&c.json, "json", false, "print JSON instead of text")
}

// client returns a client for the configured daemon socket.
func (c *common) client() (*api.Client, error) {
	sock, err := socketPath(c.config, c.socket)
	if err != nil {
		return nil, err
	}
	return api.NewClient(sock), nil
}

// socketPath returns the socket from the flag, or from the config.
func socketPath(cfgPath, socket string) (string, error) {
	if socket != "" {
		return filepath.Abs(socket)
	}
	env, err := config.FromOS()
	if err != nil {
		return "", err
	}
	if cfgPath == "" {
		cfgPath = config.DefaultPath(env)
	}
	cfg, err := config.Load(cfgPath, env)
	if err != nil {
		return "", err
	}
	return cfg.SocketPath, nil
}

// absDir returns dir as an absolute path, defaulting to the working
// directory.
func absDir(dir string) (string, error) {
	if dir == "" {
		return os.Getwd()
	}
	return filepath.Abs(dir)
}

var errUsage = errors.New("usage")

// runQuery runs one query command (search, callers, ...) via the daemon.
func runQuery(ctx context.Context, method string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sailor "+method, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var c common
	c.register(fs)
	n := fs.Int("n", 10, "number of results (search)")
	depth := fs.Int("depth", 1, "levels to follow (callers, callees)")
	limit := fs.Int("limit", query.DefaultLimit, "maximum results (callers, callees, refs, impact)")
	budget := fs.Int("budget", 2000, "approximate output size in tokens (repomap)")
	prefix := fs.String("prefix", "", "package path prefix (repomap)")
	tests := fs.Bool("tests", false, "list test symbols in traversals instead of only counting them")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	arg := strings.Join(fs.Args(), " ")
	if arg == "" && method != api.MethodRepomap {
		fmt.Fprintf(stderr, "sailor %s: missing argument\n", method)
		return 2
	}
	dir, err := absDir(c.dir)
	if err != nil {
		fmt.Fprintf(stderr, "sailor %s: %v\n", method, err)
		return 1
	}
	cl, err := c.client()
	if err != nil {
		fmt.Fprintf(stderr, "sailor %s: %v\n", method, err)
		return 1
	}
	p := api.Params{Dir: dir, Query: arg, Depth: *depth, Limit: *limit, Budget: *budget, Prefix: *prefix, Tests: *tests}
	if method == api.MethodSearch {
		p.Limit = *n
	}
	text, v, err := cl.Text(ctx, method, p)
	if err != nil {
		fmt.Fprintf(stderr, "sailor %s: %v\n", method, err)
		return 1
	}
	return output(stdout, stderr, c.json, v, text)
}

func runStatus(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sailor status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var c common
	c.register(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cl, err := c.client()
	if err != nil {
		fmt.Fprintln(stderr, "sailor status:", err)
		return 1
	}
	st, err := cl.Status(ctx)
	if err != nil {
		fmt.Fprintln(stderr, "sailor status:", err)
		return 1
	}
	return output(stdout, stderr, c.json, st, api.FormatStatus(st, time.Now()))
}

func output(stdout, stderr io.Writer, asJSON bool, v any, text string) int {
	if !asJSON {
		fmt.Fprint(stdout, text)
		return 0
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		fmt.Fprintln(stderr, "sailor:", err)
		return 1
	}
	fmt.Fprintln(stdout, string(b))
	return 0
}

func isQuery(cmd string) bool { return slices.Contains(api.QueryMethods, cmd) }

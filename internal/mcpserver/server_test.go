package mcpserver

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/n3rio/sailor/internal/api"
	"github.com/n3rio/sailor/internal/apitest"
)

var ctx = context.Background()

// connect starts the MCP server over in-memory transports and returns a
// client session.
func connect(t *testing.T, cfg Config) *mcp.ClientSession {
	t.Helper()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := New(cfg).Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func callText(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", name, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		tc, ok := c.(*mcp.TextContent)
		if !ok {
			t.Fatalf("%s: non-text content %T", name, c)
		}
		b.WriteString(tc.Text)
	}
	return b.String(), res.IsError
}

func fixtureSession(t *testing.T) (*mcp.ClientSession, string) {
	sock, root := apitest.Serve(t)
	return connect(t, Config{Client: api.NewClient(sock), Dir: filepath.Join(root, "worker"), Version: "test"}), root
}

func TestToolList(t *testing.T) {
	cs, _ := fixtureSession(t)
	want := map[string]bool{"search": true, "symbol": true, "callers": true, "callees": true, "refs": true,
		"implementations": true, "interfaces": true, "impact": true, "packages": true, "repomap": true, "status": true}
	got := map[string]*mcp.Tool{}
	for tool, err := range cs.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		got[tool.Name] = tool
	}
	for name := range want {
		tool, ok := got[name]
		if !ok {
			t.Errorf("missing tool %s", name)
			continue
		}
		if tool.Description == "" || tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("%s: description/annotations = %q %+v", name, tool.Description, tool.Annotations)
		}
	}
	if len(got) != len(want) {
		t.Errorf("tools = %d, want %d", len(got), len(want))
	}
	if !strings.Contains(got["search"].Description, "instead of grep") {
		t.Error("search description does not steer away from grep")
	}

	// Schemas: required arguments are required, optional ones are not.
	schema, ok := got["callers"].InputSchema.(map[string]any)
	if !ok {
		t.Fatalf("schema type %T", got["callers"].InputSchema)
	}
	req, _ := schema["required"].([]any)
	if len(req) != 1 || req[0] != "symbol" {
		t.Errorf("callers required = %v", schema["required"])
	}
	props, _ := schema["properties"].(map[string]any)
	for _, p := range []string{"symbol", "depth", "limit", "path"} {
		if _, ok := props[p]; !ok {
			t.Errorf("callers lacks property %s", p)
		}
	}
}

func TestInstructions(t *testing.T) {
	cs, _ := fixtureSession(t)
	ins := cs.InitializeResult().Instructions
	if !strings.Contains(ins, "prefer these tools over grep") {
		t.Errorf("instructions = %q", ins)
	}
}

func TestTools(t *testing.T) {
	cs, root := fixtureSession(t)
	cases := []struct {
		tool string
		args map[string]any
		want []string
	}{
		{"search", map[string]any{"query": "store delete", "limit": 2}, []string{"worker#Handler.HandleStoreDelete"}},
		{"symbol", map[string]any{"name": "HandleStoreDelete"}, []string{"method worker#Handler.HandleStoreDelete", "worker/worker.go:"}},
		{"callers", map[string]any{"symbol": "PGRepo.HardDelete", "depth": 2}, []string{"callers of store#PGRepo.HardDelete", "worker#Handler.HandleStoreDelete"}},
		{"callees", map[string]any{"symbol": "worker#Handler.HandleStoreDelete"}, []string{"worker#Handler.purge"}},
		{"refs", map[string]any{"symbol": "MaxBatch"}, []string{"worker#Handler.HandleStoreDelete"}},
		{"implementations", map[string]any{"name": "Repository"}, []string{"store#PGRepo"}},
		{"interfaces", map[string]any{"name": "PGRepo"}, []string{"store#Repository"}},
		{"impact", map[string]any{"symbol": "PGRepo"}, []string{"cmd/app#main"}},
		{"packages", map[string]any{"package": "store"}, []string{"imports", "imported by"}},
		{"repomap", map[string]any{"budget": 300}, []string{"module " + apitest.Module}},
		{"repomap", map[string]any{"prefix": "store"}, []string{"(packages under store)", "type PGRepo struct"}},
		{"status", map[string]any{}, []string{root, apitest.Module}},
		// An explicit path, absolute or relative to the working directory.
		{"search", map[string]any{"query": "repository", "path": root}, []string{"store#Repository"}},
		{"search", map[string]any{"query": "repository", "path": "../store"}, []string{"store#Repository"}},
	}
	for _, tc := range cases {
		out, isErr := callText(t, cs, tc.tool, tc.args)
		if isErr {
			t.Errorf("%s %v: tool error: %s", tc.tool, tc.args, out)
			continue
		}
		for _, w := range tc.want {
			if !strings.Contains(out, w) {
				t.Errorf("%s %v: output lacks %q:\n%s", tc.tool, tc.args, w, out)
			}
		}
		if tc.args["prefix"] == "store" && strings.Contains(out, "\nworker") {
			t.Errorf("repomap prefix store shows other packages:\n%s", out)
		}
	}
}

func TestIncludeTests(t *testing.T) {
	cs, _ := fixtureSession(t)
	out, _ := callText(t, cs, "callers", map[string]any{"symbol": "PGRepo.HardDelete", "depth": 2})
	if strings.Contains(out, "TestHandleStoreDelete") || !strings.Contains(out, "+1 test symbols not listed") {
		t.Errorf("default:\n%s", out)
	}
	out, _ = callText(t, cs, "callers", map[string]any{"symbol": "PGRepo.HardDelete", "depth": 2, "include_tests": true})
	if !strings.Contains(out, "TestHandleStoreDelete") {
		t.Errorf("include_tests:\n%s", out)
	}
}

func TestToolErrors(t *testing.T) {
	cs, _ := fixtureSession(t)
	cases := []struct {
		tool string
		args map[string]any
		want string
	}{
		{"symbol", map[string]any{"name": "Nope"}, "no such symbol"},
		{"callers", map[string]any{"symbol": "HardDelete"}, "ambiguous"},
		{"search", map[string]any{"query": "x", "path": "/"}, "not inside a module sailor indexes"},
	}
	for _, tc := range cases {
		out, isErr := callText(t, cs, tc.tool, tc.args)
		if !isErr || !strings.Contains(out, tc.want) {
			t.Errorf("%s %v: isErr=%v out=%q, want error containing %q", tc.tool, tc.args, isErr, out, tc.want)
		}
	}
	// Missing required arguments are rejected by schema validation.
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "search", Arguments: map[string]any{}})
	if err == nil && (res == nil || !res.IsError) {
		t.Errorf("search without query accepted: %+v", res)
	}
}

func TestDaemonDown(t *testing.T) {
	cs := connect(t, Config{Client: api.NewClient(apitest.SocketPath(t)), Dir: t.TempDir()})
	out, isErr := callText(t, cs, "search", map[string]any{"query": "x"})
	if !isErr || !strings.Contains(out, "sailord is not running") {
		t.Errorf("isErr=%v out=%q", isErr, out)
	}
}

func TestOutputCut(t *testing.T) {
	long := strings.Repeat("0123456789abcdef\n", MaxOutputBytes/16+10)
	res := text(long)
	got := res.Content[0].(*mcp.TextContent).Text
	if len(got) > MaxOutputBytes+200 || !strings.Contains(got, "output cut at") {
		t.Errorf("len %d, tail %q", len(got), got[len(got)-100:])
	}
	if short := text("ok\n").Content[0].(*mcp.TextContent).Text; short != "ok\n" {
		t.Errorf("short = %q", short)
	}
}

func TestClamp(t *testing.T) {
	for _, tc := range []struct{ v, def, max, want int }{{0, 10, 30, 10}, {-1, 10, 30, 10}, {5, 10, 30, 5}, {99, 10, 30, 30}} {
		if got := clamp(tc.v, tc.def, tc.max); got != tc.want {
			t.Errorf("clamp(%d,%d,%d) = %d", tc.v, tc.def, tc.max, got)
		}
	}
}

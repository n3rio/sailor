package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/n3rio/sailor/internal/apitest"
)

func TestQueryCommands(t *testing.T) {
	sock, root := apitest.Serve(t)
	common := []string{"-socket", sock, "-dir", filepath.Join(root, "worker")}
	tests := []struct {
		args []string
		want []string
	}{
		{[]string{"search", "-n", "2", "store", "delete"}, []string{"worker#Handler.HandleStoreDelete"}},
		{[]string{"symbol", "HandleStoreDelete"}, []string{"method worker#Handler.HandleStoreDelete"}},
		{[]string{"symbol", "HardDelete"}, []string{`3 symbols named "HardDelete"`}},
		{[]string{"callers", "-depth", "2", "PGRepo.HardDelete"}, []string{"worker#Handler.HandleStoreDelete"}},
		{[]string{"callees", "worker#Handler.HandleStoreDelete"}, []string{"worker#Handler.purge"}},
		{[]string{"refs", "MaxBatch"}, []string{"uses of"}},
		{[]string{"callers", "-depth", "2", "PGRepo.HardDelete"}, []string{"+1 test symbols not listed"}},
		{[]string{"callers", "-depth", "2", "-tests", "PGRepo.HardDelete"}, []string{"worker#TestHandleStoreDelete"}},
		{[]string{"impls", "Repository"}, []string{"store#PGRepo"}},
		{[]string{"ifaces", "PGRepo"}, []string{"store#Repository"}},
		{[]string{"impact", "PGRepo"}, []string{"cmd/app#main"}},
		{[]string{"deps", "store"}, []string{"store imports"}},
		{[]string{"rdeps", "store"}, []string{"imported by"}},
		{[]string{"repomap", "-budget", "300"}, []string{"module " + apitest.Module}},
		{[]string{"search", "nothingmatchesthisatall"}, []string{"no symbols match"}},
		{[]string{"status"}, []string{root, "[indexed]"}},
	}
	for _, tt := range tests {
		var out, errb bytes.Buffer
		// Flags go after the command name.
		args := append([]string{tt.args[0]}, append(common, tt.args[1:]...)...)
		if code := run(args, &out, &errb); code != 0 {
			t.Errorf("%v: code %d, stderr %s", tt.args, code, errb.String())
			continue
		}
		for _, w := range tt.want {
			if !strings.Contains(out.String(), w) {
				t.Errorf("%v: stdout lacks %q:\n%s", tt.args, w, out.String())
			}
		}
	}
}

func TestQueryJSON(t *testing.T) {
	sock, root := apitest.Serve(t)
	var out, errb bytes.Buffer
	if code := run([]string{"search", "-socket", sock, "-dir", root, "-json", "-n", "1", "store delete"}, &out, &errb); code != 0 {
		t.Fatalf("code %d: %s", code, errb.String())
	}
	var r struct {
		Root, Module string
		Data         []struct{ Node struct{ ID string } }
	}
	if err := json.Unmarshal(out.Bytes(), &r); err != nil || r.Module != apitest.Module || len(r.Data) != 1 {
		t.Errorf("json %s: %+v %v", out.String(), r, err)
	}
}

func TestQueryErrors(t *testing.T) {
	sock, root := apitest.Serve(t)
	tests := []struct {
		args       []string
		code       int
		wantStderr string
	}{
		{[]string{"search", "-socket", sock, "-dir", root}, 2, "missing argument"},
		{[]string{"symbol", "-socket", sock, "-dir", root, "Nope"}, 1, "no such symbol"},
		{[]string{"callers", "-socket", sock, "-dir", root, "HardDelete"}, 1, "ambiguous"},
		{[]string{"search", "-socket", sock, "-dir", t.TempDir(), "x"}, 1, "not inside a module"},
		{[]string{"search", "-socket", apitest.SocketPath(t), "x"}, 1, "sailord is not running"},
		{[]string{"status", "-socket", apitest.SocketPath(t)}, 1, "sailord is not running"},
		{[]string{"search", "-bogus"}, 2, "flag provided but not defined"},
	}
	for _, tt := range tests {
		var out, errb bytes.Buffer
		if code := run(tt.args, &out, &errb); code != tt.code || !strings.Contains(errb.String(), tt.wantStderr) {
			t.Errorf("%v: code %d stderr %q, want %d %q", tt.args, code, errb.String(), tt.code, tt.wantStderr)
		}
	}
}

// TestMCPStdio builds the real binary and talks MCP to `sailor mcp` over
// stdin/stdout, as an agent would.
func TestMCPStdio(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	sock, root := apitest.Serve(t)
	bin := filepath.Join(t.TempDir(), "sailor")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	cmd := exec.Command(bin, "mcp", "-socket", sock)
	cmd.Dir = filepath.Join(root, "worker") // tools default to the working directory
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	ctx := context.Background()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil).
		Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("connect: %v (stderr %s)", err, stderr.String())
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "search", Arguments: map[string]any{"query": "store delete", "limit": 1}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || len(res.Content) != 1 || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "HandleStoreDelete") {
		t.Errorf("search result: %+v", res.Content)
	}
	if err := cs.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
	if cmd.ProcessState == nil || !cmd.ProcessState.Success() {
		t.Errorf("sailor mcp exit: %v (stderr %s)", cmd.ProcessState, stderr.String())
	}
}

func TestMCPBadConfig(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(cfg, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"mcp", "-config", cfg}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "parse config") {
		t.Errorf("code %d stderr %q", code, errb.String())
	}
	if out.Len() != 0 {
		t.Errorf("stdout must stay clean for the protocol: %q", out.String())
	}
}

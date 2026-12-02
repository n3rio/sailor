package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os/signal"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/n3rio/sailor/internal/api"
	"github.com/n3rio/sailor/internal/buildinfo"
	"github.com/n3rio/sailor/internal/mcpserver"
)

// runMCP serves MCP on stdin/stdout until the client disconnects.
// stdout carries the protocol, so diagnostics go to stderr only.
func runMCP(ctx context.Context, args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("sailor mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "config file (default: the standard location)")
	socket := fs.String("socket", "", "daemon socket (default: socket_path from the config)")
	dir := fs.String("dir", "", "module directory tools answer for by default (default: current directory)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	srv, err := newMCPServer(*cfgPath, *socket, *dir)
	if err != nil {
		fmt.Fprintln(stderr, "sailor mcp:", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := srv.Run(ctx, &mcp.StdioTransport{}); err != nil && ctx.Err() == nil {
		fmt.Fprintln(stderr, "sailor mcp:", err)
		return 1
	}
	return 0
}

// newMCPServer builds the server. The daemon is not contacted here: tools
// report an unreachable daemon per call, so an agent session survives a
// daemon restart.
func newMCPServer(cfgPath, socket, dir string) (*mcp.Server, error) {
	sock, err := socketPath(cfgPath, socket)
	if err != nil {
		return nil, err
	}
	d, err := absDir(dir)
	if err != nil {
		return nil, err
	}
	return mcpserver.New(mcpserver.Config{Client: api.NewClient(sock), Dir: d, Version: buildinfo.String()}), nil
}

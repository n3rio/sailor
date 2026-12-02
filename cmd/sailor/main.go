// Command sailor is the client for the sailor daemon: a CLI for queries
// and the `sailor mcp` stdio server for agents. Every command talks to a
// running sailord over its unix socket.
package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/n3rio/sailor/internal/buildinfo"
)

const usage = `usage: sailor <command> [flags] [args]

queries (answered for the module containing the current directory, or -dir):
  search [-n N] <text>              find code by concept: "verify webhook signature"
  symbol <name|id>                  symbol details (lists candidates if ambiguous)
  callers [-depth D] <symbol>       who calls it (including through interfaces)
  callees [-depth D] <symbol>       what it calls
  refs <symbol>                     every direct use
  impls <interface>                 types implementing it
  ifaces <type>                     interfaces it implements
  impact <symbol>                   everything that transitively depends on it
  deps <package>                    packages it imports
  rdeps <package>                   module packages importing it
  repomap [-budget T] [-prefix P]   most central symbols of the module

other:
  status    daemon and index status
  mcp       run the MCP server for agents on stdin/stdout
  version   print version

flags for every query and status: -config F, -socket S, -dir D, -json
traversals hide test symbols (counted only) unless -tests
(see sailor <command> -h)
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	ctx := context.Background()
	if isQuery(args[0]) {
		return runQuery(ctx, args[0], args[1:], stdout, stderr)
	}
	switch args[0] {
	case "status":
		return runStatus(ctx, args[1:], stdout, stderr)
	case "mcp":
		return runMCP(ctx, args[1:], stderr)
	case "version", "-version", "--version":
		fmt.Fprintln(stdout, "sailor", buildinfo.String())
		return 0
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "sailor: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

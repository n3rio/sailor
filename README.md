# Sailor

**Go code intelligence as an MCP server.**

Ask "who calls this?" and get an answer, not a grep dump.

---

## What is Sailor?

Sailor indexes Go code into a queryable graph of symbols and their relationships. It runs as an [MCP server](https://modelcontextprotocol.io/) for Claude Code, giving your AI assistant deep understanding of your codebase.

**Instead of:**
```
> rg "HandleDelete" --type go
internal/workers/store_delete_handler.go:45:func (h *StoreDeleteHandler) HandleDelete(ctx context.Context) error {
internal/workers/store_delete_handler.go:112:    // HandleDelete processes...
cmd/worker/main.go:234:    mux.HandleFunc("store:delete", handler.HandleDelete)
... 47 more results
```

**You get:**
```
> sailor callers HandleDelete

HandleDelete is called by:
  - main.setupWorkerMux     cmd/worker/main.go:234
  - TestHandleDelete_OK     internal/workers/store_delete_handler_test.go:45
```

---

## Features

| Tool | What it does |
|------|--------------|
| `search` | Find code by concept: "verify webhook signature", "retry with backoff" |
| `symbol` | Show a symbol's signature, doc, location, and string literals |
| `callers` | Who calls this function? (follows interface dispatch) |
| `callees` | What does this function call? |
| `refs` | All references to a symbol |
| `impact` | What breaks if I change this? |
| `implementations` | What types implement this interface? |
| `interfaces` | What interfaces does this type satisfy? |
| `repomap` | High-level overview of a package or repo |
| `packages` | List indexed packages |

---

## Installation

```bash
go install github.com/n3rio/sailor/cmd/sailor@latest
go install github.com/n3rio/sailor/cmd/sailord@latest
```

### Claude Code Integration

Add to your Claude Code MCP settings (`~/.claude/settings.json`):

```json
{
  "mcpServers": {
    "sailor": {
      "command": "sailor",
      "args": ["mcp"]
    }
  }
}
```

---

## Usage

### CLI Mode

```bash
# Search by concept
sailor search "handle store deletion"

# Exact symbol lookup
sailor symbol HandleDelete

# Call graph
sailor callers MyFunction
sailor callees MyFunction

# Impact analysis
sailor impact MyType

# Interface implementations
sailor implementations Reader
```

### Daemon Mode

For large codebases, run the daemon for instant queries:

```bash
# Start daemon (indexes and watches for changes)
sailord start

# Queries hit the daemon automatically
sailor search "process payment"

# Stop daemon
sailord stop
```

---

## How It Works

```
   Your Go Code
        |
        v
  +-----------+
  |  Indexer  |  Parses AST, resolves types, builds call graph
  +-----------+
        |
        v
  +-----------+
  |  SQLite   |  Stores symbols, edges, tokens for ranking
  +-----------+
        |
        v
  +-----------+
  |  MCP API  |  Exposes tools to Claude Code
  +-----------+
```

**Indexer:** Uses `golang.org/x/tools/go/packages` for full type resolution, including interface dispatch and generics.

**Storage:** SQLite with FTS5 for fast text search and graph traversal.

**Ranking:** BM25 + call-graph centrality for relevant results.

---

## Architecture

```
cmd/
  sailor/       CLI client
  sailord/      Daemon server

internal/
  index/        Go code indexer (AST, types, call graph)
  store/        SQLite storage layer
  query/        Query engine (search, callers, impact, etc.)
  graph/        In-memory graph operations
  rank/         Result ranking (BM25, centrality)
  mcpserver/    MCP protocol handler
  daemon/       Background indexing service
  watch/        File system watcher
  api/          Client-server protocol
```

---

## Requirements

- Go 1.21+
- SQLite (via modernc.org/sqlite, no CGO required)

---

## License

MIT

---

## Author

Built by [@n3rio](https://github.com/n3rio) for seamless AI-assisted Go development.

> *"Navigate code like a sailor navigates the seas — with charts, not guesswork."*

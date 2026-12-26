# Claude-Mem Client Example

This example demonstrates connecting an `mcp-go` client to [Claude-Mem](https://github.com/thedotmack/claude-mem), an open-source persistent memory MCP server with 3-step progressive disclosure (`search` -> `timeline` -> `get_observations`), using either:

1. **Local stdio** (`client.NewStdioMCPClient`): spawns `npx -y claude-mem@17.18.1 mcp` with zero API keys required for local SQLite/FTS5 memory reads.
2. **Hosted Streamable-HTTP** (`client.NewOAuthStreamableHttpClient`): connects to `https://cmem.ai/api/mcp` using OAuth 2.1 PKCE (`S256`) and RFC 7591 Dynamic Client Registration (`https://cmem.ai/oauth/register`).

## Prerequisites

- **Go 1.25.5+**
- For `-mode stdio`: Node.js (`^20.19.0 || >=22.12.0`, excluding Node 21) and Bun (`>=1.2.16`) available on `PATH`. On a clean machine, run `npx -y claude-mem@17.18.1 install` once first to initialize the local store and worker runtime; after that, `npx -y claude-mem@17.18.1 mcp` starts the local worker automatically on demand.
- For `-mode oauth`: A `https://cmem.ai` account and browser session to complete the OAuth 2.1 authorization prompt.

## OAuth Scopes

`-mode oauth` requests only the **`read:memory`** scope, which is the least privilege needed for listing tools and running read-only recall calls such as `search` (as well as `timeline` and `get_observations`).

`https://cmem.ai` also advertises additional scopes that this example intentionally omits:

- `write:memory` — add only if you extend the example to write memories (for example, calling `save_memory`).
- `offline_access` — add only if you want refresh tokens for long-lived sessions.
- `spend:inference` — used for inference-spending operations; not required for memory recall or writes.

## Usage

Run with local stdio transport (default):

```bash
go run ./examples/claude_mem_client -mode stdio
```

Optionally pass `-query` to run a read-only `search` tool call after listing tools:

```bash
go run ./examples/claude_mem_client -mode stdio -query "architecture decision"
```

Run with hosted Streamable-HTTP + OAuth 2.1 PKCE & Dynamic Client Registration:

```bash
go run ./examples/claude_mem_client -mode oauth
```

To also execute a read-only `search` after authorizing:

```bash
go run ./examples/claude_mem_client -mode oauth -query "architecture decision"
```

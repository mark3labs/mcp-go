# Claude-Mem Client Example

This example demonstrates connecting an `mcp-go` client to [Claude-Mem](https://github.com/thedotmack/claude-mem), an open-source persistent memory MCP server with 3-step progressive disclosure (`search` -> `timeline` -> `get_observations`), using either:

1. **Local stdio** (`client.NewStdioMCPClient`): spawns `npx -y claude-mem@17.18.1 mcp` with zero API keys required for local SQLite/FTS5 memory reads.
2. **Hosted Streamable-HTTP** (`client.NewOAuthStreamableHttpClient`): connects to `https://cmem.ai/api/mcp` using OAuth 2.1 PKCE (`S256`) and RFC 7591 Dynamic Client Registration (`https://cmem.ai/oauth/register`).

## Prerequisites

- **Go 1.25+**
- For `-mode stdio`: Node.js (`^20.19.0 || >=22.12.0`) and Bun (`>=1.2.16`) available on `PATH`
- For `-mode oauth`: A browser session to authorize at `https://cmem.ai`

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

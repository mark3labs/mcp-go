# Context.dev Streamable HTTP client

This example connects to a remote MCP server, lists its tools, and asks before
calling `scrape` for `https://example.com/` as Markdown. It never calls the other
discovered tools. It uses no model, credentials, or account data. The SDK
handles negotiation and session cleanup. Both discovery and the tool call have
their own deadline, so time spent at the prompt does not use either deadline.

To opt in to the [hosted Context.dev MCP server](https://docs.context.dev/install-mcp.md),
run this command from the repository root:

```sh
go run ./examples/context_dev_http_client -endpoint https://mcp.context.dev/mcp
```

Starting the client connects to that endpoint for negotiation and tool
discovery. Entering `y` then sends one `tools/call` request for `scrape` with
`{"url":"https://example.com/","formats":["markdown"]}`. Press Enter or type
`n` to exit without calling any tool. There is no default endpoint. The hosted
server's [keyless limits](https://docs.context.dev/keyless.md) apply.

From the repository root, inspect the command and exercise it against the local
MCP fixture:

```sh
go run ./examples/context_dev_http_client -help
go test -v ./examples/context_dev_http_client
```

The tests use an in-process Streamable HTTP server with canned results. They
make no requests to Context.dev or to the sample page.

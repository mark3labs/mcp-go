# Floo Client Example

This example demonstrates how to connect the MCP Go client to [Floo](https://getfloo.com), a remote MCP server, over Streamable HTTP with bearer-token authentication.

## Overview

Floo - build and run production web apps with your agent: hosting, Postgres, auth, scheduled jobs and storage, managed through MCP. Its MCP server is live and remote at `https://api.getfloo.com/mcp`, so there is nothing to install or run locally.

This client:

- Connects to the Floo MCP server via Streamable HTTP transport
- Authenticates with a Floo API key sent as an `Authorization: Bearer` header
- Lists the tools the server exposes (40 tools, including `list_orgs`, `list_apps`, `create_app`, `plan_deploy`, `list_deploys`, `get_logs`, and `set_env_var`)
- Calls the read-only `list_orgs` tool

Floo also supports OAuth authentication; see the `oauth_client` example for that flow. Full Floo MCP documentation: https://getfloo.com/docs/guides/mcp

## Usage

1. Get a Floo API key from your Floo account and export it:

   ```bash
   export FLOO_KEY=your_floo_api_key
   ```

2. Run the client:

   ```bash
   go run main.go
   ```

## Key Features

### Streamable HTTP Transport with a Bearer Token

The client creates the HTTP transport directly, passing the API key as a static header with `WithHTTPHeaders`:

```go
httpTransport, err := transport.NewStreamableHTTP(
    "https://api.getfloo.com/mcp",
    transport.WithHTTPHeaders(map[string]string{
        "Authorization": "Bearer " + apiKey,
    }),
)
mcpClient := client.NewClient(httpTransport)
```

### Listing and Calling Tools

Once initialized, the client lists the server's tools and calls one by name:

```go
toolsResult, err := mcpClient.ListTools(ctx, mcp.ListToolsRequest{})

callRequest := mcp.CallToolRequest{}
callRequest.Params.Name = "list_orgs"
result, err := mcpClient.CallTool(ctx, callRequest)
```

Swap `list_orgs` for any other Floo tool, for example `list_apps` to see the apps in an organization or `get_logs` to read an app's logs.

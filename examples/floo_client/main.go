package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// Floo is a platform that runs agents' web apps in production: hosting,
// Postgres, sign-in for people and agents, scheduled jobs, file storage,
// secrets, and logs. Its MCP server is remote, so there is nothing to
// install or run locally: this client connects to it directly over
// Streamable HTTP.
//
// Docs: https://getfloo.com/docs/guides/mcp
const flooServerURL = "https://api.getfloo.com/mcp"

func main() {
	// Floo authenticates MCP requests with your Floo API key, sent as a
	// bearer token. The server also supports OAuth; see the oauth_client
	// example for that flow.
	apiKey := os.Getenv("FLOO_KEY")
	if apiKey == "" {
		log.Fatal("FLOO_KEY is not set: export your Floo API key first (see README.md)")
	}

	// Create the Streamable HTTP transport with the Authorization header.
	httpTransport, err := transport.NewStreamableHTTP(
		flooServerURL,
		transport.WithHTTPHeaders(map[string]string{
			"Authorization": "Bearer " + apiKey,
		}),
	)
	if err != nil {
		log.Fatalf("Failed to create HTTP transport: %v", err)
	}

	// Create the client
	mcpClient := client.NewClient(httpTransport)
	defer mcpClient.Close()

	// Create a context with timeout
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Start the client
	if err := mcpClient.Start(ctx); err != nil {
		log.Fatalf("Failed to start client: %v", err)
	}

	// Initialize the MCP session
	initRequest := mcp.InitializeRequest{}
	initRequest.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initRequest.Params.ClientInfo = mcp.Implementation{
		Name:    "floo-client",
		Version: "1.0.0",
	}
	initRequest.Params.Capabilities = mcp.ClientCapabilities{}

	serverInfo, err := mcpClient.Initialize(ctx, initRequest)
	if err != nil {
		log.Fatalf("Failed to initialize: %v", err)
	}
	fmt.Printf("Connected to server: %s (version %s)\n\n",
		serverInfo.ServerInfo.Name,
		serverInfo.ServerInfo.Version)

	// List the tools the Floo server exposes (list_orgs, list_apps,
	// create_app, plan_deploy, list_deploys, get_logs, set_env_var, and
	// more: 40 tools in total)
	fmt.Println("Fetching available tools...")
	toolsResult, err := mcpClient.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		log.Fatalf("Failed to list tools: %v", err)
	}
	fmt.Printf("Server has %d tools available\n", len(toolsResult.Tools))
	for i, tool := range toolsResult.Tools {
		fmt.Printf("  %d. %s - %s\n", i+1, tool.Name, tool.Description)
	}
	fmt.Println()

	// Call a read-only tool: list the organizations the API key can access.
	// Swap in any other Floo tool here, for example list_apps to see the
	// apps in an organization, or get_logs to read an app's logs.
	fmt.Println("Calling list_orgs...")
	callRequest := mcp.CallToolRequest{}
	callRequest.Params.Name = "list_orgs"

	result, err := mcpClient.CallTool(ctx, callRequest)
	if err != nil {
		log.Fatalf("Failed to call list_orgs: %v", err)
	}
	if result.IsError {
		log.Fatalf("list_orgs returned an error: %v", result.Content)
	}
	for _, content := range result.Content {
		if textContent, ok := content.(mcp.TextContent); ok {
			fmt.Println(textContent.Text)
		}
	}
}

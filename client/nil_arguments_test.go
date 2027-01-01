package client

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCallToolWithNilArguments(t *testing.T) {
	type input struct {
		Name string `json:"name,omitempty"`
	}
	var nilMap map[string]any
	var nilStruct *input

	srv := server.NewMCPServer("test", "1.0.0", server.WithInputSchemaValidation())
	srv.AddTool(mcp.NewTool("status", mcp.WithString("name")),
		func(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("status of " + request.GetString("name", "all")), nil
		})
	httpServer := httptest.NewServer(server.NewStreamableHTTPServer(srv))
	t.Cleanup(httpServer.Close)

	inProcess, err := NewInProcessClient(srv)
	require.NoError(t, err)
	streamable, err := NewStreamableHttpClient(httpServer.URL)
	require.NoError(t, err)

	tests := []struct {
		name      string
		arguments any
		want      string
	}{
		{name: "nil map", arguments: nilMap, want: "status of all"},
		{name: "nil pointer", arguments: nilStruct, want: "status of all"},
		{name: "nil raw message", arguments: json.RawMessage(nil), want: "status of all"},
		{name: "no arguments", want: "status of all"},
		{name: "empty map", arguments: map[string]any{}, want: "status of all"},
		{name: "map", arguments: map[string]any{"name": "db"}, want: "status of db"},
		{name: "pointer", arguments: &input{Name: "db"}, want: "status of db"},
	}
	for transportName, c := range map[string]*Client{"in-process": inProcess, "streamable HTTP": streamable} {
		t.Cleanup(func() { _ = c.Close() })
		require.NoError(t, c.Start(t.Context()))
		_, err := c.Initialize(t.Context(), mcp.InitializeRequest{})
		require.NoError(t, err)
		for _, tt := range tests {
			t.Run(transportName+"/"+tt.name, func(t *testing.T) {
				result, err := c.CallTool(t.Context(), mcp.CallToolRequest{
					Params: mcp.CallToolParams{Name: "status", Arguments: tt.arguments},
				})
				require.NoError(t, err)
				require.Len(t, result.Content, 1)
				assert.Equal(t, tt.want, result.Content[0].(mcp.TextContent).Text)
				assert.False(t, result.IsError)
			})
		}
	}
}

package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

// A null id must be rejected over Streamable HTTP too: the shortcuts for
// posted responses would otherwise accept the message with an empty 202.
func TestStreamableHTTP_RejectsNullIDOnNonResponse(t *testing.T) {
	mcpServer := NewMCPServer("test", "1.0.0", WithToolCapabilities(true))
	called := false
	mcpServer.AddTool(mcp.NewTool("work"), func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		called = true
		return mcp.NewToolResultText("ran"), nil
	})
	server := NewTestStreamableHTTPServer(mcpServer)
	defer server.Close()

	for name, body := range map[string]string{
		"empty method":                   `{"jsonrpc":"2.0","id":null,"method":""}`,
		"empty method with null result":  `{"jsonrpc":"2.0","id":null,"method":"","result":null}`,
		"empty method with empty result": `{"jsonrpc":"2.0","id":null,"method":"","result":{}}`,
		"no method, result or error":     `{"jsonrpc":"2.0","id":null}`,
		"tools/call": `{"jsonrpc":"2.0","id":null,"method":"tools/call",` +
			`"params":{"name":"work","arguments":{}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := postJSON(server.URL, json.RawMessage(body))
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()

			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
			var errResp mcp.JSONRPCError
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&errResp))
			assert.Equal(t, mcp.INVALID_REQUEST, errResp.Error.Code)
			assert.True(t, errResp.ID.IsNil())
		})
	}
	assert.False(t, called, "a request with a null id must not reach its handler")
}

func TestStreamableHTTP_NullIDResponsesAreNotRejected(t *testing.T) {
	server := NewTestStreamableHTTPServer(NewMCPServer("test", "1.0.0"))
	defer server.Close()

	for name, body := range map[string]string{
		"error":        `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error"}}`,
		"empty result": `{"jsonrpc":"2.0","id":null,"result":{}}`,
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := postJSON(server.URL, json.RawMessage(body))
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()

			got, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.NotContains(t, string(got), "Invalid request id")
		})
	}
}

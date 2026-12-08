package server

import (
	"context"
	"encoding/json"
	"fmt"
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

// The null-id check must leave responses alone: a response with a null id is
// handled exactly like the same response with a numeric id.
func TestStreamableHTTP_NullIDResponsesAreNotRejected(t *testing.T) {
	server := NewTestStreamableHTTPServer(NewMCPServer("test", "1.0.0"))
	defer server.Close()

	post := func(t *testing.T, body string) (int, string) {
		t.Helper()
		resp, err := postJSON(server.URL, json.RawMessage(body))
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(got)
	}

	t.Run("empty result is accepted", func(t *testing.T) {
		status, body := post(t, `{"jsonrpc":"2.0","id":null,"result":{}}`)
		assert.Equal(t, http.StatusAccepted, status)
		assert.Empty(t, body)
	})

	t.Run("error takes the same path as with a numeric id", func(t *testing.T) {
		const response = `{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"failed"}}`
		status, body := post(t, fmt.Sprintf(response, "null"))
		wantStatus, wantBody := post(t, fmt.Sprintf(response, "1"))
		assert.Equal(t, wantStatus, status)
		assert.Equal(t, wantBody, body)
	})
}

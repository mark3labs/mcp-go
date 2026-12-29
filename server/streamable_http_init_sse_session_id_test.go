package server

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestStreamableHTTP_InitializeUpgradedToSSEIncludesSessionID verifies that an
// initialize response upgraded to SSE includes a session ID accepted on the
// subsequent notifications/initialized request.
func TestStreamableHTTP_InitializeUpgradedToSSEIncludesSessionID(t *testing.T) {
	tests := []struct {
		name string
		opts []StreamableHTTPOption
	}{
		{
			name: "default session manager",
		},
		{
			name: "stateful with resumable event store",
			opts: []StreamableHTTPOption{
				WithStateful(true),
				WithEventStore(NewInMemoryEventStore()),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mcpServer *MCPServer
			hooks := &Hooks{}
			hooks.AddAfterInitialize(func(ctx context.Context, _ any, _ *mcp.InitializeRequest, _ *mcp.InitializeResult) {
				_ = mcpServer.SendNotificationToClient(ctx, "notifications/message", map[string]any{
					"level": "info",
					"data":  "welcome",
				})
			})
			mcpServer = NewMCPServer("test", "1.0.0", WithHooks(hooks))
			handler := NewStreamableHTTPServer(mcpServer, tt.opts...)

			initBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test-client","version":"1.0.0"}}}`)
			initReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(initBody))
			initReq.Header.Set("Content-Type", "application/json")
			initReq.Header.Set("Accept", "application/json, text/event-stream")

			initRec := httptest.NewRecorder()
			handler.ServeHTTP(initRec, initReq)
			initResp := initRec.Result()
			defer initResp.Body.Close()

			require.Equal(t, http.StatusOK, initResp.StatusCode)
			require.Equal(t, "text/event-stream", initResp.Header.Get("Content-Type"))
			assert.Contains(t, initRec.Body.String(), "notifications/message")

			sessionID := initResp.Header.Get(HeaderKeySessionID)
			require.NotEmpty(t, sessionID, "SSE response to initialize must include %s header", HeaderKeySessionID)

			// Verify a follow-up notifications/initialized with the returned session ID succeeds.
			notifBody := []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
			notifReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(notifBody))
			notifReq.Header.Set("Content-Type", "application/json")
			notifReq.Header.Set("Accept", "application/json, text/event-stream")
			notifReq.Header.Set(HeaderKeySessionID, sessionID)

			notifRec := httptest.NewRecorder()
			handler.ServeHTTP(notifRec, notifReq)
			notifResp := notifRec.Result()
			defer notifResp.Body.Close()

			assert.Equal(t, http.StatusAccepted, notifResp.StatusCode)
		})
	}
}

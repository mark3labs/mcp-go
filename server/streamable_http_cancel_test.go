package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

// postCancelTestMessage POSTs one JSON-RPC message with the headers of its
// protocol era: a 2026-07-28 message carries the per-request _meta and the
// routing headers, a 2025-11-25 one the session ID, if any.
func postCancelTestMessage(t *testing.T, url string, modern bool, sessionID string, message map[string]any) *http.Response {
	t.Helper()
	method := message["method"].(string)
	params, _ := message["params"].(map[string]any)
	if modern {
		params["_meta"] = modernMeta()
	}
	body, err := json.Marshal(message)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if modern {
		req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
		req.Header.Set(mcp.HeaderMethod, method)
		if name, ok := params["name"].(string); ok {
			req.Header.Set(mcp.HeaderName, name)
		}
	} else {
		req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20251125)
		if sessionID != "" {
			req.Header.Set(HeaderKeySessionID, sessionID)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// A notifications/cancelled cancels a request of its sender's session only.
// A POST without a session ID (a stateless server, or any 2026-07-28 request)
// is a session of its own: another client's notification naming the same
// request ID must not reach it.
func TestStreamableHTTP_CancellationStaysWithItsSender(t *testing.T) {
	tests := []struct {
		name    string
		opts    []StreamableHTTPOption
		modern  bool
		session func(t *testing.T, url string) (caller, canceller string)
		cancels bool
	}{
		{
			name:   "2026-07-28 requests",
			modern: true,
		},
		{
			name: "stateless 2025-11-25 requests",
			opts: []StreamableHTTPOption{WithStateLess(true)},
		},
		{
			name: "another 2025-11-25 session",
			session: func(t *testing.T, url string) (string, string) {
				return establishLegacySession(t, url), establishLegacySession(t, url)
			},
		},
		{
			name: "the same 2025-11-25 session",
			session: func(t *testing.T, url string) (string, string) {
				id := establishLegacySession(t, url)
				return id, id
			},
			cancels: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()

			s := NewMCPServer("test", "1.0.0", WithToolCapabilities(true))
			started := make(chan context.Context, 1)
			release := make(chan struct{})
			s.AddTool(mcp.NewTool("slow"), func(requestCtx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				started <- requestCtx
				select {
				case <-requestCtx.Done():
					return nil, requestCtx.Err()
				case <-release:
					return mcp.NewToolResultText("finished"), nil
				}
			})
			httpServer := httptest.NewServer(NewStreamableHTTPServer(s, tt.opts...))
			done := make(chan struct{})
			defer httpServer.Close()
			// After the forced close releases any in-flight handler, wait for the caller
			// goroutine to finish so it never outlives the server. It signals done on
			// every exit, including a require failure inside the helper.
			defer func() {
				select {
				case <-done:
				case <-ctx.Done():
				}
			}()
			// Close active client connections first so a failed assertion below does not
			// block teardown on the in-flight handler.
			defer httpServer.CloseClientConnections()

			var caller, canceller string
			if tt.session != nil {
				caller, canceller = tt.session(t, httpServer.URL)
			}

			answered := make(chan string, 1)
			go func() {
				defer close(done)
				resp := postCancelTestMessage(t, httpServer.URL, tt.modern, caller, map[string]any{
					"jsonrpc": "2.0", "id": 7, "method": "tools/call",
					"params": map[string]any{"name": "slow", "arguments": map[string]any{}},
				})
				body, _ := io.ReadAll(resp.Body)
				answered <- string(body)
			}()
			var requestCtx context.Context
			select {
			case requestCtx = <-started:
			case <-ctx.Done():
				t.Fatal("tool call did not start")
			}

			resp := postCancelTestMessage(t, httpServer.URL, tt.modern, canceller, map[string]any{
				"jsonrpc": "2.0", "method": "notifications/cancelled",
				"params": map[string]any{"requestId": 7},
			})
			require.Equal(t, http.StatusAccepted, resp.StatusCode)

			// The notification has been handled once it is accepted.
			if tt.cancels {
				require.ErrorIs(t, requestCtx.Err(), context.Canceled)
				// Let the caller POST complete before the deferred forced close, so a
				// correct cancellation does not fail its request in the helper. done is
				// closed on every goroutine exit, so this never blocks on a require failure.
				select {
				case <-done:
				case <-ctx.Done():
					t.Fatal("cancelled tool call did not finish")
				}
				return
			}
			require.NoError(t, requestCtx.Err(), "another sender's notification cancelled the request")
			close(release)
			select {
			case body := <-answered:
				require.Contains(t, body, "finished")
			case <-ctx.Done():
				t.Fatal("tool call was not answered")
			}
		})
	}
}

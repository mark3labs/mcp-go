package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestSSEServerCancelsInFlightHandlersWhenSessionEnds(t *testing.T) {
	tests := []struct {
		name string
		end  func(t *testing.T, sseServer *SSEServer, disconnect context.CancelFunc)
	}{
		{
			name: "client disconnect",
			end: func(_ *testing.T, _ *SSEServer, disconnect context.CancelFunc) {
				disconnect()
			},
		},
		{
			name: "CloseSessions",
			end: func(_ *testing.T, sseServer *SSEServer, _ context.CancelFunc) {
				sseServer.CloseSessions()
			},
		},
		{
			name: "Shutdown",
			end: func(t *testing.T, sseServer *SSEServer, _ context.CancelFunc) {
				require.NoError(t, sseServer.Shutdown(t.Context()))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			started := make(chan struct{})
			cancelled := make(chan struct{})
			mcpServer := NewMCPServer("test", "1.0.0", WithToolCapabilities(false))
			mcpServer.AddTool(mcp.NewTool("wait"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				close(started)
				select {
				case <-ctx.Done():
					close(cancelled)
				case <-t.Context().Done():
				}
				return mcp.NewToolResultText("done"), nil
			})
			sseServer := NewSSEServer(mcpServer, WithHTTPServer(&http.Server{}))

			getCtx, disconnect := context.WithCancel(t.Context())
			defer disconnect()
			getDone := make(chan struct{})
			go func() {
				defer close(getDone)
				req := httptest.NewRequest(http.MethodGet, "/sse", nil).WithContext(getCtx)
				sseServer.ServeHTTP(httptest.NewRecorder(), req)
			}()

			var session *sseSession
			require.Eventually(t, func() bool {
				sseServer.sessions.Range(func(_, value any) bool {
					session, _ = value.(*sseSession)
					return false
				})
				return session != nil
			}, 2*time.Second, 10*time.Millisecond, "SSE session was not registered")
			session.Initialize()

			req := httptest.NewRequest(
				http.MethodPost,
				"/message?sessionId="+session.sessionID,
				strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait","arguments":{}}}`),
			)
			rec := httptest.NewRecorder()
			sseServer.ServeHTTP(rec, req)
			require.Equal(t, http.StatusAccepted, rec.Code)
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("tool did not start")
			}

			tt.end(t, sseServer, disconnect)

			select {
			case <-cancelled:
			case <-time.After(2 * time.Second):
				t.Fatal("the tool's context was not cancelled when its session ended")
			}
			select {
			case <-getDone:
			case <-time.After(2 * time.Second):
				t.Fatal("SSE stream did not end")
			}
		})
	}
}

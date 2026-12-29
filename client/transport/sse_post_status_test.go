package transport

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestSSE_PostStatus(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		accepted bool
	}{
		{name: "ok", status: http.StatusOK, accepted: true},
		{name: "accepted", status: http.StatusAccepted, accepted: true},
		{name: "no content", status: http.StatusNoContent, accepted: true},
		{name: "not modified", status: http.StatusNotModified},
		{name: "bad request", status: http.StatusBadRequest},
		{name: "server error", status: http.StatusInternalServerError},
	}

	for _, tt := range tests {
		// Servers may answer the POST before or after they send the response
		// on the stream.
		for _, responseFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, response first %t", tt.name, responseFirst), func(t *testing.T) {
				trans := startSSEWithPostStatus(t, tt.status, tt.accepted, responseFirst)

				err := trans.SendNotification(t.Context(), mcp.JSONRPCNotification{
					JSONRPC:      mcp.JSONRPC_VERSION,
					Notification: mcp.Notification{Method: "notifications/initialized"},
				})
				if tt.accepted {
					assert.NoError(t, err)
				} else {
					assert.ErrorContains(t, err, fmt.Sprintf("status %d", tt.status))
				}

				response, err := trans.SendRequest(t.Context(), JSONRPCRequest{
					JSONRPC: mcp.JSONRPC_VERSION,
					ID:      mcp.NewRequestId(int64(1)),
					Method:  "tools/call",
				})
				if !tt.accepted {
					require.ErrorContains(t, err, fmt.Sprintf("status %d", tt.status))
					return
				}
				require.NoError(t, err)
				assert.JSONEq(t, `{"answer":42}`, string(response.Result))
			})
		}
	}
}

// startSSEWithPostStatus connects a transport to a legacy SSE server that
// answers every POST with status and, if respond is set, sends the response to
// a request on the stream.
func startSSEWithPostStatus(t *testing.T, status int, respond, responseFirst bool) *SSE {
	t.Helper()

	messages := make(chan string, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: endpoint\ndata: /message\n\n")
		_ = http.NewResponseController(w).Flush()
		for {
			select {
			case message := <-messages:
				fmt.Fprintf(w, "event: message\ndata: %s\n\n", message)
				_ = http.NewResponseController(w).Flush()
			case <-r.Context().Done():
				return
			}
		}
	})
	var pending sync.WaitGroup
	mux.HandleFunc("/message", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID json.RawMessage `json:"id"`
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		if respond && request.ID != nil {
			message := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"answer":42}}`, request.ID)
			if responseFirst {
				messages <- message
			} else {
				pending.Go(func() {
					time.Sleep(20 * time.Millisecond)
					messages <- message
				})
			}
		}
		w.WriteHeader(status)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(func() {
		pending.Wait()
		server.Close()
	})

	trans, err := NewSSE(server.URL, WithResponseTimeout(5*time.Second))
	require.NoError(t, err)
	t.Cleanup(func() { _ = trans.Close() })
	require.NoError(t, trans.Start(t.Context()))
	return trans
}

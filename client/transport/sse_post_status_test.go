package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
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
		{name: "created", status: http.StatusCreated},
		{name: "reset content", status: http.StatusResetContent},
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

func TestSSE_NoContentWithoutResponse(t *testing.T) {
	trans := startSSEWithPostStatus(t, http.StatusNoContent, false, false, WithResponseTimeout(50*time.Millisecond))

	_, err := trans.SendRequest(t.Context(), JSONRPCRequest{
		JSONRPC: mcp.JSONRPC_VERSION,
		ID:      mcp.NewRequestId(int64(1)),
		Method:  "tools/call",
	})
	require.ErrorContains(t, err, "timeout waiting for SSE response")
}

// A response that arrived before the stream ended is returned even if the
// POST's body then fails to read.
func TestSSE_DeliveredResponseSurvivesBodyReadError(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusAccepted, http.StatusNoContent} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			posted := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "event: endpoint\ndata: /message\n\n")
				_ = http.NewResponseController(w).Flush()
				select {
				case <-posted:
					fmt.Fprint(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"answer\":42}}\n\n")
				case <-r.Context().Done():
				}
			}))
			t.Cleanup(server.Close)

			base := server.Client().Transport
			httpClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost {
					return base.RoundTrip(r)
				}
				close(posted)
				return &http.Response{StatusCode: status, Body: bodyFailingOnCancel{r.Context()}, Request: r}, nil
			})}

			trans, err := NewSSE(server.URL, WithHTTPClient(httpClient))
			require.NoError(t, err)
			t.Cleanup(func() { _ = trans.Close() })
			require.NoError(t, trans.Start(t.Context()))

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			response, err := trans.SendRequest(ctx, JSONRPCRequest{
				JSONRPC: mcp.JSONRPC_VERSION,
				ID:      mcp.NewRequestId(int64(1)),
				Method:  "tools/call",
			})
			require.NoError(t, err)
			assert.JSONEq(t, `{"answer":42}`, string(response.Result))
		})
	}
}

// bodyFailingOnCancel is a response body whose read fails once ctx ends.
type bodyFailingOnCancel struct{ ctx context.Context }

// Read blocks until the context ends and returns its error.
func (b bodyFailingOnCancel) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

// Close does nothing.
func (b bodyFailingOnCancel) Close() error { return nil }

// startSSEWithPostStatus connects a transport to a legacy SSE server that
// answers every POST with status and, if respond is set, sends the response to
// a request on the stream. With responseFirst, the POST is answered only after
// the transport has received that response.
func startSSEWithPostStatus(t *testing.T, status int, respond, responseFirst bool, options ...ClientOption) *SSE {
	t.Helper()

	var client atomic.Pointer[SSE]
	// The transport registers a request before it sends the POST and removes
	// it when the response arrives.
	received := func() bool {
		trans := client.Load()
		trans.mu.RLock()
		defer trans.mu.RUnlock()
		return len(trans.responses) == 0
	}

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
				assert.Eventually(t, received, 5*time.Second, time.Millisecond)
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

	trans, err := NewSSE(server.URL, append([]ClientOption{WithResponseTimeout(5 * time.Second)}, options...)...)
	require.NoError(t, err)
	client.Store(trans)
	t.Cleanup(func() { _ = trans.Close() })
	require.NoError(t, trans.Start(t.Context()))
	return trans
}

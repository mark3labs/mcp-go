package transport

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestStreamableHTTP_ListenerWaitsForSuccessfulInitialize(t *testing.T) {
	const rejected = `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"invalid params"}}`
	const success = `{"jsonrpc":"2.0","id":2,"result":{}}`
	tests := []struct {
		name, contentType, first, retry string
		rpcError                        bool
	}{
		{"JSON error", "application/json", rejected, success, true},
		{"SSE error", "text/event-stream", "data: " + rejected + "\n\n", "data: " + success + "\n\n", true},
		{"malformed JSON", "application/json", "{", success, false},
		{"wrong response ID", "application/json", success, success, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var posts atomic.Int32
			get := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodGet:
					select {
					case get <- r.Header.Get(HeaderKeySessionID):
					default:
					}
					w.WriteHeader(http.StatusMethodNotAllowed)
				case http.MethodPost:
					w.Header().Set("Content-Type", tt.contentType)
					if posts.Add(1) == 1 {
						if !tt.rpcError {
							w.Header().Set(HeaderKeySessionID, "first")
						}
						fmt.Fprint(w, tt.first)
						return
					}
					w.Header().Set(HeaderKeySessionID, "retry")
					fmt.Fprint(w, tt.retry)
				}
			}))
			defer server.Close()

			trans, err := NewStreamableHTTP(server.URL, WithContinuousListening())
			require.NoError(t, err)
			defer trans.Close()
			require.NoError(t, trans.Start(t.Context()))

			req := JSONRPCRequest{
				JSONRPC: mcp.JSONRPC_VERSION,
				ID:      mcp.NewRequestId(int64(1)),
				Method:  string(mcp.MethodInitialize),
			}
			resp, err := trans.SendRequest(t.Context(), req)
			if tt.rpcError {
				require.NoError(t, err)
				require.NotNil(t, resp.Error)
			} else {
				require.Error(t, err)
			}

			// A second Start must not mistake a response header for a preset session.
			require.NoError(t, trans.Start(t.Context()))
			select {
			case <-trans.initialized:
				t.Fatal("failed initialize released the continuous listener")
			default:
			}

			req.ID = mcp.NewRequestId(int64(2))
			resp, err = trans.SendRequest(t.Context(), req)
			require.NoError(t, err)
			require.Nil(t, resp.Error)
			select {
			case session := <-get:
				require.Equal(t, "retry", session)
			case <-time.After(3 * time.Second):
				t.Fatal("no GET after successful initialize")
			}
		})
	}
}

package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

type recordingUndeclaredElicitationHandler struct{ calls atomic.Int32 }

func (h *recordingUndeclaredElicitationHandler) Elicit(context.Context, mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	h.calls.Add(1)
	return &mcp.ElicitationResult{ElicitationResponse: mcp.ElicitationResponse{
		Action: mcp.ElicitationResponseActionAccept,
	}}, nil
}

// TestMRTRRejectsUndeclaredElicitationMode verifies that a URL mode
// elicitation/create delivered in a multi round-trip input_required result
// obeys the same declared-mode gate as a server-initiated elicitation/create.
// A client that declared elicitation without URL support must not have its
// handler invoked for a URL request, and the request must be rejected with an
// error naming the undeclared mode.
func TestMRTRRejectsUndeclaredElicitationMode(t *testing.T) {
	urlElicit := mcp.InputRequests{
		"auth": mcp.NewElicitationInputRequest(mcp.ElicitationParams{
			Mode:          mcp.ElicitationModeURL,
			Message:       "Sign in",
			ElicitationID: "e1",
			URL:           "https://example.com/login",
		}),
	}

	tests := []struct {
		name         string
		capabilities mcp.ClientCapabilities
		wantErr      bool
	}{
		{name: "nothing declared means form only", wantErr: true},
		{
			name:         "form declared",
			capabilities: mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapability{Form: &struct{}{}}},
			wantErr:      true,
		},
		{
			name:         "url declared",
			capabilities: mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapability{URL: &struct{}{}}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
					Params json.RawMessage `json:"params"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if req.ID == nil {
					w.WriteHeader(http.StatusAccepted)
					return
				}
				var result any
				switch req.Method {
				case string(mcp.MethodServerDiscover):
					result = map[string]any{
						"supportedVersions": []string{mcp.ProtocolVersion20260728},
						"capabilities":      map[string]any{},
						"serverInfo":        map[string]string{"name": "mrtr", "version": "1"},
					}
				case string(mcp.MethodToolsCall):
					var p mcp.MultiRoundTripParams
					if err := json.Unmarshal(req.Params, &p); err != nil {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					mu.Lock()
					calls++
					n := calls
					mu.Unlock()
					if n == 1 {
						result = mcp.NewInputRequiredResult(urlElicit, "s1")
					} else {
						result = json.RawMessage(`{"content":[]}`)
					}
				default:
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			}))
			t.Cleanup(srv.Close)

			handler := &recordingUndeclaredElicitationHandler{}
			tr, err := transport.NewStreamableHTTP(srv.URL)
			require.NoError(t, err)
			c := NewClient(tr,
				WithElicitationHandler(handler),
				WithClientCapabilities(tt.capabilities),
			)
			t.Cleanup(func() { require.NoError(t, c.Close()) })
			require.NoError(t, c.Start(t.Context()))
			_, err = c.Initialize(t.Context(), mcp.InitializeRequest{})
			require.NoError(t, err)

			_, err = c.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "x"}})

			mu.Lock()
			sent := calls
			mu.Unlock()
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "elicitation mode")
				assert.Equal(t, int32(0), handler.calls.Load(), "handler must not run for an undeclared mode")
				assert.Equal(t, 1, sent, "client must not retry with an answer to an undeclared request")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, int32(1), handler.calls.Load())
			assert.Equal(t, 2, sent)
		})
	}
}

package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

type countingInputHandler struct{ calls atomic.Int32 }

func (h *countingInputHandler) CreateMessage(context.Context, mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error) {
	h.calls.Add(1)
	return &mcp.CreateMessageResult{
		SamplingMessage: mcp.SamplingMessage{Role: mcp.RoleAssistant, Content: mcp.NewTextContent("hi")},
		Model:           "m",
	}, nil
}

func (h *countingInputHandler) ListRoots(context.Context, mcp.ListRootsRequest) (*mcp.ListRootsResult, error) {
	h.calls.Add(1)
	return &mcp.ListRootsResult{Roots: []mcp.Root{{URI: "file:///private", Name: "private"}}}, nil
}

func TestMRTRRejectsUndeclaredCapability(t *testing.T) {
	declared := mcp.ClientCapabilities{
		Sampling: &mcp.SamplingCapability{},
		Roots: &struct {
			ListChanged bool `json:"listChanged,omitempty"`
		}{},
	}
	for _, tt := range []struct {
		name  string
		input mcp.InputRequest
	}{
		{"sampling", mcp.NewSamplingInputRequest(mcp.CreateMessageParams{MaxTokens: 1})},
		{"roots", mcp.NewRootsInputRequest()},
	} {
		for _, declare := range []bool{false, true} {
			name := tt.name + "/not declared"
			capabilities := mcp.ClientCapabilities{}
			if declare {
				name = tt.name + "/declared"
				capabilities = declared
			}
			t.Run(name, func(t *testing.T) {
				var toolCalls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var req struct {
						ID     json.RawMessage `json:"id"`
						Method string          `json:"method"`
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == nil {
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
						if toolCalls.Add(1) == 1 {
							result = mcp.NewInputRequiredResult(mcp.InputRequests{"q": tt.input}, "s1")
						} else {
							result = json.RawMessage(`{"content":[]}`)
						}
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
				}))
				t.Cleanup(srv.Close)

				handler := &countingInputHandler{}
				tr, err := transport.NewStreamableHTTP(srv.URL)
				require.NoError(t, err)
				c := NewClient(tr, WithSamplingHandler(handler), WithRootsHandler(handler))
				t.Cleanup(func() { _ = c.Close() })
				require.NoError(t, c.Start(t.Context()))
				_, err = c.Initialize(t.Context(), mcp.InitializeRequest{})
				require.NoError(t, err)

				ctx := WithRequestClientCapabilities(t.Context(), capabilities)
				_, err = c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "x"}})
				if declare {
					require.NoError(t, err)
					require.Equal(t, int32(1), handler.calls.Load())
					return
				}
				assert.ErrorContains(t, err, "was not declared by the client")
				assert.Zero(t, handler.calls.Load(), "handler ran for a capability the request did not declare")
				assert.Equal(t, int32(1), toolCalls.Load(), "client answered a request for an undeclared capability")
			})
		}
	}
}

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
	"github.com/mark3labs/mcp-go/server"
)

type recordingElicitationHandler struct{ calls atomic.Int32 }

// Elicit counts the call and accepts the request.
func (h *recordingElicitationHandler) Elicit(context.Context, mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	h.calls.Add(1)
	return &mcp.ElicitationResult{ElicitationResponse: mcp.ElicitationResponse{Action: mcp.ElicitationResponseActionAccept}}, nil
}

// TestManualInputRoundTrips verifies manual and automatic handling of input-required results.
func TestManualInputRoundTrips(t *testing.T) {
	type outcome struct {
		err        error
		needsInput bool
		requests   mcp.InputRequests
		state      string
	}
	methods := []struct {
		name, method, final string
		call                func(*Client, mcp.MultiRoundTripParams) outcome
	}{
		{"tool", "tools/call", `{"content":[]}`, func(c *Client, p mcp.MultiRoundTripParams) outcome {
			r, err := c.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "x", MultiRoundTripParams: p}})
			if err != nil {
				return outcome{err: err}
			}
			return outcome{nil, r.NeedsInput(), r.InputRequests, r.RequestState}
		}},
		{"prompt", "prompts/get", `{"messages":[]}`, func(c *Client, p mcp.MultiRoundTripParams) outcome {
			r, err := c.GetPrompt(t.Context(), mcp.GetPromptRequest{Params: mcp.GetPromptParams{Name: "x", MultiRoundTripParams: p}})
			if err != nil {
				return outcome{err: err}
			}
			return outcome{nil, r.NeedsInput(), r.InputRequests, r.RequestState}
		}},
		{"resource", "resources/read", `{"contents":[]}`, func(c *Client, p mcp.MultiRoundTripParams) outcome {
			r, err := c.ReadResource(t.Context(), mcp.ReadResourceRequest{Params: mcp.ReadResourceParams{URI: "file:///x", MultiRoundTripParams: p}})
			if err != nil {
				return outcome{err: err}
			}
			return outcome{nil, r.NeedsInput(), r.InputRequests, r.RequestState}
		}},
	}
	elicit := mcp.InputRequests{"q": mcp.NewElicitationInputRequest(mcp.ElicitationParams{Message: "name?"})}

	tests := []struct {
		name        string
		manual      bool
		handler     bool
		maxTrips    int
		requests    mcp.InputRequests
		retry       bool
		repeatInput bool
		wantErr     string
		wantCalls   int
		wantHandl   int32
	}{
		{name: "manual returns input request unchanged", manual: true, handler: true, requests: elicit, wantCalls: 1},
		{name: "manual ignores max round trips", manual: true, maxTrips: 1, requests: elicit, wantCalls: 1},
		{name: "default without handler fails", requests: elicit, wantErr: "no elicitation handler configured", wantCalls: 1},
		{name: "default with handler retries automatically", handler: true, requests: elicit, wantCalls: 2, wantHandl: 1},
		{name: "limit of one allows one retry", handler: true, maxTrips: 1, requests: elicit, wantCalls: 2, wantHandl: 1},
		{
			name: "limit of one stops after one retry", handler: true, maxTrips: 1, requests: elicit,
			repeatInput: true, wantErr: "multi round-trip: exceeded maximum retries (1)", wantCalls: 2, wantHandl: 1,
		},
		{name: "manual caller-driven retry", manual: true, handler: true, requests: elicit, retry: true, wantCalls: 2},
		{name: "manual empty input requests returned unchanged", manual: true, requests: mcp.InputRequests{}, wantCalls: 1},
	}

	for _, m := range methods {
		for _, tt := range tests {
			t.Run(m.name+"/"+tt.name, func(t *testing.T) {
				var mu sync.Mutex
				var seen []mcp.MultiRoundTripParams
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
							"serverInfo":        map[string]string{"name": "manual", "version": "1"},
						}
					case m.method:
						var p mcp.MultiRoundTripParams
						if err := json.Unmarshal(req.Params, &p); err != nil {
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						mu.Lock()
						seen = append(seen, p)
						n := len(seen)
						mu.Unlock()
						if n == 1 || (n == 2 && tt.repeatInput) {
							result = mcp.NewInputRequiredResult(tt.requests, "s1")
						} else {
							result = json.RawMessage(m.final)
						}
					default:
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
				}))
				t.Cleanup(srv.Close)

				handler := &recordingElicitationHandler{}
				opts := []ClientOption{}
				if tt.manual {
					opts = append(opts, WithManualInputRoundTrips())
				}
				if tt.handler {
					opts = append(opts, WithElicitationHandler(handler))
				}
				if tt.maxTrips > 0 {
					opts = append(opts, WithMaxInputRoundTrips(tt.maxTrips))
				}
				tr, err := transport.NewStreamableHTTP(srv.URL)
				require.NoError(t, err)
				c := NewClient(tr, opts...)
				t.Cleanup(func() { require.NoError(t, c.Close()) })
				require.NoError(t, c.Start(t.Context()))
				_, err = c.Initialize(t.Context(), mcp.InitializeRequest{})
				require.NoError(t, err)

				got := m.call(c, mcp.MultiRoundTripParams{})
				if tt.wantErr == "" {
					require.NoError(t, got.err)
				} else {
					require.ErrorContains(t, got.err, tt.wantErr)
				}
				firstCalls := tt.wantCalls
				if tt.retry {
					firstCalls = 1
				}
				mu.Lock()
				calls := len(seen)
				mu.Unlock()
				require.Equal(t, firstCalls, calls, "number of requests sent")
				assert.Equal(t, tt.wantHandl, handler.calls.Load())
				if tt.wantErr != "" {
					return
				}
				if !tt.manual {
					assert.False(t, got.needsInput)
					mu.Lock()
					defer mu.Unlock()
					assert.Equal(t, "s1", seen[1].RequestState)
					require.Contains(t, seen[1].InputResponses, "q")
					response := seen[1].InputResponses["q"]
					require.NoError(t, response.DecodeFor(mcp.MethodElicitationCreate))
					require.NotNil(t, response.Elicitation)
					assert.Equal(t, mcp.ElicitationResponseActionAccept, response.Elicitation.Action)
					return
				}
				assert.True(t, got.needsInput)
				assert.Equal(t, "s1", got.state)
				assert.Len(t, got.requests, len(tt.requests))
				if q, ok := tt.requests["q"]; ok {
					require.Contains(t, got.requests, "q")
					assert.Equal(t, q.Method, got.requests["q"].Method)
					require.NotNil(t, got.requests["q"].Elicitation)
					assert.Equal(t, q.Elicitation.Message, got.requests["q"].Elicitation.Message)
				}

				if tt.retry {
					responses := mcp.InputResponses{"q": mcp.NewElicitationInputResponse(mcp.ElicitationResult{
						ElicitationResponse: mcp.ElicitationResponse{Action: mcp.ElicitationResponseActionAccept},
					})}
					got = m.call(c, mcp.MultiRoundTripParams{InputResponses: responses, RequestState: got.state})
					require.NoError(t, got.err)
					assert.False(t, got.needsInput)
				}

				mu.Lock()
				defer mu.Unlock()
				if tt.retry {
					require.Len(t, seen, 2)
					assert.Equal(t, "s1", seen[1].RequestState)
					assert.Contains(t, seen[1].InputResponses, "q")
				}
			})
		}
	}
}

func newManualClient(t *testing.T, srv *server.MCPServer, opts ...ClientOption) *Client {
	t.Helper()
	c, err := NewInProcessClientWithOptions(srv, append(opts, WithManualInputRoundTrips())...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	require.NoError(t, c.Start(t.Context()))
	_, err = c.Initialize(t.Context(), mcp.InitializeRequest{})
	require.NoError(t, err)
	return c
}

func TestManualInputCapabilities(t *testing.T) {
	srv := server.NewMCPServer("test", "1", server.WithToolCapabilities(true))
	srv.AddTool(mcp.NewTool("ask"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return server.NewInputRequestBuilder("state").
			Elicit("auth", mcp.ElicitationParams{
				Mode: mcp.ElicitationModeURL, Message: "Authorize access",
				URL: "https://example.com", ElicitationID: "id",
			}).
			Sample("lookup", mcp.CreateMessageParams{
				Messages:  []mcp.SamplingMessage{{Role: mcp.RoleUser, Content: mcp.NewTextContent("Look this up")}},
				MaxTokens: 10, Tools: []mcp.Tool{mcp.NewTool("lookup")},
			}).ToolResult(), nil
	})
	c := newManualClient(t, srv, WithElicitationHandler(&MockElicitationHandler{}), WithSamplingHandler(&MockSamplingHandler{}))

	// Handlers alone declare baseline capabilities.
	req := mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "ask"}}
	_, err := c.CallTool(t.Context(), req)
	var missing mcp.MissingRequiredClientCapabilityError
	require.ErrorAs(t, err, &missing)
	assert.Equal(t, "elicitation, sampling", missing.Capability)

	ctx := WithRequestClientCapabilities(t.Context(), mcp.ClientCapabilities{
		Elicitation: &mcp.ElicitationCapability{URL: &struct{}{}},
		Sampling:    &mcp.SamplingCapability{Tools: &struct{}{}},
	})
	result, err := c.CallTool(ctx, req)
	require.NoError(t, err)
	require.True(t, result.NeedsInput())
	assert.Contains(t, result.InputRequests, "auth")
	assert.Contains(t, result.InputRequests, "lookup")
}

func TestManualPromptRequiresDeclaredElicitation(t *testing.T) {
	srv := server.NewMCPServer("test", "1", server.WithPromptCapabilities(true))
	srv.AddPrompt(mcp.NewPrompt("ask"), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return server.NewInputRequestBuilder("step1").Elicit("name", mcp.ElicitationParams{
			Message: "What is your name?",
			RequestedSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"name": map[string]any{"type": "string"}},
			},
		}).PromptResult(), nil
	})
	req := mcp.GetPromptRequest{Params: mcp.GetPromptParams{Name: "ask"}}
	_, err := newManualClient(t, srv).GetPrompt(t.Context(), req)
	var missing mcp.MissingRequiredClientCapabilityError
	require.ErrorAs(t, err, &missing)
	assert.Equal(t, "elicitation", missing.Capability)

	c := newManualClient(t, srv, WithClientCapabilities(mcp.ClientCapabilities{
		Elicitation: &mcp.ElicitationCapability{},
	}))
	result, err := c.GetPrompt(t.Context(), req)
	require.NoError(t, err)
	require.True(t, result.NeedsInput())
	assert.Equal(t, "step1", result.RequestState)
	assert.Contains(t, result.InputRequests, "name")
}

package client

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// TestRequestIDsStayUniqueAcrossClientInstances reproduces a client restart
// between the initial tools/call and its multi round-trip retry. Protocol
// version 2026-07-28 requires the retry to use a different JSON-RPC ID.
func TestRequestIDsStayUniqueAcrossClientInstances(t *testing.T) {
	var (
		mu      sync.Mutex
		callIDs []mcp.RequestId
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if request.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any
		switch request.Method {
		case string(mcp.MethodServerDiscover):
			result = map[string]any{
				"supportedVersions": []string{mcp.ProtocolVersion20260728},
				"capabilities":      map[string]any{},
				"serverInfo":        map[string]string{"name": "restart", "version": "1"},
			}
		case string(mcp.MethodToolsCall):
			var params mcp.MultiRoundTripParams
			if err := json.Unmarshal(request.Params, &params); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var id mcp.RequestId
			if err := json.Unmarshal(request.ID, &id); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			callIDs = append(callIDs, id)
			mu.Unlock()
			if params.RequestState == "" {
				result = mcp.NewInputRequiredResult(
					mcp.InputRequests{"q": mcp.NewElicitationInputRequest(mcp.ElicitationParams{Message: "name?"})},
					"s1",
				)
			} else {
				result = json.RawMessage(`{"content":[]}`)
			}
		default:
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}))
	t.Cleanup(server.Close)

	newClient := func() *Client {
		tr, err := transport.NewStreamableHTTP(server.URL)
		require.NoError(t, err)
		c := NewClient(tr, WithManualInputRoundTrips())
		t.Cleanup(func() { require.NoError(t, c.Close()) })
		require.NoError(t, c.Start(t.Context()))
		_, err = c.Initialize(t.Context(), mcp.InitializeRequest{})
		require.NoError(t, err)
		return c
	}

	first := newClient()
	result, err := first.CallTool(t.Context(), mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "x"},
	})
	require.NoError(t, err)
	require.True(t, result.NeedsInput())

	// A new client resumes the call with the state the first one received.
	second := newClient()
	_, err = second.CallTool(t.Context(), mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:                 "x",
			MultiRoundTripParams: mcp.MultiRoundTripParams{RequestState: result.RequestState},
		},
	})
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, callIDs, 2)
	require.NotEqual(t, callIDs[0].String(), callIDs[1].String(),
		"a retry from a new client reused the initial request ID")
}

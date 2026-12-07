package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// TestRequestIDGeneratorAcrossClients verifies that a caller-supplied
// generator keeps request IDs unique across client instances on the wire.
func TestRequestIDGeneratorAcrossClients(t *testing.T) {
	var (
		mu  sync.Mutex
		ids []mcp.RequestId
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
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
				"serverInfo":        map[string]string{"name": "generator", "version": "1"},
			}
		case string(mcp.MethodToolsList):
			var id mcp.RequestId
			if err := json.Unmarshal(request.ID, &id); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			ids = append(ids, id)
			mu.Unlock()
			result = map[string]any{"tools": []any{}}
		default:
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}))
	t.Cleanup(server.Close)

	var next atomic.Int64
	generator := func() string {
		return fmt.Sprintf("request-%d", next.Add(1))
	}
	newClient := func() *client.Client {
		tr, err := transport.NewStreamableHTTP(server.URL)
		require.NoError(t, err)
		c := client.NewClient(tr, client.WithRequestIDGenerator(generator))
		t.Cleanup(func() { require.NoError(t, c.Close()) })
		require.NoError(t, c.Start(t.Context()))
		_, err = c.Initialize(t.Context(), mcp.InitializeRequest{})
		require.NoError(t, err)
		return c
	}

	for range 2 {
		c := newClient()
		_, err := c.ListTools(t.Context(), mcp.ListToolsRequest{})
		require.NoError(t, err)
	}

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, ids, 2)
	for _, id := range ids {
		_, isString := id.Value().(string)
		require.True(t, isString, "generated request ID is not a string: %v", id.Value())
	}
	require.NotEqual(t, ids[0].String(), ids[1].String())
}

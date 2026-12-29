package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestModernResultDecorationDoesNotMutateCachedToolResult(t *testing.T) {
	tests := []struct {
		name string
		meta *mcp.Meta
	}{
		{name: "no metadata"},
		{name: "empty metadata", meta: &mcp.Meta{}},
		{
			name: "custom metadata",
			meta: mcp.NewMetaFromMap(map[string]any{
				"custom":        "retained",
				"progressToken": "progress",
			}),
		},
	}

	req, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": mcp.MethodToolsCall,
		"params": map[string]any{"name": "cached", "_meta": modernMeta()},
	})
	require.NoError(t, err)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cached := mcp.NewToolResultText("cached")
			cached.Meta = tt.meta
			original, err := json.Marshal(cached)
			require.NoError(t, err)

			for _, name := range []string{"first-server", "second-server"} {
				s := NewMCPServer(name, "1.0.0")
				s.AddTool(mcp.NewTool("cached"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return cached, nil
				})

				resp, ok := s.HandleMessage(t.Context(), req).(mcp.JSONRPCResponse)
				require.True(t, ok)
				require.IsType(t, cached, resp.Result)
				raw, err := json.Marshal(resp)
				require.NoError(t, err)
				var wire struct {
					Result mcp.CallToolResult `json:"result"`
				}
				require.NoError(t, json.Unmarshal(raw, &wire))
				assert.Equal(t, mcp.ResultTypeComplete, wire.Result.ResultType)
				info := wire.Result.Meta.ServerInfo()
				require.NotNil(t, info)
				assert.Equal(t, name, info.Name)
				assert.Equal(t, cached.Content, wire.Result.Content)
				assert.Equal(t, tt.meta.GetMetaField("custom"), wire.Result.Meta.GetMetaField("custom"))
				if tt.meta != nil {
					assert.Equal(t, tt.meta.ProgressToken, wire.Result.Meta.ProgressToken)
				}

				after, err := json.Marshal(cached)
				require.NoError(t, err)
				assert.Equal(t, string(original), string(after), "cached result changed")

				legacy := s.HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cached"}}`))
				legacyRaw, err := json.Marshal(legacy)
				require.NoError(t, err)
				var legacyWire struct {
					Result json.RawMessage `json:"result"`
				}
				require.NoError(t, json.Unmarshal(legacyRaw, &legacyWire))
				assert.Equal(t, string(original), string(legacyWire.Result), "legacy result changed")
			}
		})
	}
}

func TestModernResultDecorationDoesNotMutateSharedListMetadata(t *testing.T) {
	meta := mcp.NewMetaFromMap(map[string]any{"custom": "retained"})
	hooks := &Hooks{}
	hooks.AddAfterListTools(func(_ context.Context, _ any, _ *mcp.ListToolsRequest, result *mcp.ListToolsResult) {
		result.Meta = meta
	})
	s := NewMCPServer("test-server", "1.0.0", WithHooks(hooks), WithToolCapabilities(false), WithCacheHints(1000, mcp.CacheScopePublic))
	req, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": mcp.MethodToolsList,
		"params": map[string]any{"_meta": modernMeta()},
	})
	require.NoError(t, err)

	resp, ok := s.HandleMessage(t.Context(), req).(mcp.JSONRPCResponse)
	require.True(t, ok)
	result, ok := resp.Result.(mcp.ListToolsResult)
	require.True(t, ok)
	assert.Equal(t, mcp.ResultTypeComplete, result.ResultType)
	require.NotNil(t, result.Meta.ServerInfo())
	assert.Equal(t, "test-server", result.Meta.ServerInfo().Name)
	assert.Equal(t, "retained", result.Meta.GetMetaField("custom"))
	assert.Equal(t, map[string]any{"custom": "retained"}, meta.AdditionalFields)
	ttl, ok := result.TTL()
	require.True(t, ok)
	assert.Equal(t, int64(1000), ttl)
	assert.Equal(t, mcp.CacheScopePublic, result.CacheScope)
}

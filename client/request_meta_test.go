package client

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

// TestCallToolPreservesRequestMetaNumbers verifies that CallTool preserves
// numeric precision in outbound request metadata across protocol versions.
func TestCallToolPreservesRequestMetaNumbers(t *testing.T) {
	tests := []struct {
		name    string
		version string
	}{
		{"per-request metadata", mcp.ProtocolVersion20260728},
		{"legacy", mcp.ProtocolVersion20251125},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := &initialRoundTripTransport{result: json.RawMessage(`{"content":[]}`)}
			c := NewClient(tr)
			c.protocolVersion = tt.version
			c.initialized.Store(true)

			const extension = `{"ids":[18446744073709551615],"ratio":0.1234567890123456789}`
			meta := &mcp.Meta{
				ProgressToken: int64(9007199254740993),
				AdditionalFields: map[string]any{
					"example.com/data": json.RawMessage(extension),
				},
			}
			_, err := c.CallTool(t.Context(), mcp.CallToolRequest{
				Params: mcp.CallToolParams{Name: "lookup", Meta: meta},
			})
			require.NoError(t, err)

			var sent struct {
				Meta map[string]json.RawMessage `json:"_meta"`
			}
			require.NoError(t, json.Unmarshal(tr.params, &sent))
			assert.Equal(t, "9007199254740993", string(sent.Meta["progressToken"]))
			assert.Equal(t, extension, string(sent.Meta["example.com/data"]))
			if tt.version == mcp.ProtocolVersion20260728 {
				assert.Equal(t, `"2026-07-28"`, string(sent.Meta[mcp.MetaKeyProtocolVersion]))
				assert.Contains(t, sent.Meta, mcp.MetaKeyClientCapabilities)
			} else {
				assert.NotContains(t, sent.Meta, mcp.MetaKeyProtocolVersion)
			}
			assert.NotContains(t, meta.AdditionalFields, mcp.MetaKeyProtocolVersion)
		})
	}
}

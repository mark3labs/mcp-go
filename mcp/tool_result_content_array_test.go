package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestToolResultContentArraySamplingRoundTrip(t *testing.T) {
	tests := []struct {
		name        string
		content     []Content
		wantContent string
	}{
		{name: "nil", wantContent: `[]`},
		{name: "empty", content: []Content{}, wantContent: `[]`},
		{name: "text", content: []Content{NewTextContent("answer")}, wantContent: `[{"type":"text","text":"answer"}]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := NewToolResultContent("call", tt.content, true)
			result.StructuredContent = map[string]any{"source": "decoded"}
			result.RawStructuredContent = json.RawMessage(`{"id":9007199254740993}`)
			answer := NewSamplingInputResponse(CreateMessageResult{
				Model:           "m",
				SamplingMessage: SamplingMessage{Role: RoleAssistant, Content: result},
			})
			wire, err := json.Marshal(answer)
			require.NoError(t, err)
			assert.Equal(t, tt.content, result.Content, "marshaling must not change the caller's slice")

			var envelope struct {
				Content map[string]json.RawMessage `json:"content"`
			}
			require.NoError(t, json.Unmarshal(wire, &envelope))
			assert.JSONEq(t, tt.wantContent, string(envelope.Content["content"]))
			assert.Equal(t, `{"id":9007199254740993}`, string(envelope.Content["structuredContent"]))
			assert.JSONEq(t, `true`, string(envelope.Content["isError"]))

			var decoded InputResponse
			require.NoError(t, json.Unmarshal(wire, &decoded))
			require.NoError(t, decoded.DecodeFor(MethodSamplingCreateMessage))
			require.NotNil(t, decoded.Sampling)
		})
	}
}

package server

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestTaskResultPreservesRawStructuredContent(t *testing.T) {
	s := NewMCPServer("test", "1")
	entry, err := s.createTask(t.Context(), "task", "tool", nil, nil)
	require.NoError(t, err)
	var stored mcp.CallToolResult
	require.NoError(t, json.Unmarshal([]byte(`{"content":[],"structuredContent":{"id":9007199254740993}}`), &stored))
	s.completeTask(entry, &stored, nil)
	request := mcp.TaskResultRequest{}
	request.Params.TaskId = "task"
	result, requestErr := s.handleTaskResult(t.Context(), 1, request)
	require.Nil(t, requestErr)
	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"id":9007199254740993`)
}

func TestTaskResultWithNullRawStructuredContent(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		data any
		want string
	}{
		{"populated after decoding", "null", map[string]int{"count": 3}, `{"count":3}`},
		{"padded null", " null ", map[string]int{"count": 3}, `{"count":3}`},
		{"blank raw payload", "   ", map[string]int{"count": 3}, `{"count":3}`},
		{"unchanged null", "null", nil, "null"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewMCPServer("test", "1")
			entry, err := s.createTask(t.Context(), "task", "tool", nil, nil)
			require.NoError(t, err)
			s.completeTask(entry, &mcp.CallToolResult{
				RawStructuredContent: json.RawMessage(tt.raw),
				StructuredContent:    tt.data,
			}, nil)

			var request mcp.TaskResultRequest
			request.Params.TaskId = "task"
			result, requestErr := s.handleTaskResult(t.Context(), 1, request)
			require.Nil(t, requestErr)
			encoded, err := json.Marshal(result)
			require.NoError(t, err)
			var wire map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(encoded, &wire))
			require.JSONEq(t, tt.want, string(wire["structuredContent"]))
		})
	}
}

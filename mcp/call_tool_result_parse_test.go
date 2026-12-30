package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseCallToolResult_ContentAlternatives(t *testing.T) {
	tests := []struct {
		name           string
		raw            string
		wantErr        string
		wantStructured any
		wantContent    int
	}{
		{name: "content", raw: `{"content":[{"type":"text","text":"ok"}]}`, wantContent: 1},
		{name: "structured content only", raw: `{"structuredContent":{"data":"structured only"}}`, wantStructured: map[string]any{"data": "structured only"}},
		{name: "structured content array", raw: `{"structuredContent":[1,2]}`, wantStructured: []any{float64(1), float64(2)}},
		{name: "input required", raw: `{"resultType":"input_required","inputRequests":{},"requestState":"s"}`},
		{name: "null structured content", raw: `{"structuredContent":null}`, wantErr: "content is missing"},
		{name: "null structured content with spaces", raw: `{"structuredContent": null }`, wantErr: "content is missing"},
		{name: "neither", raw: `{"isError":true}`, wantErr: "content is missing"},
		{name: "null task", raw: `{"task":null}`, wantErr: "content is missing"},
		{name: "missing task ID", raw: `{"task":{"status":"working"}}`, wantErr: "content is missing"},
		{name: "invalid task ID", raw: `{"task":{"taskId":123}}`, wantErr: "invalid task"},
		{name: "unrelated task extension", raw: `{"content":[],"task":"custom"}`},
		{name: "structured result with task extension", raw: `{"structuredContent":false,"task":{"taskId":"ignored"}}`, wantStructured: false},
		{name: "input request with task extension", raw: `{"resultType":"input_required","inputRequests":{},"task":{"taskId":"ignored"}}`},
		{name: "tool error", raw: `{"content":[],"isError":true,"task":{"taskId":"ignored"}}`},
		{name: "empty object", raw: `{}`, wantErr: "content is missing"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := json.RawMessage(tt.raw)
			result, err := ParseCallToolResult(&raw)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Nil(t, result.Task)
			assert.Len(t, result.Content, tt.wantContent)
			assert.Equal(t, tt.wantStructured, result.StructuredContent)
		})
	}
}

func TestParseCallToolResult_CreatedTask(t *testing.T) {
	const task = `{"taskId":"job-1","status":"working","ttl":null,"pollInterval":250,
		"createdAt":"2025-11-25T12:00:00Z","lastUpdatedAt":"2025-11-25T12:00:00Z"}`
	tests := []struct {
		name string
		raw  string
	}{
		{name: "implicit complete", raw: `{"_meta":{"example.com/trace":"abc"},"task":` + task + `}`},
		{name: "explicit complete", raw: `{"resultType":"complete","task":` + task + `}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := json.RawMessage(tt.raw)
			result, err := ParseCallToolResult(&raw)
			require.NoError(t, err)
			require.NotNil(t, result.Task)
			assert.Equal(t, "job-1", result.Task.TaskId)
			assert.Nil(t, result.Content)
			encoded, err := json.Marshal(result)
			require.NoError(t, err)
			assert.JSONEq(t, tt.raw, string(encoded))
		})
	}
}

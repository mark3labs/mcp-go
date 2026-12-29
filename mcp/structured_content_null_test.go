package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTaskResultResultMarshalStructuredContentRules(t *testing.T) {
	tests := []struct {
		name       string
		raw        string
		structured any
		want       string
	}{
		{
			name:       "populated replaces decoded null",
			raw:        "null",
			structured: map[string]int{"count": 3},
			want:       `{"content":[],"structuredContent":{"count":3}}`,
		},
		{
			name:       "populated replaces padded null",
			raw:        " \t null \n ",
			structured: map[string]int{"count": 3},
			want:       `{"content":[],"structuredContent":{"count":3}}`,
		},
		{
			name:       "populated replaces blank raw",
			raw:        " \t \n ",
			structured: map[string]int{"count": 3},
			want:       `{"content":[],"structuredContent":{"count":3}}`,
		},
		{
			name:       "unchanged decoded null stays null",
			raw:        "null",
			structured: nil,
			want:       `{"content":[],"structuredContent":null}`,
		},
		{
			name:       "unchanged padded null stays null",
			raw:        " \t null \n ",
			structured: nil,
			want:       `{"content":[],"structuredContent":null}`,
		},
		{
			name:       "blank raw with nil structured omits field",
			raw:        " \t \n ",
			structured: nil,
			want:       `{"content":[]}`,
		},
		{
			name:       "empty raw uses structured",
			raw:        "",
			structured: map[string]int{"count": 3},
			want:       `{"content":[],"structuredContent":{"count":3}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := TaskResultResult{
				Content:              []Content{},
				RawStructuredContent: json.RawMessage(tt.raw),
				StructuredContent:    tt.structured,
			}
			data, err := json.Marshal(result)
			require.NoError(t, err)
			assert.JSONEq(t, tt.want, string(data))
		})
	}
}

func TestToolResultContentMarshalStructuredContentRules(t *testing.T) {
	tests := []struct {
		name       string
		raw        string
		structured any
		want       string
	}{
		{
			name:       "populated replaces decoded null",
			raw:        "null",
			structured: map[string]int{"count": 3},
			want:       `{"type":"tool_result","toolUseId":"t1","content":[],"structuredContent":{"count":3}}`,
		},
		{
			name:       "populated replaces padded null",
			raw:        " \t null \n ",
			structured: map[string]int{"count": 3},
			want:       `{"type":"tool_result","toolUseId":"t1","content":[],"structuredContent":{"count":3}}`,
		},
		{
			name:       "populated replaces blank raw",
			raw:        " \t \n ",
			structured: map[string]int{"count": 3},
			want:       `{"type":"tool_result","toolUseId":"t1","content":[],"structuredContent":{"count":3}}`,
		},
		{
			name:       "unchanged decoded null stays null",
			raw:        "null",
			structured: nil,
			want:       `{"type":"tool_result","toolUseId":"t1","content":[],"structuredContent":null}`,
		},
		{
			name:       "unchanged padded null stays null",
			raw:        " \t null \n ",
			structured: nil,
			want:       `{"type":"tool_result","toolUseId":"t1","content":[],"structuredContent":null}`,
		},
		{
			name:       "blank raw with nil structured omits field",
			raw:        " \t \n ",
			structured: nil,
			want:       `{"type":"tool_result","toolUseId":"t1","content":[]}`,
		},
		{
			name:       "empty raw uses structured",
			raw:        "",
			structured: map[string]int{"count": 3},
			want:       `{"type":"tool_result","toolUseId":"t1","content":[],"structuredContent":{"count":3}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := ToolResultContent{
				Type:                 ContentTypeToolResult,
				ToolUseID:            "t1",
				Content:              []Content{},
				RawStructuredContent: json.RawMessage(tt.raw),
				StructuredContent:    tt.structured,
			}
			data, err := json.Marshal(content)
			require.NoError(t, err)
			assert.JSONEq(t, tt.want, string(data))
		})
	}
}

func TestParsedNullStructuredContentAllowsPopulatedValue(t *testing.T) {
	tests := []struct {
		name  string
		parse func() (any, error)
		check func(t *testing.T, result any) ([]byte, error)
		want  string
	}{
		{
			name: "task result",
			parse: func() (any, error) {
				raw := json.RawMessage(`{"content":[],"structuredContent":null}`)
				return ParseTaskResultResult(&raw)
			},
			check: func(t *testing.T, result any) ([]byte, error) {
				tr := result.(*TaskResultResult)
				require.Equal(t, "null", string(tr.RawStructuredContent))
				tr.StructuredContent = map[string]int{"count": 3}
				return json.Marshal(tr)
			},
			want: `{"content":[],"structuredContent":{"count":3}}`,
		},
		{
			name: "tool result content",
			parse: func() (any, error) {
				var content ToolResultContent
				err := json.Unmarshal([]byte(`{"type":"tool_result","toolUseId":"t1","content":[],"structuredContent":null}`), &content)
				return &content, err
			},
			check: func(t *testing.T, result any) ([]byte, error) {
				content := result.(*ToolResultContent)
				require.Equal(t, "null", string(content.RawStructuredContent))
				content.StructuredContent = map[string]int{"count": 3}
				return json.Marshal(content)
			},
			want: `{"type":"tool_result","toolUseId":"t1","content":[],"structuredContent":{"count":3}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := tt.parse()
			require.NoError(t, err)
			data, err := tt.check(t, result)
			require.NoError(t, err)
			assert.JSONEq(t, tt.want, string(data))
		})
	}
}

func TestNonNullRawStructuredContentKeepsPrecision(t *testing.T) {
	tests := []struct {
		name    string
		marshal func() ([]byte, error)
	}{
		{
			name: "task result",
			marshal: func() ([]byte, error) {
				return json.Marshal(TaskResultResult{
					Content:              []Content{},
					RawStructuredContent: json.RawMessage(`{"id":9007199254740993}`),
					StructuredContent:    map[string]any{"id": float64(9007199254740992)},
				})
			},
		},
		{
			name: "tool result content",
			marshal: func() ([]byte, error) {
				return json.Marshal(ToolResultContent{
					Type:                 ContentTypeToolResult,
					ToolUseID:            "t1",
					Content:              []Content{},
					RawStructuredContent: json.RawMessage(`{"id":9007199254740993}`),
					StructuredContent:    map[string]any{"id": float64(9007199254740992)},
				})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := tt.marshal()
			require.NoError(t, err)
			assert.Contains(t, string(data), "9007199254740993")
		})
	}
}

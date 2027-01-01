package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadResourcePreservesMetadataIntegers(t *testing.T) {
	raw := json.RawMessage(`{"contents":[
		{"uri":"file:///records","text":"ok","_meta":{"page":2,"ratio":0.25,"rows":[{"id":9007199254740993}]}},
		{"uri":"file:///image","blob":"YQ==","_meta":{"id":18446744073709551615}}
	]}`)
	result, err := ParseReadResourceResult(&raw)
	require.NoError(t, err)
	require.Len(t, result.Contents, 2)

	text := result.Contents[0].(TextResourceContents)
	assert.Equal(t, float64(2), text.Meta["page"])
	assert.Equal(t, 0.25, text.Meta["ratio"])
	blob := result.Contents[1].(BlobResourceContents)
	assert.Equal(t, json.Number("18446744073709551615"), blob.Meta["id"])

	text.Meta["page"] = 3
	forwarded, err := json.Marshal(result)
	require.NoError(t, err)
	assert.Contains(t, string(forwarded), `"page":3`)
	assert.Contains(t, string(forwarded), `"id":9007199254740993`)
	assert.Contains(t, string(forwarded), `"id":18446744073709551615`)
}

func TestContentParsersRejectNumberOverflowOutsideResourceMeta(t *testing.T) {
	const block = `{"type":"text","text":"ok","_meta":{"x":1e400}}`
	prompt := json.RawMessage(`{"messages":[{"role":"user","content":` + block + `}]}`)
	_, err := ParseGetPromptResult(&prompt)
	assert.Error(t, err)
	_, err = ParseCreateMessageParams(prompt)
	assert.Error(t, err)
	_, err = ParseCreateMessageResult(json.RawMessage(`{"role":"assistant","content":` + block + `}`))
	assert.Error(t, err)

	extra := json.RawMessage(`{"contents":[],"messages":[],"extra":[1e400]}`)
	_, err = ParseReadResourceResult(&extra)
	assert.Error(t, err)
	_, err = ParseGetPromptResult(&extra)
	assert.Error(t, err)
}

func TestSamplingScalarNumbersKeepFloat64(t *testing.T) {
	params, err := ParseCreateMessageParams(json.RawMessage(`{"messages":[{"role":"user","content":42}]}`))
	require.NoError(t, err)
	require.Len(t, params.Messages, 1)
	assert.Equal(t, float64(42), params.Messages[0].Content)

	result, err := ParseCreateMessageResult(json.RawMessage(`{"role":"assistant","content":1.5}`))
	require.NoError(t, err)
	assert.Equal(t, 1.5, result.Content)
}

func TestSamplingKeepsOrdinaryContentNumberTypes(t *testing.T) {
	raw := json.RawMessage(`{"messages":[{"role":"user","content":[
		{"type":"tool_result","toolUseId":"call","content":[],"structuredContent":{"count":9007199254740992}},
		{"type":"text","text":"ok","_meta":{"count":9007199254740992}}
	]}],"maxTokens":10}`)
	params, err := ParseCreateMessageParams(raw)
	require.NoError(t, err)
	blocks := params.Messages[0].Content.([]Content)
	assert.Equal(t, float64(9007199254740992), blocks[0].(ToolResultContent).StructuredContent.(map[string]any)["count"])
	assert.Equal(t, float64(9007199254740992), blocks[1].(TextContent).Meta.AdditionalFields["count"])
}

func TestEmbeddedResourceRejectsMetadataNumberOverflow(t *testing.T) {
	tests := []struct {
		name    string
		payload string
	}{
		{"text", `"text":"ok"`},
		{"blob", `"blob":"YQ=="`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, meta := range []string{`{"x":1e400}`, `{"rows":[{"x":1e400}]}`} {
				resource := `{"uri":"file:///records",` + tt.payload + `,"_meta":` + meta + `}`
				read := json.RawMessage(`{"contents":[` + resource + `]}`)
				_, err := ParseReadResourceResult(&read)
				assert.ErrorAs(t, err, new(*json.UnmarshalTypeError), meta)

				block := `{"type":"resource","resource":` + resource + `}`
				_, err = UnmarshalContent([]byte(block))
				assert.ErrorAs(t, err, new(*json.UnmarshalTypeError), meta)

				tool := json.RawMessage(`{"content":[` + block + `]}`)
				_, err = ParseCallToolResult(&tool)
				assert.ErrorAs(t, err, new(*json.UnmarshalTypeError), meta)
			}
		})
	}
}

func TestEmbeddedResourcePreservesMetadataIntegers(t *testing.T) {
	tests := []struct {
		name    string
		payload string
	}{
		{"text", `"text":"ok"`},
		{"blob", `"blob":"YQ=="`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block := `{"type":"resource","resource":{"uri":"file:///records",` + tt.payload + `,"_meta":{
				"id":-9007199254740993,"page":2,"rows":[{"id":18446744073709551615,"ratio":0.25}]
			}}}`
			check := func(content Content) {
				t.Helper()
				resource := content.(EmbeddedResource).Resource
				var meta map[string]any
				switch r := resource.(type) {
				case TextResourceContents:
					meta = r.Meta
				case BlobResourceContents:
					meta = r.Meta
				}
				assert.Equal(t, json.Number("-9007199254740993"), meta["id"])
				assert.Equal(t, float64(2), meta["page"])
				assert.Equal(t, []any{map[string]any{"id": json.Number("18446744073709551615"), "ratio": 0.25}}, meta["rows"])
			}

			content, err := UnmarshalContent([]byte(block))
			require.NoError(t, err)
			check(content)

			tool := json.RawMessage(`{"content":[` + block + `]}`)
			result, err := ParseCallToolResult(&tool)
			require.NoError(t, err)
			check(result.Content[0])

			prompt := json.RawMessage(`{"messages":[{"role":"user","content":` + block + `}]}`)
			messages, err := ParseGetPromptResult(&prompt)
			require.NoError(t, err)
			check(messages.Messages[0].Content)

			history := json.RawMessage(`{"messages":[{"role":"user","content":[{"type":"tool_result","toolUseId":"call","content":[` + block + `]}]}],"maxTokens":10,"metadata":{"count":3}}`)
			params, err := ParseCreateMessageParams(history)
			require.NoError(t, err)
			assert.Equal(t, RoleUser, params.Messages[0].Role)
			assert.Equal(t, 10, params.MaxTokens)
			assert.Equal(t, map[string]any{"count": float64(3)}, params.Metadata)
			check(params.Messages[0].Content.([]Content)[0].(ToolResultContent).Content[0])
		})
	}
}

package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSamplingHistoryPreservesToolUseInputNumbers(t *testing.T) {
	const toolUse = `{"type":"tool_use","id":"call","name":"lookup","input":{"count":2,"fraction":0.25,"records":[{"id":9007199254740993,"negative":-9223372036854775808}]}}`
	for _, content := range []string{toolUse, "[" + toolUse + "]"} {
		params, err := ParseCreateMessageParams(json.RawMessage(`{"messages":[{"role":"assistant","content":` + content + `}],"maxTokens":10}`))
		require.NoError(t, err)
		decoded := params.Messages[0].Content
		if blocks, ok := decoded.([]Content); ok {
			require.Len(t, blocks, 1)
			decoded = blocks[0]
		}
		block, ok := decoded.(ToolUseContent)
		require.True(t, ok)
		testToolUseInputNumbers(t, block)
	}
}

func TestSamplingInputResponsePreservesToolUseInputNumbers(t *testing.T) {
	const raw = `{"role":"assistant","model":"test","stopReason":"toolUse","content":{"type":"tool_use","id":"call","name":"lookup","input":{"count":2,"fraction":0.25,"records":[{"id":9007199254740993,"negative":-9223372036854775808}]}}}`
	var response InputResponse
	require.NoError(t, json.Unmarshal([]byte(raw), &response))
	require.NoError(t, response.DecodeFor(MethodSamplingCreateMessage))
	require.NotNil(t, response.Sampling)
	block, ok := response.Sampling.Content.(ToolUseContent)
	require.True(t, ok)
	testToolUseInputNumbers(t, block)
}

func TestUnmarshalToolUseContentPreservesInputNumbers(t *testing.T) {
	const raw = `{"type":"tool_use","id":"call","name":"lookup","input":{"count":2,"fraction":0.25,"records":[{"id":9007199254740993,"negative":-9223372036854775808}]}}`
	content, err := UnmarshalContent([]byte(raw))
	require.NoError(t, err)
	block, ok := content.(ToolUseContent)
	require.True(t, ok)
	testToolUseInputNumbers(t, block)
}

func testToolUseInputNumbers(t *testing.T, block ToolUseContent) {
	t.Helper()
	input, ok := block.Input.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, float64(2), input["count"])
	assert.Equal(t, float64(0.25), input["fraction"])
	records := input["records"].([]any)
	require.Len(t, records, 1)
	record := records[0].(map[string]any)
	assert.Equal(t, json.Number("9007199254740993"), record["id"])
	assert.Equal(t, json.Number("-9223372036854775808"), record["negative"])
	// A handler can edit the decoded input and marshal its updated values,
	// without silently changing an unrelated nested 64-bit identifier.
	input["count"] = float64(3)
	data, err := json.Marshal(block)
	require.NoError(t, err)
	var got struct {
		Input struct {
			Count   int `json:"count"`
			Records []struct {
				ID       int64 `json:"id"`
				Negative int64 `json:"negative"`
			} `json:"records"`
		} `json:"input"`
	}
	require.NoError(t, json.Unmarshal(data, &got))
	assert.Equal(t, 3, got.Input.Count)
	require.Len(t, got.Input.Records, 1)
	assert.Equal(t, int64(9007199254740993), got.Input.Records[0].ID)
	assert.Equal(t, int64(-9223372036854775808), got.Input.Records[0].Negative)
}

// TestToolUseContentUnmarshalExistingReceiver checks that partial updates and
// caller-supplied input targets retain standard encoding/json behavior.
func TestToolUseContentUnmarshalExistingReceiver(t *testing.T) {
	t.Run("partial updates", func(t *testing.T) {
		block := ToolUseContent{ID: "call", Name: "lookup", Input: map[string]any{"id": float64(1)}}
		require.NoError(t, json.Unmarshal([]byte(`null`), &block))
		assert.Equal(t, "lookup", block.Name)
		require.NoError(t, json.Unmarshal([]byte(`{"name":"next"}`), &block))
		assert.Equal(t, "call", block.ID)
		assert.Equal(t, "next", block.Name)
		assert.Equal(t, map[string]any{"id": float64(1)}, block.Input)

		require.NoError(t, json.Unmarshal([]byte(`{"input":{"id":9007199254740993}}`), &block))
		assert.Equal(t, map[string]any{"id": json.Number("9007199254740993")}, block.Input)
		require.NoError(t, json.Unmarshal([]byte(`{"input":null}`), &block))
		assert.Nil(t, block.Input)
	})

	t.Run("typed input", func(t *testing.T) {
		var args struct {
			ID int64 `json:"id"`
		}
		block := ToolUseContent{Input: &args}
		require.NoError(t, json.Unmarshal([]byte(`{"input":{"id":9007199254740993}}`), &block))
		assert.Same(t, &args, block.Input)
		assert.Equal(t, int64(9007199254740993), args.ID)

		var typeErr *json.UnmarshalTypeError
		require.ErrorAs(t, json.Unmarshal([]byte(`{"input":{"id":"invalid"}}`), &block), &typeErr)
		require.NoError(t, json.Unmarshal([]byte(`{"input":null}`), &block))
		assert.Nil(t, block.Input)
	})
}

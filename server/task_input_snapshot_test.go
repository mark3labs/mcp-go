package server

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTaskSnapshotPreservesNumbers(t *testing.T) {
	tests := []struct {
		name   string
		number json.Number
	}{
		{name: "large positive integer", number: json.Number("9007199254740993")},
		{name: "large negative integer", number: json.Number("-9007199254740993")},
		{name: "precise decimal", number: json.Number("0.12345678901234567890123456789")},
		{name: "exponent", number: json.Number("1.234567890123456789e30")},
		{name: "outside float64 range", number: json.Number("1e400")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			meta := &mcp.Meta{ProgressToken: tt.number, AdditionalFields: map[string]any{
				"nested": map[string]any{"values": []any{tt.number}},
			}}
			schema := mcp.ToolArgumentsSchema{
				Type:                 "object",
				Properties:           map[string]any{"answer": map[string]any{"maximum": tt.number}},
				Defs:                 map[string]any{"answer": map[string]any{"minimum": tt.number}},
				AdditionalProperties: map[string]any{"multipleOf": tt.number},
				AdditionalFields:     map[string]any{"x-limit": tt.number},
			}
			tool := mcp.NewTool("lookup")
			tool.Meta = meta
			tool.InputSchema = mcp.ToolInputSchema(schema)
			tool.OutputSchema = mcp.ToolOutputSchema(schema)
			requests := mcp.InputRequests{
				"elicitation": mcp.NewElicitationInputRequest(mcp.ElicitationParams{
					Message: "Continue?", Meta: meta,
					RequestedSchema: map[string]any{"maximum": tt.number, "enum": []any{tt.number}},
				}),
				"sampling": mcp.NewSamplingInputRequest(mcp.CreateMessageParams{
					Tools: []mcp.Tool{tool}, MaxTokens: 17, Temperature: 0.25,
					Metadata: map[string]any{"limit": tt.number},
					Messages: []mcp.SamplingMessage{{Role: mcp.RoleUser, Content: map[string]any{
						"type": "text", "text": "hello", "_meta": map[string]any{"sequence": tt.number},
					}}},
				}),
				"roots": mcp.NewRootsInputRequest(),
			}
			original, err := json.Marshal(requests)
			require.NoError(t, err)
			copied, err := copyTaskInputRequests(requests)
			require.NoError(t, err)
			encoded, err := json.Marshal(copied)
			require.NoError(t, err)
			assert.Equal(t, string(original), string(encoded), "snapshot must preserve numeric literals exactly")
			assert.Equal(t, 17, copied["sampling"].Sampling.MaxTokens)
			assert.Equal(t, 0.25, copied["sampling"].Sampling.Temperature)
		})
	}
}

func TestTaskSnapshotDetachesToolFields(t *testing.T) {
	tool := mcp.NewTool("lookup")
	tool.InputSchema = mcp.ToolInputSchema{
		Types: []string{"object", "null"},
		Properties: map[string]any{
			"z": map[string]any{"maximum": int64(9007199254740993)},
			"a": map[string]any{"minimum": int64(-9007199254740993)},
		},
		Required: []string{"z"}, PropertyOrder: []string{"z", "a"},
		Defs:                 map[string]any{"limit": map[string]any{"maximum": int64(9007199254740993)}},
		AdditionalProperties: map[string]any{"minimum": int64(-9007199254740993)},
		AdditionalFields:     map[string]any{"x-limit": int64(9007199254740993)},
	}
	tool.OutputSchema = mcp.ToolOutputSchema{
		Type: "object", Properties: map[string]any{"answer": map[string]any{"maximum": int64(9007199254740993)}},
	}
	tool.Meta = &mcp.Meta{AdditionalFields: map[string]any{"tags": []any{"original"}}}
	tool.Icons = []mcp.Icon{{Src: "https://example.com/icon", Sizes: []string{"48x48"}}}
	tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportOptional}
	requests := mcp.InputRequests{"A": mcp.NewSamplingInputRequest(mcp.CreateMessageParams{Tools: []mcp.Tool{tool}})}
	original, err := json.Marshal(requests)
	require.NoError(t, err)
	earlier, err := copyTaskInputRequests(requests)
	require.NoError(t, err)
	copied, err := copyTaskInputRequests(requests)
	require.NoError(t, err)
	for _, snapshot := range []mcp.InputRequests{earlier, copied} {
		encoded, err := json.Marshal(snapshot)
		require.NoError(t, err)
		assert.JSONEq(t, string(original), string(encoded))
		assert.Contains(t, string(encoded), "9007199254740993")
		assert.NotContains(t, string(encoded), "9007199254740992")
		assert.Equal(t, []string{"z", "a"}, snapshot["A"].Sampling.Tools[0].InputSchema.PropertyOrder)
	}
	changed := &copied["A"].Sampling.Tools[0]
	*changed.Annotations.ReadOnlyHint = true
	*changed.Annotations.DestructiveHint = false
	*changed.Annotations.IdempotentHint = true
	*changed.Annotations.OpenWorldHint = false
	changed.Meta.AdditionalFields["tags"].([]any)[0] = "changed"
	changed.Icons[0].Sizes[0] = "changed"
	changed.Execution.TaskSupport = mcp.TaskSupportRequired
	changed.InputSchema.Types[0] = "string"
	changed.InputSchema.Required[0] = "changed"
	changed.InputSchema.Properties["z"].(map[string]any)["maximum"] = json.Number("1")
	changed.InputSchema.Defs["limit"].(map[string]any)["maximum"] = json.Number("1")
	changed.InputSchema.AdditionalProperties.(map[string]any)["minimum"] = json.Number("1")
	changed.InputSchema.AdditionalFields["x-limit"] = json.Number("1")
	changed.OutputSchema.Properties["answer"].(map[string]any)["maximum"] = json.Number("1")
	for _, snapshot := range []mcp.InputRequests{requests, earlier} {
		encoded, err := json.Marshal(snapshot)
		require.NoError(t, err)
		assert.JSONEq(t, string(original), string(encoded), "mutating one snapshot must not affect stored inputs or earlier snapshots")
		assert.Contains(t, string(encoded), "9007199254740993")
		assert.NotContains(t, string(encoded), "9007199254740992")
	}
}

type taskSnapshotCustomJSON struct {
	values []int64
}

func (v taskSnapshotCustomJSON) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]any{"values": v.values})
}

func TestTaskSnapshotCopiesCustomJSONValues(t *testing.T) {
	value := taskSnapshotCustomJSON{values: []int64{9007199254740993}}
	requests := mcp.InputRequests{"A": mcp.NewElicitationInputRequest(mcp.ElicitationParams{
		Message: "Continue?", RequestedSchema: value,
		Meta: &mcp.Meta{AdditionalFields: map[string]any{"custom": value}},
	})}
	copied, err := copyTaskInputRequests(requests)
	require.NoError(t, err)
	params := copied["A"].Elicitation
	values := params.RequestedSchema.(map[string]any)["values"].([]any)
	assert.Equal(t, json.Number("9007199254740993"), values[0])
	values[0] = json.Number("1")
	params.Meta.AdditionalFields["custom"].(map[string]any)["values"].([]any)[0] = json.Number("2")
	assert.Equal(t, int64(9007199254740993), value.values[0])
}

func TestTaskSnapshotRejectsCycles(t *testing.T) {
	cycle := make(map[string]any)
	cycle["self"] = cycle
	requests := mcp.InputRequests{"A": mcp.NewElicitationInputRequest(mcp.ElicitationParams{
		Message: "Continue?", RequestedSchema: cycle,
	})}
	_, err := copyTaskInputRequests(requests)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cycle")
}

func TestTaskSnapshotPreservesRawSchemas(t *testing.T) {
	tests := []struct {
		name string
		wire string
	}{
		{name: "boolean", wire: "true"},
		{name: "without type", wire: `{"oneOf":[{"maximum":9007199254740993}],"properties":{"answer":{"minimum":-9007199254740993}}}`},
		{name: "null type", wire: `{"type":null,"maximum":9007199254740993}`},
		{name: "unknown Type keyword", wire: `{"allOf":[{"type":"object"}],"Type":"string"}`},
		{name: "draft-04 unknown $defs", wire: `{"$schema":"http://json-schema.org/draft-04/schema#","type":"object","$defs":true}`},
		{name: "typed schema without defaults", wire: `{"type":"object","properties":{"answer":{"maximum":9007199254740993}}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.name == "draft-04 unknown $defs" {
				_, err := compileSchema("lookup", []byte(tt.wire))
				require.NoError(t, err, "the existing validator must accept this raw schema")
			}
			tool := mcp.NewTool("lookup")
			tool.InputSchema = mcp.ToolInputSchema{}
			tool.RawInputSchema = json.RawMessage(tt.wire)
			tool.RawOutputSchema = tool.RawInputSchema
			requests := mcp.InputRequests{"A": mcp.NewSamplingInputRequest(mcp.CreateMessageParams{Tools: []mcp.Tool{tool}})}
			original, err := json.Marshal(requests)
			require.NoError(t, err)
			earlier, err := copyTaskInputRequests(requests)
			require.NoError(t, err)
			copied, err := copyTaskInputRequests(requests)
			require.NoError(t, err)
			encoded, err := json.Marshal(copied)
			require.NoError(t, err)
			assert.Equal(t, string(original), string(encoded))
			changed := &copied["A"].Sampling.Tools[0]
			require.NotEmpty(t, changed.RawInputSchema)
			require.NotEmpty(t, changed.RawOutputSchema)
			changed.RawInputSchema[0] = ' '
			assert.Equal(t, tt.wire, string(changed.RawOutputSchema), "input and output raw schemas must be independent")
			changed.RawOutputSchema[0] = ' '
			for _, snapshot := range []mcp.InputRequests{requests, earlier} {
				encoded, err := json.Marshal(snapshot)
				require.NoError(t, err)
				assert.Equal(t, string(original), string(encoded), "raw schema mutations must not affect another snapshot")
			}
		})
	}
}

func TestTaskSnapshotLeavesPublicNumberDecodingUnchanged(t *testing.T) {
	var meta mcp.Meta
	require.NoError(t, json.Unmarshal([]byte(`{"progressToken":42,"limit":42}`), &meta))
	assert.Equal(t, float64(42), meta.ProgressToken)
	assert.Equal(t, float64(42), meta.AdditionalFields["limit"])
	var schema mcp.ToolInputSchema
	require.NoError(t, json.Unmarshal([]byte(`{"type":"object","properties":{"answer":{"maximum":42}},"$defs":{"answer":{"minimum":42}},"additionalProperties":{"maximum":42}}`), &schema))
	assert.Equal(t, float64(42), schema.Properties["answer"].(map[string]any)["maximum"])
	assert.Equal(t, float64(42), schema.Defs["answer"].(map[string]any)["minimum"])
	assert.Equal(t, float64(42), schema.AdditionalProperties.(map[string]any)["maximum"])
	var request mcp.InputRequest
	require.NoError(t, json.Unmarshal([]byte(`{"method":"elicitation/create","params":{"message":"Continue?","requestedSchema":{"maximum":42}}}`), &request))
	assert.Equal(t, float64(42), request.Elicitation.RequestedSchema.(map[string]any)["maximum"])
}

func TestTaskSnapshotPreservesMixedSchemaFormats(t *testing.T) {
	structured := mcp.NewTool("structured", mcp.WithNumber("answer", mcp.Max(int64(9007199254740993))))
	structured.OutputSchema = mcp.ToolOutputSchema{Type: "object"}
	rawInput := mcp.NewTool("raw-input")
	rawInput.InputSchema = mcp.ToolInputSchema{}
	rawInput.RawInputSchema = json.RawMessage(`{"$schema":"http://json-schema.org/draft-04/schema#","type":"object","$defs":true}`)
	rawInput.OutputSchema = structured.OutputSchema
	rawOutput := mcp.NewTool("raw-output")
	rawOutput.RawOutputSchema = rawInput.RawInputSchema
	requests := mcp.InputRequests{
		"A": mcp.NewSamplingInputRequest(mcp.CreateMessageParams{Tools: []mcp.Tool{structured, rawInput, rawOutput}}),
		"B": mcp.NewSamplingInputRequest(mcp.CreateMessageParams{Tools: []mcp.Tool{rawOutput, structured, rawInput}}),
	}
	original, err := json.Marshal(requests)
	require.NoError(t, err)
	copied, err := copyTaskInputRequests(requests)
	require.NoError(t, err)
	encoded, err := json.Marshal(copied)
	require.NoError(t, err)
	assert.Equal(t, string(original), string(encoded))
	for key, request := range requests {
		for i, tool := range request.Sampling.Tools {
			copy := copied[key].Sampling.Tools[i]
			assert.Equal(t, tool.RawInputSchema != nil, copy.RawInputSchema != nil, "input schema format for %s", tool.Name)
			assert.Equal(t, tool.RawOutputSchema != nil, copy.RawOutputSchema != nil, "output schema format for %s", tool.Name)
		}
	}
}

func TestTaskSnapshotSchemaKeywordsAreCaseSensitive(t *testing.T) {
	tests := []struct {
		name string
		wire string
	}{
		{name: "Properties", wire: `{"type":"object","properties":{},"required":[],"Properties":{"x":{"type":"string","maximum":9007199254740993}}}`},
		{name: "Required", wire: `{"type":"object","properties":{},"required":[],"Required":["x"]}`},
		{name: "$Defs", wire: `{"type":"object","properties":{},"required":[],"$Defs":{"x":{"maximum":9007199254740993}}}`},
		{name: "AdditionalProperties", wire: `{"type":"object","properties":{},"required":[],"AdditionalProperties":false}`},
		{name: "both spellings", wire: `{"type":"object","Type":"string","properties":{"a":{"maximum":9007199254740993}},"Properties":{"x":{"type":"string"}},"required":["a"],"Required":["x"],"$defs":{"a":{"type":"integer"}},"$Defs":{"x":{"type":"string"}},"additionalProperties":true,"AdditionalProperties":false}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			copied, err := copyTaskSnapshotSchema([]byte(tt.wire))
			require.NoError(t, err)
			encoded, err := json.Marshal(copied)
			require.NoError(t, err)
			var originalJSON, copiedJSON any
			require.NoError(t, decodeTaskSnapshot([]byte(tt.wire), &originalJSON))
			require.NoError(t, decodeTaskSnapshot(encoded, &copiedJSON))
			assert.Equal(t, originalJSON, copiedJSON, "unknown keywords must not add constraints or override exact keywords")
		})
	}
}

type taskSnapshotLockProbe struct {
	server *MCPServer
}

func (p taskSnapshotLockProbe) MarshalJSON() ([]byte, error) {
	if !p.server.tasksMu.TryLock() {
		return nil, fmt.Errorf("snapshot marshaling holds tasksMu")
	}
	p.server.tasksMu.Unlock()
	return []byte("{}"), nil
}

func TestGetTaskSnapshotMarshalOutsideLock(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithTasksExtension())
	ctx := buildModernContext(t.Context(), srv)
	entry, err := srv.createTask(ctx, "snapshot-lock", "work", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.cancelTaskEntry(ctx, entry, "test cleanup", false) })
	srv.tasksMu.Lock()
	entry.task.Status = mcp.TaskStatusInputRequired
	entry.inputRequests = mcp.InputRequests{"A": mcp.NewElicitationInputRequest(mcp.ElicitationParams{
		Message: "Continue?", RequestedSchema: taskSnapshotLockProbe{server: srv},
	})}
	srv.tasksMu.Unlock()
	_, reqErr := srv.handleGetTask(ctx, 1, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: entry.task.TaskId}})
	require.Nil(t, reqErr, "user-defined marshalers must run outside tasksMu")
}

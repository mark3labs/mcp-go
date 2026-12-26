package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTool_TypelessOutputSchemaRoundTrip(t *testing.T) {
	const output = `{"properties":{"x":{"type":"string"}},"required":["x"],"additionalProperties":false}`
	var tool Tool
	require.NoError(t, json.Unmarshal([]byte(`{"name":"lookup","inputSchema":{"type":"object"},"outputSchema":`+output+`}`), &tool))

	encoded, err := json.Marshal(tool)
	require.NoError(t, err)
	var wire struct {
		OutputSchema json.RawMessage `json:"outputSchema"`
	}
	require.NoError(t, json.Unmarshal(encoded, &wire))
	require.NotEmpty(t, wire.OutputSchema, "typeless outputSchema must survive marshal")
	assert.JSONEq(t, `{"properties":{"x":{"type":"string"}},"required":["x"],"additionalProperties":false}`, string(wire.OutputSchema))

	got, err := tool.OutputSchemaJSON()
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.JSONEq(t, string(wire.OutputSchema), string(got))
}

func TestTool_TypelessOutputSchemaPresence(t *testing.T) {
	tests := []struct {
		name   string
		schema ToolOutputSchema
		want   bool
	}{
		{name: "zero schema", schema: ToolOutputSchema{}},
		{name: "properties only", schema: ToolOutputSchema{Properties: map[string]any{"x": map[string]any{"type": "string"}}}, want: true},
		{name: "required only", schema: ToolOutputSchema{Required: []string{"x"}}, want: true},
		{name: "additionalProperties only", schema: ToolOutputSchema{AdditionalProperties: false}, want: true},
		{name: "defs only", schema: ToolOutputSchema{Defs: map[string]any{"x": map[string]any{"type": "string"}}}, want: true},
		{name: "allOf only", schema: ToolOutputSchema{AdditionalFields: map[string]any{"allOf": []any{map[string]any{"required": []any{"x"}}}}}, want: true},
		{name: "ref only", schema: ToolOutputSchema{AdditionalFields: map[string]any{"$ref": "#/$defs/X"}}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tool := Tool{Name: "lookup", OutputSchema: tt.schema}
			encoded, err := json.Marshal(tool)
			require.NoError(t, err)
			var wire map[string]any
			require.NoError(t, json.Unmarshal(encoded, &wire))
			_, present := wire["outputSchema"]
			assert.Equal(t, tt.want, present)

			got, err := tool.OutputSchemaJSON()
			require.NoError(t, err)
			if tt.want {
				require.NotNil(t, got)
			} else {
				assert.Nil(t, got)
			}
		})
	}
}

func TestToolArgumentsSchema_TypelessMarshalOmitsEmptyType(t *testing.T) {
	tests := []struct {
		name   string
		schema string
	}{
		{name: "ref", schema: `{"$ref":"#/$defs/X","$defs":{"X":{"type":"object"}}}`},
		{name: "allOf", schema: `{"allOf":[{"required":["name"]}]}`},
		{name: "properties", schema: `{"properties":{"name":{"type":"string"}}}`},
		{name: "required", schema: `{"required":["name"]}`},
		{name: "additionalProperties", schema: `{"additionalProperties":false}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var schema ToolArgumentsSchema
			require.NoError(t, json.Unmarshal([]byte(tt.schema), &schema))
			encoded, err := json.Marshal(schema)
			require.NoError(t, err)

			var wire map[string]any
			require.NoError(t, json.Unmarshal(encoded, &wire))
			assert.NotContains(t, wire, "type")
			assert.NotContains(t, string(encoded), `"type":""`)

			before := decodeRoundTripJSON(t, tt.schema).(map[string]any)
			after := decodeRoundTripJSON(t, string(encoded)).(map[string]any)
			for key, value := range before {
				assert.Equal(t, value, after[key], key)
			}
		})
	}
}

func TestToolArgumentsSchema_ZeroValueKeepsEmptyType(t *testing.T) {
	encoded, err := json.Marshal(ToolArgumentsSchema{})
	require.NoError(t, err)
	assert.JSONEq(t, `{"properties":{},"required":[],"type":""}`, string(encoded))
}

func TestTool_TypelessSchemaRoundTripStaysValid(t *testing.T) {
	const object = `{"type":"object","properties":{"value":{"type":"string"}},"required":["value"],"additionalProperties":false}`
	tests := []struct {
		name    string
		schema  string
		valid   any
		invalid any
	}{
		{name: "allOf", schema: `{"allOf":[` + object + `]}`, valid: map[string]any{"value": "hello"}, invalid: map[string]any{"value": 7}},
		{name: "reference", schema: `{"$ref":"#/$defs/value","$defs":{"value":` + object + `}}`, valid: map[string]any{"value": "hello"}, invalid: map[string]any{"value": 7}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for name, encoded := range roundTripToolSchemas(t, tt.schema) {
				t.Run(name, func(t *testing.T) {
					require.NotEmpty(t, encoded)
					wire := decodeRoundTripJSON(t, string(encoded)).(map[string]any)
					assert.NotContains(t, wire, "type")
					compiled := compileRoundTripSchema(t, encoded)
					assert.NoError(t, compiled.Validate(tt.valid))
					assert.Error(t, compiled.Validate(tt.invalid))
				})
			}
		})
	}
}

func TestToolArgumentsSchema_ReuseResetsModeledFields(t *testing.T) {
	first := `{
		"properties":{"a":{"type":"string"}},
		"required":["a"],
		"$defs":{"d":{"type":"string"}},
		"additionalProperties":false,
		"allOf":[{"required":["a"]}]
	}`
	second := `{"type":"object","properties":{}}`

	tests := []struct {
		name   string
		decode func([]byte, *ToolArgumentsSchema) error
	}{
		{name: "arguments", decode: func(data []byte, s *ToolArgumentsSchema) error { return json.Unmarshal(data, s) }},
		{name: "input", decode: func(data []byte, s *ToolArgumentsSchema) error { return json.Unmarshal(data, (*ToolInputSchema)(s)) }},
		{name: "output", decode: func(data []byte, s *ToolArgumentsSchema) error { return json.Unmarshal(data, (*ToolOutputSchema)(s)) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var reused ToolArgumentsSchema
			require.NoError(t, tt.decode([]byte(first), &reused))
			require.NoError(t, tt.decode([]byte(second), &reused))

			var fresh ToolArgumentsSchema
			require.NoError(t, tt.decode([]byte(second), &fresh))
			assert.Equal(t, fresh, reused)

			encoded, err := json.Marshal(reused)
			require.NoError(t, err)
			assert.JSONEq(t, `{"type":"object","properties":{},"required":[]}`, string(encoded))
			assert.Nil(t, reused.Defs)
			assert.Nil(t, reused.AdditionalProperties)
			assert.Nil(t, reused.AdditionalFields)
			assert.Empty(t, reused.Required)
		})
	}
}

func TestToolArgumentsSchema_NullDecodeLeavesReceiver(t *testing.T) {
	var schema ToolArgumentsSchema
	require.NoError(t, json.Unmarshal([]byte(`{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"$defs":{"d":{}},"additionalProperties":false}`), &schema))
	before := schema
	require.NoError(t, json.Unmarshal([]byte(`null`), &schema))
	assert.Equal(t, before, schema)
}

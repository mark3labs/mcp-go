package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOutputSchema_EmbeddedPointer(t *testing.T) {
	type Details struct {
		Summary string `json:"summary" jsonschema:"enum=ok,enum=done"`
		ID      string `json:"id"`
	}
	type Report struct {
		*Details
		ID string `json:"id"`
	}
	type Batch struct {
		Reports []Report `json:"reports"`
	}

	cache := NewSchemaCache()
	wantInput, err := SchemaForRaw[Report]()
	require.NoError(t, err)
	var input ToolInputSchema
	require.NoError(t, json.Unmarshal(wantInput, &input))
	assert.ElementsMatch(t, []string{"summary", "id"}, input.Required)

	output := NewTool("report", WithOutputSchema[Report]()).OutputSchema
	assert.Equal(t, []string{"id"}, output.Required)
	assert.Equal(t, []any{"ok", "done"}, output.Properties["summary"].(map[string]any)["enum"])

	cached := WithCachedOutputSchema[Report](cache)
	assert.Equal(t, output, NewTool("cold", cached).OutputSchema)
	assert.Equal(t, output, NewTool("warm", cached).OutputSchema)
	assert.JSONEq(t, string(wantInput), string(NewTool("report", WithCachedInputSchema[Report](cache)).RawInputSchema))

	batch := NewTool("batch", WithOutputSchema[Batch]()).OutputSchema
	reports := batch.Properties["reports"].(map[string]any)
	assert.Equal(t, []any{"id"}, reports["items"].(map[string]any)["required"])

	index := NewTool("index", WithOutputSchema[map[string]Report]()).OutputSchema
	assert.Equal(t, []any{"id"}, index.AdditionalProperties.(map[string]any)["required"])
}

func TestSchemaFor_JSONSchemaEnumTagSpacing(t *testing.T) {
	type withLeadingSpace struct {
		Name string `json:"name" jsonschema_description:"User name to query" jsonschema:" enum=Alice,enum=Bob"`
	}
	type withoutLeadingSpace struct {
		Name string `json:"name" jsonschema_description:"User name to query" jsonschema:"enum=Alice,enum=Bob"`
	}

	tests := []struct {
		name   string
		schema func() json.RawMessage
	}{
		{
			name: "leading space",
			schema: func() json.RawMessage {
				return NewTool("get_user_info", WithInputSchema[withLeadingSpace]()).RawInputSchema
			},
		},
		{
			name: "no leading space",
			schema: func() json.RawMessage {
				return NewTool("get_user_info", WithInputSchema[withoutLeadingSpace]()).RawInputSchema
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			raw := test.schema()
			require.NotNil(t, raw)

			var schema map[string]any
			require.NoError(t, json.Unmarshal(raw, &schema))

			properties := schema["properties"].(map[string]any)
			nameProp := properties["name"].(map[string]any)
			assert.Equal(t, "User name to query", nameProp["description"])
			assert.ElementsMatch(t, []any{"Alice", "Bob"}, nameProp["enum"])
		})
	}
}

func TestSchemaFor_JSONNumberEnum(t *testing.T) {
	type request struct {
		Number  json.Number  `json:"number" jsonschema:"enum=9007199254740993,enum=-1.25e-1"`
		Pointer *json.Number `json:"pointer" jsonschema:"enum=1,enum=2"`
		Quoted  json.Number  `json:"quoted,string" jsonschema:"enum=1,enum=2"`
		Text    string       `json:"text" jsonschema:"enum=1,enum=2"`
	}

	schema, err := schemaFor[request]()
	require.NoError(t, err)
	assert.Equal(t, []any{json.Number("9007199254740993"), json.Number("-1.25e-1")}, schema.Properties["number"].Enum)
	assert.Equal(t, []any{json.Number("1"), json.Number("2")}, schema.Properties["pointer"].Enum)
	assert.Equal(t, []any{"1", "2"}, schema.Properties["quoted"].Enum)
	assert.Equal(t, []any{"1", "2"}, schema.Properties["text"].Enum)

	raw, err := SchemaForRaw[request]()
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"enum":[9007199254740993,-1.25e-1]`)

	resolved, err := schema.Resolve(nil)
	require.NoError(t, err)
	payload := map[string]any{
		"number":  int64(9007199254740993),
		"pointer": 1,
		"quoted":  "1",
		"text":    "1",
	}
	assert.NoError(t, resolved.Validate(payload))
	payload["number"] = -0.125
	assert.NoError(t, resolved.Validate(payload))
	payload["number"] = int64(9007199254740992)
	assert.Error(t, resolved.Validate(payload))
	payload["number"] = "9007199254740993"
	assert.Error(t, resolved.Validate(payload))
}

func TestSchemaFor_UnsupportedJSONSchemaOptionReturnsError(t *testing.T) {
	type request struct {
		Name string `json:"name" jsonschema:"description=User name"`
	}

	_, err := SchemaForRaw[request]()
	require.ErrorContains(t, err, "tag must not begin with 'WORD='")

	type private struct {
		Count int `json:"count,string" jsonschema:"description=Count"`
	}
	type promoted struct {
		private
		Mode string `json:"mode" jsonschema:"enum=fast,enum=safe"`
	}
	_, err = SchemaForRaw[promoted]()
	require.ErrorContains(t, err, "tag must not begin with 'WORD='")
}

func TestSchemaFor_NamedAnonymousStructTags(t *testing.T) {
	type Embedded struct {
		Mode string `json:"mode" jsonschema_description:"Run mode" jsonschema:"enum=fast,enum=safe"`
	}
	type request struct {
		Embedded `json:"embedded"`
	}

	raw, err := SchemaForRaw[request]()
	require.NoError(t, err)

	var schema map[string]any
	require.NoError(t, json.Unmarshal(raw, &schema))

	properties := schema["properties"].(map[string]any)
	assert.NotContains(t, properties, "mode")
	embedded := properties["embedded"].(map[string]any)
	embeddedProperties := embedded["properties"].(map[string]any)
	mode := embeddedProperties["mode"].(map[string]any)
	assert.Equal(t, "Run mode", mode["description"])
	assert.ElementsMatch(t, []any{"fast", "safe"}, mode["enum"])
}

func TestSchemaFor_RecursiveTaggedStructReturnsError(t *testing.T) {
	type node struct {
		Kind string `json:"kind" jsonschema:"enum=branch,enum=leaf"`
		Next *node  `json:"next,omitempty"`
	}

	_, err := SchemaForRaw[node]()
	require.ErrorIs(t, err, errRecursiveSchemaFallback)

	type EmbeddedNode struct {
		Kind string `json:"kind" jsonschema:"enum=branch,enum=leaf"`
		*EmbeddedNode
	}

	_, err = SchemaForRaw[EmbeddedNode]()
	require.ErrorIs(t, err, errRecursiveSchemaFallback)
}

func TestSchemaFor_NestedStructTags(t *testing.T) {
	type mode struct {
		Name string `json:"name" jsonschema_description:"Run mode" jsonschema:"enum=fast,enum=safe"`
	}
	type request struct {
		Primary   mode            `json:"primary"`
		Secondary mode            `json:"secondary"`
		Optional  *mode           `json:"optional"`
		Modes     []mode          `json:"modes"`
		ByName    map[string]mode `json:"byName"`
	}

	raw, err := SchemaForRaw[request]()
	require.NoError(t, err)

	var schema map[string]any
	require.NoError(t, json.Unmarshal(raw, &schema))

	properties, ok := schema["properties"].(map[string]any)
	require.True(t, ok)

	assertModeSchema := func(t *testing.T, nested any) {
		t.Helper()
		nestedSchema, ok := nested.(map[string]any)
		require.True(t, ok)
		nestedProperties, ok := nestedSchema["properties"].(map[string]any)
		require.True(t, ok)
		modeName, ok := nestedProperties["name"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "Run mode", modeName["description"])
		assert.ElementsMatch(t, []any{"fast", "safe"}, modeName["enum"])
	}

	for _, name := range []string{"primary", "secondary", "optional"} {
		assertModeSchema(t, properties[name])
	}

	modes, ok := properties["modes"].(map[string]any)
	require.True(t, ok)
	assertModeSchema(t, modes["items"])

	byName, ok := properties["byName"].(map[string]any)
	require.True(t, ok)
	assertModeSchema(t, byName["additionalProperties"])
}

func TestSchemaFor_StructuredInputOutputExampleTags(t *testing.T) {
	type WeatherRequest struct {
		Location string `json:"location,required" jsonschema_description:"City or location"` //nolint:staticcheck // required is interpreted by schemaFor, not encoding/json
		Units    string `json:"units,omitempty" jsonschema_description:"celsius or fahrenheit" jsonschema:"enum=celsius,enum=fahrenheit"`
	}

	tool := NewTool("get_weather",
		WithInputSchema[WeatherRequest](),
	)
	require.NotNil(t, tool.RawInputSchema)

	var schema map[string]any
	require.NoError(t, json.Unmarshal(tool.RawInputSchema, &schema))

	properties := schema["properties"].(map[string]any)

	location := properties["location"].(map[string]any)
	assert.Equal(t, "City or location", location["description"])

	units := properties["units"].(map[string]any)
	assert.Equal(t, "celsius or fahrenheit", units["description"])
	assert.ElementsMatch(t, []any{"celsius", "fahrenheit"}, units["enum"])

	required := schema["required"].([]any)
	assert.Contains(t, required, "location")
	assert.NotContains(t, required, "units")
}

func TestSchemaFor_QuotedInt(t *testing.T) {
	type request struct {
		Count int    `json:"count,string" jsonschema_description:"Number of results"`
		Mode  string `json:"mode" jsonschema:"enum=fast,enum=safe"`
	}
	raw, err := SchemaForRaw[request]()
	require.NoError(t, err)
	var schema map[string]any
	require.NoError(t, json.Unmarshal(raw, &schema))
	properties := schema["properties"].(map[string]any)
	count := properties["count"].(map[string]any)
	payload, err := json.Marshal(request{Count: 42, Mode: "fast"})
	require.NoError(t, err)
	require.JSONEq(t, `{"count":"42","mode":"fast"}`, string(payload))
	assert.Equal(t, "string", count["type"])
	assert.Equal(t, "Number of results", count["description"])
}

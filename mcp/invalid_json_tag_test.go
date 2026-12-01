package mcp

import (
	"encoding/json"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSchemaForRaw_InvalidJSONTagName(t *testing.T) {
	//nolint:staticcheck // Verify the runtime's handling of an unusual tag name.
	type request struct {
		Value string `json:"bad\\name" jsonschema_description:"The value"`
	}
	raw, err := SchemaForRaw[request]()
	require.NoError(t, err)
	var schema jsonschema.Schema
	require.NoError(t, json.Unmarshal(raw, &schema))
	resolved, err := schema.Resolve(nil)
	require.NoError(t, err)
	payload, err := json.Marshal(request{Value: "hello"})
	require.NoError(t, err)
	var value map[string]any
	require.NoError(t, json.Unmarshal(payload, &value))
	require.Len(t, schema.Properties, 1)
	for name := range value {
		require.Contains(t, schema.Properties, name)
		assert.Equal(t, "The value", schema.Properties[name].Description)
	}
	require.NoError(t, resolved.Validate(value))
}

func TestSchemaForRaw_JSONTagNames(t *testing.T) {
	//nolint:staticcheck // Exercise invalid names and punctuation accepted by encoding/json.
	type Fields struct {
		Backslash string `json:"bad\\name" jsonschema_description:"Preserved description"`
		Quote     int    `json:"quote\"name,string"`
		Control   string `json:"bad\tname,omitempty"`
		Symbol    string `json:"snow☃man"`
		Valid     string `json:"温度 !#$%&()*+-./:;<=>?@[]^_{|}~"`
		Dash      string `json:"-,"`
		Hidden    string `json:"-"`
	}
	type fallback struct {
		Fields
		Mode string `json:"mode" jsonschema:"enum=fast,enum=safe"`
	}
	fields := Fields{Backslash: "hello", Quote: 7, Control: "control", Symbol: "snow", Valid: "valid", Dash: "dash", Hidden: "hidden"}
	tests := []struct {
		name      string
		raw       func() (json.RawMessage, error)
		value     any
		wantCount int
	}{
		{name: "native", raw: SchemaForRaw[Fields], value: fields, wantCount: 6},
		{name: "enum fallback", raw: SchemaForRaw[fallback], value: fallback{Fields: fields, Mode: "fast"}, wantCount: 7},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			raw, err := test.raw()
			require.NoError(t, err)
			var schema jsonschema.Schema
			require.NoError(t, json.Unmarshal(raw, &schema))
			payload, err := json.Marshal(test.value)
			require.NoError(t, err)
			var value map[string]any
			require.NoError(t, json.Unmarshal(payload, &value))
			assert.Len(t, schema.Properties, test.wantCount)
			assert.Len(t, value, test.wantCount)
			for name, fieldValue := range value {
				require.Contains(t, schema.Properties, name)
				switch fieldValue {
				case "hello":
					assert.Equal(t, "Preserved description", schema.Properties[name].Description)
				case "7":
					assert.Equal(t, "string", schema.Properties[name].Type)
				case "control":
					assert.NotContains(t, schema.Required, name)
				}
			}
			resolved, err := schema.Resolve(nil)
			require.NoError(t, err)
			require.NoError(t, resolved.Validate(value))
		})
	}
}

func TestSchemaForRaw_InvalidJSONTagEmbedding(t *testing.T) {
	type Embedded struct {
		Value string `json:"value"`
	}
	//nolint:staticcheck // Anonymous promotion depends on whether the runtime accepts the tag name.
	type request struct {
		Embedded `json:"bad\\name"`
	}
	raw, err := SchemaForRaw[request]()
	require.NoError(t, err)
	var schema jsonschema.Schema
	require.NoError(t, json.Unmarshal(raw, &schema))
	payload, err := json.Marshal(request{Embedded: Embedded{Value: "hello"}})
	require.NoError(t, err)
	var value map[string]any
	require.NoError(t, json.Unmarshal(payload, &value))
	require.Len(t, schema.Properties, 1)
	for name := range value {
		require.Contains(t, schema.Properties, name)
	}
	resolved, err := schema.Resolve(nil)
	require.NoError(t, err)
	require.NoError(t, resolved.Validate(value))
}

func TestSchemaForRaw_InvalidJSONTagDominance(t *testing.T) {
	//nolint:staticcheck // Exercise dominance after the runtime resolves the tag name.
	type Invalid struct {
		Value string `json:"bad\\name"`
	}
	type Tagged struct {
		Other int `json:"Value"`
	}
	type request struct {
		Invalid
		Tagged
	}
	raw, err := SchemaForRaw[request]()
	require.NoError(t, err)
	var schema jsonschema.Schema
	require.NoError(t, json.Unmarshal(raw, &schema))
	payload, err := json.Marshal(request{Invalid: Invalid{Value: "ignored"}, Tagged: Tagged{Other: 7}})
	require.NoError(t, err)
	var value map[string]any
	require.NoError(t, json.Unmarshal(payload, &value))
	require.Len(t, schema.Properties, len(value))
	require.Contains(t, schema.Properties, "Value")
	require.Equal(t, "integer", schema.Properties["Value"].Type)
	resolved, err := schema.Resolve(nil)
	require.NoError(t, err)
	require.NoError(t, resolved.Validate(value))
}

func TestSchemaForRaw_InvalidJSONTagLosingAnnotations(t *testing.T) {
	type Tagged struct {
		Other string `json:"Value" jsonschema_description:"Selected field"`
	}
	//nolint:staticcheck // This tag falls back to Value with the original JSON implementation.
	type Invalid struct {
		Value string `json:"bad\\name" jsonschema_description:"Ignored field"`
	}
	//nolint:staticcheck // The competing field also carries an enum for the fallback path.
	type InvalidEnum struct {
		Value string `json:"bad\\name" jsonschema:"enum=ignored" jsonschema_description:"Ignored field"`
	}
	type native struct {
		Tagged
		Invalid
	}
	type fallback struct {
		Tagged
		InvalidEnum
		Mode string `json:"mode" jsonschema:"enum=safe"`
	}
	tagged := Tagged{Other: "hello"}
	tests := []struct {
		name  string
		raw   func() (json.RawMessage, error)
		input any
	}{
		{name: "native", raw: SchemaForRaw[native], input: native{Tagged: tagged}},
		{name: "enum fallback", raw: SchemaForRaw[fallback], input: fallback{Tagged: tagged, InvalidEnum: InvalidEnum{Value: "ignored"}, Mode: "safe"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			raw, err := test.raw()
			require.NoError(t, err)
			var schema jsonschema.Schema
			require.NoError(t, json.Unmarshal(raw, &schema))
			require.Contains(t, schema.Properties, "Value")
			property := schema.Properties["Value"]
			assert.Equal(t, "Selected field", property.Description)
			assert.Empty(t, property.Enum)

			payload, err := json.Marshal(test.input)
			require.NoError(t, err)
			var value map[string]any
			require.NoError(t, json.Unmarshal(payload, &value))
			assert.Equal(t, "hello", value["Value"])
			resolved, err := schema.Resolve(nil)
			require.NoError(t, err)
			require.NoError(t, resolved.Validate(value))
		})
	}
}

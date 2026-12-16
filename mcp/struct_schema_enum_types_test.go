package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSchemaFor_EnumTagValueTypes verifies that enum tag values are emitted
// with the field's JSON type. Emitting them as strings for a non-string
// field produces a schema no value can satisfy, e.g.
// {"type":"integer","enum":["1","2"]}. Values are parsed at the field's
// numeric width, so a value the field cannot hold (128 for int8, 1e40 for
// float32) stays a string like any other unparseable value. Non-finite
// float values (NaN, Inf) have no JSON representation, so they stay strings.
func TestSchemaFor_EnumTagValueTypes(t *testing.T) {
	type request struct {
		Count   int     `json:"count" jsonschema:"enum=1,enum=2"`
		Offset  int64   `json:"offset" jsonschema:"enum=-1,enum=0"`
		Size    uint    `json:"size" jsonschema:"enum=10,enum=20"`
		Ratio   float64 `json:"ratio" jsonschema:"enum=0.5,enum=1.5"`
		Limit   float64 `json:"limit" jsonschema:"enum=NaN,enum=+Inf,enum=-Inf,enum=2.5"`
		Small   int8    `json:"small" jsonschema:"enum=127,enum=128"`
		Tiny    uint8   `json:"tiny" jsonschema:"enum=255,enum=256"`
		Precise float32 `json:"precise" jsonschema:"enum=0.1,enum=16777217,enum=1e40"`
		Enabled bool    `json:"enabled" jsonschema:"enum=true,enum=false"`
		Level   *int    `json:"level" jsonschema:"enum=1,enum=2"`
		Mode    string  `json:"mode" jsonschema:"enum=fast,enum=safe"`
		Maybe   *string `json:"maybe" jsonschema:"enum=fast,enum=safe"`
	}

	raw, err := SchemaForRaw[request]()
	require.NoError(t, err)

	var schema struct {
		Properties map[string]struct {
			Type any   `json:"type"`
			Enum []any `json:"enum"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(raw, &schema))

	tests := []struct {
		name string
		want []any
	}{
		{name: "count", want: []any{float64(1), float64(2)}},
		{name: "offset", want: []any{float64(-1), float64(0)}},
		{name: "size", want: []any{float64(10), float64(20)}},
		{name: "ratio", want: []any{0.5, 1.5}},
		{name: "limit", want: []any{"NaN", "+Inf", "-Inf", 2.5}},
		{name: "small", want: []any{float64(127), "128"}},
		{name: "tiny", want: []any{float64(255), "256"}},
		{name: "precise", want: []any{0.1, float64(16777216), "1e40"}},
		{name: "enabled", want: []any{true, false}},
		{name: "level", want: []any{float64(1), float64(2), nil}},
		{name: "mode", want: []any{"fast", "safe"}},
		{name: "maybe", want: []any{"fast", "safe", nil}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prop, ok := schema.Properties[tt.name]
			require.True(t, ok, "missing property %q in %s", tt.name, raw)
			assert.Equal(t, tt.want, prop.Enum)
		})
	}
}

// TestSchemaFor_EnumTagHiddenEmbeddedField verifies that annotations from a
// hidden embedded field are not applied to the selected JSON property: an
// embedded int field sharing a JSON name with a shallower string field must
// not put a numeric enum on the string property.
func TestSchemaFor_EnumTagHiddenEmbeddedField(t *testing.T) {
	type embedded struct {
		Hidden int `json:"value" jsonschema:"enum=1"`
	}
	type request struct {
		Value string `json:"value"`
		embedded
	}

	raw, err := SchemaForRaw[request]()
	require.NoError(t, err)

	var schema struct {
		Properties map[string]struct {
			Type any   `json:"type"`
			Enum []any `json:"enum"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(raw, &schema))

	prop, ok := schema.Properties["value"]
	require.True(t, ok, "missing property %q in %s", "value", raw)
	assert.Equal(t, "string", prop.Type)
	assert.Empty(t, prop.Enum)
}

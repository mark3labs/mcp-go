package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nilSafeArguments encodes its nil value as an object.
type nilSafeArguments map[string]any

func (a nilSafeArguments) MarshalJSON() ([]byte, error) {
	return []byte(`{"custom":true}`), nil
}

func TestCallToolParamsMarshalArguments(t *testing.T) {
	tests := []struct {
		name      string
		arguments any
		want      string
	}{
		{name: "absent", want: `{"name":"x"}`},
		{name: "nil map", arguments: map[string]any(nil), want: `{"name":"x"}`},
		{name: "nil map with its own encoding", arguments: nilSafeArguments(nil), want: `{"name":"x","arguments":{"custom":true}}`},
		{name: "empty map", arguments: map[string]any{}, want: `{"name":"x","arguments":{}}`},
		{name: "null value inside", arguments: map[string]any{"a": nil}, want: `{"name":"x","arguments":{"a":null}}`},
		{name: "escaped and wide values", arguments: json.RawMessage(`{"a":"<&>","b":9007199254740993}`), want: `{"name":"x","arguments":{"a":"\u003c\u0026\u003e","b":9007199254740993}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := json.Marshal(CallToolParams{Name: "x", Arguments: tt.arguments})
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(got))
		})
	}

	_, err := json.Marshal(CallToolParams{Name: "x", Arguments: func() {}})
	var unsupported *json.UnsupportedTypeError
	assert.ErrorAs(t, err, &unsupported)
}

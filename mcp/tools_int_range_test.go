package mcp

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCallToolRequest_IntOutOfRangeFloat(t *testing.T) {
	tests := []struct {
		name  string
		value float64
	}{
		{"huge positive", 1e30},
		{"huge negative", -1e30},
		{"positive infinity", math.Inf(1)},
		{"negative infinity", math.Inf(-1)},
		{"not a number", math.NaN()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := CallToolRequest{Params: CallToolParams{Arguments: map[string]any{
				"count": tt.value,
				"ids":   []any{1.0, tt.value, 3.0},
			}}}

			assert.Equal(t, 42, request.GetInt("count", 42))
			_, err := request.RequireInt("count")
			require.EqualError(t, err, `argument "count" cannot be converted to int`)

			assert.Equal(t, []int{1, 3}, request.GetIntSlice("ids", nil))
			_, err = request.RequireIntSlice("ids")
			require.EqualError(t, err, `item 1 in argument "ids" cannot be converted to int`)
		})
	}
}

func TestCallToolRequest_IntOutOfRangeWireValue(t *testing.T) {
	var request CallToolRequest
	require.NoError(t, json.Unmarshal(
		[]byte(`{"params":{"name":"lookup","arguments":{"count":1e30,"ids":[1,1e30]}}}`),
		&request,
	))

	assert.Equal(t, 42, request.GetInt("count", 42))
	_, err := request.RequireInt("count")
	require.EqualError(t, err, `argument "count" cannot be converted to int`)
	_, err = request.RequireIntSlice("ids")
	require.EqualError(t, err, `item 1 in argument "ids" cannot be converted to int`)
}

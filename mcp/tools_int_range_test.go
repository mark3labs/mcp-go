package mcp

import (
	"encoding/json"
	"math"
	"math/big"
	"strconv"
	"strings"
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

func TestCallToolRequest_RejectsRawNumbersThatRoundIntoIntRange(t *testing.T) {
	minimum := big.NewInt(int64(math.MinInt))
	belowMin := new(big.Int).Sub(minimum, big.NewInt(1)).String()
	tests := []struct {
		name string
		raw  string
	}{
		{"integer", belowMin},
		{"decimal", belowMin + ".0"},
		{"fraction outside range", belowMin + ".5"},
		{"exponent", belowMin + "0e-1"},
		{"long decimal", belowMin + "." + strings.Repeat("0", 70)},
		{"long exponent", belowMin + strings.Repeat("0", 70) + "E-70"},
		{"shifted fraction", "-0." + strings.Repeat("0", 70) + belowMin[1:] + "e" + strconv.Itoa(70+len(belowMin)-1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var request CallToolRequest
			require.NoError(t, json.Unmarshal(
				[]byte(`{"params":{"name":"lookup","arguments":{"count":`+tt.raw+`,"ids":[1,`+tt.raw+`]}}}`),
				&request,
			))

			assert.Equal(t, 99, request.GetInt("count", 99))
			_, err := request.RequireInt("count")
			require.EqualError(t, err, `argument "count" cannot be converted to int`)
			assert.Equal(t, []int{1}, request.GetIntSlice("ids", nil))
			_, err = request.RequireIntSlice("ids")
			require.EqualError(t, err, `item 1 in argument "ids" cannot be converted to int`)

			args := request.GetArguments()
			args["count"] = float64(42)
			args["ids"].([]any)[1] = float64(42)
			assert.Equal(t, 42, request.GetInt("count", 99))
			count, err := request.RequireInt("count")
			require.NoError(t, err)
			assert.Equal(t, 42, count)
			assert.Equal(t, []int{1, 42}, request.GetIntSlice("ids", nil))
			ids, err := request.RequireIntSlice("ids")
			require.NoError(t, err)
			assert.Equal(t, []int{1, 42}, ids)
		})
	}
}

func TestCallToolRequest_IntTruncatesFractionsInsideRange(t *testing.T) {
	minimum := strconv.Itoa(math.MinInt)
	tests := []struct {
		name string
		raw  string
	}{
		{"decimal", minimum + ".9"},
		{"long decimal", minimum + ".9" + strings.Repeat("0", 70)},
		{"long exponent", minimum + strings.Repeat("0", 70) + "e-70"},
		{"shifted fraction", "-0." + strings.Repeat("0", 70) + minimum[1:] + "9e" + strconv.Itoa(70+len(minimum)-1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var request CallToolRequest
			require.NoError(t, json.Unmarshal(
				[]byte(`{"params":{"name":"lookup","arguments":{"count":`+tt.raw+`,"ids":[`+tt.raw+`]}}}`),
				&request,
			))

			assert.Equal(t, math.MinInt, request.GetInt("count", 99))
			count, err := request.RequireInt("count")
			require.NoError(t, err)
			assert.Equal(t, math.MinInt, count)
			assert.Equal(t, []int{math.MinInt}, request.GetIntSlice("ids", nil))
			ids, err := request.RequireIntSlice("ids")
			require.NoError(t, err)
			assert.Equal(t, []int{math.MinInt}, ids)
		})
	}
}

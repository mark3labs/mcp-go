package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFloatArgumentsWithUseNumber(t *testing.T) {
	var req CallToolRequest
	decoder := json.NewDecoder(strings.NewReader(`{"weight":1.5,"values":[2,-3.25,4e-1,"5"],"invalid":[1,1e400]}`))
	decoder.UseNumber()
	require.NoError(t, decoder.Decode(&req.Params.Arguments))

	assert.Equal(t, 1.5, req.GetFloat("weight", 0))
	weight, err := req.RequireFloat("weight")
	require.NoError(t, err)
	assert.Equal(t, 1.5, weight)

	want := []float64{2, -3.25, 0.4, 5}
	assert.Equal(t, want, req.GetFloatSlice("values", nil))
	values, err := req.RequireFloatSlice("values")
	require.NoError(t, err)
	assert.Equal(t, want, values)

	assert.Equal(t, []float64{1}, req.GetFloatSlice("invalid", nil))
	_, err = req.RequireFloatSlice("invalid")
	require.ErrorContains(t, err, "item 1")
}

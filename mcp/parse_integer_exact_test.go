package mcp

import (
	"encoding/json"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseIntegerHelpersKeepExactJSONIntegers(t *testing.T) {
	var req CallToolRequest
	require.NoError(t, json.Unmarshal([]byte(`{"method":"tools/call","params":{"name":"x","arguments":{
		"id": 9007199254740993,
		"max": 9223372036854775807,
		"umax": 18446744073709551615,
		"small": 42,
		"negzero": -0,
		"neg": -9007199254740993,
		"edge": 9007199254740992
	}}}`), &req))

	// Above 2^53 the decoded float64 rounds; the helpers must read the
	// literal, as GetInt already does.
	assert.Equal(t, int64(9007199254740993), ParseInt64(req, "id", -1))
	assert.Equal(t, uint64(9007199254740993), ParseUInt64(req, "id", 7))
	if strconv.IntSize == 64 {
		assert.Equal(t, int64(9007199254740993), int64(ParseInt(req, "id", -1)))
		assert.Equal(t, req.GetInt("id", -1), ParseInt(req, "id", -1))
	} else {
		// The value does not fit a 32-bit int.
		assert.Equal(t, -1, ParseInt(req, "id", -1))
	}

	// The largest values are in range and must not fall back to the default.
	assert.Equal(t, int64(9223372036854775807), ParseInt64(req, "max", -1))
	assert.Equal(t, uint64(18446744073709551615), ParseUInt64(req, "umax", 7))

	// Values that do not fit, still return the default.
	assert.Equal(t, int32(-1), ParseInt32(req, "id", -1))
	assert.Equal(t, int64(-1), ParseInt64(req, "umax", -1))

	// JSON -0 is still an unsigned zero, as before.
	assert.Equal(t, uint64(0), ParseUInt64(req, "negzero", 7))
	assert.Equal(t, uint8(0), ParseUInt8(req, "negzero", 7))

	// Negative values and the 2^53 boundary keep their literal too.
	assert.Equal(t, int64(-9007199254740993), ParseInt64(req, "neg", 1))
	assert.Equal(t, int64(9007199254740992), ParseInt64(req, "edge", -1))

	// Ordinary values are unchanged.
	assert.Equal(t, int8(42), ParseInt8(req, "small", -1))
	assert.Equal(t, uint16(42), ParseUInt16(req, "small", 0))

	// Below 2^53 the decoded value is used as it stands, so a handler's
	// change to it is kept.
	req.GetArguments()["small"] = float64(7)
	assert.Equal(t, int8(7), ParseInt8(req, "small", -1))
}

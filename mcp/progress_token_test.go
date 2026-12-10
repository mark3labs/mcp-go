package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMetaUnmarshalPreservesLargeIntegerProgressToken checks that integers
// above 2^53 survive decoding unchanged; encoding/json would round
// 9007199254740993 to 9007199254740992 when decoding into any.
func TestMetaUnmarshalPreservesLargeIntegerProgressToken(t *testing.T) {
	const wire = `{"progressToken":9007199254740993}`

	var meta Meta
	require.NoError(t, json.Unmarshal([]byte(wire), &meta))
	assert.Equal(t, int64(9007199254740993), meta.ProgressToken)

	encoded, err := json.Marshal(&meta)
	require.NoError(t, err)
	assert.Equal(t, wire, string(encoded))
}

// TestCallToolRequestPreservesLargeIntegerProgressToken checks the request
// path: a tool call whose _meta carries a large integer token must keep it
// exactly through decode and re-encode.
func TestCallToolRequestPreservesLargeIntegerProgressToken(t *testing.T) {
	const wire = `{"method":"tools/call","params":{"name":"work","_meta":{"progressToken":9007199254740993}}}`

	var request CallToolRequest
	require.NoError(t, json.Unmarshal([]byte(wire), &request))
	require.NotNil(t, request.Params.Meta)
	assert.Equal(t, int64(9007199254740993), request.Params.Meta.ProgressToken)

	encoded, err := json.Marshal(request.Params.Meta.ProgressToken)
	require.NoError(t, err)
	assert.Equal(t, "9007199254740993", string(encoded))
}

// TestProgressNotificationParamsPreserveProgressToken checks the typed
// progress notification decoder for integer, string and small integer tokens.
func TestProgressNotificationParamsPreserveProgressToken(t *testing.T) {
	tests := []struct {
		name  string
		wire  string
		token ProgressToken
	}{
		{
			name:  "large integer token",
			wire:  `{"progressToken":9007199254740993,"progress":1,"total":2}`,
			token: int64(9007199254740993),
		},
		{
			name:  "string token",
			wire:  `{"progressToken":"tok-1","progress":1}`,
			token: "tok-1",
		},
		{
			name:  "small integer token",
			wire:  `{"progressToken":7,"progress":1}`,
			token: int64(7),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var params ProgressNotificationParams
			require.NoError(t, json.Unmarshal([]byte(tc.wire), &params))
			assert.Equal(t, tc.token, params.ProgressToken)
			assert.Equal(t, float64(1), params.Progress)

			encoded, err := json.Marshal(&params)
			require.NoError(t, err)
			assert.Contains(t, string(encoded), `"progressToken":`+mustTokenJSON(t, tc.token))
		})
	}
}

// TestProgressTokenBeyondInt64KeepsExactDigits checks that an integer literal
// too large for int64 keeps its exact digits instead of being rounded through
// float64. The encoded text is compared as a string, because assert.JSONEq
// decodes both sides through float64 and would accept the rounded form.
func TestProgressTokenBeyondInt64KeepsExactDigits(t *testing.T) {
	const wire = `{"progressToken":123456789012345678901234567890}`

	var meta Meta
	require.NoError(t, json.Unmarshal([]byte(wire), &meta))

	encoded, err := json.Marshal(&meta)
	require.NoError(t, err)
	assert.Equal(t, wire, string(encoded))
}

// TestProgressTokenFractionalRoundTrips checks that a fractional token is
// re-encoded without changing its digits.
func TestProgressTokenFractionalRoundTrips(t *testing.T) {
	const wire = `{"progressToken":1.5}`

	var meta Meta
	require.NoError(t, json.Unmarshal([]byte(wire), &meta))

	encoded, err := json.Marshal(&meta)
	require.NoError(t, err)
	assert.Equal(t, wire, string(encoded))
}

// mustTokenJSON encodes a progress token for substring comparison.
func mustTokenJSON(t *testing.T, token ProgressToken) string {
	t.Helper()
	encoded, err := json.Marshal(token)
	require.NoError(t, err)
	return string(encoded)
}

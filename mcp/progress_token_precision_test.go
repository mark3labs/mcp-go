package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProgressTokenPreservesLargeIntegers(t *testing.T) {
	const token = "9007199254740993"
	const notification = `{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":9007199254740993,"progress":1}}`

	t.Run("request metadata", func(t *testing.T) {
		var request CallToolRequest
		require.NoError(t, json.Unmarshal([]byte(`{"method":"tools/call","params":{"name":"work","_meta":{"progressToken":`+token+`}}}`), &request))
		require.NotNil(t, request.Params.Meta)
		encoded, err := json.Marshal(request.Params.Meta.ProgressToken)
		require.NoError(t, err)
		assert.Equal(t, token, string(encoded))
	})

	t.Run("generic notification params", func(t *testing.T) {
		var message JSONRPCNotification
		require.NoError(t, json.Unmarshal([]byte(notification), &message))
		encoded, err := json.Marshal(message.Params.AdditionalFields["progressToken"])
		require.NoError(t, err)
		assert.Equal(t, token, string(encoded))
	})

	t.Run("notification metadata", func(t *testing.T) {
		var message JSONRPCNotification
		require.NoError(t, json.Unmarshal([]byte(`{"jsonrpc":"2.0","method":"notifications/progress","params":{"_meta":{"progressToken":`+token+`},"progress":1}}`), &message))
		encoded, err := json.Marshal(message.Params.Meta["progressToken"])
		require.NoError(t, err)
		assert.Equal(t, token, string(encoded))
	})

	t.Run("typed progress notification", func(t *testing.T) {
		var message ProgressNotification
		require.NoError(t, json.Unmarshal([]byte(notification), &message))
		encoded, err := json.Marshal(message.Params.ProgressToken)
		require.NoError(t, err)
		assert.Equal(t, token, string(encoded))
	})

	t.Run("string token unchanged", func(t *testing.T) {
		var meta Meta
		require.NoError(t, json.Unmarshal([]byte(`{"progressToken":"`+token+`"}`), &meta))
		assert.Equal(t, token, meta.ProgressToken)
	})

	t.Run("small integer unchanged", func(t *testing.T) {
		var meta Meta
		require.NoError(t, json.Unmarshal([]byte(`{"progressToken":7}`), &meta))
		assert.Equal(t, float64(7), meta.ProgressToken)
	})
}

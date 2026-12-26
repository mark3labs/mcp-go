package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSubscriptionIDRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		id   string
		want any
	}{
		{"large integer", "9007199254740993", json.Number("9007199254740993")},
		{"beyond int64", "18446744073709551615", json.Number("18446744073709551615")},
		{"small integer", "7", float64(7)},
		{"numeric string", `"9007199254740993"`, "9007199254740993"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			meta := `{"io.modelcontextprotocol/subscriptionId":` + tt.id + `,"other":1}`
			ack := []byte(`{"jsonrpc":"2.0","method":"notifications/subscriptions/acknowledged","params":{"notifications":{"toolsListChanged":true},"_meta":` + meta + `}}`)

			var notification JSONRPCNotification
			require.NoError(t, json.Unmarshal(ack, &notification))
			assert.Equal(t, tt.want, notification.Params.Meta[MetaKeySubscriptionID])
			assert.Equal(t, float64(1), notification.Params.Meta["other"])

			var typed SubscriptionsAcknowledgedNotification
			require.NoError(t, json.Unmarshal(ack, &typed))
			assert.Equal(t, tt.want, typed.Params.Meta[MetaKeySubscriptionID])
			assert.True(t, typed.Params.Notifications.ToolsListChanged)

			var result SubscriptionsListenResult
			require.NoError(t, json.Unmarshal([]byte(`{"_meta":`+meta+`}`), &result))
			require.NotNil(t, result.Meta)
			assert.Equal(t, tt.want, result.Meta.SubscriptionID())
			encoded, err := json.Marshal(result.Meta.SubscriptionID())
			require.NoError(t, err)
			assert.Equal(t, tt.id, string(encoded))
		})
	}
}

func TestSubscriptionsAcknowledgedParamsReuse(t *testing.T) {
	params := SubscriptionsAcknowledgedParams{Meta: map[string]any{"trace": "original"}}
	require.NoError(t, json.Unmarshal([]byte(`{"_meta":{"io.modelcontextprotocol/subscriptionId":7}}`), &params))
	assert.Equal(t, "original", params.Meta["trace"])
	require.NoError(t, json.Unmarshal([]byte(`{"notifications":{"promptsListChanged":true}}`), &params))
	assert.Equal(t, float64(7), params.Meta[MetaKeySubscriptionID])
	require.NoError(t, json.Unmarshal([]byte(`{"_meta":null}`), &params))
	assert.Nil(t, params.Meta)
	require.Error(t, json.Unmarshal([]byte(`{"_meta":[]}`), &params))
}

func TestSubscriptionsAcknowledgedParamsRepeatedMeta(t *testing.T) {
	tests := []struct {
		name string
		data string
		want map[string]any
	}{
		{
			"merge",
			`{"_meta":{"io.modelcontextprotocol/subscriptionId":7},"_meta":{"trace":"x"}}`,
			map[string]any{MetaKeySubscriptionID: float64(7), "trace": "x"},
		},
		{
			"clear before merging",
			`{"_meta":{"trace":"old"},"_meta":null,"_meta":{"io.modelcontextprotocol/subscriptionId":7}}`,
			map[string]any{MetaKeySubscriptionID: float64(7)},
		},
		{
			"merge large ID",
			`{"_meta":{"io.modelcontextprotocol/subscriptionId":9007199254740993},"_meta":{"trace":"x"}}`,
			map[string]any{MetaKeySubscriptionID: json.Number("9007199254740993"), "trace": "x"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var params SubscriptionsAcknowledgedParams
			require.NoError(t, json.Unmarshal([]byte(tt.data), &params))
			assert.Equal(t, tt.want, params.Meta)
		})
	}
}

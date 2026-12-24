package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPollEventsParams_NilCursorIsSentAsNull(t *testing.T) {
	encoded, err := json.Marshal(PollEventsParams{Name: "tick"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"name":"tick","cursor":null}`, string(encoded))
}

func TestPollEventsResult_RequiresAnEventsArray(t *testing.T) {
	var result PollEventsResult
	require.NoError(t, json.Unmarshal([]byte(`{"events":[],"cursor":null,"truncated":false,"hasMore":false,"nextPollMs":1000}`), &result))
	assert.Empty(t, result.Events)
	assert.Nil(t, result.Cursor)
	assert.Equal(t, int64(1000), result.NextPollMs)

	assert.Error(t, json.Unmarshal([]byte(`{"cursor":"c"}`), &result))
	assert.Error(t, json.Unmarshal([]byte(`{"events":null,"cursor":"c"}`), &result))
}

func TestEventOccurrence_AbsentCursorIsNil(t *testing.T) {
	var occurrence EventOccurrence
	require.NoError(t, json.Unmarshal([]byte(`{"eventId":"e","name":"n","timestamp":"2026-02-19T15:30:00Z","data":{}}`), &occurrence))
	assert.Nil(t, occurrence.Cursor)
}

func TestJSONRPCErrorDetails_AsErrorReturnsTypedGeneralErrors(t *testing.T) {
	tests := []struct {
		name    string
		details JSONRPCErrorDetails
		want    error
	}{
		{"not found", JSONRPCErrorDetails{Code: NOT_FOUND, Message: "m", Data: map[string]any{"kind": "event"}}, NotFoundError{Message: "m", Kind: "event"}},
		{"forbidden", JSONRPCErrorDetails{Code: FORBIDDEN, Message: "m", Data: map[string]any{"reason": "Access revoked"}}, ForbiddenError{Message: "m", Reason: "Access revoked"}},
		{"resource exhausted", JSONRPCErrorDetails{Code: RESOURCE_EXHAUSTED, Message: "m", Data: map[string]any{"limit": "subscriptions", "max": float64(8)}}, ResourceExhaustedError{Message: "m", Limit: "subscriptions", Max: 8}},
		{"unsupported", JSONRPCErrorDetails{Code: UNSUPPORTED, Message: "m", Data: map[string]any{"feature": "inputSchema", "reason": "schema_changed"}}, UnsupportedError{Message: "m", Feature: "inputSchema", Reason: "schema_changed"}},
		{"callback endpoint", JSONRPCErrorDetails{Code: CALLBACK_ENDPOINT_ERROR, Message: "m", Data: map[string]any{"reason": "timeout"}}, CallbackEndpointError{Message: "m", Reason: "timeout"}},
		{"data of another shape", JSONRPCErrorDetails{Code: NOT_FOUND, Message: "m", Data: "text"}, NotFoundError{Message: "m"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.details.AsError())
		})
	}
}

func TestGeneralErrors_JSONRPCErrorRoundTrips(t *testing.T) {
	for _, err := range []interface {
		error
		JSONRPCError() JSONRPCError
	}{
		NotFoundError{Message: "unknown event", Kind: "event"},
		ForbiddenError{Message: "Forbidden", Reason: "Access revoked"},
		ResourceExhaustedError{Message: "limit", Limit: "subscriptions", Max: 4},
		UnsupportedError{Message: "Unsupported", Feature: "deliveryMode", Value: "push"},
		CallbackEndpointError{Message: "unreachable", Reason: "timeout"},
	} {
		encoded, marshalErr := json.Marshal(err.JSONRPCError())
		require.NoError(t, marshalErr)
		var response JSONRPCError
		require.NoError(t, json.Unmarshal(encoded, &response))
		assert.Equal(t, err, response.Error.AsError())
	}
}

func TestGeneralErrors_DefaultMessageIsTheSpecName(t *testing.T) {
	assert.Equal(t, "Forbidden", ForbiddenError{}.JSONRPCError().Error.Message)
	assert.Equal(t, `{"code":-32025,"message":"ResourceExhausted","data":{"limit":"subscriptions"}}`,
		mustJSON(t, ResourceExhaustedError{Limit: "subscriptions"}.JSONRPCError().Error))
	assert.Equal(t, `{"code":-32023,"message":"NotFound"}`, mustJSON(t, NotFoundError{}.JSONRPCError().Error))
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	encoded, err := json.Marshal(v)
	require.NoError(t, err)
	return string(encoded)
}

func TestEventsPollCarriesTheEventNameHeader(t *testing.T) {
	assert.True(t, MethodRequiresNameHeader(MethodEventsPoll))
	assert.False(t, MethodRequiresNameHeader(MethodEventsList))
	name, ok := ExtractHeaderName(MethodEventsPoll, json.RawMessage(`{"name":"incident.created"}`))
	assert.True(t, ok)
	assert.Equal(t, "incident.created", name)
}

func TestSchemaParamHeaderBindings(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Region"}}}`)
	bindings := ExtractSchemaParamHeaderBindings(schema)
	require.Len(t, bindings, 1)
	headers := GenerateParamHeadersWithBindings(bindings, json.RawMessage(`{"name":"e","arguments":{"region":"eu-west"}}`))
	assert.Equal(t, map[string]string{"Mcp-Param-Region": "eu-west"}, headers)

	assert.Error(t, ValidateSchemaParamHeaderAnnotations(json.RawMessage(`{"type":"object","properties":{"o":{"type":"object","x-mcp-header":"O"}}}`)))
}

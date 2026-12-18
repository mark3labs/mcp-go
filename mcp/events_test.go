package mcp

import (
	"encoding/json"
	"errors"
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

func TestJSONRPCErrorDetails_AsErrorReturnsEventsErrors(t *testing.T) {
	for _, code := range []int{NOT_FOUND, FORBIDDEN, RESOURCE_EXHAUSTED, UNSUPPORTED, CALLBACK_ENDPOINT_ERROR} {
		details := &JSONRPCErrorDetails{Code: code, Message: "m", Data: map[string]any{"kind": "event"}}
		var eventsErr *EventsError
		require.True(t, errors.As(details.AsError(), &eventsErr), "code %d", code)
		assert.Equal(t, code, eventsErr.Code)
		assert.Equal(t, "event", eventsErr.Data["kind"])
	}
}

func TestEventsError_JSONRPCError(t *testing.T) {
	response := NewEventsError(UNSUPPORTED, "Unsupported", map[string]any{"feature": "deliveryMode", "value": "push"}).JSONRPCError()
	assert.Equal(t, UNSUPPORTED, response.Error.Code)
	assert.Equal(t, "Unsupported", response.Error.Message)
	assert.Equal(t, map[string]any{"feature": "deliveryMode", "value": "push"}, response.Error.Data)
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

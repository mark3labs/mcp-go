package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInputRequestRoundTrip(t *testing.T) {
	tests := []struct {
		name    string
		request InputRequest
		wire    string
	}{
		{
			name: "elicitation",
			request: NewElicitationInputRequest(ElicitationParams{
				Mode:    ElicitationModeForm,
				Message: "What is your name?",
			}),
			wire: `{"method":"elicitation/create","params":{"mode":"form","message":"What is your name?"}}`,
		},
		{
			name: "sampling",
			request: NewSamplingInputRequest(CreateMessageParams{
				Messages:  []SamplingMessage{{Role: RoleUser, Content: NewTextContent("hi")}},
				MaxTokens: 100,
			}),
			wire: `{"method":"sampling/createMessage","params":{"messages":[{"role":"user","content":{"type":"text","text":"hi"}}],"maxTokens":100}}`,
		},
		{
			name:    "roots",
			request: NewRootsInputRequest(),
			wire:    `{"method":"roots/list"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			encoded, err := json.Marshal(tt.request)
			require.NoError(t, err)
			assert.JSONEq(t, tt.wire, string(encoded))

			var decoded InputRequest
			require.NoError(t, json.Unmarshal(encoded, &decoded))
			assert.Equal(t, tt.request.Method, decoded.Method)

			switch tt.request.Method {
			case MethodElicitationCreate:
				require.NotNil(t, decoded.Elicitation)
				assert.Equal(t, tt.request.Elicitation.Message, decoded.Elicitation.Message)
			case MethodSamplingCreateMessage:
				require.NotNil(t, decoded.Sampling)
				assert.Equal(t, tt.request.Sampling.MaxTokens, decoded.Sampling.MaxTokens)
			case MethodListRoots:
				require.NotNil(t, decoded.Roots)
			}
		})
	}
}

func TestInputRequestRejectsUnknownMethods(t *testing.T) {
	var request InputRequest
	err := json.Unmarshal([]byte(`{"method":"tools/call","params":{}}`), &request)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported input request method")

	_, err = json.Marshal(InputRequest{Method: "tools/call"})
	require.Error(t, err)
}

func TestInputResponseDecodesAgainstItsRequest(t *testing.T) {
	// An input response carries no method of its own: the variant is decided
	// by the request it answers, so decoding is deferred until they are paired
	// up.
	requests := InputRequests{
		"who":   NewElicitationInputRequest(ElicitationParams{Message: "name?"}),
		"guess": NewSamplingInputRequest(CreateMessageParams{MaxTokens: 10}),
		"where": NewRootsInputRequest(),
	}

	wire := `{
		"who":   {"action":"accept","content":{"name":"Ada"}},
		"guess": {"model":"test-model","role":"assistant","content":{"type":"text","text":"hi"}},
		"where": {"roots":[{"uri":"file:///tmp","name":"tmp"}]}
	}`

	var responses InputResponses
	require.NoError(t, json.Unmarshal([]byte(wire), &responses))
	require.NoError(t, responses.DecodeFor(requests))

	require.NotNil(t, responses["who"].Elicitation)
	assert.Equal(t, ElicitationResponseActionAccept, responses["who"].Elicitation.Action)

	require.NotNil(t, responses["guess"].Sampling)
	assert.Equal(t, "test-model", responses["guess"].Sampling.Model)

	require.NotNil(t, responses["where"].Roots)
	require.Len(t, responses["where"].Roots.Roots, 1)
	assert.Equal(t, "file:///tmp", responses["where"].Roots.Roots[0].URI)
}

func TestInputResponseRoundTrip(t *testing.T) {
	response := NewElicitationInputResponse(ElicitationResult{
		ElicitationResponse: ElicitationResponse{
			Action:  ElicitationResponseActionAccept,
			Content: map[string]any{"name": "Ada"},
		},
	})

	encoded, err := json.Marshal(response)
	require.NoError(t, err)
	assert.JSONEq(t, `{"action":"accept","content":{"name":"Ada"}}`, string(encoded))

	var decoded InputResponse
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.NoError(t, decoded.DecodeFor(MethodElicitationCreate))
	assert.Equal(t, ElicitationResponseActionAccept, decoded.Elicitation.Action)
}

func TestInputResponseDecodeForRejectsNull(t *testing.T) {
	tests := []struct {
		name   string
		method MCPMethod
	}{
		{name: "elicitation", method: MethodElicitationCreate},
		{name: "sampling", method: MethodSamplingCreateMessage},
		{name: "roots", method: MethodListRoots},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, raw := range []string{"null", " \t null \r\n"} {
				var response InputResponse
				require.NoError(t, response.UnmarshalJSON([]byte(raw)))
				err := response.DecodeFor(tt.method)
				require.Error(t, err)
				assert.Contains(t, err.Error(), "must be an object, not null")
				assert.Nil(t, response.Elicitation)
				assert.Nil(t, response.Sampling)
				assert.Nil(t, response.Roots)
			}
		})
	}
}

func TestInputResponseDecodeForSamplingRequiredFields(t *testing.T) {
	tests := []struct {
		name      string
		wire      string
		wantError bool
	}{
		{name: "empty object", wire: "{}", wantError: true},
		{name: "missing role", wire: "{\"model\":\"m\",\"content\":{\"type\":\"text\",\"text\":\"ok\"}}", wantError: true},
		{name: "missing model", wire: "{\"role\":\"assistant\",\"content\":{\"type\":\"text\",\"text\":\"ok\"}}", wantError: true},
		{name: "missing content", wire: "{\"role\":\"assistant\",\"model\":\"m\"}", wantError: true},
		{name: "null model", wire: "{\"role\":\"assistant\",\"model\":null,\"content\":{}}", wantError: true},
		{name: "null content", wire: "{\"role\":\"assistant\",\"model\":\"m\",\"content\":null}", wantError: true},
		{name: "invalid role", wire: "{\"role\":\"system\",\"model\":\"m\",\"content\":{}}", wantError: true},
		{name: "wrong model type", wire: "{\"role\":\"assistant\",\"model\":42,\"content\":{}}", wantError: true},
		{name: "empty model", wire: "{\"role\":\"assistant\",\"model\":\"\",\"content\":{\"type\":\"text\",\"text\":\"ok\"}}"},
		{name: "content array", wire: "{\"role\":\"user\",\"model\":\"m\",\"content\":[{\"type\":\"text\",\"text\":\"ok\"}]}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var response InputResponse
			require.NoError(t, json.Unmarshal([]byte(tt.wire), &response))
			err := response.DecodeFor(MethodSamplingCreateMessage)
			if tt.wantError {
				require.Error(t, err)
				assert.Nil(t, response.Sampling)
			} else {
				require.NoError(t, err)
				require.NotNil(t, response.Sampling)
				encoded, err := json.Marshal(response)
				require.NoError(t, err)
				assert.JSONEq(t, tt.wire, string(encoded))
			}
		})
	}
}

func TestInputResponseDecodeForTypedSamplingRequiredFields(t *testing.T) {
	tests := []struct {
		name      string
		response  InputResponse
		wantError bool
	}{
		{name: "missing result", wantError: true},
		{name: "empty result", response: NewSamplingInputResponse(CreateMessageResult{}), wantError: true},
		{name: "missing content", response: NewSamplingInputResponse(CreateMessageResult{
			SamplingMessage: SamplingMessage{Role: RoleAssistant},
		}), wantError: true},
		{name: "valid empty model", response: NewSamplingInputResponse(CreateMessageResult{
			SamplingMessage: SamplingMessage{Role: RoleAssistant, Content: NewTextContent("ok")},
		})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.response.DecodeFor(MethodSamplingCreateMessage)
			if tt.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestTypedSamplingValidationMatchesWire(t *testing.T) {
	tests := []struct {
		name              string
		content           any
		wantError         bool
		wantEncodingError bool
	}{
		{name: "nil slice", content: []Content(nil), wantError: true},
		{name: "nil pointer", content: (*TextContent)(nil), wantError: true},
		{name: "nil map", content: map[string]any(nil), wantError: true},
		{name: "null raw JSON", content: json.RawMessage(`null`), wantError: true},
		{name: "number", content: 42, wantError: true},
		{name: "missing text", content: map[string]any{"type": "text"}, wantError: true},
		{name: "null array element", content: []Content{nil}, wantError: true},
		{name: "unencodable content", content: make(chan int), wantError: true, wantEncodingError: true},
		{name: "empty slice", content: []Content{}},
		{name: "text", content: NewTextContent("ok")},
		{name: "exact typed integer", content: NewToolUseContent("call", "tool", map[string]any{"value": int64(9007199254740993)})},
		{name: "empty tool result", content: NewToolResultContent("call", nil, false)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := NewSamplingInputResponse(CreateMessageResult{
				Model: "m", SamplingMessage: SamplingMessage{Role: RoleAssistant, Content: tt.content},
			})
			typedErr := response.DecodeFor(MethodSamplingCreateMessage)
			wire, err := json.Marshal(response)
			if tt.wantEncodingError {
				require.Error(t, typedErr)
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			var decoded InputResponse
			require.NoError(t, json.Unmarshal(wire, &decoded))
			wireErr := decoded.DecodeFor(MethodSamplingCreateMessage)
			assert.Equal(t, tt.wantError, typedErr != nil)
			assert.Equal(t, tt.wantError, wireErr != nil)
			assert.Equal(t, tt.content, response.Sampling.Content, "validation must preserve typed content")
		})
	}
}

func TestInputResponsesDecodeForIgnoresUnpairedKeys(t *testing.T) {
	requests := InputRequests{"known": NewRootsInputRequest()}

	var responses InputResponses
	require.NoError(t, json.Unmarshal([]byte(`{"known":{"roots":[]},"stray":{}}`), &responses))

	// A response the server did not ask for is left alone rather than
	// failing the whole exchange.
	require.NoError(t, responses.DecodeFor(requests))
	assert.NotNil(t, responses["known"].Roots)
	assert.Nil(t, responses["stray"].Roots)
}

func TestNewInputRequiredResult(t *testing.T) {
	result := NewInputRequiredResult(
		InputRequests{"who": NewRootsInputRequest()},
		"opaque-state",
	)

	assert.True(t, result.NeedsInput())
	assert.Equal(t, ResultTypeInputRequired, result.ResultType)
	assert.Equal(t, "opaque-state", result.RequestState)

	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"resultType": "input_required",
		"requestState": "opaque-state",
		"inputRequests": {"who": {"method": "roots/list"}}
	}`, string(encoded))
}

func TestCallToolResultCarriesMultiRoundTripFields(t *testing.T) {
	result := &CallToolResult{
		Result: Result{ResultType: ResultTypeInputRequired},
		MultiRoundTripResult: MultiRoundTripResult{
			InputRequests: InputRequests{"who": NewRootsInputRequest()},
			RequestState:  "step=1",
		},
	}
	assert.True(t, result.NeedsInput())

	encoded, err := json.Marshal(result)
	require.NoError(t, err)

	var decoded CallToolResult
	require.NoError(t, json.Unmarshal(encoded, &decoded))

	assert.True(t, decoded.NeedsInput())
	assert.Equal(t, "step=1", decoded.RequestState)
	require.Contains(t, decoded.InputRequests, "who")
	assert.Equal(t, MethodListRoots, decoded.InputRequests["who"].Method)
}

func TestCallToolResultOmitsMultiRoundTripFieldsWhenUnused(t *testing.T) {
	// An ordinary result answered to a client on an earlier protocol version
	// must look exactly as it did before this revision.
	result := NewToolResultText("hello")

	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	assert.JSONEq(t, `{"content":[{"type":"text","text":"hello"}]}`, string(encoded))
}

func TestCallToolParamsCarryInputResponses(t *testing.T) {
	params := CallToolParams{
		Name:      "greet",
		Arguments: map[string]any{"formal": true},
		MultiRoundTripParams: MultiRoundTripParams{
			RequestState: "step=1",
			InputResponses: InputResponses{
				"who": NewElicitationInputResponse(ElicitationResult{
					ElicitationResponse: ElicitationResponse{Action: ElicitationResponseActionAccept},
				}),
			},
		},
	}

	encoded, err := json.Marshal(params)
	require.NoError(t, err)

	var decoded CallToolParams
	require.NoError(t, json.Unmarshal(encoded, &decoded))

	assert.Equal(t, "greet", decoded.Name)
	assert.Equal(t, "step=1", decoded.RequestState)
	require.Contains(t, decoded.InputResponses, "who")

	response := decoded.InputResponses["who"]
	require.NoError(t, response.DecodeFor(MethodElicitationCreate))
	assert.Equal(t, ElicitationResponseActionAccept, response.Elicitation.Action)
}

func TestCallToolParamsPreserveRawArgumentsAlongsideRoundTripFields(t *testing.T) {
	// Raw arguments are preserved to avoid precision loss; that must not drop
	// the multi round-trip fields travelling beside them.
	wire := `{
		"name": "inc",
		"arguments": {"n": 9007199254740993},
		"requestState": "step=2",
		"inputResponses": {"who": {"roots": []}}
	}`

	var params CallToolParams
	require.NoError(t, json.Unmarshal([]byte(wire), &params))
	assert.Equal(t, "step=2", params.RequestState)
	require.Contains(t, params.InputResponses, "who")

	encoded, err := json.Marshal(params)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), "9007199254740993", "raw arguments survive")
	assert.Contains(t, string(encoded), "step=2")
}

// Sampling content reaches handlers typed on the sampling/createMessage path;
// the multi round-trip path must not hand them generic JSON maps instead.
func TestInputSamplingPayloadsDecodeTypedContent(t *testing.T) {
	var request InputRequest
	require.NoError(t, json.Unmarshal([]byte(`{
		"method": "sampling/createMessage",
		"params": {"maxTokens": 10, "messages": [
			{"role": "user", "content": {"type": "text", "text": "hi"}},
			{"role": "user", "content": [{"type": "text", "text": "a"}, {"type": "text", "text": "b"}]}
		]}
	}`), &request))
	require.Len(t, request.Sampling.Messages, 2)
	assert.Equal(t, TextContent{Type: "text", Text: "hi"}, request.Sampling.Messages[0].Content)
	assert.Equal(t,
		[]Content{TextContent{Type: "text", Text: "a"}, TextContent{Type: "text", Text: "b"}},
		request.Sampling.Messages[1].Content)

	var response InputResponse
	require.NoError(t, json.Unmarshal(
		[]byte(`{"model":"m","role":"assistant","content":{"type":"text","text":"hello"}}`), &response))
	require.NoError(t, response.DecodeFor(MethodSamplingCreateMessage))
	assert.Equal(t, TextContent{Type: "text", Text: "hello"}, response.Sampling.Content)

	var invalid InputResponse
	require.NoError(t, json.Unmarshal([]byte(`{"model":"m","role":"assistant","content":{"type":"bogus"}}`), &invalid))
	require.Error(t, invalid.DecodeFor(MethodSamplingCreateMessage))
}

// An explicitly empty tool_result content must not turn into null when the
// decoded payload is encoded again.
func TestInputSamplingPayloadsKeepEmptyToolResultContent(t *testing.T) {
	const toolResult = `{"type":"tool_result","toolUseId":"t1","content":[]}`

	var request InputRequest
	require.NoError(t, json.Unmarshal([]byte(
		`{"method":"sampling/createMessage","params":{"maxTokens":10,"messages":[{"role":"user","content":`+toolResult+`}]}}`,
	), &request))
	encoded, err := json.Marshal(request)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"content":[]`)
	assert.NotContains(t, string(encoded), `"content":null`)

	var response InputResponse
	require.NoError(t, json.Unmarshal([]byte(`{"model":"m","role":"user","content":`+toolResult+`}`), &response))
	require.NoError(t, response.DecodeFor(MethodSamplingCreateMessage))
	encoded, err = json.Marshal(response)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"content":[]`)
	assert.NotContains(t, string(encoded), `"content":null`)
}

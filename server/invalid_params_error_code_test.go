package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHandleMessage_MalformedParamsErrorCode checks the error code for a
// request whose envelope parses but whose params do not decode into the
// method's parameter type. Params that are an object or array with contents
// that do not fit are invalid parameters (-32602): jsonrpc, id and method
// have already been parsed, so only the params can be at fault. A params
// value that is not an object or array at all is not a valid Request object
// and keeps -32600.
func TestHandleMessage_MalformedParamsErrorCode(t *testing.T) {
	tests := []struct {
		name     string
		message  string
		wantCode int
	}{
		{
			name:     "tools/call with a numeric tool name",
			message:  `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":123}}`,
			wantCode: mcp.INVALID_PARAMS,
		},
		{
			name:     "tools/list with a numeric cursor",
			message:  `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"cursor":123}}`,
			wantCode: mcp.INVALID_PARAMS,
		},
		{
			name:     "prompts/get with a non-string argument value",
			message:  `{"jsonrpc":"2.0","id":1,"method":"prompts/get","params":{"name":"greeting","arguments":{"style":123}}}`,
			wantCode: mcp.INVALID_PARAMS,
		},
		{
			name:     "params given as an array",
			message:  `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":[1,2]}`,
			wantCode: mcp.INVALID_PARAMS,
		},
		{
			name:     "non-object _meta",
			message:  `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":"progress"}}`,
			wantCode: mcp.INVALID_PARAMS,
		},
		{
			name:     "completion/complete with an unknown ref type",
			message:  `{"jsonrpc":"2.0","id":1,"method":"completion/complete","params":{"ref":{"type":"ref/unknown","name":"x"},"argument":{"name":"a","value":"b"}}}`,
			wantCode: mcp.INVALID_PARAMS,
		},
		{
			name:     "params given as a string",
			message:  `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":"next"}`,
			wantCode: mcp.INVALID_REQUEST,
		},
		{
			name:     "params given as a number",
			message:  `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":5}`,
			wantCode: mcp.INVALID_REQUEST,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewMCPServer("test", "1.0.0",
				WithToolCapabilities(true),
				WithPromptCapabilities(true),
				WithCompletions(),
			)
			resp := s.HandleMessage(context.Background(), json.RawMessage(tt.message))
			errResp, ok := resp.(mcp.JSONRPCError)
			require.True(t, ok, "expected a JSONRPCError response, got %T", resp)
			assert.Equal(t, tt.wantCode, errResp.Error.Code)
		})
	}
}

// TestHandleMessage_InvalidRequestObjectKeepsInvalidRequest pins the other
// side of the line: a message that is not a valid Request object at all
// keeps -32600 Invalid Request.
func TestHandleMessage_InvalidRequestObjectKeepsInvalidRequest(t *testing.T) {
	s := NewMCPServer("test", "1.0.0", WithToolCapabilities(true))
	resp := s.HandleMessage(context.Background(), json.RawMessage(
		`{"jsonrpc":"2.0","id":true,"method":"tools/list"}`))
	errResp, ok := resp.(mcp.JSONRPCError)
	require.True(t, ok, "expected a JSONRPCError response, got %T", resp)
	assert.Equal(t, mcp.INVALID_REQUEST, errResp.Error.Code,
		"an invalid Request object should keep Invalid Request (-32600)")
}

package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestHandleMessageRejectsInvalidIDBeforeDispatch(t *testing.T) {
	server := NewMCPServer("test", "1.0.0", WithToolCapabilities(true))
	called := false
	server.AddTool(mcp.NewTool("work"), func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		called = true
		return mcp.NewToolResultText("ran"), nil
	})

	resp := server.HandleMessage(t.Context(), json.RawMessage(
		`{"jsonrpc":"2.0","id":true,"method":"tools/call","params":{"name":"work","arguments":{}}}`,
	))

	require.False(t, called, "a request with an invalid id must not reach its handler")
	errResp, ok := resp.(mcp.JSONRPCError)
	require.True(t, ok, "want JSONRPCError, got %T", resp)
	assert.Equal(t, mcp.INVALID_REQUEST, errResp.Error.Code)
	assert.True(t, errResp.ID.IsNil(), "an error about the id itself must answer with a null id")
}

func TestHandleMessageRejectsNullRequestID(t *testing.T) {
	server := NewMCPServer("test", "1.0.0", WithToolCapabilities(true))
	called := false
	server.AddTool(mcp.NewTool("work"), func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		called = true
		return mcp.NewToolResultText("ran"), nil
	})

	resp := server.HandleMessage(t.Context(), json.RawMessage(
		`{"jsonrpc":"2.0","id":null,"method":"tools/call","params":{"name":"work","arguments":{}}}`,
	))

	require.False(t, called, "a request with a null id must not reach its handler")
	errResp, ok := resp.(mcp.JSONRPCError)
	require.True(t, ok, "want JSONRPCError, got %T", resp)
	assert.Equal(t, mcp.INVALID_REQUEST, errResp.Error.Code)
	assert.True(t, errResp.ID.IsNil())
}

func TestHandleMessageRejectsNullIDWithEmptyMethod(t *testing.T) {
	server := NewMCPServer("test", "1.0.0")

	resp := server.HandleMessage(t.Context(), json.RawMessage(
		`{"jsonrpc":"2.0","method":"","id":null}`,
	))

	errResp, ok := resp.(mcp.JSONRPCError)
	require.True(t, ok, "want JSONRPCError, got %T", resp)
	assert.Equal(t, mcp.INVALID_REQUEST, errResp.Error.Code)
	assert.True(t, errResp.ID.IsNil())
}

func TestHandleMessageRejectsNullIDWithMethodAndResult(t *testing.T) {
	server := NewMCPServer("test", "1.0.0", WithToolCapabilities(true))
	called := false
	server.AddTool(mcp.NewTool("work"), func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		called = true
		return mcp.NewToolResultText("ran"), nil
	})

	resp := server.HandleMessage(t.Context(), json.RawMessage(
		`{"jsonrpc":"2.0","id":null,"method":"tools/call","params":{"name":"work","arguments":{}},"result":null}`,
	))

	require.False(t, called)
	errResp, ok := resp.(mcp.JSONRPCError)
	require.True(t, ok, "want JSONRPCError, got %T", resp)
	assert.Equal(t, mcp.INVALID_REQUEST, errResp.Error.Code)
	assert.True(t, errResp.ID.IsNil())
}

func TestHandleMessageRejectsNullIDWithEmptyMethodAndResult(t *testing.T) {
	server := NewMCPServer("test", "1.0.0")

	resp := server.HandleMessage(t.Context(), json.RawMessage(
		`{"jsonrpc":"2.0","id":null,"method":"","result":null}`,
	))

	errResp, ok := resp.(mcp.JSONRPCError)
	require.True(t, ok, "want JSONRPCError, got %T", resp)
	assert.Equal(t, mcp.INVALID_REQUEST, errResp.Error.Code)
}

func TestHandleMessageNullIDErrorResponseStillConsumed(t *testing.T) {
	server := NewMCPServer("test", "1.0.0")

	resp := server.HandleMessage(t.Context(), json.RawMessage(
		`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error"}}`,
	))

	assert.Nil(t, resp, "a client error response with a null id is consumed without a reply")
}

func TestHandleMessageNotificationWithoutIDStillAccepted(t *testing.T) {
	server := NewMCPServer("test", "1.0.0")

	resp := server.HandleMessage(t.Context(), json.RawMessage(
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
	))

	assert.Nil(t, resp, "a notification without an id gets no response")
}

func TestHandleMessage_ParsesEnvelope(t *testing.T) {
	tests := []struct {
		name      string
		message   string
		wantNil   bool
		wantError int
		wantNilID bool
		wantID    any
	}{
		{name: "trailing garbage", message: `{"jsonrpc":"2.0","id":1,"method":"ping"} x`, wantError: mcp.PARSE_ERROR},
		{name: "two values", message: `{"jsonrpc":"2.0","id":1,"method":"ping"}{"a":1}`, wantError: mcp.PARSE_ERROR},
		{name: "not an object", message: `[1,2]`, wantError: mcp.PARSE_ERROR},
		{name: "invalid id", message: `{"jsonrpc":"2.0","id":{,"method":"ping"}`, wantError: mcp.PARSE_ERROR},
		{name: "response with result", message: `{"jsonrpc":"2.0","id":7,"result":{"content":[]}}`, wantNil: true},
		{name: "response with null result", message: `{"jsonrpc":"2.0","id":1,"result":null}`, wantNil: true},
		{name: "null error without result", message: `{"jsonrpc":"2.0","id":2,"error":null}`, wantError: mcp.METHOD_NOT_FOUND},
		{name: "null result is a request", message: `{"jsonrpc":"2.0","id":3,"result":null,"method":"ping"}`, wantID: float64(3)},
		{name: "null result without a method is a response", message: `{"jsonrpc":"2.0","id":3,"result":null}`, wantNil: true},
		{name: "string id", message: `{"jsonrpc":"2.0","id":"abc","method":"ping"}`, wantID: "abc"},
		{name: "large id keeps precision", message: `{"jsonrpc":"2.0","id":9007199254740993,"method":"ping"}`, wantID: int64(9007199254740993)},
		{name: "params array is invalid params", message: `{"jsonrpc":"2.0","id":4,"method":"ping","params":[1]}`, wantError: mcp.INVALID_PARAMS},
		{name: "malformed _meta is invalid params", message: `{"jsonrpc":"2.0","id":5,"method":"ping","params":{"_meta":"x"}}`, wantError: mcp.INVALID_PARAMS},
		{name: "null params", message: `{"jsonrpc":"2.0","id":6,"method":"ping","params":null}`, wantID: float64(6)},
		{name: "boolean id is an invalid request", message: `{"jsonrpc":"2.0","id":true,"method":"ping"}`, wantError: mcp.INVALID_REQUEST, wantNilID: true},
		{name: "object id is an invalid request", message: `{"jsonrpc":"2.0","id":{"a":1},"method":"ping"}`, wantError: mcp.INVALID_REQUEST, wantNilID: true},
		{name: "array id is an invalid request", message: `{"jsonrpc":"2.0","id":[1],"method":"ping"}`, wantError: mcp.INVALID_REQUEST, wantNilID: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewMCPServer("test", "1.0.0")
			resp := s.HandleMessage(t.Context(), json.RawMessage(tt.message))

			if tt.wantNil {
				assert.Nil(t, resp)
				return
			}
			require.NotNil(t, resp)

			if tt.wantError != 0 {
				errResp, ok := resp.(mcp.JSONRPCError)
				require.True(t, ok, "want JSONRPCError, got %T", resp)
				assert.Equal(t, tt.wantError, errResp.Error.Code)
				if tt.wantNilID {
					assert.True(t, errResp.ID.IsNil(), "an error about the id itself must answer with a null id")
				}
				return
			}

			okResp, ok := resp.(mcp.JSONRPCResponse)
			require.True(t, ok, "want JSONRPCResponse, got %T", resp)
			assert.Equal(t, tt.wantID, okResp.ID.Value())
		})
	}
}

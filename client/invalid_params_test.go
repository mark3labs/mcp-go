package client

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

func TestClient_HandleIncomingRequest_InvalidParams(t *testing.T) {
	tests := []struct {
		name   string
		method mcp.MCPMethod
		params any
	}{
		{
			name:   "elicitation with unknown mode",
			method: mcp.MethodElicitationCreate,
			params: map[string]any{"mode": "bogus", "message": "hi"},
		},
		{
			name:   "form elicitation without requestedSchema",
			method: mcp.MethodElicitationCreate,
			params: map[string]any{"message": "hi"},
		},
		{
			name:   "url elicitation without url",
			method: mcp.MethodElicitationCreate,
			params: map[string]any{"mode": "url", "message": "hi", "elicitationId": "1"},
		},
		{
			name:   "elicitation params of the wrong type",
			method: mcp.MethodElicitationCreate,
			params: map[string]any{"message": 5},
		},
		{
			name:   "sampling params of the wrong type",
			method: mcp.MethodSamplingCreateMessage,
			params: map[string]any{"messages": "not-an-array"},
		},
		{
			name:   "sampling message with unknown content type",
			method: mcp.MethodSamplingCreateMessage,
			params: map[string]any{
				"messages": []any{
					map[string]any{"role": "user", "content": map[string]any{"type": "bogus"}},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Client{
				elicitationHandler: &mockElicitationHandler{result: &mcp.ElicitationResult{}},
				samplingHandler:    &mockSamplingHandler{result: &mcp.CreateMessageResult{}},
			}

			response, err := c.handleIncomingRequest(t.Context(), transport.JSONRPCRequest{
				JSONRPC: mcp.JSONRPC_VERSION,
				ID:      mcp.NewRequestId(int64(1)),
				Method:  string(tt.method),
				Params:  tt.params,
			})

			// A Go error would make the transport answer with an internal error.
			require.NoError(t, err)
			require.NotNil(t, response)
			require.NotNil(t, response.Error)
			assert.Equal(t, mcp.INVALID_PARAMS, response.Error.Code)
			assert.Equal(t, mcp.NewRequestId(int64(1)), response.ID)
		})
	}
}

func TestClient_HandleIncomingRequest_UndeclaredElicitationMode(t *testing.T) {
	urlRequest := map[string]any{
		"mode":          "url",
		"message":       "sign in",
		"elicitationId": "1",
		"url":           "https://example.com/login",
	}

	tests := []struct {
		name         string
		capabilities mcp.ClientCapabilities
		wantError    bool
	}{
		{name: "nothing declared means form only", wantError: true},
		{
			name:         "form declared",
			capabilities: mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapability{Form: &struct{}{}}},
			wantError:    true,
		},
		{
			name:         "url declared",
			capabilities: mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapability{URL: &struct{}{}}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Client{
				clientCapabilities: tt.capabilities,
				elicitationHandler: &mockElicitationHandler{result: &mcp.ElicitationResult{}},
			}

			response, err := c.handleIncomingRequest(t.Context(), transport.JSONRPCRequest{
				JSONRPC: mcp.JSONRPC_VERSION,
				ID:      mcp.NewRequestId(int64(1)),
				Method:  string(mcp.MethodElicitationCreate),
				Params:  urlRequest,
			})

			require.NoError(t, err)
			require.NotNil(t, response)
			if !tt.wantError {
				assert.Nil(t, response.Error)
				return
			}
			require.NotNil(t, response.Error)
			assert.Equal(t, mcp.INVALID_PARAMS, response.Error.Code)
		})
	}
}

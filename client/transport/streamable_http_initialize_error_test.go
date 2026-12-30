package transport

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestStreamableHTTP_InitializeErrorStatus(t *testing.T) {
	const jsonRPCError = `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"tenant is suspended"}}`

	tests := []struct {
		name         string
		version      string
		status       int
		body         string
		legacy       bool
		jsonRPCError bool
	}{
		{name: "bad request", status: http.StatusBadRequest, body: "no session", legacy: true},
		{name: "bad request with a JSON-RPC error", status: http.StatusBadRequest, body: jsonRPCError, legacy: true},
		{name: "not found", status: http.StatusNotFound, body: "404 page not found", legacy: true},
		{name: "not found with a stored modern version", version: mcp.ProtocolVersion20260728, status: http.StatusNotFound, body: "404 page not found", legacy: true},
		{name: "not found with a stored modern version and a JSON-RPC error", version: mcp.ProtocolVersion20260728, status: http.StatusNotFound, body: jsonRPCError, legacy: true},
		{name: "method not allowed", status: http.StatusMethodNotAllowed, legacy: true},
		{name: "forbidden", status: http.StatusForbidden, body: "Forbidden: invalid Host header"},
		{name: "forbidden with a JSON-RPC error", status: http.StatusForbidden, body: jsonRPCError, jsonRPCError: true},
		{name: "forbidden without a body", status: http.StatusForbidden},
		{name: "proxy authentication required", status: http.StatusProxyAuthRequired, body: "proxy login needed"},
		{name: "request too large", status: http.StatusRequestEntityTooLarge, body: "request body too large"},
		{name: "rate limited", status: http.StatusTooManyRequests, body: "slow down"},
		{name: "server error", status: http.StatusServiceUnavailable, body: "maintenance"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			trans, err := NewStreamableHTTP(server.URL)
			require.NoError(t, err)
			defer trans.Close()
			if tt.version != "" {
				trans.SetProtocolVersion(tt.version)
			}

			resp, err := trans.SendRequest(t.Context(), JSONRPCRequest{
				JSONRPC: mcp.JSONRPC_VERSION,
				ID:      mcp.NewRequestId(int64(1)),
				Method:  string(mcp.MethodInitialize),
			})

			switch {
			case tt.legacy:
				require.ErrorIs(t, err, ErrLegacySSEServer)
			case tt.jsonRPCError:
				require.NoError(t, err)
				require.NotNil(t, resp.Error)
				assert.Equal(t, "tenant is suspended", resp.Error.Message)
			default:
				require.Error(t, err)
				assert.NotErrorIs(t, err, ErrLegacySSEServer)
				assert.EqualError(t, err, fmt.Sprintf("request failed with status %d: %s", tt.status, tt.body))
			}
		})
	}
}

package transport

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newNotFoundThenOKServer(t *testing.T, contentType, firstBody string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			if contentType != "" {
				w.Header().Set("Content-Type", contentType)
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(firstBody))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"tools":[]}}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestStreamableHTTP_ModernNotFoundResponses(t *testing.T) {
	oversized := fmt.Sprintf(
		`{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"%s"}}`,
		strings.Repeat("a", maxErrorBodyBytes+1024),
	)

	tests := []struct {
		name            string
		contentType     string
		body            string
		wantCode        int
		wantMsg         string
		wantErrContains string
		wantSessionTerm bool
	}{
		{
			name:        "matching id decodes JSON-RPC error",
			contentType: "application/json",
			body:        `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"method not found"}}`,
			wantCode:    mcp.METHOD_NOT_FOUND,
			wantMsg:     "method not found",
		},
		{
			name:        "null id decodes JSON-RPC error",
			contentType: "application/json",
			body:        `{"jsonrpc":"2.0","id":null,"error":{"code":-32601,"message":"unknown method"}}`,
			wantCode:    mcp.METHOD_NOT_FOUND,
			wantMsg:     "unknown method",
		},
		{
			name:            "mismatched id returns mismatch error",
			contentType:     "application/json",
			body:            `{"jsonrpc":"2.0","id":999,"error":{"code":-32601,"message":"method not found"}}`,
			wantErrContains: "response ID mismatch",
		},
		{
			name:            "html body falls back to ErrSessionTerminated",
			contentType:     "text/html",
			body:            "<html><body>404 Not Found</body></html>",
			wantSessionTerm: true,
		},
		{
			name:            "malformed json falls back to ErrSessionTerminated",
			contentType:     "application/json",
			body:            `{"jsonrpc":"2.0","id":1,"error":`,
			wantSessionTerm: true,
		},
		{
			name:            "missing jsonrpc error fields falls back to ErrSessionTerminated",
			contentType:     "application/json",
			body:            `{"error":"not found"}`,
			wantSessionTerm: true,
		},
		{
			name:            "truncated over 64 KiB falls back to ErrSessionTerminated",
			contentType:     "application/json",
			body:            oversized,
			wantSessionTerm: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := newNotFoundThenOKServer(t, tt.contentType, tt.body)

			trans, err := NewStreamableHTTP(srv.URL, WithSession("s1"))
			require.NoError(t, err)
			defer trans.Close()
			trans.SetProtocolVersion(mcp.ProtocolVersion20260728)

			resp, err := trans.SendRequest(t.Context(), JSONRPCRequest{
				JSONRPC: mcp.JSONRPC_VERSION,
				ID:      mcp.NewRequestId(int64(1)),
				Method:  "resources/list",
			})

			switch {
			case tt.wantSessionTerm:
				require.ErrorIs(t, err, ErrSessionTerminated)
				assert.Nil(t, resp)
			case tt.wantErrContains != "":
				require.Error(t, err)
				assert.Nil(t, resp)
				assert.Contains(t, err.Error(), tt.wantErrContains)
				assert.NotErrorIs(t, err, ErrSessionTerminated)
			default:
				require.NoError(t, err)
				require.NotNil(t, resp)
				require.NotNil(t, resp.Error)
				assert.Equal(t, tt.wantCode, resp.Error.Code)
				assert.Equal(t, tt.wantMsg, resp.Error.Message)
			}

			// Modern connection stays usable for subsequent requests.
			nextResp, err := trans.SendRequest(t.Context(), JSONRPCRequest{
				JSONRPC: mcp.JSONRPC_VERSION,
				ID:      mcp.NewRequestId(int64(2)),
				Method:  "tools/list",
			})
			require.NoError(t, err)
			require.NotNil(t, nextResp)
			assert.Nil(t, nextResp.Error)
		})
	}

	t.Run("legacy 404 still ends session even with JSON-RPC error body", func(t *testing.T) {
		srv, calls := newNotFoundThenOKServer(
			t,
			"application/json",
			`{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"session expired"}}`,
		)

		trans, err := NewStreamableHTTP(srv.URL, WithSession("legacy-session"))
		require.NoError(t, err)
		defer trans.Close()
		trans.SetProtocolVersion(mcp.ProtocolVersion20251125)

		_, err = trans.SendRequest(t.Context(), JSONRPCRequest{
			JSONRPC: mcp.JSONRPC_VERSION,
			ID:      mcp.NewRequestId(int64(1)),
			Method:  "tools/list",
		})
		require.ErrorIs(t, err, ErrSessionTerminated)
		assert.Equal(t, int32(1), calls.Load())

		_, err = trans.SendRequest(t.Context(), JSONRPCRequest{
			JSONRPC: mcp.JSONRPC_VERSION,
			ID:      mcp.NewRequestId(int64(2)),
			Method:  "tools/list",
		})
		require.ErrorIs(t, err, ErrSessionTerminated)
		assert.Equal(t, int32(1), calls.Load())
	})

	t.Run("SendNotification keeps returning ErrSessionTerminated on modern 404", func(t *testing.T) {
		srv, _ := newNotFoundThenOKServer(
			t,
			"application/json",
			`{"jsonrpc":"2.0","id":null,"error":{"code":-32601,"message":"method not found"}}`,
		)

		trans, err := NewStreamableHTTP(srv.URL)
		require.NoError(t, err)
		defer trans.Close()
		trans.SetProtocolVersion(mcp.ProtocolVersion20260728)

		err = trans.SendNotification(t.Context(), mcp.JSONRPCNotification{
			JSONRPC: mcp.JSONRPC_VERSION,
			Notification: mcp.Notification{
				Method: "notifications/initialized",
			},
		})
		require.ErrorIs(t, err, ErrSessionTerminated)
	})
}

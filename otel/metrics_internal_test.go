package otel

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func TestRecordToolClearsTimerBeforeEmptyNameGuard(t *testing.T) {
	m := &serverMetrics{inflight: make(map[string]time.Time)}
	ctx := t.Context()

	m.start(ctx, inflightTool, 7)
	require.Len(t, m.inflight, 1, "expected 1 in-flight entry")

	m.recordTool(ctx, 7, "", outcomeError)

	assert.Empty(t, m.inflight, "empty-name call left an in-flight entry behind")
}

func TestContextAttrsReadsProtocolVersionWithoutSession(t *testing.T) {
	m := &serverMetrics{}
	ctx := server.WithRequestProtocolInfo(t.Context(), &server.RequestProtocolInfo{
		ProtocolVersion: "2026-07-28",
	})

	assert.Equal(t, "2026-07-28", attrValue(m.contextAttrs(ctx), attrProtocolVersion))
}

func TestContextAttrsBoundsUnknownProtocolVersion(t *testing.T) {
	m := &serverMetrics{}
	ctx := server.WithRequestProtocolInfo(t.Context(), &server.RequestProtocolInfo{
		ProtocolVersion: "arbitrary-1",
	})

	assert.Equal(t, protocolVersionUnknown, attrValue(m.contextAttrs(ctx), attrProtocolVersion))
}

func TestContextAttrsOmitsSessionIDByDefault(t *testing.T) {
	m := &serverMetrics{}
	ctx := server.NewMCPServer("metrics-srv", "1.0").WithContext(t.Context(), &stubSession{id: "session-a"})

	assert.Empty(t, attrValue(m.contextAttrs(ctx), attrSessionID),
		"session ID attribute recorded without opt-in")
}

func TestContextAttrsRecordsSessionIDWhenOptedIn(t *testing.T) {
	m := &serverMetrics{includeSessionID: true}
	ctx := server.NewMCPServer("metrics-srv", "1.0").WithContext(t.Context(), &stubSession{id: "session-a"})

	assert.Equal(t, "session-a", attrValue(m.contextAttrs(ctx), attrSessionID))
}

// attrValue returns the string value of key in attrs, or "" when absent.
func attrValue(attrs []attribute.KeyValue, key string) string {
	for _, kv := range attrs {
		if string(kv.Key) == key {
			return kv.Value.AsString()
		}
	}
	return ""
}

func TestToolNameForError(t *testing.T) {
	tests := []struct {
		name string
		// dispatch records an in-flight entry, as OnBeforeCallTool would.
		dispatch bool
		err      error
		want     string
	}{
		{
			name:     "before dispatch is bounded",
			dispatch: false,
			err:      errors.New("decode failed"),
			want:     toolNameUnknown,
		},
		{
			name:     "lookup rejection is bounded",
			dispatch: true,
			err:      stubRequestError{code: mcp.INVALID_PARAMS, err: fmt.Errorf("tool not found: %w", server.ErrToolNotFound)},
			want:     toolNameUnknown,
		},
		{
			name:     "handler error keeps the registered name",
			dispatch: true,
			err:      stubRequestError{code: mcp.INTERNAL_ERROR, err: fmt.Errorf("handler failed: %w", server.ErrToolNotFound)},
			want:     "echo",
		},
		{
			name:     "handler-provided INVALID_PARAMS keeps the registered name",
			dispatch: true,
			err:      stubRequestError{code: mcp.INVALID_PARAMS, err: &stubProviderError{}},
			want:     "echo",
		},
		{
			name:     "error without a readable code is bounded",
			dispatch: true,
			err:      fmt.Errorf("tool not found: %w", server.ErrToolNotFound),
			want:     toolNameUnknown,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := &serverMetrics{inflight: make(map[string]time.Time)}
			ctx := t.Context()
			if tc.dispatch {
				m.start(ctx, inflightTool, 7)
			}
			request := &mcp.CallToolRequest{}
			request.Params.Name = "echo"

			assert.Equal(t, tc.want, m.toolNameForError(ctx, 7, request, tc.err))
		})
	}
}

// stubRequestError mimics the server's unexported request error: it exposes the
// JSON-RPC code through ToJSONRPCError and unwraps to the underlying error.
type stubRequestError struct {
	code int
	err  error
}

func (e stubRequestError) Error() string { return "request error: " + e.err.Error() }

func (e stubRequestError) Unwrap() error { return e.err }

func (e stubRequestError) ToJSONRPCError() mcp.JSONRPCError {
	return mcp.JSONRPCError{
		JSONRPC: mcp.JSONRPC_VERSION,
		Error:   mcp.NewJSONRPCErrorDetails(e.code, e.err.Error(), nil),
	}
}

// stubProviderError mimics a JSON-RPC error a handler supplied through
// server.NewHandlerError: it is a server.JSONRPCErrorProvider and unwraps to
// the tool-not-found sentinel.
type stubProviderError struct{}

func (*stubProviderError) Error() string { return "tool not found" }

func (*stubProviderError) Unwrap() error { return server.ErrToolNotFound }

func (*stubProviderError) JSONRPCError() mcp.JSONRPCError {
	return mcp.JSONRPCError{
		JSONRPC: mcp.JSONRPC_VERSION,
		Error:   mcp.NewJSONRPCErrorDetails(mcp.INVALID_PARAMS, "tool not found", nil),
	}
}

// stubSession is a minimal ClientSession for context attribute tests.
type stubSession struct {
	id string
}

func (s *stubSession) Initialize()       {}
func (s *stubSession) Initialized() bool { return true }
func (s *stubSession) SessionID() string { return s.id }
func (s *stubSession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	return nil
}

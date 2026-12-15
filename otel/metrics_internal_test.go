package otel

import (
	"context"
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
	m := &serverMetrics{inflight: make(map[inflightKey]time.Time)}
	ctx := t.Context()
	request := &mcp.CallToolRequest{}

	m.start(inflightTool, request)
	require.Len(t, m.inflight, 1, "expected 1 in-flight entry")

	m.recordTool(ctx, request, "", outcomeError)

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
	srv := server.NewMCPServer("metrics-srv", "1.0")
	srv.AddTool(mcp.Tool{Name: "echo"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})

	// The default denial from server.WithRateLimit, as the dispatcher reports
	// it: a handler-exposed JSON-RPC error that is not a lookup rejection.
	rateLimitDenial := stubRequestError{
		code: server.RateLimitExceededCode,
		err:  server.NewHandlerError(server.RateLimitExceededError{}),
	}

	tests := []struct {
		name string
		// dispatch records an in-flight entry, as OnBeforeCallTool would.
		dispatch bool
		// toolName defaults to the registered "echo".
		toolName string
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
		{
			name:     "rate-limit denial keeps a registered name",
			dispatch: true,
			err:      rateLimitDenial,
			want:     "echo",
		},
		{
			name:     "rate-limit denial bounds an unregistered name",
			dispatch: true,
			toolName: "unknown-1",
			err:      rateLimitDenial,
			want:     toolNameUnknown,
		},
		{
			name:     "handler-like error bounds an unregistered name",
			dispatch: true,
			toolName: "unknown-2",
			err:      stubRequestError{code: mcp.INTERNAL_ERROR, err: errors.New("boom")},
			want:     toolNameUnknown,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := &serverMetrics{server: srv, inflight: make(map[inflightKey]time.Time)}
			request := &mcp.CallToolRequest{}
			request.Params.Name = "echo"
			if tc.toolName != "" {
				request.Params.Name = tc.toolName
			}
			if tc.dispatch {
				m.start(inflightTool, request)
			}

			assert.Equal(t, tc.want, m.toolNameForError(t.Context(), request, tc.err))
		})
	}
}

func TestToolNameForErrorWithoutServerIsBounded(t *testing.T) {
	m := &serverMetrics{inflight: make(map[inflightKey]time.Time)}
	request := &mcp.CallToolRequest{}
	request.Params.Name = "echo"
	m.start(inflightTool, request)

	assert.Equal(t, toolNameUnknown, m.toolNameForError(t.Context(), request, errors.New("boom")),
		"a name that cannot be verified must collapse into the bounded value")
}

func TestNewInflightKeyRejectsUntrackedMessages(t *testing.T) {
	request := &mcp.CallToolRequest{}
	var nilRequest *mcp.CallToolRequest

	tests := []struct {
		name    string
		message any
		want    bool
	}{
		{name: "parsed request is tracked", message: request, want: true},
		{name: "nil message is not tracked", message: nil, want: false},
		{name: "nil pointer is not tracked", message: nilRequest, want: false},
		{name: "notification map is not tracked", message: map[string]any{"method": "notifications/x"}, want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, ok := newInflightKey(inflightTool, tc.message)
			assert.Equal(t, tc.want, ok)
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

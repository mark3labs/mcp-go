package otel

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func TestRecordToolClearsTimerBeforeEmptyNameGuard(t *testing.T) {
	m := &serverMetrics{inflight: make(map[string]time.Time)}
	ctx := t.Context()

	m.start(ctx, inflightTool, 7)
	if got := len(m.inflight); got != 1 {
		t.Fatalf("expected 1 in-flight entry, got %d", got)
	}

	m.recordTool(ctx, 7, "", outcomeError)

	if got := len(m.inflight); got != 0 {
		t.Fatalf("empty-name call left %d in-flight entries behind", got)
	}
}

func TestContextAttrsReadsProtocolVersionWithoutSession(t *testing.T) {
	m := &serverMetrics{}
	ctx := server.WithRequestProtocolInfo(t.Context(), &server.RequestProtocolInfo{
		ProtocolVersion: "2026-07-28",
	})

	var got string
	for _, kv := range m.contextAttrs(ctx) {
		if string(kv.Key) == attrProtocolVersion {
			got = kv.Value.AsString()
		}
	}
	if got != "2026-07-28" {
		t.Fatalf("protocol version attribute = %q, want %q", got, "2026-07-28")
	}
}

func TestContextAttrsBoundsUnknownProtocolVersion(t *testing.T) {
	m := &serverMetrics{}
	ctx := server.WithRequestProtocolInfo(t.Context(), &server.RequestProtocolInfo{
		ProtocolVersion: "arbitrary-1",
	})

	var got string
	for _, kv := range m.contextAttrs(ctx) {
		if string(kv.Key) == attrProtocolVersion {
			got = kv.Value.AsString()
		}
	}
	if got != protocolVersionUnknown {
		t.Fatalf("protocol version attribute = %q, want %q", got, protocolVersionUnknown)
	}
}

func TestContextAttrsOmitsSessionIDByDefault(t *testing.T) {
	m := &serverMetrics{}
	ctx := server.NewMCPServer("metrics-srv", "1.0").WithContext(t.Context(), &stubSession{id: "session-a"})

	for _, kv := range m.contextAttrs(ctx) {
		if string(kv.Key) == attrSessionID {
			t.Fatalf("session ID attribute recorded without opt-in: %q", kv.Value.AsString())
		}
	}
}

func TestContextAttrsRecordsSessionIDWhenOptedIn(t *testing.T) {
	m := &serverMetrics{includeSessionID: true}
	ctx := server.NewMCPServer("metrics-srv", "1.0").WithContext(t.Context(), &stubSession{id: "session-a"})

	var got string
	for _, kv := range m.contextAttrs(ctx) {
		if string(kv.Key) == attrSessionID {
			got = kv.Value.AsString()
		}
	}
	if got != "session-a" {
		t.Fatalf("session ID attribute = %q, want %q", got, "session-a")
	}
}

func TestToolNameForErrorBeforeDispatchIsBounded(t *testing.T) {
	m := &serverMetrics{inflight: make(map[string]time.Time)}
	request := &mcp.CallToolRequest{}
	request.Params.Name = "client-chosen-1"

	// No OnBeforeCallTool ran, so the request never reached dispatch.
	got := m.toolNameForError(t.Context(), 7, request, errors.New("decode failed"))
	if got != toolNameUnknown {
		t.Fatalf("tool name = %q, want %q", got, toolNameUnknown)
	}
}

func TestToolNameForErrorLookupRejectionIsBounded(t *testing.T) {
	m := &serverMetrics{inflight: make(map[string]time.Time)}
	ctx := t.Context()
	m.start(ctx, inflightTool, 7)

	request := &mcp.CallToolRequest{}
	request.Params.Name = "client-chosen-1"

	// A rejected lookup is reported as ErrToolNotFound with INVALID_PARAMS.
	err := stubRequestError{code: mcp.INVALID_PARAMS, err: fmt.Errorf("tool not found: %w", server.ErrToolNotFound)}

	got := m.toolNameForError(ctx, 7, request, err)
	if got != toolNameUnknown {
		t.Fatalf("tool name = %q, want %q", got, toolNameUnknown)
	}
}

func TestToolNameForErrorHandlerErrorKeepsToolName(t *testing.T) {
	m := &serverMetrics{inflight: make(map[string]time.Time)}
	ctx := t.Context()
	m.start(ctx, inflightTool, 7)

	request := &mcp.CallToolRequest{}
	request.Params.Name = "echo"

	// A registered handler may return the same sentinel; the server reports it
	// as INTERNAL_ERROR, so the registered name must be preserved.
	err := stubRequestError{code: mcp.INTERNAL_ERROR, err: fmt.Errorf("handler failed: %w", server.ErrToolNotFound)}

	got := m.toolNameForError(ctx, 7, request, err)
	if got != "echo" {
		t.Fatalf("tool name = %q, want %q", got, "echo")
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

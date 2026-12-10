package otel

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// Instrument names and attribute keys. The attribute keys follow the
// OpenTelemetry MCP semantic conventions, matching the span attributes set by
// NewTracer.
const (
	metricRequestCalls    = "mcp.request.calls"
	metricRequestDuration = "mcp.request.duration"
	metricToolCalls       = "mcp.tool.calls"
	metricToolDuration    = "mcp.tool.duration"

	attrMethod          = "mcp.method.name"
	attrToolName        = "gen_ai.tool.name"
	attrSessionID       = "mcp.session.id"
	attrProtocolVersion = "mcp.protocol.version"
	attrOutcome         = "outcome"

	outcomeOK    = "ok"
	outcomeError = "error"

	// toolNameUnknown replaces a client-supplied name that did not resolve to a
	// registered tool. Rejected lookups carry arbitrary names, so recording
	// them verbatim would let a client create unbounded metric series.
	toolNameUnknown = "unknown"

	// protocolVersionUnknown replaces a protocol version this SDK does not
	// know. A sessionless request can declare any string in _meta and the
	// dispatcher retains a malformed version as legacy, so recording it
	// verbatim would let a client create unbounded metric series.
	protocolVersionUnknown = "unknown"

	// inflightRequest and inflightTool namespace the start-time map so a
	// tools/call request, which fires both the generic and the per-method
	// hooks, does not overwrite its own entry.
	inflightRequest = "request"
	inflightTool    = "tool"
)

// serverMetrics records request- and tool-level metrics for an MCPServer.
//
// Request metrics come from the OnBeforeAny / OnSuccess / OnError hooks, which
// cover every dispatched method. Tool metrics come from the OnBeforeCallTool /
// OnAfterCallTool hooks plus the OnError path, which together cover every
// tools/call request, including the native task path that calls a task tool
// handler directly and therefore bypasses a tool handler middleware.
type serverMetrics struct {
	requestCalls    metric.Int64Counter
	requestDuration metric.Float64Histogram
	toolCalls       metric.Int64Counter
	toolDuration    metric.Float64Histogram

	includeSessionID bool

	mu       sync.Mutex
	inflight map[string]time.Time
}

// serverMetricsConfig holds the settings a ServerMetricsOption can change.
type serverMetricsConfig struct {
	includeSessionID bool
}

// ServerMetricsOption configures the instruments installed by
// WithServerMetrics.
type ServerMetricsOption func(*serverMetricsConfig)

// WithSessionIDAttribute records mcp.session.id on all four instruments.
//
// Session IDs are excluded by default. The HTTP transport mints a fresh UUID
// per session, and the SDK's default aggregation is cumulative, so every
// session would keep a set of series for the lifetime of the meter provider
// even after the session closes. Per-client attribution belongs in traces or
// logs; opt in here only when session turnover is bounded.
func WithSessionIDAttribute() ServerMetricsOption {
	return func(c *serverMetricsConfig) { c.includeSessionID = true }
}

// WithServerMetrics installs OpenTelemetry metrics on the server.
//
// It records mcp.request.calls and mcp.request.duration for every dispatched
// method, and mcp.tool.calls / mcp.tool.duration for every tools/call request.
// A nil meter makes the option a no-op.
//
// Tool metrics describe the tools/call request, not the lifetime of a task
// created by a task-augmented call: such a request is recorded as ok when the
// task is created, and the task's later outcome is observable through
// notifications/tasks/status.
//
// WithServerMetrics appends to the hooks already configured on the server. A
// WithHooks option applied after it replaces the hook set and stops the
// instruments from recording, so register WithServerMetrics after any
// WithHooks option.
func WithServerMetrics(meter metric.Meter, opts ...ServerMetricsOption) server.ServerOption {
	return func(s *server.MCPServer) {
		if meter == nil {
			return
		}
		m, err := newServerMetrics(meter)
		if err != nil {
			return
		}
		config := &serverMetricsConfig{}
		for _, opt := range opts {
			if opt != nil {
				opt(config)
			}
		}
		m.includeSessionID = config.includeSessionID

		hooks := s.GetHooks()
		if hooks == nil {
			hooks = &server.Hooks{}
			server.WithHooks(hooks)(s)
		}
		hooks.AddBeforeAny(m.onBeforeAny)
		hooks.AddOnSuccess(m.onSuccess)
		hooks.AddOnError(m.onError)
		hooks.AddBeforeCallTool(m.onBeforeCallTool)
		hooks.AddAfterCallTool(m.onAfterCallTool)
	}
}

func newServerMetrics(meter metric.Meter) (*serverMetrics, error) {
	requestCalls, err := meter.Int64Counter(
		metricRequestCalls,
		metric.WithDescription("Number of MCP requests dispatched, by method and outcome."),
		metric.WithUnit("{call}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", metricRequestCalls, err)
	}
	requestDuration, err := meter.Float64Histogram(
		metricRequestDuration,
		metric.WithDescription("Duration of MCP request dispatch, by method and outcome."),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", metricRequestDuration, err)
	}
	toolCalls, err := meter.Int64Counter(
		metricToolCalls,
		metric.WithDescription("Number of tools/call requests, by tool and outcome."),
		metric.WithUnit("{call}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", metricToolCalls, err)
	}
	toolDuration, err := meter.Float64Histogram(
		metricToolDuration,
		metric.WithDescription("Duration of tools/call request handling, by tool and outcome."),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", metricToolDuration, err)
	}
	return &serverMetrics{
		requestCalls:    requestCalls,
		requestDuration: requestDuration,
		toolCalls:       toolCalls,
		toolDuration:    toolDuration,
		inflight:        make(map[string]time.Time),
	}, nil
}

func (m *serverMetrics) onBeforeAny(ctx context.Context, id any, _ mcp.MCPMethod, _ any) {
	m.start(ctx, inflightRequest, id)
}

func (m *serverMetrics) onSuccess(ctx context.Context, id any, method mcp.MCPMethod, _ any, _ any) {
	m.recordRequest(ctx, id, method, outcomeOK)
}

func (m *serverMetrics) onError(ctx context.Context, id any, method mcp.MCPMethod, message any, err error) {
	m.recordRequest(ctx, id, method, outcomeError)
	if method != mcp.MethodToolsCall {
		return
	}
	request, ok := message.(*mcp.CallToolRequest)
	if !ok {
		return
	}
	m.recordTool(ctx, id, m.toolNameForError(ctx, id, request, err), outcomeError)
}

// toolNameForError bounds the tool-name dimension for a failed tools/call.
//
// A client controls request.Params.Name, so the name is recorded only when the
// call reached dispatch and did not fail the tool lookup. Three cases collapse
// to toolNameUnknown:
//
//   - the request never reached dispatch, because its params failed to decode
//     or the server has no tools capability. OnBeforeCallTool never ran, so no
//     in-flight entry exists for this request.
//   - the lookup rejected the name, because the tool is unregistered or
//     filtered out. Both surface as server.ErrToolNotFound reported as
//     INVALID_PARAMS.
//   - the error carries no readable JSON-RPC code, where the bounded value is
//     the safe default.
//
// An error a registered handler returned keeps the tool's name. Such an error
// reaches onError through the server's handler-error path, which reports
// INTERNAL_ERROR or the code the handler exposed, so it stays distinguishable
// from a lookup rejection even when the handler itself returned
// server.ErrToolNotFound.
func (m *serverMetrics) toolNameForError(ctx context.Context, id any, request *mcp.CallToolRequest, err error) string {
	if !m.dispatched(ctx, id) {
		return toolNameUnknown
	}
	if lookupRejected(err) {
		return toolNameUnknown
	}
	return request.Params.Name
}

// jsonRPCError is implemented by the server's request errors. It is the only
// signal that separates a tool lookup rejection from an error a registered
// handler returned: both arrive as the server's unexported request error type.
type jsonRPCError interface {
	ToJSONRPCError() mcp.JSONRPCError
}

// lookupRejected reports whether err is the server rejecting a tool name
// rather than a registered handler failing.
//
// Both wrap server.ErrToolNotFound, so the sentinel alone cannot tell them
// apart: a registered handler may return that sentinel too. The dispatcher
// reports a lookup rejection as INVALID_PARAMS and a handler error as
// INTERNAL_ERROR, so the JSON-RPC code separates them in the common case.
//
// The code alone is not enough: a handler may return a JSON-RPC error through
// server.NewHandlerError, and the dispatcher preserves both its code and its
// error chain. Such a provider can report INVALID_PARAMS and unwrap to
// server.ErrToolNotFound, which would otherwise look exactly like a lookup
// rejection. A handler-provided error is the only case whose chain contains a
// server.JSONRPCErrorProvider, so check for that first.
func lookupRejected(err error) bool {
	if !errors.Is(err, server.ErrToolNotFound) {
		return false
	}
	var provider server.JSONRPCErrorProvider
	if errors.As(err, &provider) {
		return false
	}
	var rpcErr jsonRPCError
	if !errors.As(err, &rpcErr) {
		return true
	}
	return rpcErr.ToJSONRPCError().Error.Code == mcp.INVALID_PARAMS
}

func (m *serverMetrics) onBeforeCallTool(ctx context.Context, id any, _ *mcp.CallToolRequest) {
	m.start(ctx, inflightTool, id)
}

func (m *serverMetrics) onAfterCallTool(ctx context.Context, id any, request *mcp.CallToolRequest, result any) {
	outcome := outcomeOK
	if toolResult, ok := result.(*mcp.CallToolResult); ok && toolResult != nil && toolResult.IsError {
		outcome = outcomeError
	}
	if request == nil {
		m.recordTool(ctx, id, "", outcome)
		return
	}
	m.recordTool(ctx, id, request.Params.Name, outcome)
}

// recordRequest emits the request counter and, when a matching OnBeforeAny was
// seen, the request duration. OnError can fire without a prior OnBeforeAny for
// requests rejected before dispatch, in which case only the counter is
// recorded.
func (m *serverMetrics) recordRequest(ctx context.Context, id any, method mcp.MCPMethod, outcome string) {
	attrs := append([]attribute.KeyValue{
		attribute.String(attrMethod, string(method)),
		attribute.String(attrOutcome, outcome),
	}, m.contextAttrs(ctx)...)
	m.requestCalls.Add(ctx, 1, metric.WithAttributes(attrs...))

	if elapsed, ok := m.stop(ctx, inflightRequest, id); ok {
		m.requestDuration.Record(ctx, elapsed, metric.WithAttributes(attrs...))
	}
}

// recordTool emits the tool counter and duration. The timer is cleared before
// the empty-name guard so a parsed call that never resolves to a tool cannot
// leave an entry behind in the in-flight map.
func (m *serverMetrics) recordTool(ctx context.Context, id any, name, outcome string) {
	elapsed, timed := m.stop(ctx, inflightTool, id)
	if name == "" {
		return
	}
	attrs := append([]attribute.KeyValue{
		attribute.String(attrToolName, name),
		attribute.String(attrOutcome, outcome),
	}, m.contextAttrs(ctx)...)
	m.toolCalls.Add(ctx, 1, metric.WithAttributes(attrs...))

	if timed {
		m.toolDuration.Record(ctx, elapsed, metric.WithAttributes(attrs...))
	}
}

func (m *serverMetrics) start(ctx context.Context, kind string, id any) {
	m.mu.Lock()
	m.inflight[requestKey(ctx, kind, id)] = time.Now()
	m.mu.Unlock()
}

func (m *serverMetrics) stop(ctx context.Context, kind string, id any) (float64, bool) {
	key := requestKey(ctx, kind, id)
	m.mu.Lock()
	start, ok := m.inflight[key]
	delete(m.inflight, key)
	m.mu.Unlock()
	if !ok {
		return 0, false
	}
	return time.Since(start).Seconds(), true
}

// dispatched reports whether OnBeforeCallTool ran for this request, which is
// what separates a dispatched call from one rejected before dispatch.
func (m *serverMetrics) dispatched(ctx context.Context, id any) bool {
	key := requestKey(ctx, inflightTool, id)
	m.mu.Lock()
	_, ok := m.inflight[key]
	m.mu.Unlock()
	return ok
}

// contextAttrs returns the session- and request-scoped attributes available on
// ctx. Both are optional: the session ID is recorded only when
// WithSessionIDAttribute opted in, and requests without _meta omit the protocol
// version.
func (m *serverMetrics) contextAttrs(ctx context.Context) []attribute.KeyValue {
	var attrs []attribute.KeyValue
	if m.includeSessionID {
		if session := server.ClientSessionFromContext(ctx); session != nil {
			if id := session.SessionID(); id != "" {
				attrs = append(attrs, attribute.String(attrSessionID, id))
			}
		}
	}
	// RequestProtocolVersion resolves the version from the request _meta first
	// and falls back to the session, so a sessionless request still reports the
	// version it negotiated on the wire. A version this SDK does not know is
	// client-supplied, so it collapses into one bounded value.
	if version := server.RequestProtocolVersion(ctx); version != "" {
		if !mcp.IsValidProtocolVersion(version) {
			version = protocolVersionUnknown
		}
		attrs = append(attrs, attribute.String(attrProtocolVersion, version))
	}
	return attrs
}

// requestKey builds a key that is unique per session and per request, and that
// keeps the JSON-RPC id type: the number 7 and the string "7" are different
// requests and must not share an entry. The kind prefix separates the generic
// request entry from the tool entry of the same tools/call request.
//
// The session ID is part of the key regardless of WithSessionIDAttribute: it
// keeps concurrent requests apart and is never recorded as an attribute here.
func requestKey(ctx context.Context, kind string, id any) string {
	var sessionID string
	if session := server.ClientSessionFromContext(ctx); session != nil {
		sessionID = session.SessionID()
	}
	return kind + "\x00" + sessionID + "\x00" + mcp.NewRequestId(id).String()
}

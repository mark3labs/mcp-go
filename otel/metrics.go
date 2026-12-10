package otel

import (
	"context"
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
)

// serverMetrics records request- and tool-level metrics for an MCPServer.
//
// Request metrics come from the OnBeforeAny / OnSuccess / OnError hooks, which
// cover every dispatched method. Tool metrics come from a tool handler
// middleware, which is the only place the tool name is available.
type serverMetrics struct {
	requestCalls    metric.Int64Counter
	requestDuration metric.Float64Histogram
	toolCalls       metric.Int64Counter
	toolDuration    metric.Float64Histogram

	mu       sync.Mutex
	inflight map[string]time.Time
}

// WithServerMetrics installs OpenTelemetry metrics on the server.
//
// It records mcp.request.calls and mcp.request.duration for every dispatched
// method through the server hooks, and mcp.tool.calls / mcp.tool.duration for
// every tools/call invocation through a tool handler middleware. A nil meter
// makes the option a no-op.
//
// WithServerMetrics appends to the hooks already configured on the server. A
// WithHooks option applied after it replaces the hook set and stops the
// request-level instruments from recording, so register WithServerMetrics
// after any WithHooks option.
func WithServerMetrics(meter metric.Meter) server.ServerOption {
	return func(s *server.MCPServer) {
		if meter == nil {
			return
		}
		m, err := newServerMetrics(meter)
		if err != nil {
			return
		}
		hooks := s.GetHooks()
		if hooks == nil {
			hooks = &server.Hooks{}
			server.WithHooks(hooks)(s)
		}
		hooks.AddBeforeAny(m.onBeforeAny)
		hooks.AddOnSuccess(m.onSuccess)
		hooks.AddOnError(m.onError)
		server.WithToolHandlerMiddleware(m.toolMiddleware)(s)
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
		metric.WithDescription("Number of tools/call invocations, by tool and outcome."),
		metric.WithUnit("{call}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", metricToolCalls, err)
	}
	toolDuration, err := meter.Float64Histogram(
		metricToolDuration,
		metric.WithDescription("Duration of tools/call invocations, by tool and outcome."),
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

func (m *serverMetrics) onBeforeAny(_ context.Context, id any, _ mcp.MCPMethod, _ any) {
	m.mu.Lock()
	m.inflight[requestKey(id)] = time.Now()
	m.mu.Unlock()
}

func (m *serverMetrics) onSuccess(ctx context.Context, id any, method mcp.MCPMethod, _ any, _ any) {
	m.record(ctx, id, method, outcomeOK)
}

func (m *serverMetrics) onError(ctx context.Context, id any, method mcp.MCPMethod, _ any, _ error) {
	m.record(ctx, id, method, outcomeError)
}

// record emits the request counter and, when a matching OnBeforeAny was seen,
// the request duration. OnError can fire without a prior OnBeforeAny for
// requests rejected before dispatch, in which case only the counter is
// recorded.
func (m *serverMetrics) record(ctx context.Context, id any, method mcp.MCPMethod, outcome string) {
	attrs := append([]attribute.KeyValue{
		attribute.String(attrMethod, string(method)),
		attribute.String(attrOutcome, outcome),
	}, sessionAttrs(ctx)...)
	m.requestCalls.Add(ctx, 1, metric.WithAttributes(attrs...))

	key := requestKey(id)
	m.mu.Lock()
	start, ok := m.inflight[key]
	delete(m.inflight, key)
	m.mu.Unlock()
	if ok {
		m.requestDuration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(attrs...))
	}
}

func (m *serverMetrics) toolMiddleware(next server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		start := time.Now()
		result, err := next(ctx, request)

		outcome := outcomeOK
		if err != nil || (result != nil && result.IsError) {
			outcome = outcomeError
		}
		attrs := append([]attribute.KeyValue{
			attribute.String(attrToolName, request.Params.Name),
			attribute.String(attrOutcome, outcome),
		}, sessionAttrs(ctx)...)
		m.toolCalls.Add(ctx, 1, metric.WithAttributes(attrs...))
		m.toolDuration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(attrs...))
		return result, err
	}
}

// sessionAttrs returns the session-scoped attributes available on ctx. Both are
// optional: in-process callers and transports that do not attach a session
// simply omit them.
func sessionAttrs(ctx context.Context) []attribute.KeyValue {
	session := server.ClientSessionFromContext(ctx)
	if session == nil {
		return nil
	}
	var attrs []attribute.KeyValue
	if id := session.SessionID(); id != "" {
		attrs = append(attrs, attribute.String(attrSessionID, id))
	}
	if versioned, ok := session.(interface{ ProtocolVersion() string }); ok {
		if version := versioned.ProtocolVersion(); version != "" {
			attrs = append(attrs, attribute.String(attrProtocolVersion, version))
		}
	}
	return attrs
}

// requestKey normalizes a JSON-RPC id so the same request can be matched
// between OnBeforeAny and OnSuccess/OnError.
func requestKey(id any) string {
	return fmt.Sprint(id)
}

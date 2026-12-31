package server

import (
	"context"
	"fmt"
	"net/http"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/tracing"
)

// The OpenTelemetry MCP semantic conventions name the method and tool
// attributes mcp.method.name and gen_ai.tool.name. Spans carry both those and
// the earlier mcp.method and mcp.tool.name, which are deprecated.
const (
	attrMethod          = "mcp.method"
	attrMethodName      = "mcp.method.name"
	attrToolName        = "mcp.tool.name"
	attrGenAIToolName   = "gen_ai.tool.name"
	attrSessionID       = "mcp.session.id"
	attrProtocolVersion = "mcp.protocol.version"
)

// WithTracer installs a tracer on the server. Spans:
//
//   - mcp.<method> (server) around every dispatched JSON-RPC method
//   - tool.<name> (internal) around every tool handler invocation
//
// Span attributes: mcp.method.name, gen_ai.tool.name (tools/call),
// mcp.session.id (when set), mcp.protocol.version (from the
// Mcp-Protocol-Version header). The deprecated mcp.method and mcp.tool.name
// are set alongside them.
//
// For end-to-end propagation install a Propagator with WithPropagator as
// well. Tool-handler panics surface in span status only when paired with
// WithRecovery. A nil tracer is treated as a no-op.
func WithTracer(tracer tracing.Tracer) ServerOption {
	if tracer == nil {
		tracer = tracing.NoopTracer()
	}
	return func(s *MCPServer) {
		s.tracer = tracer
		s.toolMiddlewareMu.Lock()
		s.toolHandlerMiddlewares = append(s.toolHandlerMiddlewares, toolTracingMiddleware(tracer))
		s.toolMiddlewareMu.Unlock()
	}
}

// WithSemConvSpanNames names the message spans of [WithTracer] as the
// OpenTelemetry MCP semantic conventions do: "tools/call get_weather" rather
// than "mcp.tools/call". The tool.<name> spans keep their name.
//
// The span starts as "<method>". The tool or prompt name is added once the
// server has found that tool or prompt, so names a client makes up do not end
// up in span names. This needs a span that implements [tracing.NameSetter], as
// those of the otel module do; other spans stay "<method>".
func WithSemConvSpanNames() ServerOption {
	return func(s *MCPServer) {
		s.semConvSpanNames = true
	}
}

// WithPropagator installs a propagator that extracts trace context from
// inbound request headers. A nil propagator is treated as a no-op.
func WithPropagator(p tracing.Propagator) ServerOption {
	if p == nil {
		p = tracing.NoopPropagator()
	}
	return func(s *MCPServer) {
		s.propagator = p
	}
}

// WithMetaPropagator installs a propagator that extracts trace context from
// the MCP _meta property bag of inbound requests (per SEP-414). It covers
// all transports including stdio, where HTTP headers are unavailable.
// A nil propagator is treated as a no-op.
func WithMetaPropagator(p tracing.MetaPropagator) ServerOption {
	if p == nil {
		p = tracing.NoopMetaPropagator()
	}
	return func(s *MCPServer) {
		s.metaPropagator = p
	}
}

// extractMeta extracts trace context from the _meta bag into ctx.
// It is a no-op when no MetaPropagator is installed or meta is nil.
func (s *MCPServer) extractMeta(ctx context.Context, meta *mcp.Meta) context.Context {
	p := s.metaPropagator
	if p == nil {
		return ctx
	}
	return p.ExtractMeta(ctx, meta)
}

func (s *MCPServer) startMessageSpan(
	ctx context.Context,
	headers http.Header,
	method string,
) (context.Context, func(mcp.JSONRPCMessage)) {
	propagator := s.propagator
	if propagator == nil {
		propagator = tracing.NoopPropagator()
	}
	ctx = propagator.Extract(ctx, headers)

	attrs := []tracing.Attribute{tracing.String(attrMethodName, method), tracing.String(attrMethod, method)}
	if session := ClientSessionFromContext(ctx); session != nil {
		if id := session.SessionID(); id != "" {
			attrs = append(attrs, tracing.String(attrSessionID, id))
		}
	}
	if v := headers.Get(HeaderKeyProtocolVersion); v != "" {
		attrs = append(attrs, tracing.String(attrProtocolVersion, v))
	}

	tracer := s.tracer
	if tracer == nil {
		tracer = tracing.NoopTracer()
	}
	name := "mcp." + method
	if s.semConvSpanNames {
		name = method
	}
	ctx, span := tracer.Start(ctx, name, tracing.SpanKindServer, attrs...)
	ctx = tracing.ContextWithSpan(ctx, span)

	return ctx, func(resp mcp.JSONRPCMessage) {
		if e, ok := resp.(mcp.JSONRPCError); ok {
			span.SetStatus(tracing.StatusError, e.Error.Message)
		}
		span.End()
	}
}

// nameMessageSpan adds the target of the request to the name of the message
// span in ctx. Call it only with the name of a registered tool or prompt.
func (s *MCPServer) nameMessageSpan(ctx context.Context, method mcp.MCPMethod, target string) {
	if !s.semConvSpanNames || target == "" {
		return
	}
	if span, ok := tracing.SpanFromContext(ctx).(tracing.NameSetter); ok {
		span.SetName(string(method) + " " + target)
	}
}

// readableError returns the message of err and err itself. If reading the
// message panics, as for an error joined with a nil pointer, it returns an
// error that reports the panic instead, because spans read the message too.
func readableError(err error) (message string, readable error) {
	defer func() {
		if r := recover(); r != nil {
			readable = fmt.Errorf("reading the handler error panicked: %v", r)
			message = readable.Error()
		}
	}()
	return err.Error(), err
}

func toolTracingMiddleware(tracer tracing.Tracer) ToolHandlerMiddleware {
	return func(next ToolHandlerFunc) ToolHandlerFunc {
		return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			name := request.Params.Name
			parent := tracing.SpanFromContext(ctx)
			toolAttrs := []tracing.Attribute{tracing.String(attrGenAIToolName, name), tracing.String(attrToolName, name)}

			ctx, span := tracer.Start(ctx, "tool."+name, tracing.SpanKindInternal, toolAttrs...)
			defer span.End()

			result, err := next(ctx, request)
			switch {
			case err != nil:
				message, recorded := readableError(err)
				span.SetStatus(tracing.StatusError, message)
				span.RecordError(recorded)
			case result != nil && result.IsError:
				const msg = "tool returned error result"
				span.SetStatus(tracing.StatusError, msg)
				parent.SetStatus(tracing.StatusError, msg)
			}
			return result, err
		}
	}
}

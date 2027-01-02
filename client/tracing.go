package client

import (
	"context"
	"maps"
	"net/http"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/tracing"
)

// attrMethodName is the OpenTelemetry MCP semantic convention name; the
// deprecated attrMethod is set alongside it.
const (
	attrMethodName    = "mcp.method.name"
	attrMethod        = "mcp.method"
	attrGenAIToolName = "gen_ai.tool.name"
)

// WithTracer installs a tracer on the client. The tracer starts a client-kind
// span around every outgoing JSON-RPC method ("mcp.<method>"). For end-to-end
// propagation install a Propagator with WithPropagator as well. A nil tracer
// is treated as a no-op.
func WithTracer(tracer tracing.Tracer) ClientOption {
	if tracer == nil {
		tracer = tracing.NoopTracer()
	}
	return func(c *Client) {
		c.tracer = tracer
	}
}

// WithSemConvSpanNames names the spans of [WithTracer] as the OpenTelemetry
// MCP semantic conventions do: "<method> <name>" for a tool call or a prompt
// request, such as "tools/call get_weather", and "<method>" for the others.
func WithSemConvSpanNames() ClientOption {
	return func(c *Client) {
		c.semConvSpanNames = true
	}
}

// WithPropagator installs a propagator that injects trace context into
// outgoing request headers. A nil propagator is treated as a no-op.
func WithPropagator(p tracing.Propagator) ClientOption {
	if p == nil {
		p = tracing.NoopPropagator()
	}
	return func(c *Client) {
		c.propagator = p
	}
}

// WithMetaPropagator installs a propagator that injects trace context into
// the MCP _meta property bag of outgoing requests (per SEP-414). It covers
// all transports including stdio, where HTTP headers are unavailable.
// A nil propagator is treated as a no-op.
func WithMetaPropagator(p tracing.MetaPropagator) ClientOption {
	if p == nil {
		p = tracing.NoopMetaPropagator()
	}
	return func(c *Client) {
		c.metaPropagator = p
	}
}

func (c *Client) injectMeta(ctx context.Context, meta *mcp.Meta) *mcp.Meta {
	p := c.metaPropagator
	if p == nil {
		return meta
	}
	// InjectMeta writes into the Meta it is given, which belongs to the caller
	// and may be reused by later or concurrent requests.
	if meta != nil {
		meta = &mcp.Meta{
			ProgressToken:    meta.ProgressToken,
			AdditionalFields: maps.Clone(meta.AdditionalFields),
		}
	}
	return p.InjectMeta(ctx, meta)
}

// startSendSpan starts the span of an outgoing request. target is the name of
// the tool or prompt it is for, if any.
func (c *Client) startSendSpan(
	ctx context.Context,
	method string,
	header http.Header,
	target string,
) (context.Context, http.Header, tracing.Span) {
	tracer := c.tracer
	if tracer == nil {
		tracer = tracing.NoopTracer()
	}
	propagator := c.propagator
	if propagator == nil {
		propagator = tracing.NoopPropagator()
	}

	attributes := []tracing.Attribute{
		tracing.String(attrMethodName, method),
		tracing.String(attrMethod, method),
	}
	if method == string(mcp.MethodToolsCall) {
		attributes = append(attributes, tracing.String(attrGenAIToolName, target))
	}
	name := "mcp." + method
	if c.semConvSpanNames {
		name = method
		if target != "" {
			name += " " + target
		}
	}
	ctx, span := tracer.Start(ctx, name, tracing.SpanKindClient, attributes...)

	if header == nil {
		header = make(http.Header)
	} else {
		header = header.Clone()
	}
	propagator.Inject(ctx, header)

	return ctx, header, span
}

func endSendSpan(span tracing.Span, err error) {
	if err != nil {
		span.SetStatus(tracing.StatusError, err.Error())
		span.RecordError(err)
	}
	span.End()
}

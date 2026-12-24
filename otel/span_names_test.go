package otel_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	otelmcp "github.com/mark3labs/mcp-go/otel"
	"github.com/mark3labs/mcp-go/server"
)

func spanNames(spans []sdktrace.ReadOnlySpan, kind trace.SpanKind) []string {
	names := []string{}
	for _, span := range spans {
		if span.SpanKind() == kind {
			names = append(names, span.Name())
		}
	}
	return names
}

func hideSecretTool(_ context.Context, tools []mcp.Tool) []mcp.Tool {
	visible := []mcp.Tool{}
	for _, tool := range tools {
		if tool.Name != "secret" {
			visible = append(visible, tool)
		}
	}
	return visible
}

func TestSemConvSpanNames(t *testing.T) {
	tests := []struct {
		name       string
		call       func(context.Context, *client.Client) error
		wantErr    bool
		clientSpan string
		serverSpan string
	}{
		{
			name: "tool call",
			call: func(ctx context.Context, c *client.Client) error {
				_, err := c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "echo"}})
				return err
			},
			clientSpan: "tools/call echo",
			serverSpan: "tools/call echo",
		},
		{
			name: "prompt",
			call: func(ctx context.Context, c *client.Client) error {
				_, err := c.GetPrompt(ctx, mcp.GetPromptRequest{Params: mcp.GetPromptParams{Name: "greet"}})
				return err
			},
			clientSpan: "prompts/get greet",
			serverSpan: "prompts/get greet",
		},
		{
			name: "no target",
			call: func(ctx context.Context, c *client.Client) error {
				_, err := c.ListTools(ctx, mcp.ListToolsRequest{})
				return err
			},
			clientSpan: "tools/list",
			serverSpan: "tools/list",
		},
		{
			name: "unknown tool",
			call: func(ctx context.Context, c *client.Client) error {
				_, err := c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "missing"}})
				return err
			},
			wantErr:    true,
			clientSpan: "tools/call missing",
			serverSpan: "tools/call",
		},
		{
			name: "filtered tool",
			call: func(ctx context.Context, c *client.Client) error {
				_, err := c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "secret"}})
				return err
			},
			wantErr:    true,
			clientSpan: "tools/call secret",
			serverSpan: "tools/call",
		},
		{
			name: "unknown prompt",
			call: func(ctx context.Context, c *client.Client) error {
				_, err := c.GetPrompt(ctx, mcp.GetPromptRequest{Params: mcp.GetPromptParams{Name: "missing"}})
				return err
			},
			wantErr:    true,
			clientSpan: "prompts/get missing",
			serverSpan: "prompts/get",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tracer, recorder := newTestTracer(t)
			srv := server.NewMCPServer("trace-srv", "1.0",
				otelmcp.WithServerTracing(tracer),
				server.WithSemConvSpanNames(),
				server.WithToolFilter(hideSecretTool),
			)
			ok := func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("ok"), nil
			}
			srv.AddTool(mcp.NewTool("echo"), ok)
			srv.AddTool(mcp.NewTool("secret"), ok)
			srv.AddPrompt(mcp.NewPrompt("greet"), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
				return mcp.NewGetPromptResult("hi", nil), nil
			})

			c := client.NewClient(transport.NewInProcessTransport(srv),
				otelmcp.WithClientTracing(tracer),
				client.WithSemConvSpanNames(),
			)
			require.NoError(t, c.Start(t.Context()))
			t.Cleanup(func() { _ = c.Close() })
			initReq := mcp.InitializeRequest{}
			initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
			initReq.Params.ClientInfo = mcp.Implementation{Name: "test", Version: "1"}
			_, err := c.Initialize(t.Context(), initReq)
			require.NoError(t, err)

			since := spansSince(recorder)
			err = tt.call(t.Context(), c)
			assert.Equal(t, tt.wantErr, err != nil, "error: %v", err)

			spans := since()
			assert.Equal(t, []string{tt.clientSpan}, spanNames(spans, trace.SpanKindClient))
			assert.Equal(t, []string{tt.serverSpan}, spanNames(spans, trace.SpanKindServer))
		})
	}
}

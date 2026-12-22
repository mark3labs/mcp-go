package otel_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	otelmcp "github.com/mark3labs/mcp-go/otel"
	"github.com/mark3labs/mcp-go/server"
)

func TestSpanNamesFollowMCPConventions(t *testing.T) {
	t.Run("server", func(t *testing.T) {
		tracer, rec := newTestTracer(t)
		srv := server.NewMCPServer("trace-srv", "1.0", otelmcp.WithServerTracing(tracer))
		srv.AddTool(mcp.Tool{Name: "echo"}, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok"), nil
		})
		srv.AddPrompt(mcp.NewPrompt("summarize"), func(ctx context.Context, req mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			return mcp.NewGetPromptResult("ok", nil), nil
		})
		dispatchInitialized(t, srv)

		since := spansSince(rec)
		srv.HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":{}}}`))
		assert.NotNil(t, findSpan(since(), "tools/call echo"), "tools/call server span should include the tool name")
		assert.NotNil(t, findSpan(since(), "tool.echo"), "tool handler span should keep its name")

		since = spansSince(rec)
		srv.HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":3,"method":"prompts/get","params":{"name":"summarize"}}`))
		assert.NotNil(t, findSpan(since(), "prompts/get summarize"), "prompts/get server span should include the prompt name")

		since = spansSince(rec)
		srv.HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":4,"method":"tools/list","params":{}}`))
		spans := since()
		require.Len(t, spans, 1)
		assert.Equal(t, "tools/list", spans[0].Name(), "methods without a target should omit the target suffix")
	})

	t.Run("client", func(t *testing.T) {
		tracer, rec := newTestTracer(t)
		srv := server.NewMCPServer("trace-srv", "1.0")
		srv.AddTool(mcp.Tool{Name: "echo"}, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok"), nil
		})
		srv.AddPrompt(mcp.NewPrompt("summarize"), func(ctx context.Context, req mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			return mcp.NewGetPromptResult("ok", nil), nil
		})
		c := client.NewClient(transport.NewInProcessTransport(srv), otelmcp.WithClientTracing(tracer))
		require.NoError(t, c.Start(t.Context()))
		t.Cleanup(func() { _ = c.Close() })

		initReq := mcp.InitializeRequest{}
		initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
		initReq.Params.ClientInfo = mcp.Implementation{Name: "test", Version: "1"}
		_, err := c.Initialize(t.Context(), initReq)
		require.NoError(t, err)

		since := spansSince(rec)
		_, err = c.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "echo"}})
		require.NoError(t, err)
		assert.NotNil(t, findSpan(since(), "tools/call echo"), "tools/call client span should include the tool name")

		since = spansSince(rec)
		_, err = c.GetPrompt(t.Context(), mcp.GetPromptRequest{Params: mcp.GetPromptParams{Name: "summarize"}})
		require.NoError(t, err)
		assert.NotNil(t, findSpan(since(), "prompts/get summarize"), "prompts/get client span should include the prompt name")

		since = spansSince(rec)
		_, err = c.ListTools(t.Context(), mcp.ListToolsRequest{})
		require.NoError(t, err)
		spans := since()
		require.Len(t, spans, 1)
		assert.Equal(t, "tools/list", spans[0].Name(), "methods without a target should omit the target suffix")
	})
}

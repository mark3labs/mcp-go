package client

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// Close ends the requests still being handled, as it does on the other
// transports, rather than leave their callers waiting for a handler that
// nothing else would stop.
func TestInProcessClient_CloseEndsRequestsInFlight(t *testing.T) {
	newClient := func(t *testing.T, started chan<- struct{}) *Client {
		t.Helper()
		s := server.NewMCPServer("test", "1", server.WithToolCapabilities(true))
		s.AddTool(mcp.NewTool("wait"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			started <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		})
		c := NewClient(transport.NewInProcessTransport(s))
		t.Cleanup(func() { _ = c.Close() })
		// The acknowledgement of a subscription arrives as a notification.
		c.OnNotification(func(mcp.JSONRPCNotification) { started <- struct{}{} })
		require.NoError(t, c.Start(t.Context()))
		_, err := c.Initialize(t.Context(), mcp.InitializeRequest{})
		require.NoError(t, err)
		return c
	}

	tests := []struct {
		name string
		send func(ctx context.Context, c *Client) error
	}{
		{name: "tool call", send: func(ctx context.Context, c *Client) error {
			_, err := c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "wait"}})
			return err
		}},
		{name: "subscription", send: func(ctx context.Context, c *Client) error {
			return c.Listen(ctx, mcp.SubscriptionFilter{ToolsListChanged: true})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			started := make(chan struct{}, 1)
			c := newClient(t, started)
			returned := make(chan error, 1)
			go func() { returned <- tt.send(t.Context(), c) }()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("the request did not start")
			}

			require.NoError(t, c.Close())
			select {
			case err := <-returned:
				require.ErrorIs(t, err, transport.ErrTransportClosed)
			case <-time.After(2 * time.Second):
				t.Fatal("the request did not return after Close")
			}
		})
	}
}

// A request that completes with a result keeps it, even if the client is closed
// before the request returns.
func TestInProcessClient_CloseKeepsCompletedResult(t *testing.T) {
	var c *Client
	s := server.NewMCPServer("test", "1", server.WithToolCapabilities(true))
	s.AddTool(mcp.NewTool("close"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("done"), c.Close()
	})
	c = NewClient(transport.NewInProcessTransport(s))
	require.NoError(t, c.Start(t.Context()))
	_, err := c.Initialize(t.Context(), mcp.InitializeRequest{})
	require.NoError(t, err)

	result, err := c.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "close"}})
	require.NoError(t, err)
	require.Equal(t, "done", result.Content[0].(mcp.TextContent).Text)
}

package client

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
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
		s.AddTool(mcp.NewTool("wait-result"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			started <- struct{}{}
			<-ctx.Done()
			return mcp.NewToolResultError(ctx.Err().Error()), nil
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
		{name: "tool call answered with a result", send: func(ctx context.Context, c *Client) error {
			_, err := c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "wait-result"}})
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

// closeOnMarshal closes the client when the transport encodes the response,
// which is after the server has handled the request.
type closeOnMarshal struct{ close func() error }

func (c closeOnMarshal) MarshalJSON() ([]byte, error) {
	return []byte(`{"done":true}`), c.close()
}

// A request handled before Close keeps its result, even if Close runs before
// the request returns.
func TestInProcessClient_CloseKeepsCompletedResult(t *testing.T) {
	var c *Client
	var handled, closedAfterHandling atomic.Bool
	hooks := &server.Hooks{}
	hooks.AddAfterCallTool(func(context.Context, any, *mcp.CallToolRequest, any) { handled.Store(true) })
	s := server.NewMCPServer("test", "1", server.WithToolCapabilities(true), server.WithHooks(hooks))
	s.AddTool(mcp.NewTool("finish"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultStructured(closeOnMarshal{close: func() error {
			closedAfterHandling.Store(handled.Load())
			return c.Close()
		}}, "done"), nil
	})
	c = NewClient(transport.NewInProcessTransport(s))
	require.NoError(t, c.Start(t.Context()))
	_, err := c.Initialize(t.Context(), mcp.InitializeRequest{})
	require.NoError(t, err)

	result, err := c.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "finish"}})
	require.NoError(t, err)
	require.True(t, closedAfterHandling.Load())
	require.Equal(t, "done", result.Content[0].(mcp.TextContent).Text)

	_, err = c.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "finish"}})
	require.ErrorIs(t, err, transport.ErrTransportClosed)
}

// A request whose reply is complete can still wait for its notifications to be
// delivered. Close ends that wait at once, and the reply is kept.
func TestInProcessClient_CloseReleasesRequestWaitingOnDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := server.NewMCPServer("test", "1", server.WithToolCapabilities(true))
		s.AddTool(mcp.NewTool("notify"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			err := server.ServerFromContext(ctx).SendNotificationToClient(ctx, "notifications/test", nil)
			return mcp.NewToolResultText("done"), err
		})
		c := startInProcessOrderClient(t, s)
		release := make(chan struct{})
		defer close(release)
		c.OnNotification(func(mcp.JSONRPCNotification) { <-release })

		var result *mcp.CallToolResult
		var err error
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			result, err = c.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "notify"}})
		}()
		synctest.Wait()
		select {
		case <-returned:
			t.Fatal("the request did not wait for its notification")
		default:
		}

		closedAt := time.Now()
		require.NoError(t, c.Close())
		<-returned
		require.Zero(t, time.Since(closedAt), "Close did not end the wait")
		require.NoError(t, err)
		require.Equal(t, "done", result.Content[0].(mcp.TextContent).Text)
	})
}

// Close ends a request still being handled, even if the handler of one of its
// notifications is blocked as well.
func TestInProcessClient_CloseEndsRequestWithPendingNotification(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := server.NewMCPServer("test", "1", server.WithToolCapabilities(true))
		s.AddTool(mcp.NewTool("notify-wait"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if err := server.ServerFromContext(ctx).SendNotificationToClient(ctx, "notifications/test", nil); err != nil {
				return nil, err
			}
			<-ctx.Done()
			return mcp.NewToolResultText("cancelled"), nil
		})
		c := startInProcessOrderClient(t, s)
		release := make(chan struct{})
		defer close(release)
		c.OnNotification(func(mcp.JSONRPCNotification) { <-release })

		returned := make(chan error, 1)
		go func() {
			_, err := c.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "notify-wait"}})
			returned <- err
		}()
		synctest.Wait()

		closedAt := time.Now()
		require.NoError(t, c.Close())
		require.ErrorIs(t, <-returned, transport.ErrTransportClosed)
		require.Zero(t, time.Since(closedAt), "Close did not end the request")
	})
}

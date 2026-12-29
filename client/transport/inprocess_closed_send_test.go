package transport

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const closedSendTestNotification = "notifications/roots/list_changed"

func newClosedSendTestServer(toolCalls, notifications *atomic.Int32, opts ...server.ServerOption) *server.MCPServer {
	s := server.NewMCPServer("test", "1", opts...)
	s.AddTool(mcp.NewTool("echo"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		toolCalls.Add(1)
		return mcp.NewToolResultText("ok"), nil
	})
	s.AddNotificationHandler(closedSendTestNotification, func(context.Context, mcp.JSONRPCNotification) {
		notifications.Add(1)
	})
	return s
}

func closedSendToolCall(id int) JSONRPCRequest {
	return JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(id),
		Method:  "tools/call",
		Params:  map[string]any{"name": "echo"},
	}
}

func closedSendNotification() mcp.JSONRPCNotification {
	return mcp.JSONRPCNotification{JSONRPC: "2.0", Notification: mcp.Notification{Method: closedSendTestNotification}}
}

func TestInProcessSendsAfterCloseAreRejected(t *testing.T) {
	for _, startFirst := range []bool{true, false} {
		name := "after Start"
		if !startFirst {
			name = "without Start"
		}
		t.Run(name, func(t *testing.T) {
			var toolCalls, notifications atomic.Int32
			tr := NewInProcessTransport(newClosedSendTestServer(&toolCalls, &notifications))
			if startFirst {
				require.NoError(t, tr.Start(t.Context()))
			}

			// Sends work while the transport is open.
			_, err := tr.SendRequest(t.Context(), closedSendToolCall(1))
			require.NoError(t, err)
			require.NoError(t, tr.SendNotification(t.Context(), closedSendNotification()))
			require.Equal(t, int32(1), toolCalls.Load())
			require.Equal(t, int32(1), notifications.Load())

			require.NoError(t, tr.Close())

			_, err = tr.SendRequest(t.Context(), closedSendToolCall(2))
			require.ErrorIs(t, err, ErrTransportClosed)
			require.ErrorIs(t, tr.SendNotification(t.Context(), closedSendNotification()), ErrTransportClosed)
			require.Equal(t, int32(1), toolCalls.Load(), "tool handler ran after Close")
			require.Equal(t, int32(1), notifications.Load(), "notification handler ran after Close")
		})
	}
}

func TestInProcessSendDuringRegistrationUsesSession(t *testing.T) {
	hooks := &server.Hooks{}
	s := server.NewMCPServer("test", "1", server.WithHooks(hooks))
	var got server.ClientSession
	s.AddNotificationHandler(closedSendTestNotification, func(ctx context.Context, _ mcp.JSONRPCNotification) {
		got = server.ClientSessionFromContext(ctx)
	})
	tr := NewInProcessTransport(s)
	entered, release := make(chan struct{}), make(chan struct{})
	hooks.AddOnRegisterSession(func(context.Context, server.ClientSession) {
		close(entered)
		<-release
	})

	started := make(chan error, 1)
	go func() { started <- tr.Start(t.Context()) }()
	<-entered

	// The send must not wait for registration hooks to return.
	sent := make(chan error, 1)
	go func() { sent <- tr.SendNotification(t.Context(), closedSendNotification()) }()
	select {
	case err := <-sent:
		require.NoError(t, err)
	case <-time.After(time.Second):
		close(release)
		t.Fatal("send blocked on session registration")
	}
	close(release)
	require.NoError(t, <-started)
	defer tr.Close()

	require.NotNil(t, got, "send that overlapped registration ran without a session")
	require.Equal(t, tr.sessionID, got.SessionID())
}

func TestInProcessConcurrentStartSendClose(t *testing.T) {
	for range 20 {
		var toolCalls, notifications atomic.Int32
		tr := NewInProcessTransport(newClosedSendTestServer(&toolCalls, &notifications))
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			_ = tr.Start(t.Context())
		}()
		go func() {
			defer wg.Done()
			_, _ = tr.SendRequest(t.Context(), closedSendToolCall(1))
		}()
		go func() {
			defer wg.Done()
			_ = tr.SendNotification(t.Context(), closedSendNotification())
		}()
		wg.Wait()
		require.NoError(t, tr.Close())
		_, err := tr.SendRequest(t.Context(), closedSendToolCall(2))
		require.ErrorIs(t, err, ErrTransportClosed)
	}
}

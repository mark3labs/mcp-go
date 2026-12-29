package server

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestSessionMutatorCapabilitiesReadRace(t *testing.T) {
	t.Run("DeleteSessionTools with concurrent AddTool", func(t *testing.T) {
		s := NewMCPServer("race-test", "1.0.0")
		sess := &sseSession{
			sessionID:           "sess-1",
			notificationChannel: make(chan mcp.JSONRPCNotification, 16),
		}
		sess.Initialize()
		sess.SetSessionTools(map[string]ServerTool{
			"t1": {Tool: mcp.NewTool("t1")},
		})
		require.NoError(t, s.RegisterSession(t.Context(), sess))

		tool := mcp.NewTool("global-tool")
		handler := func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok"), nil
		}

		start := make(chan struct{})
		var deleteErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			s.AddTool(tool, handler)
		}()
		go func() {
			defer wg.Done()
			<-start
			deleteErr = s.DeleteSessionTools("sess-1", "t1")
		}()
		close(start)
		wg.Wait()
		require.NoError(t, deleteErr)
	})

	t.Run("DeleteSessionResources with concurrent AddResource", func(t *testing.T) {
		s := NewMCPServer("race-test", "1.0.0")
		sess := &sseSession{
			sessionID:           "sess-2",
			notificationChannel: make(chan mcp.JSONRPCNotification, 16),
		}
		sess.Initialize()
		sess.SetSessionResources(map[string]ServerResource{
			"file:///a": {Resource: mcp.NewResource("file:///a", "a")},
		})
		require.NoError(t, s.RegisterSession(t.Context(), sess))

		res := mcp.NewResource("file:///global", "global")
		handler := func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			return nil, nil
		}

		start := make(chan struct{})
		var deleteErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			s.AddResource(res, handler)
		}()
		go func() {
			defer wg.Done()
			<-start
			deleteErr = s.DeleteSessionResources("sess-2", "file:///a")
		}()
		close(start)
		wg.Wait()
		require.NoError(t, deleteErr)
	})
}

type capabilityReentrySession struct {
	*sseSession
	srv   *MCPServer
	calls atomic.Int32
}

func (c *capabilityReentrySession) Initialized() bool {
	c.calls.Add(1)
	c.srv.EnableSampling()
	return true
}

func (c *capabilityReentrySession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	c.calls.Add(1)
	c.srv.EnableSampling()
	return c.sseSession.NotificationChannel()
}

func TestCapabilitiesReadDoesNotHoldLockAcrossSessionCallbacks(t *testing.T) {
	s := NewMCPServer("reentry-test", "1.0.0", WithToolCapabilities(true))
	base := &sseSession{
		sessionID:           "sess-reentry",
		notificationChannel: make(chan mcp.JSONRPCNotification, 4),
	}
	base.SetSessionTools(map[string]ServerTool{
		"t1": {Tool: mcp.NewTool("t1")},
	})
	sess := &capabilityReentrySession{sseSession: base, srv: s}
	require.NoError(t, s.RegisterSession(t.Context(), sess))

	sess.calls.Store(0)
	require.NoError(t, s.DeleteSessionTools("sess-reentry", "t1"))
	require.GreaterOrEqual(t, sess.calls.Load(), int32(2))

	select {
	case notif := <-base.notificationChannel:
		require.Equal(t, mcp.MethodNotificationToolsListChanged, notif.Method)
	default:
		t.Fatal("expected tools/list_changed notification")
	}
}

package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

func requireDelivered(t *testing.T, delivered <-chan struct{}) {
	t.Helper()
	select {
	case <-delivered:
	case <-time.After(5 * time.Second):
		t.Fatal("the notifications of the request were not reported as delivered")
	}
}

func requireNotDelivered(t *testing.T, delivered <-chan struct{}) {
	t.Helper()
	select {
	case <-delivered:
		t.Fatal("notifications reported as delivered while one is pending")
	case <-time.After(20 * time.Millisecond):
	}
}

// newForwardingSession returns a session whose notifications are delivered
// one by one as the test receives from the returned channel.
func newForwardingSession(t *testing.T) (*MCPServer, *InProcessSession, <-chan string) {
	t.Helper()
	srv := NewMCPServer("test", "1.0.0")
	session := NewInProcessSession("tracked", nil)
	session.Initialize()
	delivered := make(chan string)
	session.ForwardNotifications(t.Context(), func(n mcp.JSONRPCNotification) {
		select {
		case delivered <- n.Method:
		case <-t.Context().Done():
		}
	})
	return srv, session, delivered
}

func TestInProcessSession_TrackNotificationsWaitsForItsOwnOnly(t *testing.T) {
	srv, session, delivered := newForwardingSession(t)
	untracked := srv.WithContext(t.Context(), session)
	ctx, handled := session.TrackNotifications(untracked)

	require.NoError(t, srv.SendNotificationToClient(untracked, "notifications/before", nil))
	require.NoError(t, srv.SendNotificationToClient(ctx, "notifications/own", nil))
	require.NoError(t, srv.SendNotificationToClient(untracked, "notifications/after", nil))

	done := handled()
	requireNotDelivered(t, done)
	require.Equal(t, "notifications/before", <-delivered)
	requireNotDelivered(t, done)
	require.Equal(t, "notifications/own", <-delivered)
	requireDelivered(t, done)
	require.Equal(t, "notifications/after", <-delivered)
}

func TestInProcessSession_TrackNotificationsWithNothingToWaitFor(t *testing.T) {
	srv, session, delivered := newForwardingSession(t)
	other := NewInProcessSession("other", nil)
	other.Initialize()

	ctx, handled := session.TrackNotifications(srv.WithContext(t.Context(), session))
	require.NoError(t, srv.SendNotificationToClient(srv.WithContext(ctx, other), "notifications/other", nil))
	requireDelivered(t, handled())

	ctx, handled = session.TrackNotifications(srv.WithContext(t.Context(), session))
	require.NoError(t, srv.SendNotificationToClient(ctx, "notifications/own", nil))
	require.Equal(t, "notifications/own", <-delivered)
	require.NoError(t, srv.SendNotificationToClient(srv.WithContext(t.Context(), session), "notifications/untracked", nil))
	requireDelivered(t, handled())
}

func TestInProcessSession_TrackNotificationsIgnoresLaterAndRefused(t *testing.T) {
	srv, session, delivered := newForwardingSession(t)
	ctx, handled := session.TrackNotifications(srv.WithContext(t.Context(), session))
	require.NoError(t, srv.SendNotificationToClient(ctx, "notifications/own", nil))
	done := handled()

	var err error
	for err == nil {
		err = srv.SendNotificationToClient(ctx, "notifications/later", nil)
	}
	require.ErrorIs(t, err, ErrNotificationChannelBlocked)

	requireNotDelivered(t, done)
	require.Equal(t, "notifications/own", <-delivered)
	requireDelivered(t, done)
}

func TestInProcessSession_StoppedForwardingReleasesRequests(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0")
	session := NewInProcessSession("stopped", nil)
	session.Initialize()
	forwardCtx, stop := context.WithCancel(t.Context())
	entered := make(chan struct{})
	session.ForwardNotifications(forwardCtx, func(mcp.JSONRPCNotification) {
		close(entered)
		<-forwardCtx.Done()
	})
	ctx, handled := session.TrackNotifications(srv.WithContext(t.Context(), session))
	for range 3 {
		require.NoError(t, srv.SendNotificationToClient(ctx, "notifications/own", nil))
	}
	<-entered
	done := handled()
	requireNotDelivered(t, done)

	stop()
	requireDelivered(t, done)

	ctx, handled = session.TrackNotifications(srv.WithContext(t.Context(), session))
	for range 2 * cap(session.forwarded) {
		require.NoError(t, srv.SendNotificationToClient(ctx, "notifications/late", nil))
	}
	requireDelivered(t, handled())
}

func TestInProcessSession_ForwardNotificationsReadsChannel(t *testing.T) {
	_, session, delivered := newForwardingSession(t)
	n := mcp.JSONRPCNotification{}
	n.Method = "notifications/direct"
	session.NotificationChannel() <- n
	require.Equal(t, "notifications/direct", <-delivered)
}

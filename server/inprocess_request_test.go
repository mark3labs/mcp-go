package server

import (
	"context"
	"fmt"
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
	require.NoError(t, srv.SendNotificationToClient(ctx, "notifications/late", nil))
	requireDelivered(t, handled())
}

func directNotification(method string) mcp.JSONRPCNotification {
	return mcp.JSONRPCNotification{JSONRPC: mcp.JSONRPC_VERSION, Notification: mcp.Notification{Method: method}}
}

func TestInProcessSession_ChannelAndServerNotificationsKeepOrder(t *testing.T) {
	srv, session, delivered := newForwardingSession(t)
	untracked := srv.WithContext(t.Context(), session)
	ctx, handled := session.TrackNotifications(untracked)

	var want []string
	for i := range 20 {
		direct := fmt.Sprintf("notifications/direct-%d", i)
		session.NotificationChannel() <- directNotification(direct)
		request := fmt.Sprintf("notifications/request-%d", i)
		require.NoError(t, srv.SendNotificationToClient(ctx, request, nil))
		server := fmt.Sprintf("notifications/server-%d", i)
		require.NoError(t, srv.SendNotificationToClient(untracked, server, nil))
		want = append(want, direct, request, server)
	}
	done := handled()
	requireNotDelivered(t, done)

	var got []string
	for range want {
		got = append(got, <-delivered)
	}
	require.Equal(t, want, got)
	requireDelivered(t, done)
}

func TestInProcessSession_ForwardNotificationsStopsWhenChannelCloses(t *testing.T) {
	srv, session, delivered := newForwardingSession(t)
	ctx, handled := session.TrackNotifications(srv.WithContext(t.Context(), session))
	require.NoError(t, srv.SendNotificationToClient(ctx, "notifications/own", nil))
	close(session.NotificationChannel())
	done := handled()

	require.Equal(t, "notifications/own", <-delivered)
	requireDelivered(t, done)
	select {
	case method := <-delivered:
		t.Fatalf("delivered %q after the channel was closed", method)
	case <-time.After(50 * time.Millisecond):
	}
	require.Eventually(t, func() bool {
		session.trackMu.Lock()
		defer session.trackMu.Unlock()
		return session.forwardStopped
	}, 5*time.Second, time.Millisecond)
}

func TestInProcessSession_ClientNotificationsSeesServerNotifications(t *testing.T) {
	srv, session, delivered := newForwardingSession(t)
	ctx, handled := session.TrackNotifications(srv.WithContext(t.Context(), session))
	send := func(method string) {
		require.NoError(t, srv.SendNotificationToClient(ctx, method, map[string]any{"from": method}))
	}
	send("notifications/first")
	require.Eventually(t, func() bool { return len(session.ClientNotifications()) == 0 }, 5*time.Second, time.Millisecond)

	// The forwarder is busy with the first one, so this reader gets the next.
	send("notifications/second")
	send("notifications/third")
	n := <-session.ClientNotifications()
	require.Equal(t, "notifications/second", n.Method)
	require.Equal(t, map[string]any{"from": "notifications/second"}, n.Params.AdditionalFields)

	done := handled()
	require.Equal(t, "notifications/first", <-delivered)
	require.Equal(t, "notifications/third", <-delivered)
	requireDelivered(t, done)
}

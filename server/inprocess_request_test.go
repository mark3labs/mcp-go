package server

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInProcessSession_TrackNotifications(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0")
	session := NewInProcessSession("tracked", nil)
	session.Initialize()
	other := NewInProcessSession("other", nil)
	other.Initialize()

	ctx, notified := session.TrackNotifications(srv.WithContext(t.Context(), session))
	require.False(t, notified())

	require.NoError(t, srv.SendNotificationToClient(srv.WithContext(t.Context(), session), "notifications/untracked", nil))
	require.False(t, notified(), "sent without the tracked context")

	require.NoError(t, srv.SendNotificationToClient(srv.WithContext(ctx, other), "notifications/other", nil))
	require.False(t, notified(), "sent to another session")

	require.NoError(t, srv.SendNotificationToClient(ctx, "notifications/tracked", nil))
	require.True(t, notified())
}

func TestInProcessSession_TrackNotificationsIgnoresRefusedNotification(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0")
	session := NewInProcessSession("full", nil)
	session.Initialize()
	for range cap(session.notifications) {
		require.NoError(t, srv.SendNotificationToClient(srv.WithContext(t.Context(), session), "notifications/fill", nil))
	}

	ctx, notified := session.TrackNotifications(srv.WithContext(t.Context(), session))
	require.ErrorIs(t, srv.SendNotificationToClient(ctx, "notifications/refused", nil), ErrNotificationChannelBlocked)
	require.False(t, notified())
}

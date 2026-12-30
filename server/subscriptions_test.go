package server

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// listenSession records the notifications it is sent and tracks the
// subscription filter the server established.
//
// The filter is written by the goroutine serving subscriptions/listen and read
// by notification fan-out, so the state is mutex-guarded as
// SessionWithSubscriptionFilter requires.
type listenSession struct {
	clientInfoStore
	id     string
	notify chan mcp.JSONRPCNotification

	mu         sync.RWMutex
	filter     mcp.SubscriptionFilter
	active     bool
	subscribed []string

	// failOn makes SubscribeToResourceErr reject a specific URI.
	failOn           string
	beforeReject     func()
	beforeID         func()
	beforeAck        func()
	onResourceChange func()
}

func newListenSession() *listenSession {
	return &listenSession{id: "listen", notify: make(chan mcp.JSONRPCNotification, 32)}
}

func (s *listenSession) SessionID() string {
	if f := s.beforeID; f != nil {
		s.beforeID = nil
		f()
	}
	return s.id
}

func (s *listenSession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	if f := s.beforeAck; f != nil {
		s.beforeAck = nil
		f()
	}
	return s.notify
}
func (s *listenSession) Initialize()       {}
func (s *listenSession) Initialized() bool { return true }

func (s *listenSession) SetSubscriptionFilter(filter mcp.SubscriptionFilter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.filter = filter
	s.active = !filter.IsEmpty()
}

func (s *listenSession) SubscriptionFilter() (mcp.SubscriptionFilter, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.filter, s.active
}

func (s *listenSession) SubscribeToResource(uri string) {
	if s.onResourceChange != nil {
		s.onResourceChange()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.subscribed = append(s.subscribed, uri)
}

func (s *listenSession) SubscribeToResourceErr(uri string) error {
	if uri == s.failOn {
		if s.beforeReject != nil {
			s.beforeReject()
		}
		return fmt.Errorf("cannot subscribe to %q", uri)
	}
	s.SubscribeToResource(uri)
	return nil
}

func (s *listenSession) UnsubscribeFromResource(uri string) {
	if s.onResourceChange != nil {
		s.onResourceChange()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, existing := range s.subscribed {
		if existing == uri {
			s.subscribed = append(s.subscribed[:i], s.subscribed[i+1:]...)
			return
		}
	}
}

func (s *listenSession) SubscribedResources() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.subscribed)
}

func (s *listenSession) IsSubscribedToResource(uri string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Contains(s.subscribed, uri)
}

var (
	_ ClientSession                       = (*listenSession)(nil)
	_ SessionWithSubscriptionFilter       = (*listenSession)(nil)
	_ SessionWithResourceSubscriptions    = (*listenSession)(nil)
	_ SessionWithResourceSubscriptionsErr = (*listenSession)(nil)
)

// listen runs subscriptions/listen in the background and returns a function
// that closes the stream and yields the result.
func listen(
	t *testing.T,
	srv *MCPServer,
	session *listenSession,
	filter mcp.SubscriptionFilter,
) (stop func() *mcp.SubscriptionsListenResult) {
	t.Helper()

	require.NoError(t, srv.RegisterSession(t.Context(), session))

	ctx, cancel := context.WithCancel(srv.WithContext(t.Context(), session))
	ctx = WithRequestProtocolInfo(ctx, &RequestProtocolInfo{
		Modern:          true,
		ProtocolVersion: mcp.ProtocolVersion20260728,
	})

	type outcome struct {
		result *mcp.SubscriptionsListenResult
		err    *requestError
	}
	done := make(chan outcome, 1)

	go func() {
		result, err := srv.handleSubscriptionsListen(ctx, 7, mcp.SubscriptionsListenRequest{
			Params: mcp.SubscriptionsListenParams{Notifications: filter},
		})
		done <- outcome{result, err}
	}()

	// Wait for the acknowledgement, which the server sends once the
	// subscription is established.
	select {
	case notification := <-session.notify:
		require.Equal(t, mcp.MethodNotificationSubscriptionsAcknowledged, notification.Method)
		assert.Equal(t, 7, notification.Params.Meta[mcp.MetaKeySubscriptionID],
			"the acknowledgement must identify the stream it belongs to")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for subscriptions/acknowledged")
	}

	return func() *mcp.SubscriptionsListenResult {
		cancel()
		select {
		case got := <-done:
			require.Nil(t, got.err)
			return got.result
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for subscriptions/listen to close")
			return nil
		}
	}
}

func TestSubscriptionsListen_AcknowledgesAndCloses(t *testing.T) {
	srv := NewMCPServer("listen-test", "1.0.0", WithToolCapabilities(true))
	session := newListenSession()

	stop := listen(t, srv, session, mcp.SubscriptionFilter{ToolsListChanged: true})
	result := stop()

	// The result identifies the stream it closes.
	require.NotNil(t, result)
	assert.Equal(t, 7, result.Meta.SubscriptionID())
}

func TestSubscriptionsListen_FilterIsIntersectedWithCapabilities(t *testing.T) {
	// The server offers tools with listChanged, but no prompts at all.
	srv := NewMCPServer("listen-test", "1.0.0", WithToolCapabilities(true))
	session := newListenSession()

	stop := listen(t, srv, session, mcp.SubscriptionFilter{
		ToolsListChanged:   true,
		PromptsListChanged: true,
	})
	defer stop()

	filter, active := session.SubscriptionFilter()
	require.True(t, active)
	assert.True(t, filter.ToolsListChanged)
	assert.False(t, filter.PromptsListChanged,
		"a server must not establish a subscription it cannot serve")
}

func TestSubscriptionsListen_OnlyOptedInNotificationsAreDelivered(t *testing.T) {
	srv := NewMCPServer("listen-test", "1.0.0",
		WithToolCapabilities(true),
		WithPromptCapabilities(true),
	)
	session := newListenSession()

	stop := listen(t, srv, session, mcp.SubscriptionFilter{ToolsListChanged: true})
	defer stop()

	// The client opted in to tool list changes only.
	srv.sendNotificationToAllClients(mcp.JSONRPCNotification{
		JSONRPC:      mcp.JSONRPC_VERSION,
		Notification: mcp.Notification{Method: mcp.MethodNotificationPromptsListChanged},
	})
	srv.sendNotificationToAllClients(mcp.JSONRPCNotification{
		JSONRPC:      mcp.JSONRPC_VERSION,
		Notification: mcp.Notification{Method: mcp.MethodNotificationToolsListChanged},
	})

	select {
	case notification := <-session.notify:
		assert.Equal(t, mcp.MethodNotificationToolsListChanged, notification.Method,
			"the prompts notification must have been filtered out")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the opted-in notification")
	}
}

func TestSubscriptionsListen_ResourceSubscriptionsUseTheSessionStore(t *testing.T) {
	srv := NewMCPServer("listen-test", "1.0.0", WithResourceCapabilities(true, true))
	session := newListenSession()

	stop := listen(t, srv, session, mcp.SubscriptionFilter{
		ResourceSubscriptions: []string{"file:///a", "file:///b"},
	})

	assert.True(t, session.IsSubscribedToResource("file:///a"))
	assert.True(t, session.IsSubscribedToResource("file:///b"))

	stop()

	// Closing the stream releases them.
	assert.Empty(t, session.SubscribedResources())
}

func TestSubscriptionsListen_EmptyFilterClosesImmediately(t *testing.T) {
	// The server advertises nothing the client asked for, so there is nothing
	// to hold the stream open for.
	srv := NewMCPServer("listen-test", "1.0.0")
	session := newListenSession()
	require.NoError(t, srv.RegisterSession(t.Context(), session))

	ctx := srv.WithContext(t.Context(), session)
	ctx = WithRequestProtocolInfo(ctx, &RequestProtocolInfo{
		Modern:          true,
		ProtocolVersion: mcp.ProtocolVersion20260728,
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		result, err := srv.handleSubscriptionsListen(ctx, 1, mcp.SubscriptionsListenRequest{
			Params: mcp.SubscriptionsListenParams{
				Notifications: mcp.SubscriptionFilter{ToolsListChanged: true},
			},
		})
		assert.Nil(t, err)
		assert.NotNil(t, result)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscriptions/listen should not block when nothing was established")
	}
}

func TestSubscriptionsListen_RequiresRequestID(t *testing.T) {
	srv := NewMCPServer("listen-test", "1.0.0", WithToolCapabilities(true))
	session := newListenSession()

	ctx := srv.WithContext(t.Context(), session)
	_, err := srv.handleSubscriptionsListen(ctx, nil, mcp.SubscriptionsListenRequest{})
	require.NotNil(t, err)
	assert.Contains(t, err.Error(), "request ID")
}

func TestSubscriptionsListen_LegacySessionsAreUnfiltered(t *testing.T) {
	// A session that never opened a subscription stream is a legacy session:
	// notifications are not opt-in there, so nothing is filtered.
	session := newListenSession()
	assert.True(t, subscriptionAllowsNotification(session, mcp.Notification{Method: mcp.MethodNotificationToolsListChanged}))
	assert.True(t, subscriptionAllowsNotification(session, mcp.Notification{Method: mcp.MethodNotificationPromptsListChanged}))
}

func TestPerRequestLogLevel(t *testing.T) {
	srv := NewMCPServer("log-test", "1.0.0", WithLogging())

	// Protocol version 2026-07-28 replaced logging/setLevel with a per-request
	// _meta field, and forbids emitting log notifications for a request that
	// did not ask for them.
	tests := []struct {
		name     string
		info     *RequestProtocolInfo
		level    mcp.LoggingLevel
		wantSent bool
	}{
		{
			name:     "no level requested means no notifications",
			info:     &RequestProtocolInfo{Modern: true, ProtocolVersion: mcp.ProtocolVersion20260728},
			level:    mcp.LoggingLevelError,
			wantSent: false,
		},
		{
			name: "a message at the requested level is sent",
			info: &RequestProtocolInfo{
				Modern:          true,
				ProtocolVersion: mcp.ProtocolVersion20260728,
				LogLevel:        mcp.LoggingLevelInfo,
			},
			level:    mcp.LoggingLevelError,
			wantSent: true,
		},
		{
			name: "a message below the requested level is dropped",
			info: &RequestProtocolInfo{
				Modern:          true,
				ProtocolVersion: mcp.ProtocolVersion20260728,
				LogLevel:        mcp.LoggingLevelError,
			},
			level:    mcp.LoggingLevelDebug,
			wantSent: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			session := newListenSession()
			require.NoError(t, srv.RegisterSession(t.Context(), session))
			defer srv.UnregisterSession(t.Context(), session.SessionID())

			ctx := WithRequestProtocolInfo(srv.WithContext(t.Context(), session), tt.info)
			err := srv.SendLogMessageToClient(ctx, mcp.LoggingMessageNotification{
				Notification: mcp.Notification{Method: string(mcp.MethodNotificationMessage)},
				Params: mcp.LoggingMessageNotificationParams{
					Level: tt.level,
					Data:  "hello",
				},
			})
			require.NoError(t, err)

			select {
			case notification := <-session.notify:
				assert.True(t, tt.wantSent, "unexpected notification %s", notification.Method)
			default:
				assert.False(t, tt.wantSent, "expected a log notification")
			}
		})
	}
}

func TestSubscriptionsListen_ResourceUpdatesWaitForAcknowledgement(t *testing.T) {
	srv := NewMCPServer("listen-test", "1.0.0", WithResourceCapabilities(true, true))
	session := newListenSession()
	const uri = "file:///watched"
	session.beforeAck = func() {
		srv.SendNotificationToAllClients(mcp.MethodNotificationResourceUpdated, map[string]any{"uri": uri})
	}

	stop := listen(t, srv, session, mcp.SubscriptionFilter{ResourceSubscriptions: []string{uri}})
	defer stop()
	srv.SendNotificationToAllClients(mcp.MethodNotificationResourceUpdated, map[string]any{"uri": uri})
	require.Len(t, session.notify, 1)
	update := <-session.notify
	assert.Equal(t, mcp.MethodNotificationResourceUpdated, update.Method)
	assert.Equal(t, 7, update.Params.Meta[mcp.MetaKeySubscriptionID])
}

type closureSession func() *listenSession

func (s closureSession) SessionID() string { return s().SessionID() }
func (s closureSession) Initialize()       {}
func (s closureSession) Initialized() bool { return true }
func (s closureSession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	return s().NotificationChannel()
}

func TestSubscriptionsListen_PendingClosureDoesNotBlockAnotherSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewMCPServer("listen-test", "1.0.0", WithResourceCapabilities(true, true))
		first, second := newListenSession(), newListenSession()
		second.id = "other"
		var clients [2]closureSession
		for i, session := range []*listenSession{first, second} {
			clients[i] = func() *listenSession { return session }
			require.NoError(t, srv.RegisterSession(t.Context(), clients[i]))
		}

		const uri = "file:///watched"
		first.beforeID = func() {
			params := map[string]any{"uri": uri}
			srv.SendNotificationToAllClients(mcp.MethodNotificationResourceUpdated, params)
			assert.NoError(t, srv.SendNotificationToSpecificClient(second.id, mcp.MethodNotificationResourceUpdated, params))
			assert.Empty(t, first.notify)
			assert.Len(t, second.notify, 2)
		}
		ctx, cancel := context.WithCancel(srv.WithContext(t.Context(), clients[0]))
		defer cancel()
		req := mcp.SubscriptionsListenRequest{}
		req.Params.Notifications.ResourceSubscriptions = []string{uri}
		go func() {
			_, err := srv.handleSubscriptionsListen(ctx, 7, req)
			assert.Nil(t, err)
		}()
		synctest.Wait()
		require.Len(t, first.notify, 1)
		assert.Equal(t, mcp.MethodNotificationSubscriptionsAcknowledged, (<-first.notify).Method)
		for len(second.notify) > 0 {
			update := <-second.notify
			assert.Equal(t, mcp.MethodNotificationResourceUpdated, update.Method)
			assert.NotContains(t, update.Params.Meta, mcp.MetaKeySubscriptionID)
		}
	})
}

func TestSubscriptionsListen_ValueSessionWaitsForAcknowledgement(t *testing.T) {
	type valueSession struct {
		reading float64
		data    any
		*listenSession
	}
	tests := []struct {
		name     string
		reading  float64
		data     any
		beforeID bool
		replace  bool
		closure  bool
	}{
		{name: "broadcast during NotificationChannel", data: []byte{}},
		{name: "broadcast during SessionID", data: []byte{}, beforeID: true},
		{name: "replacement during NotificationChannel", data: []byte{}, replace: true},
		{name: "non-comparable session with NaN", data: []byte{}, reading: math.NaN()},
		{name: "replacement with the same NaN field", data: []byte{}, reading: math.NaN(), replace: true},
		{name: "comparable session with nested NaN", data: [1]float64{math.NaN()}},
		{name: "NaN in imaginary component", data: complex(1, math.NaN())},
		{name: "closure replacement during SessionID", closure: true, replace: true, beforeID: true},
		{name: "closure replacement during NotificationChannel", closure: true, replace: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := NewMCPServer("listen-test", "1.0.0", WithResourceCapabilities(true, true))
				session, replacement := newListenSession(), newListenSession()
				var clients []ClientSession
				for _, client := range []*listenSession{session, replacement} {
					if tt.closure {
						// Same function literal, different captured notification queues.
						clients = append(clients, closureSession(func() *listenSession { return client }))
					} else {
						clients = append(clients, valueSession{reading: tt.reading, data: tt.data, listenSession: client})
					}
				}
				first, second := clients[0], clients[1]
				require.NoError(t, srv.RegisterSession(t.Context(), first))
				id := first.SessionID()
				const uri = "file:///watched"
				params := map[string]any{"uri": uri}
				broadcast := func() {
					srv.SendNotificationToAllClients(mcp.MethodNotificationResourceUpdated, params)
				}
				replace := func() {
					srv.UnregisterSession(t.Context(), id)
					assert.NoError(t, srv.RegisterSession(t.Context(), second))
				}
				send := func() {
					broadcast()
					assert.NoError(t, srv.SendNotificationToSpecificClient(id, mcp.MethodNotificationResourceUpdated, params))
				}
				duringRegistration := func() {
					send()
					if tt.replace {
						replace()
						send()
					}
				}
				if tt.beforeID {
					session.beforeID = duringRegistration
				} else {
					session.beforeAck = duringRegistration
				}

				ctx, cancel := context.WithCancel(srv.WithContext(t.Context(), first))
				defer cancel()
				req := mcp.SubscriptionsListenRequest{}
				req.Params.Notifications.ResourceSubscriptions = []string{uri}
				go func() {
					_, err := srv.handleSubscriptionsListen(ctx, 7, req)
					assert.Nil(t, err)
				}()
				synctest.Wait()
				require.Len(t, session.notify, 1)
				require.Equal(t, mcp.MethodNotificationSubscriptionsAcknowledged, (<-session.notify).Method)
				if !tt.replace {
					broadcast()
					require.Len(t, session.notify, 1)
					assert.Equal(t, 7, (<-session.notify).Params.Meta[mcp.MetaKeySubscriptionID])
					replace()
					send()
				}
				assert.Empty(t, session.notify)
				require.Len(t, replacement.notify, 2)
				for range 2 {
					update := <-replacement.notify
					assert.Equal(t, mcp.MethodNotificationResourceUpdated, update.Method)
					assert.NotContains(t, update.Params.Meta, mcp.MetaKeySubscriptionID)
				}
				cancel()
				synctest.Wait()
				assert.Empty(t, srv.subscriptions)
				assert.Empty(t, srv.resolvingSubscriptions)
				srv.UnregisterSession(t.Context(), id)
				assert.Empty(t, srv.sessionGenerations)
			})
		})
	}
}

func TestSubscriptionsListen_DeliveryDuringSessionReplacement(t *testing.T) {
	tests := []struct {
		name      string
		broadcast bool
		cancelOld bool
	}{
		{name: "directed"},
		{name: "broadcast", broadcast: true},
		{name: "directed after listener cleanup", cancelOld: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := NewMCPServer("listen-test", "1.0.0", WithResourceCapabilities(true, true))
				old, replacement := newListenSession(), newListenSession()
				first := closureSession(func() *listenSession { return old })
				second := closureSession(func() *listenSession { return replacement })
				require.NoError(t, srv.RegisterSession(t.Context(), first))
				id := first.SessionID()
				const uri = "file:///watched"
				ctx, cancel := context.WithCancel(srv.WithContext(t.Context(), first))
				defer cancel()
				req := mcp.SubscriptionsListenRequest{}
				req.Params.Notifications.ResourceSubscriptions = []string{uri}
				go func() {
					_, err := srv.handleSubscriptionsListen(ctx, 7, req)
					assert.Nil(t, err)
				}()
				synctest.Wait()
				require.Len(t, old.notify, 1)
				require.Equal(t, mcp.MethodNotificationSubscriptionsAcknowledged, (<-old.notify).Method)

				// Replace the session after delivery has selected its destination.
				old.beforeID = func() {
					srv.UnregisterSession(t.Context(), id)
					require.NoError(t, srv.RegisterSession(t.Context(), second))
					if tt.cancelOld {
						cancel()
						synctest.Wait()
					}
				}
				send := func() {
					params := map[string]any{"uri": uri}
					if tt.broadcast {
						srv.SendNotificationToAllClients(mcp.MethodNotificationResourceUpdated, params)
					} else {
						require.NoError(t, srv.SendNotificationToSpecificClient(id, mcp.MethodNotificationResourceUpdated, params))
					}
				}
				send()
				assert.Empty(t, replacement.notify)
				if tt.cancelOld {
					assert.Empty(t, old.notify)
				} else {
					require.Len(t, old.notify, 1)
					assert.Equal(t, 7, (<-old.notify).Params.Meta[mcp.MetaKeySubscriptionID])
				}
				send()
				require.Len(t, replacement.notify, 1)
				assert.NotContains(t, (<-replacement.notify).Params.Meta, mcp.MetaKeySubscriptionID)
			})
		})
	}
}

func TestSubscriptionsListen_ReusedSessionID(t *testing.T) {
	srv := NewMCPServer("listen-test", "1.0.0", WithResourceCapabilities(true, true))
	const uri = "file:///watched"
	old := newListenSession()
	stop := listen(t, srv, old, mcp.SubscriptionFilter{ResourceSubscriptions: []string{uri}})
	defer stop()
	srv.UnregisterSession(t.Context(), old.SessionID())

	replacement := newListenSession()
	require.NoError(t, srv.RegisterSession(t.Context(), replacement))
	srv.SendNotificationToAllClients(mcp.MethodNotificationResourceUpdated, map[string]any{"uri": uri})
	assert.Empty(t, old.notify)
	require.Len(t, replacement.notify, 1)
	assert.NotContains(t, (<-replacement.notify).Params.Meta, mcp.MetaKeySubscriptionID)
}

func TestSubscriptionsListen_FiltersDuringResourceCallbacks(t *testing.T) {
	srv := NewMCPServer("listen-test", "1.0.0", WithResourceCapabilities(true, true))
	session := newListenSession()
	session.onResourceChange = func() {
		srv.SendNotificationToAllClients(mcp.MethodNotificationToolsListChanged, nil)
	}
	stop := listen(t, srv, session, mcp.SubscriptionFilter{ResourceSubscriptions: []string{"file:///watched"}})
	stop()
	assert.Empty(t, session.notify)
}

type pausedFilterSession struct {
	*listenSession
	resume chan struct{}
}

func (s *pausedFilterSession) SubscriptionFilter() (mcp.SubscriptionFilter, bool) {
	filter, active := s.listenSession.SubscriptionFilter()
	<-s.resume
	return filter, active
}

func TestSubscriptionsListen_BroadcastRacingActivation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewMCPServer("listen-test", "1.0.0", WithResourceCapabilities(true, true))
		session := &pausedFilterSession{newListenSession(), make(chan struct{})}
		require.NoError(t, srv.RegisterSession(t.Context(), session))
		const uri = "file:///watched"
		go srv.SendNotificationToAllClients(mcp.MethodNotificationResourceUpdated, map[string]any{"uri": uri})
		synctest.Wait()

		ctx, cancel := context.WithCancel(srv.WithContext(t.Context(), session))
		defer cancel()
		req := mcp.SubscriptionsListenRequest{}
		req.Params.Notifications.ResourceSubscriptions = []string{uri}
		go func() {
			_, err := srv.handleSubscriptionsListen(ctx, 7, req)
			assert.Nil(t, err)
		}()
		synctest.Wait()
		close(session.resume)
		synctest.Wait()
		require.Len(t, session.notify, 2)
		ack, update := <-session.notify, <-session.notify
		require.Equal(t, mcp.MethodNotificationSubscriptionsAcknowledged, ack.Method)
		assert.Equal(t, mcp.MethodNotificationResourceUpdated, update.Method)
		assert.Equal(t, 7, update.Params.Meta[mcp.MetaKeySubscriptionID])
	})
}

func TestSubscriptionsListen_RejectedFilterSnapshotCannotDeliver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewMCPServer("listen-test", "1.0.0", WithResourceCapabilities(true, true))
		session := &pausedFilterSession{newListenSession(), make(chan struct{})}
		require.NoError(t, srv.RegisterSession(t.Context(), session))
		session.failOn = "file:///denied"
		session.beforeReject = func() {
			go srv.SendNotificationToAllClients(mcp.MethodNotificationResourceUpdated, map[string]any{"uri": session.failOn})
			synctest.Wait() // A broadcast reading the tentative filter stops after taking its snapshot.
		}
		req := mcp.SubscriptionsListenRequest{}
		req.Params.Notifications.ResourceSubscriptions = []string{session.failOn}
		_, err := srv.handleSubscriptionsListen(srv.WithContext(t.Context(), session), 7, req)
		close(session.resume)
		synctest.Wait()
		require.NotNil(t, err)
		assert.Equal(t, mcp.INVALID_PARAMS, err.code)
		assert.Empty(t, session.notify)
	})
}

func TestSubscriptionsListen_OverlappingResourceRegistrations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewMCPServer("listen-test", "1.0.0", WithResourceCapabilities(true, true))
		session := newListenSession()
		require.NoError(t, srv.RegisterSession(t.Context(), session))
		session.failOn = "file:///pending"
		blocked, reject := context.WithCancel(t.Context())
		defer reject()
		session.beforeReject = func() { <-blocked.Done() }
		ctx, cancel := context.WithCancel(srv.WithContext(t.Context(), session))
		defer cancel()
		start := func(id int, uri string) <-chan *requestError {
			req := mcp.SubscriptionsListenRequest{}
			req.Params.Notifications.ResourceSubscriptions = []string{uri}
			done := make(chan *requestError, 1)
			go func() {
				_, err := srv.handleSubscriptionsListen(ctx, id, req)
				done <- err
			}()
			synctest.Wait()
			return done
		}
		first := start(7, session.failOn)
		second := start(8, "file:///active")
		require.Len(t, session.notify, 1)
		ack := <-session.notify
		require.Equal(t, mcp.MethodNotificationSubscriptionsAcknowledged, ack.Method)
		require.Equal(t, 8, ack.Params.Meta[mcp.MetaKeySubscriptionID])

		checkUpdate := func() {
			t.Helper()
			srv.SendNotificationToAllClients(mcp.MethodNotificationResourceUpdated, map[string]any{"uri": session.failOn})
			srv.SendNotificationToAllClients(mcp.MethodNotificationResourceUpdated, map[string]any{"uri": "file:///active"})
			require.Len(t, session.notify, 1)
			update := <-session.notify
			assert.Equal(t, "file:///active", update.Params.AdditionalFields["uri"])
			assert.Equal(t, 8, update.Params.Meta[mcp.MetaKeySubscriptionID])
		}
		checkUpdate()
		reject()
		err := <-first
		require.NotNil(t, err)
		assert.Equal(t, mcp.INVALID_PARAMS, err.code)
		checkUpdate()
		cancel()
		require.Nil(t, <-second)
		assert.Empty(t, srv.subscriptions)
	})
}

func TestSubscriptionsListen_PartialResourceSubscriptionIsUnwound(t *testing.T) {
	srv := NewMCPServer("listen-test", "1.0.0", WithResourceCapabilities(true, true))

	// The second URI is refused. The first must not stay subscribed for the
	// life of the session.
	session := newListenSession()
	session.failOn = "file:///b"
	session.beforeReject = func() {
		srv.SendNotificationToAllClients(mcp.MethodNotificationResourceUpdated, map[string]any{"uri": session.failOn})
	}
	require.NoError(t, srv.RegisterSession(t.Context(), session))

	ctx := srv.WithContext(t.Context(), session)
	ctx = WithRequestProtocolInfo(ctx, &RequestProtocolInfo{
		Modern:          true,
		ProtocolVersion: mcp.ProtocolVersion20260728,
	})

	_, reqErr := srv.handleSubscriptionsListen(ctx, 1, mcp.SubscriptionsListenRequest{
		Params: mcp.SubscriptionsListenParams{
			Notifications: mcp.SubscriptionFilter{
				ResourceSubscriptions: []string{"file:///a", "file:///b"},
			},
		},
	})

	require.NotNil(t, reqErr)
	assert.Contains(t, reqErr.Error(), "file:///b")
	assert.Empty(t, session.notify, "a rejected URI must not receive updates during registration")
	assert.Empty(t, session.SubscribedResources(),
		"a failed subscription must not leave earlier URIs subscribed")
}

func TestSubscriptionsListen_UnrequestedNotificationsAreRejected(t *testing.T) {
	srv := NewMCPServer("listen-test", "1.0.0", WithToolCapabilities(true))
	session := newListenSession()

	stop := listen(t, srv, session, mcp.SubscriptionFilter{ToolsListChanged: true})
	defer stop()

	// Opt-in is absolute: a method outside the filter's vocabulary must not be
	// delivered on a subscription stream, even though it is broadcast to
	// every other session.
	srv.sendNotificationToAllClients(mcp.JSONRPCNotification{
		JSONRPC:      mcp.JSONRPC_VERSION,
		Notification: mcp.Notification{Method: mcp.MethodNotificationTasksStatus},
	})
	srv.sendNotificationToAllClients(mcp.JSONRPCNotification{
		JSONRPC:      mcp.JSONRPC_VERSION,
		Notification: mcp.Notification{Method: "custom/broadcast"},
	})
	srv.sendNotificationToAllClients(mcp.JSONRPCNotification{
		JSONRPC:      mcp.JSONRPC_VERSION,
		Notification: mcp.Notification{Method: mcp.MethodNotificationToolsListChanged},
	})

	select {
	case notification := <-session.notify:
		assert.Equal(t, mcp.MethodNotificationToolsListChanged, notification.Method,
			"only the opted-in notification may be delivered")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the opted-in notification")
	}
}

func TestSubscriptionsListen_SessionsWithoutAFilterStillReceiveEverything(t *testing.T) {
	// A session that never opened a subscription stream is a legacy session,
	// where notifications are not opt-in. Denying by default must not leak
	// into that path.
	session := newListenSession()

	for _, method := range []string{
		mcp.MethodNotificationToolsListChanged,
		mcp.MethodNotificationTasksStatus,
		"custom/broadcast",
	} {
		assert.True(t, subscriptionAllowsNotification(session, mcp.Notification{Method: method}), "method %q", method)
	}
}

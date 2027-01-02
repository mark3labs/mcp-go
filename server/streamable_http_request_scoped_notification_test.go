package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

// TestStreamableHTTP_RequestNotificationsStayOnThePOSTStream proves that
// notifications a tool handler sends reach the client on the POST stream of
// the call, ahead of its response, while a standalone GET stream of the same
// session is open. On the session's shared channel the GET stream's forwarder
// competed for them and could deliver them after the response.
func TestStreamableHTTP_RequestNotificationsStayOnThePOSTStream(t *testing.T) {
	const (
		iterations = 30
		perCall    = 5
		method     = "test/progress"
	)

	mcpServer := NewMCPServer("test-mcp-server", "1.0")
	mcpServer.AddTool(mcp.Tool{Name: "notifyMany"}, func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		srv := ServerFromContext(ctx)
		for i := range perCall {
			if err := srv.SendNotificationToClient(ctx, method, map[string]any{"n": i}); err != nil {
				return nil, err
			}
		}
		return mcp.NewToolResultText("ok"), nil
	})

	server := NewTestStreamableHTTPServer(mcpServer)
	defer server.Close()

	resp, err := postJSON(server.URL, initRequest)
	require.NoError(t, err, "initialize")
	sessionID := resp.Header.Get(HeaderKeySessionID)
	resp.Body.Close()
	require.NotEmpty(t, sessionID)

	getReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	getReq.Header.Set("Accept", "text/event-stream")
	getReq.Header.Set(HeaderKeySessionID, sessionID)
	getResp, err := server.Client().Do(getReq)
	require.NoError(t, err, "open the GET stream")
	defer getResp.Body.Close()
	require.Equal(t, http.StatusOK, getResp.StatusCode)
	var getBody bytes.Buffer
	getRead := make(chan struct{})
	go func() {
		defer close(getRead)
		_, _ = io.Copy(&getBody, getResp.Body)
	}()

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": "notifyMany"},
	})
	require.NoError(t, err)

	for i := range iterations {
		req, err := http.NewRequest(http.MethodPost, server.URL, bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set(HeaderKeySessionID, sessionID)

		resp, err := server.Client().Do(req)
		require.NoErrorf(t, err, "iteration %d", i)
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoErrorf(t, err, "iteration %d: read body", i)

		assert.Equalf(t, perCall, countNotifications(t, string(raw), method),
			"iteration %d: every notification of the call belongs on its POST stream", i)
	}

	getResp.Body.Close()
	<-getRead
	assert.Zero(t, countNotifications(t, getBody.String(), method),
		"the standalone GET stream must not carry a call's notifications")
}

// TestRequestScopedSSE_NotificationForAnotherSession proves that a
// notification addressed to a session other than the one the POST serves is
// not written to that POST's stream.
func TestRequestScopedSSE_NotificationForAnotherSession(t *testing.T) {
	notifications := make(chan mcp.JSONRPCNotification, 1)
	served := fakeSession{sessionID: "served", notificationChannel: make(chan mcp.JSONRPCNotification, 1), initialized: true}
	other := fakeSession{sessionID: "other", notificationChannel: make(chan mcp.JSONRPCNotification, 1), initialized: true}
	ctx := context.WithValue(t.Context(), requestScopedSSEKey{}, &requestScopedSSE{
		session:       served,
		notifications: notifications,
		done:          make(chan struct{}),
	})

	require.NoError(t, NewMCPServer("test", "1.0").SendElicitationComplete(ctx, other, "elicitation-1"))

	assert.Empty(t, notifications, "the served POST's stream must not carry another session's notification")
	assert.Len(t, other.notificationChannel, 1, "the notification goes to the session it is addressed to")
}

// TestRequestScopedSSE_NoSendLandsAfterClose proves that once close returns,
// no send reports success and every send that did is already queued, so the
// drain that follows close sees all of them.
func TestRequestScopedSSE_NoSendLandsAfterClose(t *testing.T) {
	const (
		iterations = 500
		senders    = 8
	)
	for range iterations {
		notifications := make(chan mcp.JSONRPCNotification, senders)
		scoped := &requestScopedSSE{notifications: notifications, done: make(chan struct{})}

		var (
			wg   sync.WaitGroup
			sent atomic.Int32
		)
		for range senders {
			wg.Go(func() {
				if scoped.trySendNotification(t.Context(), mcp.JSONRPCNotification{}) {
					sent.Add(1)
				}
			})
		}
		scoped.close()
		queuedAtClose := len(notifications)
		wg.Wait()

		require.Equal(t, queuedAtClose, len(notifications), "a send landed after close")
		require.Equal(t, int(sent.Load()), queuedAtClose, "a send reported success without being queued before close")
	}
}

// TestRequestScopedSSE_CloseDoesNotWaitOnABlockedSend proves that close
// returns while a send that cannot be cancelled is blocked on a full channel
// nobody reads, and that the send then reports failure.
func TestRequestScopedSSE_CloseDoesNotWaitOnABlockedSend(t *testing.T) {
	notifications := make(chan mcp.JSONRPCNotification, 1)
	notifications <- mcp.JSONRPCNotification{}
	scoped := &requestScopedSSE{notifications: notifications, done: make(chan struct{})}

	sent := make(chan bool, 1)
	go func() {
		sent <- scoped.trySendNotification(context.WithoutCancel(t.Context()), mcp.JSONRPCNotification{})
	}()
	require.Eventually(t, func() bool {
		if !scoped.sendMu.TryLock() {
			return true
		}
		scoped.sendMu.Unlock()
		return false
	}, time.Second, time.Millisecond, "the send never blocked")

	closed := make(chan struct{})
	go func() {
		scoped.close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("close waited on a send blocked on a full channel")
	}
	assert.False(t, <-sent, "a send that never queued must report failure")
}

func notificationSession(t *testing.T, srv *MCPServer, opts ...StreamableHTTPOption) (*StreamableHTTPServer, string, string) {
	t.Helper()
	handler := NewStreamableHTTPServer(srv, opts...)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	t.Cleanup(func() { _ = handler.Shutdown(t.Context()) })
	return handler, ts.URL, initializeSession(t, ts.URL)
}

func postNotificationAccepted(t *testing.T, url, sessionID, method string) {
	t.Helper()
	body, err := json.Marshal(newNotification(method, nil))
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(HeaderKeySessionID, sessionID)
	resp, err := scopedRequestClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusAccepted, resp.StatusCode, "Content-Type %q", resp.Header.Get("Content-Type"))
	require.NotContains(t, resp.Header.Get("Content-Type"), "text/event-stream")
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Empty(t, raw)
}

func openNotificationGET(t *testing.T, url, sessionID string) *bufio.Reader {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	require.NoError(t, err)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set(HeaderKeySessionID, sessionID)
	resp, err := scopedRequestClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { resp.Body.Close() })
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
	return bufio.NewReader(resp.Body)
}

// A client may wait for the complete 202 before it starts listening (#1702).
var notificationGETCases = []struct {
	name     string
	getFirst bool
	store    bool
}{
	{name: "GET after POST"},
	{name: "GET already open", getFirst: true},
	{name: "GET after POST with event store", store: true},
	{name: "GET already open with event store", getFirst: true, store: true},
}

func TestStreamableHTTP_NotificationHandlerNotificationsReachGET(t *testing.T) {
	for _, tt := range notificationGETCases {
		// Even "initialize" without an ID must use the existing session.
		for _, trigger := range []string{"notifications/initialized", "notifications/test", "initialize"} {
			t.Run(tt.name+"/"+trigger, func(t *testing.T) {
				srv := NewMCPServer("test", "1", WithToolCapabilities(true), WithLogging())
				var finished atomic.Bool
				srv.AddNotificationHandler(trigger, func(ctx context.Context, _ mcp.JSONRPCNotification) {
					assert.NoError(t, srv.SendNotificationToClient(ctx, "test/sent", nil))
					ClientSessionFromContext(ctx).NotificationChannel() <- newNotification("test/direct", nil)
					assert.NoError(t, srv.SendLogMessageToClient(ctx, mcp.NewLoggingMessageNotification(mcp.LoggingLevelError, "test", "log")))
					assert.NoError(t, srv.SendProgressNotificationToClient(ctx, mcp.NewProgressNotification("token", 1, nil, nil)))
					finished.Store(true)
				})
				var store EventStore
				if tt.store {
					store = NewInMemoryEventStore()
				}
				_, url, id := notificationSession(t, srv, WithEventStore(store))
				var reader *bufio.Reader
				if tt.getFirst {
					reader = openNotificationGET(t, url, id)
				}
				postNotificationAccepted(t, url, id, trigger)
				require.True(t, finished.Load(), "ordinary handlers must finish before the 202")
				if !tt.getFirst {
					reader = openNotificationGET(t, url, id)
				}
				for _, method := range []string{"test/sent", "test/direct", "notifications/message", "notifications/progress"} {
					var notification mcp.JSONRPCNotification
					readSSEData(t, reader, &notification)
					require.Equal(t, method, notification.Method)
				}
				srv.AddTool(mcp.NewTool("new-tool"), nil)
				var changed mcp.JSONRPCNotification
				readSSEData(t, reader, &changed)
				require.Equal(t, mcp.MethodNotificationToolsListChanged, changed.Method)
			})
		}
	}
}

// notificationsAfterPOST opens GET only after the 202 and collects all queued
// events. It must run inside synctest.
func notificationsAfterPOST(t *testing.T, srv *MCPServer, opts ...StreamableHTTPOption) []json.RawMessage {
	t.Helper()
	handler := NewStreamableHTTPServer(srv, opts...)
	defer func() { _ = handler.Shutdown(t.Context()) }()
	id := handler.sessionIdManager.Generate()
	require.True(t, handler.registerInitializedSession(t.Context(), id, handler.newSession(id)))
	header := http.Header{"Content-Type": {"application/json"}, HeaderKeySessionID: {id}}
	post := newFlushableHTTPResponseWriter()
	go handler.Handle(post, &HTTPRequest{
		Method: http.MethodPost, Header: header, Context: t.Context(),
		Body: []byte(`{"jsonrpc":"2.0","method":"notifications/test"}`),
	})
	synctest.Wait()
	require.Equal(t, http.StatusAccepted, post.status, "POST must finish before GET opens")
	require.Empty(t, post.body)

	get := newFlushableHTTPResponseWriter()
	go handler.Handle(get, &HTTPRequest{Method: http.MethodGet, Header: header, Context: t.Context()})
	synctest.Wait()
	return sseMessages(t, string(get.body))
}

func sendElicitationCompleteWithBackground(ctx context.Context, srv *MCPServer) error {
	return srv.SendElicitationComplete(context.Background(), ClientSessionFromContext(ctx), "e")
}

func withDecoratedSession(srv *MCPServer) StreamableHTTPOption {
	type decoratedSession struct{ ClientSession }
	return WithHTTPContextFunc(func(ctx context.Context, _ *http.Request) context.Context {
		return srv.WithContext(ctx, decoratedSession{ClientSessionFromContext(ctx)})
	})
}

func TestStreamableHTTP_NotificationHandlerExplicitSessionBeforeGET(t *testing.T) {
	tests := []struct {
		name string
		wrap bool
	}{
		{name: "default"},
		{name: "decorated", wrap: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := NewMCPServer("test", "1")
				var opts []StreamableHTTPOption
				if tt.wrap {
					opts = append(opts, withDecoratedSession(srv))
				}
				srv.AddNotificationHandler("notifications/test", func(ctx context.Context, _ mcp.JSONRPCNotification) {
					assert.NoError(t, sendElicitationCompleteWithBackground(ctx, srv))
				})
				events := notificationsAfterPOST(t, srv, opts...)
				require.Len(t, events, 1)
				require.JSONEq(t, `{"jsonrpc":"2.0","method":"notifications/elicitation/complete","params":{"elicitationId":"e"}}`, string(events[0]))
			})
		})
	}
}

func TestStreamableHTTP_NotificationHandlerDecoratedSessionBeforeRegistration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewMCPServer("test", "1")
		var results []error
		srv.AddNotificationHandler("notifications/test", func(ctx context.Context, _ mcp.JSONRPCNotification) {
			for range maxGETNotificationBacklog + 1 {
				results = append(results, sendElicitationCompleteWithBackground(ctx, srv))
			}
		})
		handler := NewStreamableHTTPServer(srv, withDecoratedSession(srv))
		defer func() { _ = handler.Shutdown(t.Context()) }()
		id := handler.sessionIdManager.Generate()
		// A concurrent initialize or GET has claimed the ID but has yet to call RegisterSession.
		handler.activeSessions.Store(id, handler.newSession(id))
		post := newFlushableHTTPResponseWriter()
		go handler.Handle(post, &HTTPRequest{
			Method: http.MethodPost, Context: t.Context(),
			Header: http.Header{"Content-Type": {"application/json"}, HeaderKeySessionID: {id}},
			Body:   []byte(`{"jsonrpc":"2.0","method":"notifications/test"}`),
		})
		synctest.Wait()
		require.Equal(t, http.StatusAccepted, post.status)
		_, registered := srv.sessions.Load(id)
		require.False(t, registered)
		require.Len(t, results, maxGETNotificationBacklog+1)
		for i, err := range results[:maxGETNotificationBacklog] {
			require.NoError(t, err, "notification %d", i+1)
		}
		require.ErrorIs(t, results[maxGETNotificationBacklog], ErrNotificationChannelBlocked)
	})
}

func TestStreamableHTTP_NotificationHandlerHelperOverflowBeforeGET(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		blocked := make(chan string, 2)
		hooks := &Hooks{}
		hooks.AddOnError(func(_ context.Context, _ any, method mcp.MCPMethod, message any, err error) {
			assert.Equal(t, mcp.MCPMethod("notification"), method)
			assert.ErrorIs(t, err, ErrNotificationChannelBlocked)
			blocked <- message.(map[string]any)["method"].(string)
		})
		srv := NewMCPServer("test", "1", WithHooks(hooks))
		srv.AddNotificationHandler("notifications/test", func(ctx context.Context, _ mcp.JSONRPCNotification) {
			for i := range maxGETNotificationBacklog {
				if !assert.NoError(t, srv.SendNotificationToClient(ctx, "test/queued", map[string]any{"n": i})) {
					return
				}
			}
			assert.ErrorIs(t, srv.SendNotificationToClient(ctx, "test/overflow", nil), ErrNotificationChannelBlocked)
			assert.ErrorIs(t, sendElicitationCompleteWithBackground(ctx, srv), ErrNotificationChannelBlocked)
		})
		events := notificationsAfterPOST(t, srv)
		require.Len(t, blocked, 2)
		require.ElementsMatch(t, []string{"test/overflow", "notifications/elicitation/complete"}, []string{<-blocked, <-blocked})
		require.Len(t, events, maxGETNotificationBacklog)
		for i, event := range events {
			var notification mcp.JSONRPCNotification
			require.NoError(t, json.Unmarshal(event, &notification))
			require.Equal(t, "test/queued", notification.Method)
			require.Equal(t, float64(i), notification.Params.AdditionalFields["n"])
		}
	})
}

func TestStreamableHTTP_NotificationHandlerDirectSendsBeforeGET(t *testing.T) {
	tests := []struct {
		name  string
		store EventStore
		count int
		noGET bool
	}{
		{name: "standard", count: 150},
		{name: "resumable", count: 150, store: NewInMemoryEventStore()},
		{name: "overflow keeps oldest", count: maxGETNotificationBacklog + 50},
		{name: "DELETE without GET", count: maxGETNotificationBacklog + 50, noGET: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := NewMCPServer("test", "1")
				release := make(chan struct{})
				srv.AddNotificationHandler("notifications/test", func(ctx context.Context, _ mcp.JSONRPCNotification) {
					ch := ClientSessionFromContext(ctx).NotificationChannel()
					for i := range tt.count {
						ch <- newNotification("test/direct", map[string]any{"n": i})
					}
					<-release
				})
				var logs bytes.Buffer
				logger := slog.New(slog.NewTextHandler(&logs, nil))
				handler := NewStreamableHTTPServer(srv, WithStateful(true), WithEventStore(tt.store), WithStreamableHTTPLogger(logger))
				defer func() { _ = handler.Shutdown(t.Context()) }()
				id := handler.sessionIdManager.Generate()
				session := handler.newSession(id)
				require.True(t, handler.registerInitializedSession(t.Context(), id, session))
				header := http.Header{"Content-Type": {"application/json"}, HeaderKeySessionID: {id}}
				post := newFlushableHTTPResponseWriter()
				go handler.Handle(post, &HTTPRequest{
					Method: http.MethodPost, Header: header, Context: t.Context(),
					Body: []byte(`{"jsonrpc":"2.0","method":"notifications/test"}`),
				})
				synctest.Wait()
				assert.False(t, post.wrote, "ordinary handlers must finish before the 202")
				close(release)
				synctest.Wait()
				require.Equal(t, http.StatusAccepted, post.status, "POST must finish before GET opens")
				require.Empty(t, post.body)
				if tt.count > maxGETNotificationBacklog {
					require.Contains(t, logs.String(), "level=WARN")
					require.Equal(t, 1, strings.Count(logs.String(), "GET notification backlog full"))
				}
				if tt.noGET {
					del := newBufferingHTTPResponseWriter()
					handler.Handle(del, &HTTPRequest{Method: http.MethodDelete, Header: header, Context: t.Context()})
					require.Equal(t, http.StatusOK, del.status)
					requireWithin(t, session.done, "DELETE to close the session")
					return
				}

				get := newFlushableHTTPResponseWriter()
				go handler.Handle(get, &HTTPRequest{Method: http.MethodGet, Header: header, Context: t.Context()})
				synctest.Wait()
				events := sseMessages(t, string(get.body))
				require.Len(t, events, min(tt.count, maxGETNotificationBacklog))
				for i, event := range events {
					var notification mcp.JSONRPCNotification
					require.NoError(t, json.Unmarshal(event, &notification))
					require.Equal(t, "test/direct", notification.Method)
					require.Equal(t, float64(i), notification.Params.AdditionalFields["n"])
				}
			})
		})
	}
}

func TestStreamableHTTP_NotificationHandlerDirectSendDuringTeardown(t *testing.T) {
	for _, end := range []string{"disconnect", "idle sweep", "Shutdown", "pump already stopped"} {
		t.Run(end, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := NewMCPServer("test", "1")
				release := make(chan struct{})
				srv.AddNotificationHandler("notifications/test", func(ctx context.Context, _ mcp.JSONRPCNotification) {
					ch := ClientSessionFromContext(ctx).NotificationChannel()
					ch <- newNotification("test/before", nil)
					<-ctx.Done()
					<-release
					assert.ErrorIs(t, srv.SendNotificationToClient(ctx, "test/closed", nil), ErrNotificationChannelBlocked)
					assert.ErrorIs(t, sendElicitationCompleteWithBackground(ctx, srv), ErrNotificationChannelBlocked)
					ch <- newNotification("test/last", nil)
				})
				handler := NewStreamableHTTPServer(srv, WithSessionIdleTTL(time.Hour), withDecoratedSession(srv))
				defer func() { _ = handler.Shutdown(t.Context()) }()
				id := handler.sessionIdManager.Generate()
				session := handler.newSession(id)
				require.True(t, handler.registerInitializedSession(t.Context(), id, session))
				if end == "pump already stopped" {
					// CloseSessions signals done before removing the session from activeSessions.
					session.startGETPump()
					session.closeDone()
					synctest.Wait()
				}
				post := newBufferingHTTPResponseWriter()
				go handler.Handle(post, &HTTPRequest{
					Method: http.MethodPost, Context: t.Context(),
					Header: http.Header{"Content-Type": {"application/json"}, HeaderKeySessionID: {id}},
					Body:   []byte(`{"jsonrpc":"2.0","method":"notifications/test"}`),
				})
				synctest.Wait()
				require.False(t, post.wrote)
				switch end {
				case "disconnect":
					handler.disconnectGETStream(t.Context(), id)
				case "idle sweep":
					last, ok := handler.sessionLastActive.Load(id)
					require.True(t, ok)
					last.(*atomic.Int64).Store(time.Now().Add(-2 * time.Hour).UnixNano())
					handler.sweepExpiredSessions()
				case "Shutdown":
					require.NoError(t, handler.Shutdown(t.Context()))
				}
				// Let the pump exit so only the teardown drain can receive direct sends.
				synctest.Wait()
				close(release)
				synctest.Wait()
				require.Equal(t, http.StatusAccepted, post.status)
				_, retained := getNotificationSessions.Load((chan<- mcp.JSONRPCNotification)(session.getNotificationInput))
				require.False(t, retained, "the last GET input reader must release the session")
			})
		})
	}
}

func TestStreamableHTTP_NotificationHandlerOutputDuringConcurrentPOST(t *testing.T) {
	tests := []struct {
		name       string
		toolSSE    bool
		buffered   bool
		drainFirst bool
		store      EventStore
	}{
		{name: "streaming", toolSSE: true},
		{name: "buffered", buffered: true},
		{name: "resumable", toolSSE: true, store: NewInMemoryEventStore()},
		{name: "JSON after POST drain", drainFirst: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := NewMCPServer("test", "1")
				started := make(chan struct{})
				block, release := context.WithCancel(t.Context())
				defer release()
				srv.AddTool(mcp.NewTool("block"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					if tt.toolSSE {
						assert.NoError(t, srv.SendNotificationToClient(ctx, "test/tool", nil))
					}
					close(started)
					<-block.Done()
					return mcp.NewToolResultText("done"), nil
				})
				srv.AddNotificationHandler("notifications/test", func(ctx context.Context, _ mcp.JSONRPCNotification) {
					assert.NoError(t, srv.SendNotificationToClient(ctx, "test/sent", nil))
					ClientSessionFromContext(ctx).NotificationChannel() <- newNotification("test/direct", nil)
					assert.NoError(t, srv.SendProgressNotificationToClient(ctx, mcp.NewProgressNotification("token", 1, nil, nil)))
				})
				handler := NewStreamableHTTPServer(srv, WithEventStore(tt.store))
				defer func() { _ = handler.Shutdown(t.Context()) }()
				id := handler.sessionIdManager.Generate()
				require.True(t, handler.registerInitializedSession(t.Context(), id, handler.newSession(id)))
				header := http.Header{"Content-Type": {"application/json"}, HeaderKeySessionID: {id}}

				tool := newFlushableHTTPResponseWriter()
				var writer HTTPResponseWriter = tool
				if tt.buffered {
					writer = &tool.bufferingHTTPResponseWriter
				}
				go handler.Handle(writer, &HTTPRequest{
					Method: http.MethodPost, Header: header, Context: t.Context(),
					Body: []byte(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"block"}}`),
				})
				requireWithin(t, started, "tools/call to start")
				synctest.Wait()

				// Wait for the 202 before opening GET. The blocked tool's forwarder
				// gets the first chance to consume anything on the shared channel.
				post := newFlushableHTTPResponseWriter()
				handler.Handle(post, &HTTPRequest{
					Method: http.MethodPost, Header: header, Context: t.Context(),
					Body: []byte(`{"jsonrpc":"2.0","method":"notifications/test"}`),
				})
				require.Equal(t, http.StatusAccepted, post.status)
				require.Empty(t, post.body)
				if tt.drainFirst {
					release()
				}
				synctest.Wait()

				get := newFlushableHTTPResponseWriter()
				go handler.Handle(get, &HTTPRequest{Method: http.MethodGet, Header: header, Context: t.Context()})
				synctest.Wait()
				require.Equal(t, "text/event-stream", get.header.Get("Content-Type"))
				events := sseMessages(t, string(get.body))
				require.Len(t, events, 3)
				require.JSONEq(t, `{"jsonrpc":"2.0","method":"test/sent"}`, string(events[0]))
				require.JSONEq(t, `{"jsonrpc":"2.0","method":"test/direct"}`, string(events[1]))
				require.JSONEq(t, `{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":"token","progress":1}}`, string(events[2]))
				if tt.store != nil {
					firstID, _ := readOwnerSSEEvent(t, bufio.NewReader(bytes.NewReader(get.body)))
					require.NotEmpty(t, firstID)
					resume := header.Clone()
					resume.Set("Last-Event-ID", firstID)
					replay := newFlushableHTTPResponseWriter()
					go handler.Handle(replay, &HTTPRequest{Method: http.MethodGet, Header: resume, Context: t.Context()})
					synctest.Wait()
					require.Equal(t, events[1:], sseMessages(t, string(replay.body)))
				}

				release()
				synctest.Wait()
				require.Equal(t, http.StatusOK, tool.status)
				result := tool.body
				if tt.toolSSE {
					require.Equal(t, "text/event-stream", tool.header.Get("Content-Type"))
					frames := sseMessages(t, string(tool.body))
					require.Len(t, frames, 2)
					require.JSONEq(t, `{"jsonrpc":"2.0","method":"test/tool"}`, string(frames[0]))
					result = frames[1]
				} else {
					require.Equal(t, "application/json", tool.header.Get("Content-Type"))
				}
				require.JSONEq(t, `{"jsonrpc":"2.0","id":7,"result":{"content":[{"type":"text","text":"done"}]}}`, string(result))
			})
		})
	}
}

type warningLogSession struct{ SessionWithLogging }

func (warningLogSession) GetLogLevel() mcp.LoggingLevel { return mcp.LoggingLevelWarning }

func TestStreamableHTTP_NotificationHandlerPreservesHTTPContextSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewMCPServer("test", "1", WithLogging())
		started := make(chan struct{})
		block, release := context.WithCancel(t.Context())
		defer release()
		srv.AddTool(mcp.NewTool("block"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			close(started)
			<-block.Done()
			return mcp.NewToolResultText("done"), nil
		})
		srv.AddNotificationHandler("notifications/test", func(ctx context.Context, _ mcp.JSONRPCNotification) {
			assert.NoError(t, srv.SendLogMessageToClient(ctx, mcp.NewLoggingMessageNotification(mcp.LoggingLevelInfo, "test", "filtered")))
			assert.NoError(t, srv.SendLogMessageToClient(ctx, mcp.NewLoggingMessageNotification(mcp.LoggingLevelWarning, "test", "allowed")))
		})
		handler := NewStreamableHTTPServer(srv, WithHTTPContextFunc(func(ctx context.Context, _ *http.Request) context.Context {
			return srv.WithContext(ctx, warningLogSession{ClientSessionFromContext(ctx).(SessionWithLogging)})
		}))
		defer func() { _ = handler.Shutdown(t.Context()) }()
		id := handler.sessionIdManager.Generate()
		session := handler.newSession(id)
		session.SetLogLevel(mcp.LoggingLevelInfo)
		require.True(t, handler.registerInitializedSession(t.Context(), id, session))
		header := http.Header{"Content-Type": {"application/json"}, HeaderKeySessionID: {id}}

		tool := newFlushableHTTPResponseWriter()
		go handler.Handle(tool, &HTTPRequest{
			Method: http.MethodPost, Header: header, Context: t.Context(),
			Body: []byte(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"block"}}`),
		})
		requireWithin(t, started, "tools/call to start")
		synctest.Wait()
		get := newFlushableHTTPResponseWriter()
		go handler.Handle(get, &HTTPRequest{Method: http.MethodGet, Header: header, Context: t.Context()})
		synctest.Wait()
		require.Equal(t, "text/event-stream", get.header.Get("Content-Type"))

		post := newFlushableHTTPResponseWriter()
		handler.Handle(post, &HTTPRequest{
			Method: http.MethodPost, Header: header, Context: t.Context(),
			Body: []byte(`{"jsonrpc":"2.0","method":"notifications/test"}`),
		})
		require.Equal(t, http.StatusAccepted, post.status)
		require.Empty(t, post.body)
		synctest.Wait()
		events := sseMessages(t, string(get.body))
		require.Len(t, events, 1)
		require.JSONEq(t, `{"jsonrpc":"2.0","method":"notifications/message","params":{"level":"warning","logger":"test","data":"allowed"}}`, string(events[0]))

		release()
		synctest.Wait()
		require.Equal(t, "application/json", tool.header.Get("Content-Type"))
		require.JSONEq(t, `{"jsonrpc":"2.0","id":7,"result":{"content":[{"type":"text","text":"done"}]}}`, string(tool.body))
	})
}

func TestStreamableHTTP_NotificationHandlerRequestCancellation(t *testing.T) {
	srv := NewMCPServer("test", "1", WithRoots())
	cancelRequest := make(chan context.CancelFunc, 1)
	finished := make(chan error, 1)
	srv.AddNotificationHandler("notifications/test", func(ctx context.Context, _ mcp.JSONRPCNotification) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		cancelRequest <- cancel
		_, err := srv.RequestRoots(ctx, mcp.ListRootsRequest{})
		finished <- err
	})
	handler := NewStreamableHTTPServer(srv)
	defer func() { _ = handler.Shutdown(t.Context()) }()
	session := handler.newSession(handler.sessionIdManager.Generate())
	defer session.closeDone()
	ctx := srv.WithContext(t.Context(), notificationPostSession{session})
	require.Nil(t, handler.handleNotificationPost(ctx, session, true, []byte(`{"jsonrpc":"2.0","method":"notifications/test"}`)))

	// Once GET has written the request, its cancellation is a separate notification.
	item := requireWithin(t, session.rootsRequestChan, "roots request")
	require.True(t, item.take())
	require.Nil(t, item.wrote())
	(<-cancelRequest)()
	require.ErrorIs(t, requireWithin(t, finished, "roots cancellation"), context.Canceled)
	require.Empty(t, session.notificationChannel, "a request POST could take the cancellation")
	requireCancels(t, requireWithin(t, session.getNotifications, "GET cancellation"), item.requestID)
}

func TestStreamableHTTP_NotificationServerRequestsReachGET(t *testing.T) {
	for _, tt := range notificationGETCases {
		for _, kind := range serverRequestKinds {
			t.Run(tt.name+"/"+kind.name, func(t *testing.T) {
				srv := NewMCPServer("test", "1", WithRoots())
				srv.EnableSampling()
				finished := make(chan error, 1)
				srv.AddNotificationHandler("notifications/initialized", func(ctx context.Context, _ mcp.JSONRPCNotification) {
					assert.NoError(t, srv.SendNotificationToClient(ctx, "test/before", nil))
					result, err := kind.ask(ctx, srv)
					if err == nil {
						assert.Equal(t, kind.want("workspace"), result)
						err = srv.SendNotificationToClient(ctx, "test/after", nil)
					}
					finished <- err
				})
				var store EventStore
				if tt.store {
					store = NewInMemoryEventStore()
				}
				_, url, id := notificationSession(t, srv, WithEventStore(store))
				var reader *bufio.Reader
				if tt.getFirst {
					reader = openNotificationGET(t, url, id)
				}
				postNotificationAccepted(t, url, id, "notifications/initialized")
				if !tt.getFirst {
					reader = openNotificationGET(t, url, id)
				}

				// Requests and notifications have separate queues on GET.
				var requestID json.RawMessage
				var methods []mcp.MCPMethod
				for range 2 {
					var event struct {
						ID     json.RawMessage `json:"id"`
						Method mcp.MCPMethod   `json:"method"`
					}
					readSSEData(t, reader, &event)
					methods = append(methods, event.Method)
					if event.Method == kind.method {
						requestID = event.ID
					}
				}
				require.ElementsMatch(t, []mcp.MCPMethod{"test/before", kind.method}, methods)
				require.NotEmpty(t, requestID)
				answerServerRequest(t, url, id, requestID, kind.answer("workspace"))
				select {
				case err := <-finished:
					require.NoError(t, err)
				case <-time.After(3 * time.Second):
					t.Fatalf("%s did not receive the client's response", kind.method)
				}
				var after mcp.JSONRPCNotification
				readSSEData(t, reader, &after)
				require.Equal(t, "test/after", after.Method)
			})
		}
	}
}

func TestStreamableHTTP_NotificationRootsSessionEnd(t *testing.T) {
	for _, end := range []string{"DELETE", "Shutdown", "CloseSessions", "idle sweep"} {
		t.Run(end, func(t *testing.T) {
			srv := NewMCPServer("test", "1", WithRoots())
			finished := make(chan error, 1)
			srv.AddNotificationHandler("notifications/initialized", func(ctx context.Context, _ mcp.JSONRPCNotification) {
				_, err := srv.RequestRoots(ctx, mcp.ListRootsRequest{})
				select {
				case <-ctx.Done():
				case <-t.Context().Done():
					return
				}
				finished <- err
			})
			handler, url, id := notificationSession(t, srv, WithStateful(true), WithSessionIdleTTL(time.Hour))
			postNotificationAccepted(t, url, id, "notifications/initialized")
			inUse := func() bool {
				handler.pendingRequests.mu.Lock()
				defer handler.pendingRequests.mu.Unlock()
				return handler.pendingRequests.inUse(id)
			}
			require.True(t, inUse(), "request must already be pending after the POST ends")
			switch end {
			case "DELETE":
				req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, url, nil)
				require.NoError(t, err)
				req.Header.Set(HeaderKeySessionID, id)
				resp, err := scopedRequestClient.Do(req)
				require.NoError(t, err)
				resp.Body.Close()
				require.Equal(t, http.StatusOK, resp.StatusCode)
			case "Shutdown":
				require.NoError(t, handler.Shutdown(t.Context()))
			case "CloseSessions":
				handler.CloseSessions(t.Context())
			case "idle sweep":
				last, ok := handler.sessionLastActive.Load(id)
				require.True(t, ok)
				last.(*atomic.Int64).Store(time.Now().Add(-2 * time.Hour).UnixNano())
				handler.sweepExpiredSessions()
			}
			select {
			case err := <-finished:
				require.Error(t, err)
			case <-time.After(3 * time.Second):
				t.Fatal("session ended without releasing RequestRoots")
			}
			require.False(t, inUse())
		})
	}
}

func TestStreamableHTTP_NotificationRootsSessionEndBeforeRegistration(t *testing.T) {
	srv := NewMCPServer("test", "1", WithRoots())
	handler, url, id := notificationSession(t, srv, WithStateful(true))
	var cancelled atomic.Bool
	srv.AddNotificationHandler("notifications/test", func(ctx context.Context, _ mcp.JSONRPCNotification) {
		handler.CloseSessions(ctx)
		_, err := srv.RequestRoots(ctx, mcp.ListRootsRequest{})
		assert.ErrorContains(t, err, "was terminated")
		select {
		case <-ctx.Done():
			cancelled.Store(true)
		case <-time.After(3 * time.Second):
		}
	})
	postNotificationAccepted(t, url, id, "notifications/test")
	require.True(t, cancelled.Load(), "session teardown must cancel the handler before the POST ends")
}

func TestStreamableHTTP_NotificationRootsWithBufferedPOST(t *testing.T) {
	srv := NewMCPServer("test", "1", WithRoots())
	finished := make(chan error, 1)
	srv.AddNotificationHandler("notifications/test", func(ctx context.Context, _ mcp.JSONRPCNotification) {
		_, err := srv.RequestRoots(ctx, mcp.ListRootsRequest{})
		finished <- err
	})
	handler, url, id := notificationSession(t, srv)
	reader := openNotificationGET(t, url, id)
	w := newBufferingHTTPResponseWriter()
	handler.Handle(w, &HTTPRequest{
		Method:  http.MethodPost,
		Header:  http.Header{"Content-Type": {"application/json"}, HeaderKeySessionID: {id}},
		Body:    []byte(`{"jsonrpc":"2.0","method":"notifications/test"}`),
		Context: t.Context(),
	})
	require.Equal(t, http.StatusAccepted, w.status)
	require.Empty(t, w.body)

	var request struct {
		ID     json.RawMessage `json:"id"`
		Method mcp.MCPMethod   `json:"method"`
	}
	readSSEData(t, reader, &request)
	require.Equal(t, mcp.MethodListRoots, request.Method)
	require.NotEmpty(t, request.ID)
	answerServerRequest(t, url, id, request.ID, mcp.ListRootsResult{Roots: []mcp.Root{}})
	require.NoError(t, requireWithin(t, finished, "RequestRoots to receive the client's response"))
}

func TestStreamableHTTP_NotificationRootsWithoutGET(t *testing.T) {
	tests := []struct {
		name    string
		options []StreamableHTTPOption
		modern  bool
	}{
		{name: "stateless", options: []StreamableHTTPOption{WithStateLess(true)}},
		{name: "untracked session"},
		{name: "streaming disabled", options: []StreamableHTTPOption{WithDisableStreaming(true)}},
		{name: "modern", modern: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewMCPServer("test", "1", WithRoots())
			finished := make(chan error, 1)
			srv.AddNotificationHandler("notifications/test", func(ctx context.Context, _ mcp.JSONRPCNotification) {
				_, err := srv.RequestRoots(ctx, mcp.ListRootsRequest{})
				finished <- err
			})
			handler := NewStreamableHTTPServer(srv, tt.options...)
			defer func() { _ = handler.Shutdown(t.Context()) }()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			header := http.Header{"Content-Type": {"application/json"}}
			var params map[string]any
			if tt.modern {
				header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
				header.Set(mcp.HeaderMethod, "notifications/test")
				params = map[string]any{"_meta": modernMeta()}
			} else {
				id := handler.sessionIdManager.Generate()
				if handler.disableStreaming {
					handler.activeSessions.Store(id, handler.newSession(id))
				}
				header.Set(HeaderKeySessionID, id)
			}
			body, err := json.Marshal(newNotification("notifications/test", params))
			require.NoError(t, err)
			req := &HTTPRequest{Method: http.MethodPost, Header: header, Body: body, Context: ctx}
			w := newFlushableHTTPResponseWriter()
			handler.Handle(w, req)
			require.Equal(t, http.StatusAccepted, w.status)
			require.Empty(t, w.body)
			require.NoError(t, ctx.Err())
			select {
			case err := <-finished:
				require.ErrorContains(t, err, "request requires a session with a GET stream")
			default:
				t.Fatal("handler left waiting for an unavailable GET")
			}
			handler.pendingRequests.requests.Range(func(key, _ any) bool {
				t.Errorf("unexpected pending request %v", key)
				return false
			})
		})
	}
}

func TestStreamableHTTP_IDLessInitializeWithoutSession(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		status int
	}{
		{name: "invalid version", body: `{"jsonrpc":"1.0","method":"initialize"}`, status: http.StatusOK},
		{name: "notification", body: `{"jsonrpc":"2.0","method":"initialize"}`, status: http.StatusAccepted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewMCPServer("test", "1", WithRoots())
			var called atomic.Bool
			srv.AddNotificationHandler("initialize", func(ctx context.Context, _ mcp.JSONRPCNotification) {
				assert.Empty(t, ClientSessionFromContext(ctx).SessionID())
				_, err := srv.RequestRoots(ctx, mcp.ListRootsRequest{})
				assert.ErrorContains(t, err, "request requires a session with a GET stream")
				called.Store(true)
			})
			manager := &InsecureStatefulSessionIdManager{}
			handler := NewStreamableHTTPServer(srv,
				WithSessionIdManager(manager),
				WithSessionOwner(func(*http.Request) string { return "alice" }),
				WithSessionIdleTTL(time.Hour),
			)
			defer func() { _ = handler.Shutdown(t.Context()) }()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", bytes.NewBufferString(tt.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			require.Equal(t, tt.status, rec.Code)
			require.Empty(t, rec.Header().Get(HeaderKeySessionID))
			if tt.status == http.StatusAccepted {
				require.True(t, called.Load())
				require.Empty(t, rec.Body.Bytes())
			} else {
				require.False(t, called.Load())
				require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
				var msg mcp.JSONRPCError
				require.NoError(t, json.NewDecoder(rec.Body).Decode(&msg))
				require.Equal(t, mcp.INVALID_REQUEST, msg.Error.Code)
			}
			for name, entries := range map[string]*sync.Map{
				"generated": &manager.sessions,
				"active":    &handler.activeSessions,
				"idle":      &handler.sessionLastActive,
			} {
				entries.Range(func(key, _ any) bool {
					t.Errorf("unexpected %s session %v", name, key)
					return false
				})
			}
			handler.sessionOwners.mu.RLock()
			defer handler.sessionOwners.mu.RUnlock()
			assert.Empty(t, handler.sessionOwners.owners)
		})
	}
}

func TestStreamableHTTP_NotificationHandlerPanic(t *testing.T) {
	srv := NewMCPServer("test", "1")
	srv.AddNotificationHandler("notifications/test", func(context.Context, mcp.JSONRPCNotification) {
		panic("test panic")
	})
	_, url, id := notificationSession(t, srv)
	postNotificationAccepted(t, url, id, "notifications/test")
}

func TestStreamableHTTP_NotificationValidation(t *testing.T) {
	srv := NewMCPServer("test", "1")
	var called atomic.Bool
	srv.AddNotificationHandler("notifications/test", func(context.Context, mcp.JSONRPCNotification) {
		called.Store(true)
	})
	handler := NewStreamableHTTPServer(srv)
	defer func() { _ = handler.Shutdown(t.Context()) }()
	id := handler.sessionIdManager.Generate()
	session := handler.newSession(id)
	handler.activeSessions.Store(id, session)
	session.NotificationChannel() <- newNotification("test/queued", nil)
	tests := []struct {
		name      string
		version   string
		methodKey string
		code      int
	}{
		{name: "version", version: "1.0", methodKey: "method", code: mcp.INVALID_REQUEST},
		{name: "folded", version: "2.0", methodKey: "Method", code: mcp.INVALID_REQUEST},
		{name: "params", version: "2.0", methodKey: "method", code: mcp.PARSE_ERROR},
	}
	for _, tt := range tests {
		for _, era := range []string{"legacy", "modern"} {
			t.Run(era+"/"+tt.name, func(t *testing.T) {
				body := map[string]any{"jsonrpc": tt.version, tt.methodKey: "notifications/test"}
				status, code := http.StatusOK, tt.code
				if era == "modern" {
					body["params"] = map[string]any{"_meta": modernMeta()}
					status = http.StatusBadRequest
				}
				if tt.name == "params" {
					body["params"] = 123
					if era == "modern" {
						code = mcp.INVALID_PARAMS // missing required _meta
					}
				}
				raw, err := json.Marshal(body)
				require.NoError(t, err)
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", bytes.NewReader(raw))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set(HeaderKeySessionID, id)
				if era == "modern" {
					req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
					req.Header.Set(mcp.HeaderMethod, "notifications/test")
				}
				resp := httptest.NewRecorder()
				handler.ServeHTTP(resp, req)
				require.Equal(t, status, resp.Code)
				require.Equal(t, "application/json", resp.Header().Get("Content-Type"))
				var msg mcp.JSONRPCError
				require.NoError(t, json.NewDecoder(resp.Body).Decode(&msg))
				require.Equal(t, code, msg.Error.Code)
				require.False(t, called.Load())
				require.Len(t, session.notificationChannel, 1)
			})
		}
	}
}

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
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

// TestStreamableHTTP_NotificationHandlerReturns202AndDeliversOnGETStream proves
// that a client notification POST always returns 202 Accepted with an empty
// body (per the Streamable HTTP spec), and notifications emitted by its handler
// are delivered over the session's standalone GET stream — both when the GET
// stream is opened after receiving 202 and when it is already open.
func TestStreamableHTTP_NotificationHandlerReturns202AndDeliversOnGETStream(t *testing.T) {
	const (
		perCall = 5
		method  = "notifications/message"
	)

	for _, tc := range []struct {
		name           string
		withEventStore bool
		openGETBefore  bool
	}{
		{name: "get_after_202_without_event_store", withEventStore: false, openGETBefore: false},
		{name: "get_after_202_with_event_store", withEventStore: true, openGETBefore: false},
		{name: "get_before_post_without_event_store", withEventStore: false, openGETBefore: true},
		{name: "get_before_post_with_event_store", withEventStore: true, openGETBefore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mcpServer := NewMCPServer("test-mcp-server", "1.0", WithToolCapabilities(true), WithLogging())
			mcpServer.AddNotificationHandler("notifications/initialized", func(ctx context.Context, _ mcp.JSONRPCNotification) {
				srv := ServerFromContext(ctx)
				for i := range perCall {
					_ = srv.SendNotificationToClient(ctx, method, map[string]any{"level": "info", "data": i})
				}
			})

			var opts []StreamableHTTPOption
			if tc.withEventStore {
				opts = append(opts, WithEventStore(NewInMemoryEventStore()))
			}
			ts := NewTestStreamableHTTPServer(mcpServer, opts...)
			defer ts.Close()

			initResp, err := postJSON(ts.URL, initRequest)
			require.NoError(t, err, "initialize")
			sessionID := initResp.Header.Get(HeaderKeySessionID)
			initResp.Body.Close()
			require.NotEmpty(t, sessionID)

			var (
				getMu     sync.Mutex
				getBuf    bytes.Buffer
				getCancel context.CancelFunc
				getDone   chan struct{}
			)
			defer func() {
				if getCancel != nil {
					getCancel()
					<-getDone
				}
			}()
			openGET := func() {
				getCtx, cancel := context.WithCancel(t.Context())
				getCancel = cancel
				getReq, err := http.NewRequestWithContext(getCtx, http.MethodGet, ts.URL, nil)
				require.NoError(t, err)
				getReq.Header.Set("Accept", "text/event-stream")
				getReq.Header.Set(HeaderKeySessionID, sessionID)
				getResp, err := ts.Client().Do(getReq)
				require.NoError(t, err, "open GET stream")
				require.Equal(t, http.StatusOK, getResp.StatusCode)
				getDone = make(chan struct{})
				go func() {
					defer close(getDone)
					defer getResp.Body.Close()
					buf := make([]byte, 4096)
					for {
						n, err := getResp.Body.Read(buf)
						if n > 0 {
							getMu.Lock()
							getBuf.Write(buf[:n])
							getMu.Unlock()
						}
						if err != nil {
							return
						}
					}
				}()
			}

			if tc.openGETBefore {
				openGET()
			}

			notifBody, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"method":  "notifications/initialized",
			})
			require.NoError(t, err)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL, bytes.NewReader(notifBody))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set(HeaderKeySessionID, sessionID)

			resp, err := ts.Client().Do(req)
			require.NoError(t, err)
			raw, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			require.NoError(t, err)

			require.Equal(t, http.StatusAccepted, resp.StatusCode, "notification POST must return 202 Accepted")
			require.Empty(t, raw, "notification POST 202 response must have no body")

			if !tc.openGETBefore {
				openGET()
			}

			require.Eventually(t, func() bool {
				getMu.Lock()
				snapshot := getBuf.String()
				getMu.Unlock()
				return countNotifications(t, snapshot, method) == perCall
			}, 3*time.Second, 10*time.Millisecond, "all handler notifications must arrive on the GET stream")

			// Verify subsequent server broadcasts also reach the same GET stream.
			mcpServer.AddTool(mcp.NewTool("late"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("ok"), nil
			})
			require.Eventually(t, func() bool {
				getMu.Lock()
				snapshot := getBuf.String()
				getMu.Unlock()
				return countNotifications(t, snapshot, string(mcp.MethodNotificationToolsListChanged)) >= 1
			}, 3*time.Second, 10*time.Millisecond, "later list_changed broadcast must arrive on the GET stream")
		})
	}
}

// TestStreamableHTTP_NotificationHandlerCanRequestRootsAfter202 proves that a
// notification handler calling RequestRoots does not block the 202 Accepted
// response or get cancelled when the POST finishes, allowing a spec-compliant
// client that opens its GET stream only after receiving 202 to answer the
// server-initiated roots/list request.
func TestStreamableHTTP_NotificationHandlerCanRequestRootsAfter202(t *testing.T) {
	mcpServer := NewMCPServer("test-mcp-server", "1.0")
	rootsResultCh := make(chan *mcp.ListRootsResult, 1)
	rootsErrCh := make(chan error, 1)

	mcpServer.AddNotificationHandler("notifications/initialized", func(ctx context.Context, _ mcp.JSONRPCNotification) {
		reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		res, err := mcpServer.RequestRoots(reqCtx, mcp.ListRootsRequest{})
		if err != nil {
			rootsErrCh <- err
			return
		}
		rootsResultCh <- res
	})

	ts := NewTestStreamableHTTPServer(mcpServer)
	defer ts.Close()

	initResp, err := postJSON(ts.URL, initRequest)
	require.NoError(t, err, "initialize")
	sessionID := initResp.Header.Get(HeaderKeySessionID)
	initResp.Body.Close()
	require.NotEmpty(t, sessionID)

	// Send notifications/initialized before opening GET (as the TS SDK does).
	notifReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL, bytes.NewReader([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)))
	require.NoError(t, err)
	notifReq.Header.Set("Content-Type", "application/json")
	notifReq.Header.Set("Accept", "application/json, text/event-stream")
	notifReq.Header.Set(HeaderKeySessionID, sessionID)

	notifResp, err := ts.Client().Do(notifReq)
	require.NoError(t, err)
	notifRaw, err := io.ReadAll(notifResp.Body)
	notifResp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, notifResp.StatusCode)
	require.Empty(t, notifRaw)

	// Now open the GET stream and wait for the roots/list request.
	getCtx, cancelGET := context.WithCancel(t.Context())
	defer cancelGET()
	getReq, err := http.NewRequestWithContext(getCtx, http.MethodGet, ts.URL, nil)
	require.NoError(t, err)
	getReq.Header.Set("Accept", "text/event-stream")
	getReq.Header.Set(HeaderKeySessionID, sessionID)
	getResp, err := ts.Client().Do(getReq)
	require.NoError(t, err)
	defer getResp.Body.Close()
	require.Equal(t, http.StatusOK, getResp.StatusCode)

	reqIDCh := make(chan any, 1)
	go func() {
		buf := make([]byte, 4096)
		var acc bytes.Buffer
		for {
			n, err := getResp.Body.Read(buf)
			if n > 0 {
				acc.Write(buf[:n])
				for line := range bytes.SplitSeq(acc.Bytes(), []byte("\n")) {
					if !bytes.HasPrefix(line, []byte("data: ")) {
						continue
					}
					var msg struct {
						ID     any    `json:"id"`
						Method string `json:"method"`
					}
					if json.Unmarshal(bytes.TrimPrefix(line, []byte("data: ")), &msg) == nil && msg.Method == string(mcp.MethodListRoots) {
						reqIDCh <- msg.ID
						return
					}
				}
			}
			if err != nil {
				return
			}
		}
	}()

	var rootsReqID any
	select {
	case rootsReqID = <-reqIDCh:
	case err := <-rootsErrCh:
		t.Fatalf("RequestRoots failed before client received request: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for roots/list request on GET stream")
	}

	replyBody, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      rootsReqID,
		"result": map[string]any{
			"roots": []map[string]any{
				{"uri": "file:///workspace", "name": "workspace"},
			},
		},
	})
	require.NoError(t, err)

	replyReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL, bytes.NewReader(replyBody))
	require.NoError(t, err)
	replyReq.Header.Set("Content-Type", "application/json")
	replyReq.Header.Set("Accept", "application/json, text/event-stream")
	replyReq.Header.Set(HeaderKeySessionID, sessionID)
	replyResp, err := ts.Client().Do(replyReq)
	require.NoError(t, err)
	replyResp.Body.Close()
	require.Equal(t, http.StatusAccepted, replyResp.StatusCode)

	select {
	case err := <-rootsErrCh:
		t.Fatalf("RequestRoots failed: %v", err)
	case res := <-rootsResultCh:
		require.Len(t, res.Roots, 1)
		assert.Equal(t, "file:///workspace", res.Roots[0].URI)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for RequestRoots result")
	}
}

// TestStreamableHTTP_InvalidNotificationStillReturnsJSONRPCError verifies that
// invalid notification envelopes (wrong jsonrpc version or non-canonical member
// names) are not silently accepted with 202.
func TestStreamableHTTP_InvalidNotificationStillReturnsJSONRPCError(t *testing.T) {
	mcpServer := NewMCPServer("test-mcp-server", "1.0")
	ts := NewTestStreamableHTTPServer(mcpServer)
	defer ts.Close()

	initResp, err := postJSON(ts.URL, initRequest)
	require.NoError(t, err)
	sessionID := initResp.Header.Get(HeaderKeySessionID)
	initResp.Body.Close()
	require.NotEmpty(t, sessionID)

	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "wrong_jsonrpc_version", body: `{"jsonrpc":"1.0","method":"notifications/initialized"}`},
		{name: "wrong_member_casing", body: `{"jsonrpc":"2.0","Method":"notifications/initialized"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL, bytes.NewReader([]byte(tc.body)))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set(HeaderKeySessionID, sessionID)

			resp, err := ts.Client().Do(req)
			require.NoError(t, err)
			raw, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			require.NoError(t, err)

			assert.NotEqual(t, http.StatusAccepted, resp.StatusCode)
			var errResp mcp.JSONRPCError
			require.NoError(t, json.Unmarshal(raw, &errResp))
			assert.Equal(t, mcp.INVALID_REQUEST, errResp.Error.Code)
		})
	}
}

package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

// sessionOwnerHeader carries the caller identity in these tests.
const sessionOwnerHeader = "X-MCP-Session-Owner"

// headerSessionOwner takes the principal from sessionOwnerHeader, standing in
// for an authentication middleware.
func headerSessionOwner(r *http.Request) string {
	return r.Header.Get(sessionOwnerHeader)
}

var ownerPingRequest = map[string]any{
	"jsonrpc": "2.0",
	"id":      2,
	"method":  "ping",
	"params":  map[string]any{},
}

func postOwnerJSON(t *testing.T, url, sessionID, owner string, body any) *http.Response {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	if sessionID != "" {
		req.Header.Set(HeaderKeySessionID, sessionID)
	}
	if owner != "" {
		req.Header.Set(sessionOwnerHeader, owner)
		req.Header.Set("Authorization", "Bearer "+owner)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func initOwnerSession(t *testing.T, url, owner string) string {
	t.Helper()
	resp := postOwnerJSON(t, url, "", owner, initRequest)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	sessionID := resp.Header.Get(HeaderKeySessionID)
	require.NotEmpty(t, sessionID)
	return sessionID
}

func postOwnerPing(t *testing.T, url, sessionID, owner string) (*http.Response, string) {
	t.Helper()
	resp := postOwnerJSON(t, url, sessionID, owner, ownerPingRequest)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, string(body)
}

// ownerRecordCount snapshots the store under its lock, so tests do not race
// with request handling or the sweeper.
func ownerRecordCount(s *sessionOwnerStore) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.owners)
}

func openOwnerGET(t *testing.T, url, sessionID, owner, lastEventID string) (*http.Response, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	require.NoError(t, err)
	if sessionID != "" {
		req.Header.Set(HeaderKeySessionID, sessionID)
	}
	if owner != "" {
		req.Header.Set(sessionOwnerHeader, owner)
		req.Header.Set("Authorization", "Bearer "+owner)
	}
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp, cancel
}

// readOwnerSSEEvent reads the next SSE event's id and payload, bounded by a
// timeout so a broken delivery fails the test rather than hanging it.
func readOwnerSSEEvent(t *testing.T, br *bufio.Reader) (string, json.RawMessage) {
	t.Helper()
	type event struct {
		id   string
		data json.RawMessage
		err  error
	}
	ch := make(chan event, 1)
	go func() {
		var ev event
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				ev.err = err
				ch <- ev
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				ev.data = json.RawMessage(data)
				ch <- ev
				return
			}
			if id, ok := strings.CutPrefix(line, "id: "); ok {
				ev.id = id
			}
		}
	}()
	select {
	case ev := <-ch:
		require.NoError(t, ev.err, "reading SSE event")
		return ev.id, ev.data
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for an SSE event")
		return "", nil
	}
}

func TestStreamableHTTP_SessionOwner_BindsInitializedSession(t *testing.T) {
	mcpServer := NewMCPServer("owner-test", "1.0.0")
	httpServer := NewStreamableHTTPServer(mcpServer, WithSessionOwner(headerSessionOwner))
	t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })
	ts := httptest.NewServer(httpServer)
	t.Cleanup(ts.Close)

	sessionID := initOwnerSession(t, ts.URL, "alice")

	recorded, ok := httpServer.sessionOwners.load(sessionID)
	require.True(t, ok, "initialize must record the session owner")
	assert.Equal(t, "alice", recorded)

	tests := []struct {
		name       string
		sessionID  string
		owner      string
		wantStatus int
	}{
		{"matching owner", sessionID, "alice", http.StatusOK},
		{"different owner", sessionID, "bob", http.StatusNotFound},
		{"missing owner", sessionID, "", http.StatusNotFound},
		{"unknown session", "mcp-session-" + uuid.NewString(), "alice", http.StatusNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := postOwnerPing(t, ts.URL, tc.sessionID, tc.owner)
			assert.Equal(t, tc.wantStatus, resp.StatusCode, "body: %s", body)
			if tc.wantStatus == http.StatusNotFound {
				assert.Contains(t, body, "Invalid session ID",
					"ownership rejection must look like an unknown session")
			}
		})
	}
}

func TestStreamableHTTP_SessionOwner_EmptyOwnerIsEnforced(t *testing.T) {
	mcpServer := NewMCPServer("owner-test", "1.0.0")
	httpServer := NewStreamableHTTPServer(mcpServer, WithSessionOwner(headerSessionOwner))
	t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })
	ts := httptest.NewServer(httpServer)
	t.Cleanup(ts.Close)

	sessionID := initOwnerSession(t, ts.URL, "")

	recorded, ok := httpServer.sessionOwners.load(sessionID)
	require.True(t, ok)
	assert.Empty(t, recorded, "an empty owner is a recorded owner")

	resp, body := postOwnerPing(t, ts.URL, sessionID, "")
	assert.Equal(t, http.StatusOK, resp.StatusCode, "body: %s", body)

	resp, body = postOwnerPing(t, ts.URL, sessionID, "alice")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "body: %s", body)
	assert.Contains(t, body, "Invalid session ID")
}

func TestStreamableHTTP_SessionOwner_Delete(t *testing.T) {
	mcpServer := NewMCPServer("owner-test", "1.0.0")
	httpServer := NewStreamableHTTPServer(mcpServer,
		WithStateful(true),
		WithSessionOwner(headerSessionOwner),
	)
	t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })
	ts := httptest.NewServer(httpServer)
	t.Cleanup(ts.Close)

	sessionID := initOwnerSession(t, ts.URL, "alice")

	deleteSession := func(owner string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, ts.URL, nil)
		require.NoError(t, err)
		req.Header.Set(HeaderKeySessionID, sessionID)
		if owner != "" {
			req.Header.Set(sessionOwnerHeader, owner)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}

	resp := deleteSession("bob")
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Contains(t, string(body), "Invalid session ID")

	// The rejected DELETE must not have terminated or unbound the session.
	pingResp, pingBody := postOwnerPing(t, ts.URL, sessionID, "alice")
	assert.Equal(t, http.StatusOK, pingResp.StatusCode, "body: %s", pingBody)
	_, ok := httpServer.sessionOwners.load(sessionID)
	assert.True(t, ok, "rejected DELETE must not remove the owner record")

	require.Equal(t, http.StatusOK, deleteSession("alice").StatusCode)
	_, ok = httpServer.sessionOwners.load(sessionID)
	assert.False(t, ok, "DELETE must remove the owner record")
	_, ok = httpServer.activeSessions.Load(sessionID)
	assert.False(t, ok)
}

func TestStreamableHTTP_SessionOwner_TerminatedSessionDoesNotRevealState(t *testing.T) {
	mcpServer := NewMCPServer("owner-test", "1.0.0")
	httpServer := NewStreamableHTTPServer(mcpServer,
		WithStateful(true),
		WithSessionOwner(headerSessionOwner),
	)
	t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })
	ts := httptest.NewServer(httpServer)
	t.Cleanup(ts.Close)

	sessionID := initOwnerSession(t, ts.URL, "alice")

	deleteReq, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, ts.URL, nil)
	require.NoError(t, err)
	deleteReq.Header.Set(HeaderKeySessionID, sessionID)
	deleteReq.Header.Set(sessionOwnerHeader, "alice")
	delResp, err := http.DefaultClient.Do(deleteReq)
	require.NoError(t, err)
	delResp.Body.Close()
	require.Equal(t, http.StatusOK, delResp.StatusCode)

	for _, tc := range []struct {
		name  string
		owner string
	}{
		{name: "owner", owner: "alice"},
		{name: "non-owner", owner: "bob"},
	} {
		t.Run(tc.name+"/POST", func(t *testing.T) {
			resp, body := postOwnerPing(t, ts.URL, sessionID, tc.owner)
			assert.Equal(t, http.StatusNotFound, resp.StatusCode)
			assert.Contains(t, body, "Invalid session ID")
			assert.NotContains(t, body, "Session terminated",
				"a terminated session must not be distinguishable from an unknown one")
		})
		t.Run(tc.name+"/GET", func(t *testing.T) {
			resp, _ := openOwnerGET(t, ts.URL, sessionID, tc.owner, "")
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.Equal(t, http.StatusNotFound, resp.StatusCode)
			assert.Contains(t, string(body), "Invalid session ID")
			assert.NotContains(t, string(body), "Session terminated")
		})
	}
}

func TestStreamableHTTP_SessionOwner_GETRejectsUnknownSession(t *testing.T) {
	mcpServer := NewMCPServer("owner-test", "1.0.0")
	httpServer := NewStreamableHTTPServer(mcpServer, WithSessionOwner(headerSessionOwner))
	t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })
	ts := httptest.NewServer(httpServer)
	t.Cleanup(ts.Close)

	sessionID := "mcp-session-" + uuid.NewString()
	getResp, _ := openOwnerGET(t, ts.URL, sessionID, "alice", "")
	body, err := io.ReadAll(getResp.Body)
	require.NoError(t, err)

	assert.Equal(t, http.StatusNotFound, getResp.StatusCode,
		"an unknown supplied ID must not be distinguishable from another owner's ID")
	assert.Contains(t, string(body), "Invalid session ID")
	_, ok := httpServer.sessionOwners.load(sessionID)
	assert.False(t, ok, "a rejected GET must not bind an owner")
	_, ok = httpServer.activeSessions.Load(sessionID)
	assert.False(t, ok, "a rejected GET must not create a session")
}

func TestStreamableHTTP_SessionOwner_GETWithoutSessionIDBindsOwner(t *testing.T) {
	mcpServer := NewMCPServer("owner-test", "1.0.0")
	httpServer := NewStreamableHTTPServer(mcpServer, WithSessionOwner(headerSessionOwner))
	t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })
	ts := httptest.NewServer(httpServer)
	t.Cleanup(ts.Close)

	getResp, cancelGET := openOwnerGET(t, ts.URL, "", "alice", "")
	require.Equal(t, http.StatusOK, getResp.StatusCode)

	var sessionID string
	httpServer.activeSessions.Range(func(key, _ any) bool {
		sessionID, _ = key.(string)
		return false
	})
	require.NotEmpty(t, sessionID, "GET without an ID must create a session")

	recorded, ok := httpServer.sessionOwners.load(sessionID)
	require.True(t, ok, "GET-created sessions must record their owner")
	assert.Equal(t, "alice", recorded)

	resp, body := postOwnerPing(t, ts.URL, sessionID, "bob")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "body: %s", body)
	resp, body = postOwnerPing(t, ts.URL, sessionID, "alice")
	assert.Equal(t, http.StatusOK, resp.StatusCode, "body: %s", body)

	cancelGET()
	require.Eventually(t, func() bool {
		_, exists := httpServer.sessionOwners.load(sessionID)
		return !exists
	}, 3*time.Second, 20*time.Millisecond, "owner record must be removed with the non-resumable GET session")
}

func TestStreamableHTTP_SessionOwner_GETOnEstablishedSession(t *testing.T) {
	mcpServer := NewMCPServer("owner-test", "1.0.0")
	httpServer := NewStreamableHTTPServer(mcpServer, WithSessionOwner(headerSessionOwner))
	t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })
	ts := httptest.NewServer(httpServer)
	t.Cleanup(ts.Close)

	sessionID := initOwnerSession(t, ts.URL, "alice")

	otherGET, _ := openOwnerGET(t, ts.URL, sessionID, "bob", "")
	assert.Equal(t, http.StatusNotFound, otherGET.StatusCode)

	ownGET, cancel := openOwnerGET(t, ts.URL, sessionID, "alice", "")
	require.Equal(t, http.StatusOK, ownGET.StatusCode)
	cancel()
	_ = ownGET.Body.Close()

	// The established session keeps its owner record after a listening GET ends.
	_, ok := httpServer.sessionOwners.load(sessionID)
	assert.True(t, ok)
}

func TestStreamableHTTP_SessionOwner_Resume(t *testing.T) {
	mcpServer := NewMCPServer("owner-test", "1.0.0")
	eventStore := NewInMemoryEventStore()
	httpServer := NewStreamableHTTPServer(mcpServer,
		WithSessionOwner(headerSessionOwner),
		WithEventStore(eventStore),
	)
	t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })
	ts := httptest.NewServer(httpServer)
	t.Cleanup(ts.Close)

	sessionID := initOwnerSession(t, ts.URL, "alice")

	listenResp, cancelListen := openOwnerGET(t, ts.URL, sessionID, "alice", "")
	require.Equal(t, http.StatusOK, listenResp.StatusCode)
	br := bufio.NewReader(listenResp.Body)

	require.NoError(t, mcpServer.SendNotificationToSpecificClient(sessionID, "test/notification", map[string]any{"data": "n1"}))
	eventID, _ := readOwnerSSEEvent(t, br)
	require.NotEmpty(t, eventID)

	cancelListen()
	_ = listenResp.Body.Close()

	// Record one more event while nobody is listening, so the resume has
	// something to replay after eventID.
	require.NoError(t, mcpServer.SendNotificationToSpecificClient(sessionID, "test/notification", map[string]any{"data": "n2"}))
	require.Eventually(t, func() bool {
		count := 0
		_, err := eventStore.ReplayEventsAfter(t.Context(), sessionID, eventID, func(string, json.RawMessage) error {
			count++
			return nil
		})
		return err == nil && count >= 1
	}, 3*time.Second, 20*time.Millisecond, "second event must be recorded for replay")

	// A resume attempt by another owner is refused before the event store is
	// consulted, so the event ID cannot be used to probe or replay events.
	otherResume, _ := openOwnerGET(t, ts.URL, sessionID, "bob", eventID)
	assert.Equal(t, http.StatusNotFound, otherResume.StatusCode)

	anonymousResume, _ := openOwnerGET(t, ts.URL, sessionID, "", eventID)
	assert.Equal(t, http.StatusNotFound, anonymousResume.StatusCode)

	ownResume, cancelResume := openOwnerGET(t, ts.URL, sessionID, "alice", eventID)
	require.Equal(t, http.StatusOK, ownResume.StatusCode)
	replayedID, payload := readOwnerSSEEvent(t, bufio.NewReader(ownResume.Body))
	require.NotEmpty(t, replayedID)
	assert.Contains(t, string(payload), "test/notification")
	assert.Contains(t, string(payload), "n2")
	cancelResume()
	_ = ownResume.Body.Close()
}

func TestStreamableHTTP_SessionOwner_SamplingResponse(t *testing.T) {
	mcpServer := NewMCPServer("owner-test", "1.0.0")
	httpServer := NewStreamableHTTPServer(mcpServer, WithSessionOwner(headerSessionOwner))
	t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })
	ts := httptest.NewServer(httpServer)
	t.Cleanup(ts.Close)

	sessionID := initOwnerSession(t, ts.URL, "alice")
	samplingResponse := map[string]any{
		"jsonrpc": "2.0",
		"id":      99,
		"result":  map[string]any{"role": "assistant", "content": map[string]any{"type": "text", "text": "hi"}},
	}

	resp := postOwnerJSON(t, ts.URL, sessionID, "bob", samplingResponse)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "body: %s", body)
	assert.Contains(t, string(body), "Invalid session ID")

	// The owning caller gets past the ownership check and fails only because
	// no such request is pending.
	resp = postOwnerJSON(t, ts.URL, sessionID, "alice", samplingResponse)
	body, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "body: %s", body)
	assert.Contains(t, string(body), "No pending sampling request")
}

func TestStreamableHTTP_SessionOwner_ContextInjection(t *testing.T) {
	type principalKey struct{}

	ownerFromContext := func(r *http.Request) string {
		principal, _ := r.Context().Value(principalKey{}).(string)
		return principal
	}
	mcpServer := NewMCPServer("owner-test", "1.0.0")
	httpServer := NewStreamableHTTPServer(mcpServer, WithSessionOwner(ownerFromContext))
	t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })

	// An authentication middleware in front of ServeHTTP puts the principal
	// into the request context; the owner function must see it.
	authenticated := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		httpServer.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, principal)))
	})
	ts := httptest.NewServer(authenticated)
	t.Cleanup(ts.Close)

	sessionID := initOwnerSession(t, ts.URL, "alice")

	resp, body := postOwnerPing(t, ts.URL, sessionID, "alice")
	assert.Equal(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	resp, body = postOwnerPing(t, ts.URL, sessionID, "bob")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "body: %s", body)

	t.Run("Handle sees the prepared context", func(t *testing.T) {
		handleServer := NewStreamableHTTPServer(mcpServer, WithSessionOwner(ownerFromContext))
		t.Cleanup(func() { _ = handleServer.Shutdown(t.Context()) })

		raw, err := json.Marshal(initRequest)
		require.NoError(t, err)
		rec := httptest.NewRecorder()
		ctx := context.WithValue(t.Context(), principalKey{}, "alice")
		handleServer.Handle(newHTTPResponseWriterAdapter(rec), &HTTPRequest{
			Method:  http.MethodPost,
			Header:  http.Header{"Content-Type": {"application/json"}},
			Body:    raw,
			Context: ctx,
		})
		require.Equal(t, http.StatusOK, rec.Code)
		handleSessionID := rec.Header().Get(HeaderKeySessionID)
		require.NotEmpty(t, handleSessionID)

		pingBody, err := json.Marshal(ownerPingRequest)
		require.NoError(t, err)
		otherRec := httptest.NewRecorder()
		otherCtx := context.WithValue(t.Context(), principalKey{}, "bob")
		handleServer.Handle(newHTTPResponseWriterAdapter(otherRec), &HTTPRequest{
			Method:  http.MethodPost,
			Header:  http.Header{"Content-Type": {"application/json"}, HeaderKeySessionID: {handleSessionID}},
			Body:    pingBody,
			Context: otherCtx,
		})
		assert.Equal(t, http.StatusNotFound, otherRec.Code)

		ownRec := httptest.NewRecorder()
		handleServer.Handle(newHTTPResponseWriterAdapter(ownRec), &HTTPRequest{
			Method:  http.MethodPost,
			Header:  http.Header{"Content-Type": {"application/json"}, HeaderKeySessionID: {handleSessionID}},
			Body:    pingBody,
			Context: ctx,
		})
		assert.Equal(t, http.StatusOK, ownRec.Code)
	})
}

func TestStreamableHTTP_SessionOwner_OptionUnsetUnchanged(t *testing.T) {
	mcpServer := NewMCPServer("owner-test", "1.0.0")
	// The default StatelessGeneratingSessionIdManager validates an ID by shape,
	// so this also shows a never-initialized session is still accepted when the
	// option is not configured.
	httpServer := NewStreamableHTTPServer(mcpServer)
	t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })
	ts := httptest.NewServer(httpServer)
	t.Cleanup(ts.Close)

	sessionID := initOwnerSession(t, ts.URL, "alice")

	// A different principal header is just an unused request header.
	resp, body := postOwnerPing(t, ts.URL, sessionID, "bob")
	assert.Equal(t, http.StatusOK, resp.StatusCode, "body: %s", body)

	arbitrary := "mcp-session-" + uuid.NewString()
	resp, body = postOwnerPing(t, ts.URL, arbitrary, "bob")
	assert.Equal(t, http.StatusOK, resp.StatusCode, "body: %s", body)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, ts.URL, nil)
	require.NoError(t, err)
	req.Header.Set(HeaderKeySessionID, sessionID)
	req.Header.Set(sessionOwnerHeader, "bob")
	delResp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer delResp.Body.Close()
	assert.Equal(t, http.StatusMethodNotAllowed, delResp.StatusCode)
	assert.Equal(t, "GET, POST", delResp.Header.Get("Allow"))

	assert.Empty(t, ownerRecordCount(httpServer.sessionOwners), "no owner records without the option")
}

func TestStreamableHTTP_SessionOwner_Cleanup(t *testing.T) {
	t.Run("idle sweeper removes the owner", func(t *testing.T) {
		mcpServer := NewMCPServer("owner-test", "1.0.0")
		httpServer := NewStreamableHTTPServer(mcpServer,
			WithStateful(true),
			WithSessionOwner(headerSessionOwner),
			WithSessionIdleTTL(100*time.Millisecond),
		)
		t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })
		ts := httptest.NewServer(httpServer)
		t.Cleanup(ts.Close)

		sessionID := initOwnerSession(t, ts.URL, "alice")
		_, ok := httpServer.sessionOwners.load(sessionID)
		require.True(t, ok)

		require.Eventually(t, func() bool {
			_, exists := httpServer.sessionOwners.load(sessionID)
			return !exists
		}, 3*time.Second, 50*time.Millisecond, "sweeper must remove the owner record")
	})

	t.Run("CloseSessions removes the owner", func(t *testing.T) {
		mcpServer := NewMCPServer("owner-test", "1.0.0")
		httpServer := NewStreamableHTTPServer(mcpServer,
			WithStateful(true),
			WithSessionOwner(headerSessionOwner),
		)
		t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })
		ts := httptest.NewServer(httpServer)
		t.Cleanup(ts.Close)

		sessionID := initOwnerSession(t, ts.URL, "alice")
		_, ok := httpServer.sessionOwners.load(sessionID)
		require.True(t, ok)

		httpServer.CloseSessions(t.Context())
		_, ok = httpServer.sessionOwners.load(sessionID)
		assert.False(t, ok, "CloseSessions must remove the owner record")
		assert.Zero(t, ownerRecordCount(httpServer.sessionOwners))
	})

	t.Run("failed GET registration rolls the owner back", func(t *testing.T) {
		mcpServer := NewMCPServer("owner-test", "1.0.0")
		sessionID := "mcp-session-" + uuid.NewString()
		httpServer := NewStreamableHTTPServer(mcpServer,
			WithSessionIdManager(&fixedSessionIDManager{id: sessionID}),
			WithSessionOwner(headerSessionOwner),
		)
		t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })
		ts := httptest.NewServer(httpServer)
		t.Cleanup(ts.Close)

		// Force RegisterSession to fail by occupying the ID in the server's
		// session table with an unrelated session object. The GET has no
		// session header, so the fixed manager supplies the colliding ID.
		mcpServer.sessions.Store(sessionID, httpServer.newSession(sessionID))

		resp, _ := openOwnerGET(t, ts.URL, "", "alice", "")
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

		_, ok := httpServer.sessionOwners.load(sessionID)
		assert.False(t, ok, "owner must be rolled back when the session is not registered")
	})
}

func TestStreamableHTTP_SessionOwner_StatelessUnaffected(t *testing.T) {
	mcpServer := NewMCPServer("owner-test", "1.0.0")
	httpServer := NewStreamableHTTPServer(mcpServer,
		WithStateLess(true),
		WithSessionOwner(headerSessionOwner),
	)
	t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })
	ts := httptest.NewServer(httpServer)
	t.Cleanup(ts.Close)

	resp := postOwnerJSON(t, ts.URL, "", "alice", initRequest)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, resp.Header.Get(HeaderKeySessionID))

	// Stateless mode has no sessions to bind: a client-supplied session ID and
	// a different owner must not be rejected.
	arbitrary := "mcp-session-" + uuid.NewString()
	resp, body := postOwnerPing(t, ts.URL, arbitrary, "bob")
	assert.Equal(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	resp, body = postOwnerPing(t, ts.URL, "", "")
	assert.Equal(t, http.StatusOK, resp.StatusCode, "body: %s", body)

	assert.Zero(t, ownerRecordCount(httpServer.sessionOwners))
}

func TestStreamableHTTP_SessionOwner_StatelessResolverCannotBypass(t *testing.T) {
	stateful := &InsecureStatefulSessionIdManager{}
	mcpServer := NewMCPServer("owner-test", "1.0.0")
	httpServer := NewStreamableHTTPServer(mcpServer,
		WithSessionIdManagerResolver(&ownerHeaderSessionIdManagerResolver{
			stateful:  stateful,
			stateless: &StatelessSessionIdManager{},
		}),
		WithSessionOwner(headerSessionOwner),
	)
	t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })
	ts := httptest.NewServer(httpServer)
	t.Cleanup(ts.Close)

	sessionID := initOwnerSession(t, ts.URL, "alice")
	require.Contains(t, sessionID, idPrefix)

	// bob resolves a stateless manager for this request, but the ID names an
	// active session, so ownership must still be enforced.
	getResp, _ := openOwnerGET(t, ts.URL, sessionID, "bob", "")
	body, err := io.ReadAll(getResp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, getResp.StatusCode, "body: %s", body)

	resp, bodyText := postOwnerPing(t, ts.URL, sessionID, "bob")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "body: %s", bodyText)
}

func TestStreamableHTTP_SessionOwner_StatelessClientChosenGETUnaffected(t *testing.T) {
	mcpServer := NewMCPServer("owner-test", "1.0.0")
	httpServer := NewStreamableHTTPServer(mcpServer,
		WithStateLess(true),
		WithSessionOwner(headerSessionOwner),
	)
	t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })
	ts := httptest.NewServer(httpServer)
	t.Cleanup(ts.Close)

	sessionID := "mcp-session-" + uuid.NewString()
	getResp, cancelGET := openOwnerGET(t, ts.URL, sessionID, "alice", "")
	require.Equal(t, http.StatusOK, getResp.StatusCode,
		"a stateless GET with a client-chosen ID must remain unaffected")

	resp, body := postOwnerPing(t, ts.URL, sessionID, "bob")
	assert.Equal(t, http.StatusOK, resp.StatusCode,
		"a stateless session created without an owner record must remain usable; body: %s", body)

	delReq, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, ts.URL, nil)
	require.NoError(t, err)
	delReq.Header.Set(HeaderKeySessionID, sessionID)
	delResp, err := http.DefaultClient.Do(delReq)
	require.NoError(t, err)
	defer delResp.Body.Close()
	assert.Equal(t, http.StatusOK, delResp.StatusCode)

	cancelGET()
	assert.Zero(t, ownerRecordCount(httpServer.sessionOwners),
		"stateless requests must not create owner records")
}

func TestStreamableHTTP_SessionOwner_CleanupCancelsPendingRequests(t *testing.T) {
	mcpServer := NewMCPServer("owner-test", "1.0.0")
	httpServer := NewStreamableHTTPServer(mcpServer, WithSessionOwner(headerSessionOwner))
	t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })

	sessionID := "mcp-session-" + uuid.NewString()
	responseChan := make(chan samplingResponseItem, 1)
	httpServer.pendingRequests.requests.Store(pendingRequestKey{sessionID: sessionID, requestID: 7}, pendingClientRequest{
		method:   mcp.MethodSamplingCreateMessage,
		response: responseChan,
	})

	httpServer.cleanupSessionState(t.Context(), sessionID)

	_, exists := httpServer.pendingRequests.requests.Load(pendingRequestKey{sessionID: sessionID, requestID: 7})
	assert.False(t, exists, "cleanup must remove the pending request")

	// The response channel is buffered, so cleanup's cancellation is
	// available to the waiting goroutine whenever it is scheduled.
	select {
	case response := <-responseChan:
		require.Error(t, response.err, "the waiting goroutine must be released with an error")
		assert.Contains(t, response.err.Error(), "was terminated")
	default:
		t.Fatal("cleanup did not deliver a cancellation to the pending request")
	}
}

func TestStreamableHTTP_SessionOwner_CleanupRejectsLatePendingRequest(t *testing.T) {
	mcpServer := NewMCPServer("owner-test", "1.0.0")
	httpServer := NewStreamableHTTPServer(mcpServer, WithSessionOwner(headerSessionOwner))
	t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })

	sessionID := "mcp-session-" + uuid.NewString()
	_, _ = httpServer.sessionOwners.loadOrStore(sessionID, "alice")
	session := httpServer.newSession(sessionID)
	require.True(t, session.ownerBound, "a session with an owner record is owner-bound")

	httpServer.cleanupSessionState(t.Context(), sessionID)

	// A handler that outlives its session must not register a request after
	// the session was cleaned up: no response could ever be delivered for it,
	// so the caller would wait for a response that cannot arrive.
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	_, err := session.RequestSampling(ctx, mcp.CreateMessageRequest{})
	require.Error(t, err)
	assert.NotErrorIs(t, err, context.DeadlineExceeded,
		"registration must be refused instead of waiting for a response")
	assert.Contains(t, err.Error(), "was terminated")

	httpServer.pendingRequests.requests.Range(func(key, _ any) bool {
		if pendingKey, ok := key.(pendingRequestKey); ok && pendingKey.sessionID == sessionID {
			t.Errorf("cleanup left a pending request behind: %+v", pendingKey)
		}
		return true
	})
}

func TestStreamableHTTP_SessionOwner_DeleteEndsPendingSampling(t *testing.T) {
	mcpServer := NewMCPServer("owner-test", "1.0.0")
	httpServer := NewStreamableHTTPServer(mcpServer,
		WithStateful(true),
		WithSessionOwner(headerSessionOwner),
	)
	t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })
	ts := httptest.NewServer(httpServer)
	t.Cleanup(ts.Close)

	sessionID := initOwnerSession(t, ts.URL, "alice")

	value, ok := httpServer.activeSessions.Load(sessionID)
	require.True(t, ok)
	session, ok := value.(*streamableHttpSession)
	require.True(t, ok)
	require.True(t, session.ownerBound)

	done := make(chan error, 1)
	go func() {
		_, err := session.RequestSampling(t.Context(), mcp.CreateMessageRequest{})
		done <- err
	}()
	require.Eventually(t, func() bool {
		pending := false
		httpServer.pendingRequests.requests.Range(func(key, _ any) bool {
			if pendingKey, ok := key.(pendingRequestKey); ok && pendingKey.sessionID == sessionID {
				pending = true
				return false
			}
			return true
		})
		return pending
	}, 2*time.Second, 10*time.Millisecond, "the sampling request must be registered")

	deleteReq, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, ts.URL, nil)
	require.NoError(t, err)
	deleteReq.Header.Set(HeaderKeySessionID, sessionID)
	deleteReq.Header.Set(sessionOwnerHeader, "alice")
	deleteResp, err := http.DefaultClient.Do(deleteReq)
	require.NoError(t, err)
	t.Cleanup(func() { _ = deleteResp.Body.Close() })
	require.Equal(t, http.StatusOK, deleteResp.StatusCode)

	// DELETE must release the waiting handler rather than leave it blocked on
	// a session that no longer exists.
	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "was terminated")
	case <-time.After(2 * time.Second):
		t.Fatal("DELETE did not release the waiting sampling request")
	}

	// A response submitted after the session ended must not be delivered, and
	// a caller that never owned the session must not learn that it existed.
	samplingResponse := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"result":  map[string]any{"role": "assistant", "content": map[string]any{"type": "text", "text": "hi"}},
	}
	resp := postOwnerJSON(t, ts.URL, sessionID, "bob", samplingResponse)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "body: %s", body)
	assert.Contains(t, string(body), "Invalid session ID")

	// The session is gone for its owner too, so the response is refused rather
	// than delivered to a waiter that no longer exists.
	resp = postOwnerJSON(t, ts.URL, sessionID, "alice", samplingResponse)
	body, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "body: %s", body)
	assert.Contains(t, string(body), "Invalid session ID")
}

func TestStreamableHTTP_SessionOwner_InitializeCollisionKeepsOwner(t *testing.T) {
	mcpServer := NewMCPServer("owner-test", "1.0.0")
	sessionID := "mcp-session-" + uuid.NewString()
	httpServer := NewStreamableHTTPServer(mcpServer,
		WithSessionIdManager(&fixedSessionIDManager{id: sessionID}),
		WithSessionOwner(headerSessionOwner),
	)
	t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })
	ts := httptest.NewServer(httpServer)
	t.Cleanup(ts.Close)

	// Occupy the ID in the server's session table so initialize finds an
	// existing session instead of registering a new one.
	registered := httpServer.newSession(sessionID)
	mcpServer.sessions.Store(sessionID, registered)

	resp := postOwnerJSON(t, ts.URL, "", "alice", initRequest)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	recorded, ok := httpServer.sessionOwners.load(sessionID)
	require.True(t, ok, "an initialize that collides with an existing session must keep its owner record")
	assert.Equal(t, "alice", recorded)

	// The session the collision found is the one that stays active; the object
	// this POST created is discarded.
	active, ok := httpServer.activeSessions.Load(sessionID)
	require.True(t, ok)
	assert.Same(t, registered, active)
}

func TestStreamableHTTP_SessionOwner_ModernProtocolUnaffected(t *testing.T) {
	mcpServer := NewMCPServer("owner-test", "1.0.0", WithToolCapabilities(true))
	httpServer := NewStreamableHTTPServer(mcpServer,
		WithStateful(true),
		WithSessionOwner(headerSessionOwner),
	)
	t.Cleanup(func() { _ = httpServer.Shutdown(t.Context()) })
	ts := httptest.NewServer(httpServer)
	t.Cleanup(ts.Close)

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  mcp.MethodToolsList,
		"params":  map[string]any{"_meta": modernMeta()},
	})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
	req.Header.Set(mcp.HeaderMethod, string(mcp.MethodToolsList))
	// The session header is retired in this protocol version, so neither it
	// nor an owner mismatch may affect the request.
	req.Header.Set(HeaderKeySessionID, "mcp-session-"+uuid.NewString())
	req.Header.Set(sessionOwnerHeader, "bob")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	assert.Zero(t, ownerRecordCount(httpServer.sessionOwners))
}

type fixedSessionIDManager struct {
	id string
}

func (m *fixedSessionIDManager) Generate() string { return m.id }

func (m *fixedSessionIDManager) Validate(string) (bool, error) { return false, nil }

func (m *fixedSessionIDManager) Terminate(string) (bool, error) { return false, nil }

type ownerHeaderSessionIdManagerResolver struct {
	stateful  SessionIdManager
	stateless SessionIdManager
}

func (r *ownerHeaderSessionIdManagerResolver) ResolveSessionIdManager(req *http.Request) SessionIdManager {
	if req != nil && req.Header.Get(sessionOwnerHeader) == "bob" {
		return r.stateless
	}
	return r.stateful
}

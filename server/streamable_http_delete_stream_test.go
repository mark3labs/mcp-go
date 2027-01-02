package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

// TestStreamableHTTP_DeleteClosesActiveGetStream verifies that terminating a
// stateful session with DELETE ends the standalone GET stream already attached
// to that session, even when no event store is configured.
func TestStreamableHTTP_DeleteClosesActiveGetStream(t *testing.T) {
	mcpServer := NewMCPServer("test", "1.0")
	handler := NewStreamableHTTPServer(mcpServer, WithStateful(true))
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	t.Cleanup(func() { _ = handler.Shutdown(t.Context()) })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	resp, err := postJSON(ts.URL, initRequest)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	sessionID := resp.Header.Get(HeaderKeySessionID)
	require.NotEmpty(t, sessionID)

	getCtx, stopGet := context.WithCancel(ctx)
	defer stopGet()
	getReq, err := http.NewRequestWithContext(getCtx, http.MethodGet, ts.URL, nil)
	require.NoError(t, err)
	getReq.Header.Set(HeaderKeySessionID, sessionID)
	getResp, err := ts.Client().Do(getReq)
	require.NoError(t, err)
	defer getResp.Body.Close()
	require.Equal(t, http.StatusOK, getResp.StatusCode)

	ended := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, getResp.Body)
		close(ended)
	}()

	deleteReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, ts.URL, nil)
	require.NoError(t, err)
	deleteReq.Header.Set(HeaderKeySessionID, sessionID)
	deleteResp, err := ts.Client().Do(deleteReq)
	require.NoError(t, err)
	deleteResp.Body.Close()
	require.Equal(t, http.StatusOK, deleteResp.StatusCode)

	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("GET SSE stream stayed open after DELETE terminated its session")
	}
}

// TestStreamableHTTP_ShutdownDoesNotHangAfterDelete verifies that a DELETE for
// a session with an open standalone GET stream releases the stream so a later
// bounded Shutdown can complete while the client is still connected.
func TestStreamableHTTP_ShutdownDoesNotHangAfterDelete(t *testing.T) {
	mcpServer := NewMCPServer("test", "1.0")
	ts := httptest.NewUnstartedServer(nil)
	handler := NewStreamableHTTPServer(mcpServer,
		WithStateful(true),
		WithStreamableHTTPServer(ts.Config),
	)
	ts.Config.Handler = handler
	ts.Start()
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	resp, err := postJSON(ts.URL, initRequest)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	sessionID := resp.Header.Get(HeaderKeySessionID)
	require.NotEmpty(t, sessionID)

	getCtx, stopGet := context.WithCancel(ctx)
	defer stopGet()
	getReq, err := http.NewRequestWithContext(getCtx, http.MethodGet, ts.URL, nil)
	require.NoError(t, err)
	getReq.Header.Set(HeaderKeySessionID, sessionID)
	getResp, err := ts.Client().Do(getReq)
	require.NoError(t, err)
	defer getResp.Body.Close()
	require.Equal(t, http.StatusOK, getResp.StatusCode)

	// Keep the client reading from the stream, as the bug report describes.
	go func() { _, _ = io.Copy(io.Discard, getResp.Body) }()

	deleteReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, ts.URL, nil)
	require.NoError(t, err)
	deleteReq.Header.Set(HeaderKeySessionID, sessionID)
	deleteResp, err := ts.Client().Do(deleteReq)
	require.NoError(t, err)
	deleteResp.Body.Close()
	require.Equal(t, http.StatusOK, deleteResp.StatusCode)

	shutdownCtx, stopShutdown := context.WithTimeout(ctx, time.Second)
	defer stopShutdown()
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- handler.Shutdown(shutdownCtx) }()

	select {
	case err := <-shutdownDone:
		require.NoError(t, err)
	case <-shutdownCtx.Done():
		t.Fatal("Shutdown did not complete after DELETE while the GET stream was open")
	}
}

// TestStreamableHTTP_TerminatedSessionDoesNotLeakListeningPump verifies that
// ensureListeningStream and serve exit immediately without spawning orphan pump
// goroutines once session.done is closed.
func TestStreamableHTTP_TerminatedSessionDoesNotLeakListeningPump(t *testing.T) {
	mcpServer := NewMCPServer("test", "1.0")
	eventStore := NewInMemoryEventStore()
	handler := NewStreamableHTTPServer(mcpServer,
		WithStateful(true),
		WithEventStore(eventStore),
	)
	t.Cleanup(func() { _ = handler.Shutdown(t.Context()) })

	sessionID := "terminated-session-id"
	session := &streamableHttpSession{
		done: make(chan struct{}),
	}
	close(session.done)

	st := handler.ensureListeningStream(sessionID, session)
	require.NotNil(t, st)

	_, leaked := handler.listeningPumpStops.Load(sessionID)
	require.False(t, leaked, "ensureListeningStream must not register a listening pump for a terminated session")

	st.deliver(t.Context(), map[string]string{"jsonrpc": "2.0"}, false)
	st.deliver(t.Context(), map[string]string{"jsonrpc": "2.0"}, true)

	eventStore.mu.RLock()
	_, resurrected := eventStore.sessions[sessionID]
	eventStore.mu.RUnlock()
	require.False(t, resurrected, "deliver must not write events to eventStore for a closed stream")

	// Verify that attach returns an already-closed connection so serve exits
	// immediately instead of hanging on a terminated session's stream.
	conn := st.attach()
	select {
	case <-conn.gone:
	default:
		t.Fatal("attach must return a closed connection for a terminated session stream")
	}
}

// TestStreamableHTTP_CleanupRacingWithListeningStreamRegistration verifies
// that a GET holding a session cannot register a new listening stream after
// session termination has started, and that cleanup leaves no stream or pump
// entries behind.
func TestStreamableHTTP_CleanupRacingWithListeningStreamRegistration(t *testing.T) {
	mcpServer := NewMCPServer("test", "1.0")
	eventStore := NewInMemoryEventStore()
	handler := NewStreamableHTTPServer(mcpServer,
		WithStateful(true),
		WithEventStore(eventStore),
	)
	t.Cleanup(func() { _ = handler.Shutdown(t.Context()) })

	const sessionID = "cleanup-racing-session"
	session := handler.newSession(sessionID)
	handler.activeSessions.Store(sessionID, session)

	// Register the stream as if an earlier GET already established it.
	original := handler.ensureListeningStream(sessionID, session)
	require.NotNil(t, original)
	require.False(t, original.closed)

	// Hold the lifecycle lock to make registration overlap with termination.
	// A GET that already holds this session must wait for the lock.
	session.lifecycleMu.Lock()

	ensureStarted := make(chan struct{})
	ensureDone := make(chan *resumableStream, 1)
	go func() {
		close(ensureStarted)
		ensureDone <- handler.ensureListeningStream(sessionID, session)
	}()

	<-ensureStarted

	// Termination closes done while holding the same lifecycle lock used by
	// ensureListeningStream. Once the lock is released, the waiting GET must
	// observe the closed session instead of registering a stream or pump.
	session.closeDone()
	session.lifecycleMu.Unlock()

	var returned *resumableStream
	select {
	case returned = <-ensureDone:
	case <-time.After(time.Second):
		t.Fatal("ensureListeningStream did not return after session termination")
	}
	require.NotNil(t, returned)
	require.True(t, returned.closed,
		"GET must not register a listening stream after session termination")

	// Run the actual session cleanup to remove the stream registered by the
	// earlier GET and verify that the racing GET did not resurrect any state.
	handler.cleanupSessionState(t.Context(), sessionID)

	_, exists := handler.listeningStreams.Load(sessionID)
	require.False(t, exists, "listening stream entry remained after cleanup")

	_, exists = handler.listeningPumpStops.Load(sessionID)
	require.False(t, exists, "listening pump entry remained after cleanup")

	var remaining int
	handler.resumableStreams.Range(func(_, _ any) bool {
		remaining++
		return true
	})
	require.Zero(t, remaining, "resumable stream entries remained after cleanup")
}

// TestStreamableHTTP_LatePOSTDoesNotRestoreDeletedSessionEvents verifies that a
// tool call still running when its session is deleted cannot put that session
// back in the event store. The request stream is created on the first SSE
// message, so a notification or result produced after DELETE used to open a
// fresh stream and record events under the purged session ID.
func TestStreamableHTTP_LatePOSTDoesNotRestoreDeletedSessionEvents(t *testing.T) {
	entered := make(chan struct{})
	deleted := make(chan struct{})
	mcpServer := NewMCPServer("test", "1.0")
	mcpServer.AddTool(mcp.NewTool("block"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		close(entered)
		select {
		case <-deleted:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		_ = mcpServer.SendNotificationToClient(ctx, "test/after-delete", map[string]any{"ok": true})
		return mcp.NewToolResultText("done"), nil
	})

	eventStore := NewInMemoryEventStore()
	handler := NewStreamableHTTPServer(mcpServer,
		WithStateful(true),
		WithEventStore(eventStore),
	)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	t.Cleanup(func() { _ = handler.Shutdown(t.Context()) })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	post := func(sessionID string, body map[string]any) (*http.Response, error) {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL, bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if sessionID != "" {
			req.Header.Set(HeaderKeySessionID, sessionID)
		}
		return ts.Client().Do(req)
	}

	initResp, err := post("", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": mcp.LATEST_LEGACY_PROTOCOL_VERSION,
			"clientInfo":      map[string]any{"name": "test-client", "version": "1.0.0"},
		},
	})
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, initResp.Body)
	initResp.Body.Close()
	require.Equal(t, http.StatusOK, initResp.StatusCode)
	sessionID := initResp.Header.Get(HeaderKeySessionID)
	require.NotEmpty(t, sessionID)

	type postResult struct {
		status      int
		contentType string
		body        string
		err         error
	}
	called := make(chan postResult, 1)
	go func() {
		resp, err := post(sessionID, map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/call",
			"params":  map[string]any{"name": "block"},
		})
		if err != nil {
			called <- postResult{err: err}
			return
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		called <- postResult{
			status:      resp.StatusCode,
			contentType: resp.Header.Get("Content-Type"),
			body:        string(body),
			err:         err,
		}
	}()

	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("tool call did not start")
	}

	deleteReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, ts.URL, nil)
	require.NoError(t, err)
	deleteReq.Header.Set(HeaderKeySessionID, sessionID)
	deleteResp, err := ts.Client().Do(deleteReq)
	require.NoError(t, err)
	deleteResp.Body.Close()
	require.Equal(t, http.StatusOK, deleteResp.StatusCode)
	close(deleted)

	var result postResult
	select {
	case result = <-called:
		require.NoError(t, result.err)
	case <-ctx.Done():
		t.Fatal("tool call did not finish after DELETE")
	}
	require.Equal(t, http.StatusOK, result.status)
	require.Equal(t, "text/event-stream", result.contentType)
	require.Contains(t, result.body, "test/after-delete", "late POST must still deliver the notification to the connected client")
	require.Contains(t, result.body, `"text":"done"`, "late POST must still deliver the tool result to the connected client")
	require.NotContains(t, result.body, "id:", "events delivered after DELETE must not carry replay IDs")

	eventStore.mu.RLock()
	_, resurrected := eventStore.sessions[sessionID]
	eventStore.mu.RUnlock()
	require.False(t, resurrected, "a POST that finishes after DELETE must not restore the purged session in the event store")

	var leftover int
	handler.resumableStreams.Range(func(_, value any) bool {
		if st, ok := value.(*resumableStream); ok && st.sessionID == sessionID {
			leftover++
		}
		return true
	})
	require.Zero(t, leftover, "a POST that finishes after DELETE must not leave a resumable stream for the deleted session")
}

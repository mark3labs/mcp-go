package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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

	gone := make(chan struct{})
	var closeOnce sync.Once
	conn := &resumableConn{
		sink: make(chan resumableEvent, 1),
		gone: gone,
		closeGone: func() {
			closeOnce.Do(func() {
				close(gone)
			})
		},
	}
	serveDone := make(chan struct{})
	parsedURL, err := url.Parse("/")
	require.NoError(t, err)
	httpRequest := &HTTPRequest{
		Method:  http.MethodGet,
		URL:     parsedURL,
		Header:  make(http.Header),
		Context: t.Context(),
	}
	go func() {
		defer close(serveDone)

		st.serve(newHTTPResponseWriterAdapter(httptest.NewRecorder()), httpRequest, conn)
	}()
	select {
	case <-serveDone:
	case <-time.After(time.Second):
		t.Fatal("serve did not exit immediately for closed stream")
	}

	st.deliver(t.Context(), map[string]string{"jsonrpc": "2.0"}, true)
	eventStore.mu.RLock()
	_, resurrected := eventStore.sessions[sessionID]
	eventStore.mu.RUnlock()
	require.False(t, resurrected, "deliver must not write events to eventStore for a closed stream")

}

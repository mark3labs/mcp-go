package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

type brokenResponseWriter struct {
	*flushableHTTPResponseWriter
}

func (w *brokenResponseWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("tool result")) {
		return 0, io.ErrClosedPipe
	}
	return w.flushableHTTPResponseWriter.Write(p)
}

func TestCompletedPOSTStreamsReleaseWritersAndRemainReplayable(t *testing.T) {
	srv := NewMCPServer("test", "1")
	srv.AddTool(mcp.NewTool("progress"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		err := srv.SendNotificationToClient(ctx, "notifications/message", map[string]any{"data": "started"})
		return mcp.NewToolResultText("tool result"), err
	})
	h := NewStreamableHTTPServer(srv, WithEventStore(NewInMemoryEventStore()))
	ts := httptest.NewServer(h)
	defer ts.Close()
	sessionID := initializeSession(t, ts.URL)

	var eventID string
	for i := range 32 {
		w := newFlushableHTTPResponseWriter()
		var dst HTTPResponseWriter = w
		if i == 0 {
			dst = &brokenResponseWriter{w}
		}
		h.Handle(dst, &HTTPRequest{
			Method: http.MethodPost, URL: &url.URL{Path: "/mcp"}, Context: t.Context(),
			Header: http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json, text/event-stream"}, HeaderKeySessionID: {sessionID}},
			Body:   fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"progress"}}`, i+1),
		})
		if i == 0 {
			require.Contains(t, string(w.body), "started")
			require.NotContains(t, string(w.body), "tool result")
			first, _, _ := strings.Cut(string(w.body), "\n")
			eventID = strings.TrimPrefix(first, "id: ")
		} else {
			require.Contains(t, string(w.body), "tool result")
		}
	}
	replay := newFlushableHTTPResponseWriter()
	h.Handle(replay, &HTTPRequest{
		Method: http.MethodGet, URL: &url.URL{Path: "/mcp"}, Context: t.Context(),
		Header: http.Header{"Accept": {"text/event-stream"}, HeaderKeySessionID: {sessionID}, "Last-Event-Id": {eventID}},
	})
	messages := sseMessages(t, string(replay.body))
	require.Len(t, messages, 1)
	require.Contains(t, string(messages[0]), "tool result")
	var response struct {
		ID int `json:"id"`
	}
	require.NoError(t, json.Unmarshal(messages[0], &response))
	require.Equal(t, 1, response.ID)
	retained := 0
	h.resumableStreams.Range(func(_, v any) bool {
		st := v.(*resumableStream)
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.closed {
			retained++
		}
		return true
	})
	require.Zero(t, retained, "completed POST streams retained in a live session")
}

func TestResumedPOSTRetiresAfterFinalDelivery(t *testing.T) {
	h := NewStreamableHTTPServer(NewMCPServer("test", "1"), WithEventStore(NewInMemoryEventStore()))
	st := h.newResumableStream("session", newFlushableHTTPResponseWriter())
	conn := st.attach()
	st.deliver(t.Context(), "result", true)
	_, ok := h.resumableStreams.Load(st.id)
	require.True(t, ok, "the attached GET must remain reachable for takeover and cleanup")
	w := newFlushableHTTPResponseWriter()
	st.serve(w, &HTTPRequest{Context: t.Context()}, conn)
	require.Contains(t, string(w.body), "result")
	_, ok = h.resumableStreams.Load(st.id)
	require.False(t, ok)
}

func TestResumeTakesOverQueuedFinalEvent(t *testing.T) {
	h := NewStreamableHTTPServer(NewMCPServer("test", "1"), WithEventStore(NewInMemoryEventStore()))
	w := newFlushableHTTPResponseWriter()
	st := h.newResumableStream("session", w)
	st.deliver(t.Context(), "progress", false)
	first, _, _ := strings.Cut(string(w.body), "\n")
	id := strings.TrimPrefix(first, "id: ")
	old := st.attach()
	st.deliver(t.Context(), "result", true)

	replay := newFlushableHTTPResponseWriter()
	require.Nil(t, st.replayAndAttach(replay, &HTTPRequest{Context: t.Context()}, id))
	require.Contains(t, string(replay.body), "result")
	select {
	case <-old.gone:
	default:
		t.Fatal("previous reader still attached")
	}
	_, ok := h.resumableStreams.Load(st.id)
	require.False(t, ok)
}

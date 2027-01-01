package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

type notificationRootsHandler struct{}

func (notificationRootsHandler) ListRoots(context.Context, mcp.ListRootsRequest) (*mcp.ListRootsResult, error) {
	return &mcp.ListRootsResult{Roots: []mcp.Root{{URI: "file:///workspace"}}}, nil
}

type notificationResponseWriter struct {
	http.ResponseWriter
	http.Flusher
	status    int
	bodyBytes int
}

func (w *notificationResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *notificationResponseWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.bodyBytes += n
	return n, err
}

// SendNotification closes the POST as soon as headers arrive. The server's
// roots request and both notifications must still reach the client's GET.
func TestStreamableHTTP_NotificationRootsGoClient(t *testing.T) {
	srv := server.NewMCPServer("test", "1", server.WithRoots())
	finished := make(chan error, 1)
	srv.AddNotificationHandler("notifications/initialized", func(ctx context.Context, _ mcp.JSONRPCNotification) {
		if err := srv.SendNotificationToClient(ctx, "test/before", nil); err != nil {
			finished <- err
			return
		}
		result, err := srv.RequestRoots(ctx, mcp.ListRootsRequest{})
		if err == nil {
			assert.Equal(t, []mcp.Root{{URI: "file:///workspace"}}, result.Roots)
			err = srv.SendNotificationToClient(ctx, "test/after", nil)
		}
		finished <- err
	})
	handler := server.NewStreamableHTTPServer(srv)
	var observed atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			handler.ServeHTTP(w, r)
			return
		}
		var body bytes.Buffer
		r.Body = io.NopCloser(io.TeeReader(r.Body, &body))
		resp := &notificationResponseWriter{ResponseWriter: w, Flusher: w.(http.Flusher)}
		handler.ServeHTTP(resp, r)
		var msg mcp.Request
		if json.Unmarshal(body.Bytes(), &msg) == nil && msg.Method == "notifications/initialized" {
			assert.Equal(t, http.StatusAccepted, resp.status)
			assert.Zero(t, resp.bodyBytes)
			observed.Store(true)
		}
	}))
	defer ts.Close()
	defer func() { _ = handler.Shutdown(t.Context()) }()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, err := client.NewStreamableHttpClient(ts.URL, transport.WithContinuousListening())
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	client.WithRootsHandler(notificationRootsHandler{})(c)
	received := make(chan mcp.JSONRPCNotification, 2)
	c.OnNotification(func(n mcp.JSONRPCNotification) {
		select {
		case received <- n:
		case <-ctx.Done():
		}
	})
	require.NoError(t, c.Start(ctx))
	var init mcp.InitializeRequest
	init.Params.ProtocolVersion = mcp.LATEST_LEGACY_PROTOCOL_VERSION
	init.Params.ClientInfo = mcp.Implementation{Name: "test", Version: "1"}
	_, err = c.Initialize(ctx, init)
	require.NoError(t, err)
	require.True(t, observed.Load(), "missing POST notifications/initialized")
	select {
	case err := <-finished:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("RequestRoots did not complete")
	}
	for _, method := range []string{"test/before", "test/after"} {
		select {
		case n := <-received:
			require.Equal(t, method, n.Method)
		case <-ctx.Done():
			t.Fatalf("did not receive %s", method)
		}
	}
}

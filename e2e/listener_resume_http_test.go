package e2e

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// listenerProxy forwards requests to a server that can be replaced. Each GET
// waits until the test admits it, and can be dropped.
type listenerProxy struct {
	mu      sync.Mutex
	handler http.Handler
	arrived chan string // the Last-Event-ID of each GET
	admit   chan struct{}
	drop    chan struct{}
}

func (p *listenerProxy) serveFrom(handler http.Handler) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.handler = handler
}

func (p *listenerProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		select {
		case p.arrived <- r.Header.Get("Last-Event-ID"):
		case <-r.Context().Done():
			return
		}
		select {
		case <-p.admit:
		case <-r.Context().Done():
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		go func() {
			select {
			case <-p.drop:
				cancel()
			case <-ctx.Done():
			}
		}()
		r = r.WithContext(ctx)
	}
	p.mu.Lock()
	handler := p.handler
	p.mu.Unlock()
	handler.ServeHTTP(w, r)
}

func within[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(waitTimeout):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// startListener connects a client with a listening stream through a proxy to a
// server that records its events in store. It returns once the client has
// received a first notification on that stream.
func startListener(t *testing.T, store *recordingStore) (*server.MCPServer, *listenerProxy, string, <-chan string) {
	t.Helper()
	mcpServer := server.NewMCPServer("listener-test-server", "1.0.0")
	proxy := &listenerProxy{
		handler: server.NewStreamableHTTPServer(mcpServer, server.WithEventStore(store)),
		arrived: make(chan string),
		admit:   make(chan struct{}),
		drop:    make(chan struct{}),
	}
	ts := httptest.NewServer(proxy)
	t.Cleanup(ts.Close)

	c, err := client.NewStreamableHttpClient(ts.URL,
		transport.WithContinuousListening(),
		transport.WithContinuousListeningBackoff(time.Millisecond, time.Millisecond))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	received := make(chan string, 10)
	c.OnNotification(func(notification mcp.JSONRPCNotification) { received <- notification.Method })
	require.NoError(t, c.Start(t.Context()))
	_, err = c.Initialize(t.Context(), mcp.InitializeRequest{})
	require.NoError(t, err)

	require.Empty(t, within(t, proxy.arrived, "the first GET"))
	sessionID := c.GetSessionId()
	require.NoError(t, mcpServer.SendNotificationToSpecificClient(sessionID, "notifications/first", nil))
	proxy.admit <- struct{}{}
	require.Equal(t, "notifications/first", within(t, received, "the first notification"))
	return mcpServer, proxy, sessionID, received
}

// A notification the server sends while the listening stream is down reaches
// the client once it has reconnected.
func TestListener_ReceivesWhatItMissed(t *testing.T) {
	store := newRecordingStore()
	mcpServer, proxy, sessionID, received := startListener(t, store)

	proxy.drop <- struct{}{}
	lastEventID := within(t, proxy.arrived, "the second GET")
	recorded := len(store.snapshot())
	require.NoError(t, mcpServer.SendNotificationToSpecificClient(sessionID, "notifications/missed", nil))
	store.waitTotalStored(t, recorded+1)
	proxy.admit <- struct{}{}

	require.Equal(t, "notifications/missed", within(t, received, "the missed notification"))
	require.Equal(t, store.snapshot()[recorded-1].eventID, lastEventID)
}

// After a restart, only the event store still knows the stream: the server
// replays what the client missed and ends the response. The client then has to
// open a new stream, or it would never receive anything again.
func TestListener_OpensNewStreamAfterServerRestart(t *testing.T) {
	store := newRecordingStore()
	_, proxy, sessionID, received := startListener(t, store)

	restarted := server.NewMCPServer("listener-test-server", "1.0.0")
	proxy.serveFrom(server.NewStreamableHTTPServer(restarted, server.WithEventStore(store)))
	proxy.drop <- struct{}{}
	require.NotEmpty(t, within(t, proxy.arrived, "the GET that resumes the stream"))
	proxy.admit <- struct{}{}
	require.Empty(t, within(t, proxy.arrived, "the GET that opens a new stream"))
	proxy.admit <- struct{}{}

	require.Eventually(t, func() bool {
		return restarted.SendNotificationToSpecificClient(sessionID, "notifications/live", nil) == nil
	}, waitTimeout, time.Millisecond)
	require.Equal(t, "notifications/live", within(t, received, "a notification from the restarted server"))
}

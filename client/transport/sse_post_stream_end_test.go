package transport

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

func newStallingPostServer(t *testing.T, sendHeaders bool) *httptest.Server {
	posted := make(chan struct{})
	release := make(chan struct{})
	var postedOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if sendHeaders {
				w.WriteHeader(http.StatusAccepted)
				_, _ = io.WriteString(w, "partial")
				w.(http.Flusher).Flush()
			}
			postedOnce.Do(func() { close(posted) })
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: endpoint\ndata: /messages\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-posted:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})
	return srv
}

func assertPostFailsOnStreamEnd(t *testing.T, sendHeaders bool) {
	srv := newStallingPostServer(t, sendHeaders)
	tr, err := NewSSE(srv.URL, WithEndpointTimeout(time.Second))
	require.NoError(t, err)
	t.Cleanup(func() { _ = tr.Close() })
	require.NoError(t, tr.Start(t.Context()))

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	start := time.Now()
	_, err = tr.SendRequest(ctx, JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(int64(1)), Method: "ping"})
	require.ErrorIs(t, err, ErrSSEStreamClosed)
	assert.NotErrorIs(t, err, context.Canceled)
	assert.NotErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), time.Second)
}

func TestSSEStreamEndInterruptsPostAwaitingHeaders(t *testing.T) {
	assertPostFailsOnStreamEnd(t, false)
}

func TestSSEStreamEndInterruptsPostBodyRead(t *testing.T) {
	assertPostFailsOnStreamEnd(t, true)
}

func TestSSEStaleStreamEndKeepsNewerPost(t *testing.T) {
	posted := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posted <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	c := newBareSSE()
	endpoint, err := url.Parse(srv.URL + "/messages")
	require.NoError(t, err)
	c.endpoint = endpoint
	c.started.Store(true)

	bump := func() uint64 {
		ctx, cancel := context.WithCancelCause(t.Context())
		c.mu.Lock()
		defer c.mu.Unlock()
		c.streamCtx, c.streamCancel = ctx, cancel
		return c.streamGen.Add(1)
	}
	stale := bump()
	current := bump()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, err := c.SendRequest(ctx, JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(int64(1)), Method: "ping"})
		errCh <- err
	}()
	<-posted

	c.endStream(stale, io.EOF)
	select {
	case err := <-errCh:
		t.Fatalf("stale stream end cancelled a newer request: %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	c.endStream(current, io.EOF)
	select {
	case err := <-errCh:
		require.ErrorIs(t, err, ErrSSEStreamClosed)
		require.ErrorIs(t, err, io.EOF)
	case <-time.After(time.Second):
		t.Fatal("request not interrupted by its own stream end")
	}
}

func TestSSEStreamEndAfterPostKeepsReaderCause(t *testing.T) {
	posted := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		posted <- struct{}{}
	}))
	t.Cleanup(srv.Close)

	c := newBareSSE()
	endpoint, err := url.Parse(srv.URL + "/messages")
	require.NoError(t, err)
	c.endpoint = endpoint
	c.started.Store(true)
	c.responseTimeout = 3 * time.Second

	streamCtx, streamCancel := context.WithCancelCause(t.Context())
	c.mu.Lock()
	c.streamCtx, c.streamCancel = streamCtx, streamCancel
	gen := c.streamGen.Add(1)
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, err := c.SendRequest(ctx, JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(int64(1)), Method: "ping"})
		errCh <- err
	}()
	<-posted
	time.Sleep(50 * time.Millisecond)

	c.endStream(gen, bufio.ErrTooLong)
	select {
	case err := <-errCh:
		require.ErrorIs(t, err, ErrSSEStreamClosed)
		require.ErrorIs(t, err, bufio.ErrTooLong)
	case <-time.After(time.Second):
		t.Fatal("request not ended by the stream end")
	}
}

func TestSSEStreamEndKeepsResponseDeliveredDuringPost(t *testing.T) {
	posted := make(chan struct{})
	release := make(chan struct{})
	var postedOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			postedOnce.Do(func() { close(posted) })
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: endpoint\ndata: /messages\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-posted:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n\n")
		w.(http.Flusher).Flush()
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	tr, err := NewSSE(srv.URL, WithEndpointTimeout(time.Second))
	require.NoError(t, err)
	t.Cleanup(func() { _ = tr.Close() })
	require.NoError(t, tr.Start(t.Context()))

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	resp, err := tr.SendRequest(ctx, JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(int64(1)), Method: "ping"})
	require.NoError(t, err)
	require.NotNil(t, resp)
}

func TestSSEStreamEndKeepsRejectedPostFailing(t *testing.T) {
	rejected := make(chan struct{})
	release := make(chan struct{})
	var rejectedOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "partial")
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: endpoint\ndata: /messages\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-rejected:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n\n")
		w.(http.Flusher).Flush()
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	// The stream answers only once the client holds the POST's status. A
	// stream that ends earlier cancels the POST before its status is known,
	// and the response the stream delivered is then returned.
	base := srv.Client().Transport
	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := base.RoundTrip(req)
		if err == nil && req.Method == http.MethodPost {
			rejectedOnce.Do(func() { close(rejected) })
		}
		return resp, err
	})}

	tr, err := NewSSE(srv.URL, WithEndpointTimeout(time.Second), WithHTTPClient(httpClient))
	require.NoError(t, err)
	t.Cleanup(func() { _ = tr.Close() })
	require.NoError(t, tr.Start(t.Context()))

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	resp, err := tr.SendRequest(ctx, JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(int64(1)), Method: "ping"})
	require.Error(t, err)
	assert.Nil(t, resp)
}

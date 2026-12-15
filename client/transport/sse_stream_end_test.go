package transport

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

func newStreamEndServer(t *testing.T, respond bool) *httptest.Server {
	posted := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusAccepted)
			select {
			case posted <- struct{}{}:
			default:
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
		if respond {
			b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{}})
			_, _ = io.WriteString(w, "event: message\ndata: "+string(b)+"\n\n")
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestSSESendRequestFailsWhenStreamEnds(t *testing.T) {
	srv := newStreamEndServer(t, false)
	tr, err := NewSSE(srv.URL, WithEndpointTimeout(time.Second))
	require.NoError(t, err)
	t.Cleanup(func() { _ = tr.Close() })
	require.NoError(t, tr.Start(t.Context()))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := time.Now()
	_, err = tr.SendRequest(ctx, JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(int64(1)), Method: "ping"})
	require.ErrorIs(t, err, ErrSSEStreamClosed)
	assert.NotErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 3*time.Second)
}

func TestSSEResponseBeforeStreamEndIsDelivered(t *testing.T) {
	srv := newStreamEndServer(t, true)
	tr, err := NewSSE(srv.URL, WithEndpointTimeout(time.Second))
	require.NoError(t, err)
	t.Cleanup(func() { _ = tr.Close() })
	require.NoError(t, tr.Start(t.Context()))

	resp, err := tr.SendRequest(t.Context(), JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(int64(1)), Method: "ping"})
	require.NoError(t, err)
	require.NotNil(t, resp)
}

func TestSSECloseAfterStreamEnd(t *testing.T) {
	srv := newStreamEndServer(t, false)
	tr, err := NewSSE(srv.URL, WithEndpointTimeout(time.Second))
	require.NoError(t, err)
	require.NoError(t, tr.Start(t.Context()))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = tr.SendRequest(ctx, JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(int64(1)), Method: "ping"})
	require.Error(t, err)
	require.NoError(t, tr.Close())
}

func TestSSEFailPendingKeepsBufferedResponse(t *testing.T) {
	c := newBareSSE()
	ch := make(chan *JSONRPCResponse, 1)
	c.responses["1"] = ch
	ch <- &JSONRPCResponse{JSONRPC: mcp.JSONRPC_VERSION}
	c.failPendingResponses()

	resp, ok := <-ch
	require.True(t, ok)
	require.NotNil(t, resp)
	_, ok = <-ch
	assert.False(t, ok)
}

func TestSSEResponseAfterStreamEndIsDropped(t *testing.T) {
	c := newBareSSE()
	ch := make(chan *JSONRPCResponse, 1)
	c.responses["1"] = ch
	c.failPendingResponses()

	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{}})
	assert.NotPanics(t, func() {
		c.handleSSEEvent("message", string(b), make(chan struct{}), &sync.Once{})
	})
	_, ok := <-ch
	assert.False(t, ok)
}

func TestSSEStaleStreamEndKeepsNewerPending(t *testing.T) {
	c := newBareSSE()
	stale := c.streamGen.Add(1)
	current := c.streamGen.Add(1)
	ch := make(chan *JSONRPCResponse, 1)
	c.responses["1"] = ch

	c.endStream(stale, nil)
	select {
	case _, ok := <-ch:
		t.Fatalf("pending request failed by a stale stream end (ok=%v)", ok)
	default:
	}
	assert.False(t, c.streamEnded.Load())

	c.endStream(current, nil)
	_, ok := <-ch
	assert.False(t, ok)
	assert.True(t, c.streamEnded.Load())
}

func TestSSEFailPendingIdempotent(t *testing.T) {
	c := newBareSSE()
	c.responses["1"] = make(chan *JSONRPCResponse, 1)
	assert.NotPanics(t, func() {
		c.failPendingResponses()
		c.failPendingResponses()
		c.failPendingResponses()
	})
}

func TestSSEFailPendingRaceWithDispatch(t *testing.T) {
	for range 200 {
		c := newBareSSE()
		ch := make(chan *JSONRPCResponse, 1)
		c.responses["1"] = ch
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{}})
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			c.handleSSEEvent("message", string(b), make(chan struct{}), &sync.Once{})
		}()
		go func() {
			defer wg.Done()
			c.failPendingResponses()
		}()
		go func() {
			defer wg.Done()
			c.failPendingResponses()
		}()
		wg.Wait()
		select {
		case <-ch:
		default:
			t.Fatal("channel neither delivered nor closed")
		}
	}
}

func TestSSEStreamEndStress(t *testing.T) {
	for i := range 50 {
		srv := newStreamEndServer(t, i%2 == 0)
		tr, err := NewSSE(srv.URL, WithEndpointTimeout(time.Second))
		require.NoError(t, err)
		require.NoError(t, tr.Start(t.Context()))
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		resp, err := tr.SendRequest(ctx, JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(int64(1)), Method: "ping"})
		if i%2 == 0 {
			require.NoError(t, err)
			assert.NotNil(t, resp)
		} else {
			require.Error(t, err)
			assert.NotErrorIs(t, err, context.DeadlineExceeded)
		}
		cancel()
		_ = tr.Close()
	}
}

func TestSSEStreamEndingRightAfterEndpointFailsFast(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: endpoint\ndata: /messages\n\n")
	}))
	t.Cleanup(srv.Close)

	tr, err := NewSSE(srv.URL, WithEndpointTimeout(time.Second))
	require.NoError(t, err)
	t.Cleanup(func() { _ = tr.Close() })
	require.NoError(t, tr.Start(t.Context()))

	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err = tr.SendRequest(ctx, JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(int64(1)), Method: "ping"})
	require.ErrorIs(t, err, ErrSSEStreamClosed)
}

func TestSSESendRequestAfterStreamEOFIssuesNoPost(t *testing.T) {
	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: endpoint\ndata: /messages\n\n")
		w.(http.Flusher).Flush()
	}))
	t.Cleanup(srv.Close)

	tr, err := NewSSE(srv.URL, WithEndpointTimeout(time.Second))
	require.NoError(t, err)
	t.Cleanup(func() { _ = tr.Close() })
	require.NoError(t, tr.Start(t.Context()))

	tr.mu.RLock()
	streamCtx := tr.streamCtx
	tr.mu.RUnlock()
	select {
	case <-streamCtx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("stream end was not recorded")
	}
	require.True(t, tr.streamEnded.Load())

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = tr.SendRequest(ctx, JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(int64(1)), Method: "ping"})
	require.ErrorIs(t, err, ErrSSEStreamClosed)
	require.ErrorIs(t, err, io.EOF)
	require.ErrorIs(t, err, context.Cause(streamCtx))
	assert.Zero(t, posts.Load())
	tr.mu.RLock()
	assert.Empty(t, tr.responses)
	tr.mu.RUnlock()
}

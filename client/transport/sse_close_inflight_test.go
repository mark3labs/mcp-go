package transport

import (
	"context"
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

func newBlockingPostSSEServer(t *testing.T) (*httptest.Server, <-chan struct{}) {
	t.Helper()
	postEntered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			enteredOnce.Do(func() { close(postEntered) })
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: endpoint\ndata: /message\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})
	return srv, postEntered
}

func waitForPost(t *testing.T, postEntered <-chan struct{}, errCh <-chan error) {
	t.Helper()
	select {
	case <-postEntered:
	case err := <-errCh:
		t.Fatalf("call returned before the POST reached the server: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("the POST did not reach the server")
	}
}

func TestSSECloseCancelsInFlightPost(t *testing.T) {
	tests := []struct {
		name string
		call func(context.Context, *SSE) error
	}{
		{
			name: "SendRequest",
			call: func(ctx context.Context, tr *SSE) error {
				_, err := tr.SendRequest(ctx, JSONRPCRequest{
					JSONRPC: mcp.JSONRPC_VERSION,
					ID:      mcp.NewRequestId(int64(1)),
					Method:  "ping",
				})
				return err
			},
		},
		{
			name: "SendNotification",
			call: func(ctx context.Context, tr *SSE) error {
				return tr.SendNotification(ctx, mcp.JSONRPCNotification{
					JSONRPC:      mcp.JSONRPC_VERSION,
					Notification: mcp.Notification{Method: "notifications/initialized"},
				})
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, postEntered := newBlockingPostSSEServer(t)
			tr, err := NewSSE(srv.URL, WithEndpointTimeout(time.Second))
			require.NoError(t, err)
			require.NoError(t, tr.Start(t.Context()))

			errCh := make(chan error, 1)
			go func() {
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				errCh <- tt.call(ctx, tr)
			}()

			waitForPost(t, postEntered, errCh)
			require.NoError(t, tr.Close())
			require.NoError(t, tr.Close())

			select {
			case err := <-errCh:
				require.ErrorIs(t, err, ErrTransportClosed)
				assert.NotErrorIs(t, err, context.Canceled)
			case <-time.After(time.Second):
				t.Fatalf("%s remained blocked in HTTP POST after SSE.Close()", tt.name)
			}
		})
	}
}

func TestSSECloseBeforeRequestRegistration(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: endpoint\ndata: /message\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	var tr *SSE
	var closeOnNextHeader atomic.Bool
	var posts atomic.Int32

	base := srv.Client().Transport
	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost {
			posts.Add(1)
			return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody, Request: req}, nil
		}
		return base.RoundTrip(req)
	})}

	var err error
	tr, err = NewSSE(
		srv.URL,
		WithEndpointTimeout(time.Second),
		WithResponseTimeout(2*time.Second),
		WithHTTPClient(httpClient),
		WithHeaderFunc(func(context.Context) map[string]string {
			if closeOnNextHeader.Swap(false) {
				_ = tr.Close()
			}
			return nil
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tr.Close() })
	require.NoError(t, tr.Start(t.Context()))

	closeOnNextHeader.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err = tr.SendRequest(ctx, JSONRPCRequest{
		JSONRPC: mcp.JSONRPC_VERSION,
		ID:      mcp.NewRequestId(int64(1)),
		Method:  "ping",
	})
	require.ErrorIs(t, err, ErrTransportClosed)
	assert.Zero(t, posts.Load())
	tr.mu.RLock()
	assert.Empty(t, tr.responses)
	tr.mu.RUnlock()
}

func TestSSECallerCancelPreservesError(t *testing.T) {
	tests := []struct {
		name string
		call func(context.Context, *SSE) error
	}{
		{
			name: "SendRequest",
			call: func(ctx context.Context, tr *SSE) error {
				_, err := tr.SendRequest(ctx, JSONRPCRequest{
					JSONRPC: mcp.JSONRPC_VERSION,
					ID:      mcp.NewRequestId(int64(1)),
					Method:  "ping",
				})
				return err
			},
		},
		{
			name: "SendNotification",
			call: func(ctx context.Context, tr *SSE) error {
				return tr.SendNotification(ctx, mcp.JSONRPCNotification{
					JSONRPC:      mcp.JSONRPC_VERSION,
					Notification: mcp.Notification{Method: "notifications/initialized"},
				})
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, postEntered := newBlockingPostSSEServer(t)
			tr, err := NewSSE(srv.URL, WithEndpointTimeout(time.Second))
			require.NoError(t, err)
			t.Cleanup(func() { _ = tr.Close() })
			require.NoError(t, tr.Start(t.Context()))

			ctx, cancel := context.WithCancel(t.Context())
			errCh := make(chan error, 1)
			go func() { errCh <- tt.call(ctx, tr) }()

			waitForPost(t, postEntered, errCh)
			cancel()

			select {
			case err := <-errCh:
				require.ErrorIs(t, err, context.Canceled)
				assert.NotErrorIs(t, err, ErrTransportClosed)
			case <-time.After(time.Second):
				t.Fatalf("%s remained blocked after caller context cancellation", tt.name)
			}
		})
	}
}

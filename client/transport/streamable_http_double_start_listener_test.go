package transport

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// TestStreamableHTTP_DoubleStartBeforeInitializeOpensOneListener verifies
// that calling Start twice before initialize does not spawn two continuous
// listeners. Start is documented as idempotent, but the early return only
// triggers once the transport is initialized, so two Start calls made before
// initialize each launched a listenForever goroutine and the server saw two
// GET streams, duplicating every notification.
func TestStreamableHTTP_DoubleStartBeforeInitializeOpensOneListener(t *testing.T) {
	var getCount atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			getCount.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case http.MethodPost:
			var request map[string]any
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, "invalid JSON", http.StatusBadRequest)
				return
			}
			if request["method"] != "initialize" {
				http.Error(w, "unexpected method", http.StatusBadRequest)
				return
			}
			w.Header().Set(HeaderKeySessionID, "test-session")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      request["id"],
				"result":  "initialized",
			})
		default:
			http.Error(w, "unexpected method", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	trans, err := NewStreamableHTTP(server.URL, WithContinuousListening())
	require.NoError(t, err)
	defer trans.Close()

	// Start is idempotent, including before initialize.
	require.NoError(t, trans.Start(t.Context()))
	require.NoError(t, trans.Start(t.Context()))

	_, err = trans.SendRequest(t.Context(), JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(0)),
		Method:  "initialize",
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return getCount.Load() >= 1
	}, 3*time.Second, 10*time.Millisecond, "listener never opened the GET stream")

	// Give a duplicate listener goroutine time to connect too.
	time.Sleep(300 * time.Millisecond)
	require.Equal(t, int32(1), getCount.Load(),
		"double Start before initialize opened duplicate GET streams")
}

// TestStreamableHTTP_StartAfterCanceledStartOpensListener verifies that a
// Start whose context is canceled before initialize does not block continuous
// listening for the rest of the session: a later Start with a live context
// must still launch the listener, opening exactly one GET stream.
func TestStreamableHTTP_StartAfterCanceledStartOpensListener(t *testing.T) {
	var getCount atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			getCount.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case http.MethodPost:
			var request map[string]any
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, "invalid JSON", http.StatusBadRequest)
				return
			}
			if request["method"] != "initialize" {
				http.Error(w, "unexpected method", http.StatusBadRequest)
				return
			}
			w.Header().Set(HeaderKeySessionID, "test-session")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      request["id"],
				"result":  "initialized",
			})
		default:
			http.Error(w, "unexpected method", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	trans, err := NewStreamableHTTP(server.URL, WithContinuousListening())
	require.NoError(t, err)
	defer trans.Close()

	// First Start's context is canceled before initialize, so its listener
	// waiter exits without ever opening the GET stream.
	ctx, cancel := context.WithCancel(t.Context())
	require.NoError(t, trans.Start(ctx))
	cancel()

	// Wait for the canceled waiter to release the listener slot, so the
	// next Start is the one that has to launch a replacement.
	require.Eventually(t, func() bool {
		return !trans.listenStarted.Load()
	}, 3*time.Second, 10*time.Millisecond,
		"canceled Start never released the listener slot")

	require.NoError(t, trans.Start(t.Context()))

	_, err = trans.SendRequest(t.Context(), JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(0)),
		Method:  "initialize",
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return getCount.Load() >= 1
	}, 3*time.Second, 10*time.Millisecond, "listener never opened the GET stream")

	// Give a duplicate listener goroutine time to connect too.
	time.Sleep(300 * time.Millisecond)
	require.Equal(t, int32(1), getCount.Load(),
		"Start after a canceled Start opened duplicate GET streams")
}

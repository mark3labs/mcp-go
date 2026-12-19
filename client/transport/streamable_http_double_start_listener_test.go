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

	// Replace it immediately, without waiting for the canceled waiter
	// goroutine to run again and release the slot: the replacement Start
	// must still leave exactly one live waiter.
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

// TestStreamableHTTP_SupersededWaiterDoesNotClobberReplacementCancel verifies
// the generation guard on listener startup and cleanup: a waiter whose Start
// context was canceled and replaced must not record its own cancel handle
// over the replacement's, and its exit must not clear the replacement's
// handle. Otherwise a later session change cannot cancel the replacement's
// GET stream. This is the deterministic form of the race where a canceled
// waiter wakes after its replacement has opened the GET stream.
func TestStreamableHTTP_SupersededWaiterDoesNotClobberReplacementCancel(t *testing.T) {
	trans, err := NewStreamableHTTP("http://localhost", WithContinuousListening())
	require.NoError(t, err)
	defer trans.Close()
	trans.sessionID.Store("test-session")

	// First Start claims the slot, is canceled, and a replacement Start
	// claims the slot before the canceled waiter runs again.
	staleCtx, cancelStale := context.WithCancel(t.Context())
	staleGen, claimed := trans.claimListenerSlot(staleCtx)
	require.True(t, claimed)
	cancelStale()
	replacementGen, claimed := trans.claimListenerSlot(t.Context())
	require.True(t, claimed)

	// The replacement opens the GET stream and records its cancel handle.
	replacementCanceled := false
	trans.sessionMu.Lock()
	trans.listenSession = "test-session"
	trans.listenCancel = func() { replacementCanceled = true }
	trans.listenCancelGen = replacementGen
	trans.sessionMu.Unlock()

	// The canceled waiter wakes late and tries to start listening: it must
	// not overwrite the replacement's cancel handle.
	_, ok := trans.listenOn(staleCtx, func() {}, staleGen)
	require.False(t, ok, "canceled superseded waiter entered listenForever")
	// Copy the guarded fields out and unlock before asserting: a fatal
	// assertion under sessionMu would leave it locked, and the deferred
	// Close would then block on it instead of reporting the failure.
	trans.sessionMu.Lock()
	replacementCancel := trans.listenCancel
	trans.sessionMu.Unlock()
	require.NotNil(t, replacementCancel)
	replacementCancel()
	require.True(t, replacementCanceled,
		"superseded waiter overwrote the replacement's cancel handle")

	// The canceled waiter's cleanup must not clear the replacement's handle.
	trans.listenDone(staleGen)
	trans.sessionMu.Lock()
	replacementCancel = trans.listenCancel
	listenSession := trans.listenSession
	trans.sessionMu.Unlock()
	require.NotNil(t, replacementCancel,
		"superseded waiter cleared the replacement's cancel handle")
	require.Equal(t, "test-session", listenSession)

	// The replacement's own cleanup still clears its handle.
	trans.listenDone(replacementGen)
	trans.sessionMu.Lock()
	replacementCancel = trans.listenCancel
	trans.sessionMu.Unlock()
	require.Nil(t, replacementCancel)
}

// TestStreamableHTTP_ReplacementListenerRemainsCancellable verifies end to
// end that after a canceled Start is replaced and the replacement opens the
// GET stream, a session change still cancels that stream so the listener
// reconnects on the new session.
func TestStreamableHTTP_ReplacementListenerRemainsCancellable(t *testing.T) {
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

	ctx, cancel := context.WithCancel(t.Context())
	require.NoError(t, trans.Start(ctx))
	cancel()
	require.NoError(t, trans.Start(t.Context()))

	_, err = trans.SendRequest(t.Context(), JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(0)),
		Method:  "initialize",
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return getCount.Load() >= 1
	}, 3*time.Second, 10*time.Millisecond, "replacement listener never opened the GET stream")

	// A new session starts: markSessionStarted must cancel the replacement's
	// GET stream (connected on the old session) so it reconnects.
	trans.sessionID.Store("new-session")
	trans.markSessionStarted(
		JSONRPCRequest{JSONRPC: "2.0", Method: "initialize"},
		&JSONRPCResponse{JSONRPC: "2.0"},
		"new-session",
	)

	require.Eventually(t, func() bool {
		return getCount.Load() >= 2
	}, 3*time.Second, 10*time.Millisecond,
		"replacement GET stream was not canceled on session change")
}

package transport

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// A server request such as elicitation/create can wait on a person, so the
// handler must not be cut off by a fixed deadline; stdio sets none either.
func TestStreamableHTTP_ServerRequestHandlerHasNoDeadline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client, err := NewStreamableHTTP(server.URL)
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}
	defer client.Close()

	hasDeadline := make(chan bool, 1)
	client.SetRequestHandler(func(ctx context.Context, request JSONRPCRequest) (*JSONRPCResponse, error) {
		_, ok := ctx.Deadline()
		hasDeadline <- ok
		return NewJSONRPCResultResponse(request.ID, json.RawMessage(`{"action":"cancel"}`)), nil
	})

	client.handleIncomingRequest(t.Context(), JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(1)),
		Method:  string(mcp.MethodElicitationCreate),
	})

	select {
	case ok := <-hasDeadline:
		require.False(t, ok, "handler context has a deadline; the handler is cut off with %q", "request timed out")
	case <-time.After(5 * time.Second):
		t.Fatal("handler was not called")
	}
}

// The handler's reply is a POST of its own. It keeps the 30-second bound, so a
// server that never answers it does not hold the goroutine until Close.
func TestStreamableHTTP_ServerRequestResponseIsBounded(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	type post struct {
		deadline time.Time
		ok       bool
	}
	posts := make(chan post, 1)
	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		d, ok := req.Context().Deadline()
		select {
		case posts <- post{deadline: d, ok: ok}:
		default:
		}
		return http.DefaultTransport.RoundTrip(req)
	})}

	client, err := NewStreamableHTTP(server.URL, WithHTTPBasicClient(httpClient))
	require.NoError(t, err)
	defer client.Close()

	client.SetRequestHandler(func(_ context.Context, request JSONRPCRequest) (*JSONRPCResponse, error) {
		return NewJSONRPCResultResponse(request.ID, json.RawMessage(`{"action":"cancel"}`)), nil
	})

	client.handleIncomingRequest(t.Context(), JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(1)),
		Method:  string(mcp.MethodElicitationCreate),
	})

	select {
	case p := <-posts:
		require.True(t, p.ok, "the response POST has no deadline; a server that never answers it holds it open")
		require.WithinDuration(t, time.Now().Add(30*time.Second), p.deadline, 5*time.Second)
	case <-time.After(5 * time.Second):
		t.Fatal("response was not sent")
	}
}

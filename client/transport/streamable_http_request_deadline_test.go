package transport

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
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

	deadline := make(chan time.Duration, 1)
	client.SetRequestHandler(func(ctx context.Context, request JSONRPCRequest) (*JSONRPCResponse, error) {
		d, ok := ctx.Deadline()
		if !ok {
			deadline <- 0
		} else {
			deadline <- time.Until(d).Round(time.Second)
		}
		return NewJSONRPCResultResponse(request.ID, json.RawMessage(`{"action":"cancel"}`)), nil
	})

	client.handleIncomingRequest(t.Context(), JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(1)),
		Method:  string(mcp.MethodElicitationCreate),
	})

	select {
	case d := <-deadline:
		if d != 0 {
			t.Fatalf("handler context expires in %v; the handler is cut off with %q", d, "request timed out")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handler was not called")
	}
}

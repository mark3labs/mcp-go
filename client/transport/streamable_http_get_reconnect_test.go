package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A server request received on the GET stream is still pending on the server
// when that connection drops, for example at a proxy's idle timeout, so its
// handler keeps running and the answer is still sent.
func TestStreamableHTTP_ServerRequestSurvivesGETReconnect(t *testing.T) {
	drop := make(chan struct{})
	reconnected := make(chan struct{})
	answers := make(chan JSONRPCResponse, 1)
	gets := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var answer JSONRPCResponse
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&answer))
			w.WriteHeader(http.StatusAccepted)
			answers <- answer
			return
		}
		if r.Method != http.MethodGet {
			return
		}
		gets++
		w.Header().Set("Content-Type", "text/event-stream")
		if gets > 1 {
			w.(http.Flusher).Flush()
			close(reconnected)
			<-r.Context().Done()
			return
		}
		fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":7,\"method\":\"elicitation/create\"}\n\n")
		w.(http.Flusher).Flush()
		<-drop
	}))
	defer server.Close()

	client, err := NewStreamableHTTP(server.URL, WithContinuousListening(), WithSession("session"))
	require.NoError(t, err)
	client.retryInterval = time.Millisecond

	handlerCtx := make(chan context.Context, 1)
	client.SetRequestHandler(func(ctx context.Context, request JSONRPCRequest) (*JSONRPCResponse, error) {
		handlerCtx <- ctx
		<-reconnected
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return NewJSONRPCResultResponse(request.ID, json.RawMessage(`{"action":"accept"}`)), nil
	})
	require.NoError(t, client.Start(t.Context()))
	defer client.Close()

	select {
	case <-handlerCtx:
	case <-time.After(5 * time.Second):
		t.Fatal("handler was not called")
	}
	close(drop)

	select {
	case answer := <-answers:
		assert.Equal(t, "7", fmt.Sprint(answer.ID.Value()))
		require.Nil(t, answer.Error, "the dropped connection cancelled the request")
		assert.JSONEq(t, `{"action":"accept"}`, string(answer.Result))
	case <-time.After(5 * time.Second):
		t.Fatal("the answer was not sent")
	}
}

// Once the session is over, nobody waits for the answer, so the handler of a
// request received on its GET stream is cancelled.
func TestStreamableHTTP_ServerRequestCancelledWithSession(t *testing.T) {
	tests := []struct {
		name string
		end  func(t *testing.T, client *StreamableHTTP, drop chan struct{})
	}{
		{
			name: "session terminated by the server",
			end:  func(_ *testing.T, _ *StreamableHTTP, drop chan struct{}) { close(drop) },
		},
		{
			name: "client initialized again",
			end: func(t *testing.T, client *StreamableHTTP, _ chan struct{}) {
				_, err := client.SendRequest(t.Context(), JSONRPCRequest{
					JSONRPC: "2.0",
					ID:      mcp.NewRequestId(int64(1)),
					Method:  string(mcp.MethodInitialize),
				})
				require.NoError(t, err)
			},
		},
		{
			name: "client closed",
			end: func(t *testing.T, client *StreamableHTTP, _ chan struct{}) {
				require.NoError(t, client.Close())
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			drop := make(chan struct{})
			gets := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodPost:
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set(HeaderKeySessionID, "next-session")
					fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
				case http.MethodGet:
					if r.Header.Get(HeaderKeySessionID) != "session" {
						w.WriteHeader(http.StatusMethodNotAllowed)
						return
					}
					gets++
					if gets > 1 {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":7,\"method\":\"elicitation/create\"}\n\n")
					w.(http.Flusher).Flush()
					select {
					case <-drop:
					case <-r.Context().Done():
					}
				}
			}))
			defer server.Close()

			client, err := NewStreamableHTTP(server.URL, WithContinuousListening(), WithSession("session"))
			require.NoError(t, err)
			client.retryInterval = time.Millisecond

			handlerCtx := make(chan context.Context, 1)
			client.SetRequestHandler(func(ctx context.Context, _ JSONRPCRequest) (*JSONRPCResponse, error) {
				handlerCtx <- ctx
				<-ctx.Done()
				return nil, ctx.Err()
			})
			require.NoError(t, client.Start(t.Context()))
			defer client.Close()

			var ctx context.Context
			select {
			case ctx = <-handlerCtx:
			case <-time.After(5 * time.Second):
				t.Fatal("handler was not called")
			}
			tt.end(t, client, drop)

			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("the handler outlived the session")
			}
		})
	}
}

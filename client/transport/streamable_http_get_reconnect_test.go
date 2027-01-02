package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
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
		select {
		case <-drop:
		case <-r.Context().Done():
		}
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

// While the GET stream waits to reconnect, no connection is left to cancel, but
// the end of the session still ends the handlers, and the next session does not
// get their answers.
func TestStreamableHTTP_ServerRequestCancelledWhileReconnecting(t *testing.T) {
	initialize := func(t *testing.T, client *StreamableHTTP) {
		_, err := client.SendRequest(t.Context(), JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(1)),
			Method:  string(mcp.MethodInitialize),
		})
		require.NoError(t, err)
	}
	tests := []struct {
		name string
		end  func(t *testing.T, client *StreamableHTTP)
	}{
		{
			name: "session terminated by the server",
			end: func(t *testing.T, client *StreamableHTTP) {
				_, err := client.SendRequest(t.Context(), JSONRPCRequest{
					JSONRPC: "2.0",
					ID:      mcp.NewRequestId(int64(1)),
					Method:  string(mcp.MethodPing),
				})
				require.ErrorIs(t, err, ErrSessionTerminated)
			},
		},
		{name: "client initialized again", end: initialize},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			drop := make(chan struct{})
			answers := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodPost:
					var message struct {
						Method string `json:"method"`
					}
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&message))
					switch message.Method {
					case string(mcp.MethodInitialize):
						w.Header().Set("Content-Type", "application/json")
						w.Header().Set(HeaderKeySessionID, "next-session")
						fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
					case "":
						answers <- r.Header.Get(HeaderKeySessionID)
						w.WriteHeader(http.StatusAccepted)
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				case http.MethodGet:
					if r.Header.Get(HeaderKeySessionID) != "session" {
						w.WriteHeader(http.StatusMethodNotAllowed)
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

			logs := make(logLines, 100)
			client, err := NewStreamableHTTP(server.URL, WithContinuousListening(), WithSession("session"),
				WithHTTPLogger(slog.New(slog.NewTextHandler(logs, nil))))
			require.NoError(t, err)
			// The stream does not reconnect while the session lasts.
			client.retryInterval = time.Hour

			called := make(chan struct{})
			cancelled := make(chan struct{})
			release := make(chan struct{})
			client.SetRequestHandler(func(ctx context.Context, _ JSONRPCRequest) (*JSONRPCResponse, error) {
				close(called)
				<-ctx.Done()
				close(cancelled)
				<-release
				return nil, ctx.Err()
			})
			require.NoError(t, client.Start(t.Context()))
			defer client.Close()

			select {
			case <-called:
			case <-time.After(5 * time.Second):
				t.Fatal("handler was not called")
			}
			close(drop)
			require.Eventually(t, func() bool {
				client.sessionMu.Lock()
				defer client.sessionMu.Unlock()
				return client.listenCancel == nil
			}, 5*time.Second, time.Millisecond, "the stream did not end")
			tt.end(t, client)

			select {
			case <-cancelled:
			case <-time.After(5 * time.Second):
				t.Fatal("the handler outlived the session")
			}
			if session, _ := client.currentSession(); session != "next-session" {
				initialize(t, client)
			}
			close(release)

			timeout := time.After(5 * time.Second)
			for {
				select {
				case session := <-answers:
					t.Fatalf("the answer was sent on session %q", session)
				case line := <-logs:
					if strings.Contains(line, "failed to send response to server") {
						return
					}
				case <-timeout:
					t.Fatal("the answer was neither sent nor dropped")
				}
			}
		})
	}
}

// A session can start after the listener chose the one to connect on. The GET
// must not go out on the new session then, as its handlers belong to the old one.
func TestStreamableHTTP_GETStaysOnTheSessionOfItsHandlers(t *testing.T) {
	sessions := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			sessions <- r.Header.Get(HeaderKeySessionID)
			w.Header().Set("Content-Type", "text/event-stream")
		}
	}))
	defer server.Close()

	client, err := NewStreamableHTTP(server.URL, WithSession("session"))
	require.NoError(t, err)
	defer client.Close()
	handlerCtx, cancel := client.handlerContext(t.Context(), "session", 0)
	defer cancel()

	opened, err := client.createGETConnectionToServer(t.Context(), handlerCtx, &sseCursor{})
	require.NoError(t, err)
	assert.True(t, opened)
	assert.Equal(t, "session", <-sessions)

	client.publishSessionID("next-session")
	opened, err = client.createGETConnectionToServer(t.Context(), handlerCtx, &sseCursor{})
	require.ErrorIs(t, err, ErrSessionTerminated)
	assert.False(t, opened)
	assert.Empty(t, sessions)
}

// logLines is an io.Writer that passes on each log line.
type logLines chan string

func (l logLines) Write(p []byte) (int, error) {
	l <- string(p)
	return len(p), nil
}

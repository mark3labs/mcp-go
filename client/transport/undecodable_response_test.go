package transport

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

// undecodableTransports starts a client whose server answers the nth request
// with the messages in replies[n].
var undecodableTransports = []struct {
	name  string
	start func(t *testing.T, replies [][]string) Interface
}{
	{name: "stdio", start: startScriptedStdio},
	{name: "sse", start: startScriptedSSE},
	{name: "streamable http", start: startScriptedStreamableHTTP},
}

func startScriptedStdio(t *testing.T, replies [][]string) Interface {
	t.Helper()
	stdinReader, stdinWriter := io.Pipe()
	stdoutReader, stdoutWriter := io.Pipe()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		scanner := bufio.NewScanner(stdinReader)
		for scanner.Scan() {
			var message struct {
				Method string `json:"method"`
			}
			// Skip the client's own replies to server requests.
			if json.Unmarshal(scanner.Bytes(), &message) != nil || message.Method == "" || len(replies) == 0 {
				continue
			}
			// A single write: the client may write to stdin between two
			// messages, which would block until this loop reads again.
			_, _ = io.WriteString(stdoutWriter, strings.Join(replies[0], "\n")+"\n")
			replies = replies[1:]
		}
	}()

	tr := NewIO(stdoutReader, stdinWriter, nil)
	t.Cleanup(func() {
		_ = stdoutWriter.Close()
		_ = tr.Close()
		<-serverDone
	})
	require.NoError(t, tr.Start(t.Context()))
	return tr
}

func startScriptedSSE(t *testing.T, replies [][]string) Interface {
	t.Helper()
	posted := make(chan struct{}, len(replies))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusAccepted)
			posted <- struct{}{}
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: endpoint\ndata: /messages\n\n")
		w.(http.Flusher).Flush()
		for _, messages := range replies {
			select {
			case <-posted:
			case <-r.Context().Done():
				return
			}
			for _, message := range messages {
				_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", message)
			}
			w.(http.Flusher).Flush()
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	tr, err := NewSSE(srv.URL, WithEndpointTimeout(2*time.Second))
	require.NoError(t, err)
	t.Cleanup(func() { _ = tr.Close() })
	require.NoError(t, tr.Start(t.Context()))
	return tr
}

// startScriptedStreamableHTTP answers each POST with an SSE stream that stays
// open after the messages.
func startScriptedStreamableHTTP(t *testing.T, replies [][]string) Interface {
	t.Helper()
	scripted := make(chan []string, len(replies))
	for _, messages := range replies {
		scripted <- messages
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The client also posts its replies to server requests.
		var message struct {
			Method string `json:"method"`
		}
		if json.NewDecoder(r.Body).Decode(&message) != nil || message.Method == "" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, message := range <-scripted {
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", message)
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	tr, err := NewStreamableHTTP(srv.URL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tr.Close() })
	require.NoError(t, tr.Start(t.Context()))
	return tr
}

func pingWithTimeout(t *testing.T, tr Interface, id int64) (*JSONRPCResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	return tr.SendRequest(ctx, JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(id), Method: "ping"})
}

// TestSendRequest_UndecodableErrorResponse verifies that an error response the
// client cannot decode fails its request instead of leaving it waiting for the
// timeout, and that the connection stays usable.
func TestSendRequest_UndecodableErrorResponse(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body string
	}{
		{
			name: "string code",
			body: `{"jsonrpc":"2.0","id":1,"error":{"code":"ENOENT","message":"no such file"}}`,
		},
		{
			name: "object message",
			body: `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":{"text":"no such file"}}}`,
		},
		{
			name: "array error",
			body: `{"jsonrpc":"2.0","id":1,"error":["no such file"]}`,
		},
	}

	for _, transport := range undecodableTransports {
		for _, tt := range tests {
			t.Run(transport.name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				tr := transport.start(t, [][]string{
					{tt.body},
					{`{"jsonrpc":"2.0","id":2,"result":{"ok":true}}`},
				})

				resp, err := pingWithTimeout(t, tr, 1)
				require.NoError(t, err)
				require.NotNil(t, resp)
				require.NotNil(t, resp.Error)
				assert.Equal(t, mcp.INTERNAL_ERROR, resp.Error.Code)
				assert.Contains(t, resp.Error.Message, "failed to decode response error")
				assert.Contains(t, resp.Error.Message, "no such file")
				assert.Equal(t, mcp.NewRequestId(int64(1)), resp.ID)

				resp, err = pingWithTimeout(t, tr, 2)
				require.NoError(t, err)
				require.NotNil(t, resp)
				assert.Nil(t, resp.Error)
				assert.JSONEq(t, `{"ok":true}`, string(resp.Result))
			})
		}
	}
}

// TestSendRequest_UndecodableServerRequest verifies that a message with a
// method does not complete the pending request that has the same id: the server
// numbers its own requests independently.
func TestSendRequest_UndecodableServerRequest(t *testing.T) {
	t.Parallel()

	for _, transport := range undecodableTransports {
		t.Run(transport.name, func(t *testing.T) {
			t.Parallel()
			tr := transport.start(t, [][]string{{
				`{"jsonrpc":"2.0","id":1,"method":"ping","error":{"code":"ENOENT","message":"no such file"}}`,
				`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`,
			}})

			resp, err := pingWithTimeout(t, tr, 1)
			require.NoError(t, err)
			require.NotNil(t, resp)
			assert.Nil(t, resp.Error)
			assert.Equal(t, mcp.NewRequestId(int64(1)), resp.ID)
			assert.JSONEq(t, `{"ok":true}`, string(resp.Result))
		})
	}
}

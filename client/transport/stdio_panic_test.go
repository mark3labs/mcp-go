package transport

import (
	"bufio"
	"context"
	"io"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newStdioWithPeer returns a Stdio transport, the lines it writes to the
// server, and a function that sends it a line from the server.
func newStdioWithPeer(t *testing.T) (*Stdio, <-chan string, func(string)) {
	t.Helper()
	stdoutReader, stdoutWriter := io.Pipe()
	stdinReader, stdinWriter := io.Pipe()
	stdio := NewIO(stdoutReader, stdinWriter, nil)
	t.Cleanup(func() {
		_ = stdoutWriter.Close()
		_ = stdinReader.Close()
		_ = stdio.Close()
	})

	lines := make(chan string, 10)
	go func() {
		scanner := bufio.NewScanner(stdinReader)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
	}()
	return stdio, lines, func(line string) {
		_, err := io.WriteString(stdoutWriter, line+"\n")
		require.NoError(t, err)
	}
}

// A panic in the handler of a server request must not end the process. The
// server gets an error with the request's id, and later requests are handled.
func TestStdio_RequestHandlerPanicRecovery(t *testing.T) {
	stdio, lines, send := newStdioWithPeer(t)
	logger := &panicTestLogger{}
	stdio.logger = logger.slogger()
	stdio.SetRequestHandler(func(_ context.Context, request JSONRPCRequest) (*JSONRPCResponse, error) {
		if request.Method == "sampling/createMessage" {
			panic("boom")
		}
		return NewJSONRPCResultResponse(request.ID, []byte(`{}`)), nil
	})
	require.NoError(t, stdio.Start(t.Context()))

	tests := []struct {
		name    string
		request string
		want    string
	}{
		{
			name:    "numeric id",
			request: `{"jsonrpc":"2.0","id":7,"method":"sampling/createMessage"}`,
			want:    `{"jsonrpc":"2.0","id":7,"error":{"code":-32603,"message":"internal error: panic in request handler: boom"}}`,
		},
		{
			name:    "string id",
			request: `{"jsonrpc":"2.0","id":"seven","method":"sampling/createMessage"}`,
			want:    `{"jsonrpc":"2.0","id":"seven","error":{"code":-32603,"message":"internal error: panic in request handler: boom"}}`,
		},
		{
			name:    "later request",
			request: `{"jsonrpc":"2.0","id":8,"method":"ping"}`,
			want:    `{"jsonrpc":"2.0","id":8,"result":{}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			send(tt.request)
			select {
			case line := <-lines:
				assert.JSONEq(t, tt.want, line)
			case <-time.After(5 * time.Second):
				t.Fatal("the server request was not answered")
			}
		})
	}
	assert.True(t, logger.hasMessageContaining("panic handling server request"))
}

// A panic in the notification handler must not end the process or the read
// loop, and gets no response, as a notification has no id.
func TestStdio_NotificationHandlerPanicRecovery(t *testing.T) {
	stdio, lines, send := newStdioWithPeer(t)
	logger := &panicTestLogger{}
	stdio.logger = logger.slogger()
	received := make(chan string, 1)
	stdio.SetNotificationHandler(func(notification mcp.JSONRPCNotification) {
		if notification.Method == "notifications/first" {
			panic("boom")
		}
		received <- notification.Method
	})
	require.NoError(t, stdio.Start(t.Context()))

	send(`{"jsonrpc":"2.0","method":"notifications/first"}`)
	send(`{"jsonrpc":"2.0","method":"notifications/second"}`)

	select {
	case method := <-received:
		assert.Equal(t, "notifications/second", method)
	case <-time.After(5 * time.Second):
		t.Fatal("the read loop did not go on")
	}
	assert.True(t, logger.hasMessageContaining("panic in notification handler"))

	// Answers are written in order, so the first line is the answer to this
	// request only if the notification got none.
	send(`{"jsonrpc":"2.0","id":9,"method":"ping"}`)
	select {
	case line := <-lines:
		assert.Contains(t, line, `"id":9`)
	case <-time.After(5 * time.Second):
		t.Fatal("the server request was not answered")
	}
}

package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const notificationTestTimeout = 5 * time.Second

// stdioPeer is the client end of a stdio server that runs Listen.
type stdioPeer struct {
	t      *testing.T
	stdin  *io.PipeWriter
	lines  chan string
	listen chan error
}

func startStdioPeer(t *testing.T, server *MCPServer) *stdioPeer {
	t.Helper()
	stdinReader, stdin := io.Pipe()
	stdout, stdoutWriter := io.Pipe()
	p := &stdioPeer{t: t, stdin: stdin, lines: make(chan string, 100), listen: make(chan error, 1)}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() {
		cancel()
		_ = stdin.Close()
		_ = stdout.Close()
	})
	go func() {
		p.listen <- NewStdioServer(server).Listen(ctx, stdinReader, stdoutWriter)
		_ = stdoutWriter.Close()
	}()
	go func() {
		defer close(p.lines)
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			p.lines <- scanner.Text()
		}
	}()
	return p
}

func (p *stdioPeer) send(message string) {
	p.t.Helper()
	sent := make(chan error, 1)
	go func() {
		_, err := io.WriteString(p.stdin, message+"\n")
		sent <- err
	}()
	select {
	case err := <-sent:
		require.NoError(p.t, err)
	case <-time.After(notificationTestTimeout):
		require.FailNow(p.t, "the server does not read its input", message)
	}
}

type stdioPeerMessage struct {
	ID     any             `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
}

func (p *stdioPeer) receive() stdioPeerMessage {
	p.t.Helper()
	select {
	case line, ok := <-p.lines:
		require.True(p.t, ok, "the server closed its output")
		var message stdioPeerMessage
		require.NoError(p.t, json.Unmarshal([]byte(line), &message))
		return message
	case <-time.After(notificationTestTimeout):
		require.FailNow(p.t, "no message from the server")
		return stdioPeerMessage{}
	}
}

func (p *stdioPeer) closeInput() {
	p.t.Helper()
	require.NoError(p.t, p.stdin.Close())
	select {
	case err := <-p.listen:
		require.NoError(p.t, err)
	case <-time.After(notificationTestTimeout):
		require.FailNow(p.t, "Listen did not return after its input ended")
	}
}

func receiveOrFail[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(notificationTestTimeout):
		require.FailNow(t, "timed out waiting for "+what)
		panic("unreachable")
	}
}

func TestStdioServer_NotificationHandlerRequestsFromClient(t *testing.T) {
	tests := []struct {
		name   string
		method mcp.MCPMethod
		result string
		call   func(context.Context, *MCPServer) error
	}{
		{
			name:   "roots",
			method: mcp.MethodListRoots,
			result: `{"roots":[{"uri":"file:///work"}]}`,
			call: func(ctx context.Context, s *MCPServer) error {
				_, err := s.RequestRoots(ctx, mcp.ListRootsRequest{})
				return err
			},
		},
		{
			name:   "sampling",
			method: mcp.MethodSamplingCreateMessage,
			result: `{"role":"assistant","model":"m","content":{"type":"text","text":"hi"}}`,
			call: func(ctx context.Context, s *MCPServer) error {
				_, err := s.RequestSampling(ctx, mcp.CreateMessageRequest{})
				return err
			},
		},
		{
			name:   "elicitation",
			method: mcp.MethodElicitationCreate,
			result: `{"action":"decline"}`,
			call: func(ctx context.Context, s *MCPServer) error {
				_, err := s.RequestElicitation(ctx, mcp.ElicitationRequest{Params: mcp.ElicitationParams{
					Message:         "ok?",
					RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{}},
				}})
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := NewMCPServer("test", "1.0.0", WithRoots(), WithElicitation())
			server.EnableSampling()
			handled := make(chan error, 1)
			server.AddNotificationHandler(mcp.MethodNotificationRootsListChanged, func(ctx context.Context, _ mcp.JSONRPCNotification) {
				handled <- tt.call(ctx, server)
			})
			peer := startStdioPeer(t, server)

			peer.send(`{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`)
			request := peer.receive()
			require.Equal(t, string(tt.method), request.Method)
			peer.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":%s}`, request.ID, tt.result))
			require.NoError(t, receiveOrFail(t, handled, "the notification handler"))

			peer.send(`{"jsonrpc":"2.0","id":"ping","method":"ping"}`)
			assert.Equal(t, "ping", peer.receive().ID)
			peer.closeInput()
		})
	}
}

func TestStdioServer_InputEndReleasesNotificationHandlerRequest(t *testing.T) {
	server := NewMCPServer("test", "1.0.0", WithRoots())
	handled := make(chan error, 1)
	server.AddNotificationHandler(mcp.MethodNotificationRootsListChanged, func(ctx context.Context, _ mcp.JSONRPCNotification) {
		_, err := server.RequestRoots(ctx, mcp.ListRootsRequest{})
		handled <- err
	})
	peer := startStdioPeer(t, server)

	peer.send(`{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`)
	require.Equal(t, string(mcp.MethodListRoots), peer.receive().Method)
	peer.closeInput()
	require.ErrorIs(t, receiveOrFail(t, handled, "the notification handler"), ErrStdioServerClosed)
}

func TestStdioServer_CancellationPassesBlockedNotificationHandler(t *testing.T) {
	server := NewMCPServer("test", "1.0.0", WithToolCapabilities(true))
	started := make(chan struct{})
	cancelled := make(chan error, 1)
	server.AddTool(mcp.NewTool("wait"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		close(started)
		<-ctx.Done()
		cancelled <- ctx.Err()
		return nil, ctx.Err()
	})
	blocked, release := make(chan struct{}), make(chan struct{})
	server.AddNotificationHandler("notifications/block", func(context.Context, mcp.JSONRPCNotification) {
		close(blocked)
		<-release
	})
	peer := startStdioPeer(t, server)

	peer.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait"}}`)
	receiveOrFail(t, started, "the tool call")
	peer.send(`{"jsonrpc":"2.0","method":"notifications/block"}`)
	receiveOrFail(t, blocked, "the notification handler")
	defer close(release)
	peer.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
	require.ErrorIs(t, receiveOrFail(t, cancelled, "the cancellation"), context.Canceled)
}

// Handlers run one at a time in arrival order, and a request sees the effects
// of every notification sent before it.
func TestStdioServer_NotificationOrder(t *testing.T) {
	const count = 3 * inputQueueSize
	for _, method := range []string{"tools/call", "prompts/get"} {
		t.Run(method, func(t *testing.T) {
			server := NewMCPServer("test", "1.0.0")
			var seen []float64 // not synchronized: the race detector checks the ordering
			server.AddNotificationHandler("notifications/count", func(_ context.Context, n mcp.JSONRPCNotification) {
				if len(seen) == 0 {
					time.Sleep(50 * time.Millisecond)
				}
				seen = append(seen, n.Params.AdditionalFields["n"].(float64))
			})
			atRequest := make(chan int, 1)
			server.AddTool(mcp.NewTool("x"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				atRequest <- len(seen)
				return mcp.NewToolResultText("ok"), nil
			})
			server.AddPrompt(mcp.NewPrompt("x"), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
				atRequest <- len(seen)
				return mcp.NewGetPromptResult("", nil), nil
			})
			peer := startStdioPeer(t, server)

			var batch strings.Builder
			for i := range count {
				fmt.Fprintf(&batch, `{"jsonrpc":"2.0","method":"notifications/count","params":{"n":%d}}`+"\n", i)
			}
			peer.send(batch.String() + fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":{"name":"x"}}`, method))
			assert.Equal(t, count, receiveOrFail(t, atRequest, "the request"))
			peer.receive()
			for i, n := range seen {
				require.Equal(t, float64(i), n)
			}
			peer.closeInput()
		})
	}
}

func TestStdioServer_InputEndWaitsForQueuedNotifications(t *testing.T) {
	server := NewMCPServer("test", "1.0.0")
	var errs []error
	server.AddNotificationHandler("notifications/slow", func(ctx context.Context, _ mcp.JSONRPCNotification) {
		time.Sleep(20 * time.Millisecond)
		errs = append(errs, ctx.Err())
	})
	input := strings.Repeat(`{"jsonrpc":"2.0","method":"notifications/slow"}`+"\n", 3)
	require.NoError(t, NewStdioServer(server).Listen(t.Context(), strings.NewReader(input), io.Discard))
	assert.Equal(t, []error{nil, nil, nil}, errs)
}

// Responses are read while many messages wait behind the handler that needs
// one, and calls that wait behind it are not rejected as a full tool queue.
func TestStdioServer_ResponsePassesBacklog(t *testing.T) {
	tests := []struct {
		name    string
		count   int
		message string
		replies bool
	}{
		{name: "notifications", count: 500, message: `{"jsonrpc":"2.0","method":"notifications/other","params":{"n":%d}}`},
		{name: "tool calls", count: 150, message: `{"jsonrpc":"2.0","id":"call-%d","method":"tools/call","params":{"name":"x"}}`, replies: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := NewMCPServer("test", "1.0.0", WithRoots())
			answered, release := make(chan error, 1), make(chan struct{})
			server.AddNotificationHandler(mcp.MethodNotificationRootsListChanged, func(ctx context.Context, _ mcp.JSONRPCNotification) {
				_, err := server.RequestRoots(ctx, mcp.ListRootsRequest{})
				answered <- err
				<-release
			})
			server.AddTool(mcp.NewTool("x"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("ok"), nil
			})
			peer := startStdioPeer(t, server)
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()

			peer.send(`{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`)
			request := peer.receive()
			var batch strings.Builder
			for i := range tt.count {
				fmt.Fprintf(&batch, tt.message+"\n", i)
			}
			peer.send(batch.String() + fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":{"roots":[]}}`, request.ID))
			require.NoError(t, receiveOrFail(t, answered, "the response to the handler"))
			select {
			case line := <-peer.lines:
				require.FailNow(t, "a call was answered before the notification was handled", line)
			case <-time.After(50 * time.Millisecond):
			}
			unblock()
			if tt.replies {
				for range tt.count {
					peer.receive()
				}
			}
			peer.closeInput()
		})
	}
}

// A request cancelled behind a notification still waits for it, and then sees
// the cancellation.
func TestStdioServer_CancelledRequestWaitsForNotification(t *testing.T) {
	server := NewMCPServer("test", "1.0.0")
	blocked, release := make(chan struct{}), make(chan struct{})
	server.AddNotificationHandler("notifications/block", func(context.Context, mcp.JSONRPCNotification) {
		close(blocked)
		<-release
	})
	called, cancelled := make(chan struct{}), make(chan error, 1)
	server.AddTool(mcp.NewTool("wait"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		close(called)
		<-ctx.Done()
		cancelled <- ctx.Err()
		return nil, ctx.Err()
	})
	peer := startStdioPeer(t, server)
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()

	peer.send(`{"jsonrpc":"2.0","method":"notifications/block"}`)
	receiveOrFail(t, blocked, "the notification handler")
	peer.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait"}}`)
	peer.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
	select {
	case <-called:
		require.FailNow(t, "the call ran before the notification was handled")
	case <-time.After(50 * time.Millisecond):
	}
	unblock()
	require.ErrorIs(t, receiveOrFail(t, cancelled, "the cancellation"), context.Canceled)
	assert.EqualValues(t, 1, peer.receive().ID)
	peer.closeInput()
}

// A message with an id is a request, whatever its method, and is handled once.
func TestStdioServer_CancelledMethodWithIDIsHandledOnce(t *testing.T) {
	var calls atomic.Int32
	hooks := &Hooks{}
	hooks.AddOnRequestInitialization(func(context.Context, any, any) error {
		calls.Add(1)
		return nil
	})
	server := NewMCPServer("test", "1.0.0", WithHooks(hooks))
	input := `{"jsonrpc":"2.0","id":7,"method":"notifications/cancelled","params":{"requestId":1}}` + "\n"
	require.NoError(t, NewStdioServer(server).Listen(t.Context(), strings.NewReader(input), io.Discard))
	assert.EqualValues(t, 1, calls.Load())
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// The client may answer and close its input before the handler starts to wait.
func TestStdioServer_ResponseBeforeInputEndIsKept(t *testing.T) {
	for range 20 { // The wrong case is picked at random.
		server := NewMCPServer("test", "1.0.0", WithRoots())
		err := errors.New("the handler did not finish")
		server.AddNotificationHandler(mcp.MethodNotificationRootsListChanged, func(ctx context.Context, _ mcp.JSONRPCNotification) {
			_, err = server.RequestRoots(ctx, mcp.ListRootsRequest{})
		})
		input, client := io.Pipe()
		output := writerFunc(func(p []byte) (int, error) {
			var request struct {
				ID int64 `json:"id"`
			}
			if err := json.Unmarshal(p, &request); err != nil {
				return 0, err
			}
			fmt.Fprintf(client, `{"jsonrpc":"2.0","id":%d,"result":{"roots":[]}}`+"\n", request.ID)
			client.Close()
			time.Sleep(5 * time.Millisecond) // Let the server see the end.
			return len(p), nil
		})
		go fmt.Fprintln(client, `{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`)
		require.NoError(t, NewStdioServer(server).Listen(t.Context(), input, output))
		require.NoError(t, err)
	}
}

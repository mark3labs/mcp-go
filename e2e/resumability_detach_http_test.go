package e2e

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/mark3labs/mcp-go/server/servertest"
)

// These tests cover a dropped POST connection for a resumable request whose
// handler is not oblivious to its context. The existing resumability tests use
// an emitter that never looks at ctx and run one request at a time, so they do
// not exercise either effect of the handler context being cancelled with the
// connection.
//
// To stay deterministic they drive the handler past the disconnect explicitly:
// the "await-disconnect" command blocks the handler on server.ClientDisconnected
// until the connection is actually observed as gone, so the assertions always
// run against execution that continued after the drop.

// startCtxAwareServer builds a server whose "emitter" tool respects its
// context: it streams a notification per command and returns the error if the
// context is cancelled. A resumable request must not be cancelled by its
// connection dropping, so this handler must keep running and finish normally.
func startCtxAwareServer(t *testing.T, store server.EventStore) (*server.MCPServer, *httptest.Server, chan string) {
	t.Helper()
	mcpServer := server.NewMCPServer("resume-ctx-test-server", "1.0.0")

	cmds := make(chan string, 32)
	closeCmds := sync.OnceFunc(func() { close(cmds) })

	mcpServer.AddTool(mcp.NewTool("emitter"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		disconnected := server.ClientDisconnected(ctx)
		for {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case cmd, ok := <-cmds:
				switch {
				case !ok || cmd == "return":
					return mcp.NewToolResultText("done"), nil
				case cmd == "await-disconnect":
					// Block until the client connection is actually gone, so
					// the commands that follow are handled after the drop.
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-disconnected:
					}
					// The connection is gone; for a resumable request the
					// handler context must have survived it. If it was
					// cancelled, the drop was treated as cancellation (the bug
					// this guards against), so a later command could still
					// succeed and mask the regression — surface it instead.
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				default:
					if err := mcpServer.SendNotificationToClient(ctx, "notifications/message", map[string]any{"data": cmd}); err != nil {
						return nil, fmt.Errorf("send notification: %w", err)
					}
				}
			}
		}
	})

	var opts []server.StreamableHTTPOption
	if store != nil {
		opts = append(opts, server.WithEventStore(store))
	}
	ts := servertest.NewTestStreamableHTTPServer(mcpServer, opts...)
	t.Cleanup(ts.Close)
	t.Cleanup(closeCmds)
	return mcpServer, ts, cmds
}

// startRoutedServer builds a server whose "emitter" tool is addressed by a
// "tag" argument, so several calls can run concurrently on one session and be
// driven independently. The tool ignores its context, like mcp-go's own e2e
// emitter and like any tool that simply streams what it produces.
func startRoutedServer(t *testing.T, store server.EventStore) (*server.MCPServer, *httptest.Server, func(tag, cmd string)) {
	t.Helper()
	mcpServer := server.NewMCPServer("resume-routed-test-server", "1.0.0")

	var mu sync.Mutex
	chans := map[string]chan string{}
	getCh := func(tag string) chan string {
		mu.Lock()
		defer mu.Unlock()
		ch, ok := chans[tag]
		if !ok {
			ch = make(chan string, 32)
			chans[tag] = ch
		}
		return ch
	}

	mcpServer.AddTool(
		mcp.NewTool("emitter", mcp.WithString("tag", mcp.Required())),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			tag := req.GetString("tag", "")
			for cmd := range getCh(tag) {
				switch cmd {
				case "return":
					return mcp.NewToolResultText("done-" + tag), nil
				case "await-disconnect":
					<-server.ClientDisconnected(ctx)
					// A resumable request's handler context must survive the
					// drop; if it was cancelled, surface it so the reroute
					// assertions cannot pass against a cancelled handler.
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				default:
					if err := mcpServer.SendNotificationToClient(ctx, "notifications/message", map[string]any{"data": cmd}); err != nil {
						return nil, fmt.Errorf("send notification: %w", err)
					}
				}
			}
			return mcp.NewToolResultText("done-" + tag), nil
		})

	var opts []server.StreamableHTTPOption
	if store != nil {
		opts = append(opts, server.WithEventStore(store))
	}
	ts := servertest.NewTestStreamableHTTPServer(mcpServer, opts...)
	t.Cleanup(ts.Close)
	// Unblock any emitter still ranging over its channel so shutdown can't hang.
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		for _, ch := range chans {
			close(ch)
		}
		chans = map[string]chan string{}
	})
	return mcpServer, ts, func(tag, cmd string) { getCh(tag) <- cmd }
}

// startToolCallArgs POSTs a tools/call with the given tool name and raw JSON
// arguments and returns a channel yielding the response once its headers
// arrive, mirroring startToolCall.
func startToolCallArgs(t *testing.T, ts *httptest.Server, sessionID string, requestID int, name, args string) (<-chan postResult, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, requestID, name, args)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(sessionHeader, sessionID)

	ch := make(chan postResult, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		ch <- postResult{resp: resp, err: err}
	}()
	return ch, cancel
}

// A resumable request whose handler respects its context must survive the
// connection dropping: the handler keeps running, and the resumed stream
// delivers the rest of its notifications and the real response, not a
// "context canceled" error produced by treating the disconnection as a
// cancellation.
func TestResumability_InterruptedCtxAwareRequestSucceeds(t *testing.T) {
	store := newRecordingStore()
	_, ts, cmds := startCtxAwareServer(t, store)
	sid := initSession(t, ts)

	respCh, cancelPost := startToolCall(t, ts, sid, 42)
	cmds <- "p1"
	postResp := waitResponse(t, respCh)
	br := bufio.NewReader(postResp.Body)
	evP1 := requireEvent(t, br)
	require.NotEmpty(t, evP1.id)
	require.Equal(t, "p1", notificationData(t, evP1.data))

	// Park the handler until the drop is observed, then drop the connection.
	// The handler respects its context, so before the fix it is cancelled here
	// and only "context canceled" is recorded; it must instead keep running.
	cmds <- "await-disconnect"
	cancelPost()
	cmds <- "p2"
	cmds <- "return"
	store.waitTotalStored(t, 3) // p1, p2, response

	resp2, _ := openGET(t, ts, sid, evP1.id)
	br2 := bufio.NewReader(resp2.Body)
	evP2 := requireEvent(t, br2)
	assert.Equal(t, "p2", notificationData(t, evP2.data))
	evR := requireEvent(t, br2)
	id, text := toolResponse(t, evR.data)
	assert.Equal(t, 42, id)
	assert.Equal(t, "done", text)

	requireEOF(t, br2)
}

// While a resumable request's stream is broken, its notifications must be kept
// for its own resumption, not sent out on another live stream of the same
// session. Before the fix, the broken request's cancelled context made its
// notifications fall back to the session's shared channel, where a second
// request's forwarder could pick them up.
func TestResumability_BrokenStreamDoesNotReroute(t *testing.T) {
	store := newRecordingStore()
	_, ts, send := startRoutedServer(t, store)
	sid := initSession(t, ts)

	// A: one live notification, then its connection drops. The tool ignores
	// ctx and waits for the drop, so it goes on emitting while disconnected.
	respChA, cancelA := startToolCallArgs(t, ts, sid, 1, "emitter", `{"tag":"A"}`)
	send("A", "a1")
	respA := waitResponse(t, respChA)
	brA := bufio.NewReader(respA.Body)
	evA1 := requireEvent(t, brA)
	require.Equal(t, "a1", notificationData(t, evA1.data))
	send("A", "await-disconnect")
	cancelA()

	// B: a second call on the same session, kept live throughout.
	respChB, _ := startToolCallArgs(t, ts, sid, 2, "emitter", `{"tag":"B"}`)
	send("B", "b1")
	respB := waitResponse(t, respChB)
	brB := bufio.NewReader(respB.Body)
	evB1 := requireEvent(t, brB)
	require.Equal(t, "b1", notificationData(t, evB1.data))

	// A emits more while its stream is broken; these must be kept for A.
	send("A", "a2")
	send("A", "a3")
	send("A", "a4")
	send("A", "return")
	store.waitTotalStored(t, 6) // a1, a2, a3, a4, response A, and b1

	// Finish B and read its stream to the end: it must carry only B's data.
	send("B", "return")
	for {
		ev := requireEvent(t, brB)
		var probe struct {
			Method string `json:"method"`
		}
		require.NoError(t, json.Unmarshal(ev.data, &probe))
		if probe.Method == "notifications/message" {
			assert.Equal(t, "b1", notificationData(t, ev.data), "B's stream must carry only B's notifications")
			continue
		}
		id, text := toolResponse(t, ev.data)
		assert.Equal(t, 2, id)
		assert.Equal(t, "done-B", text)
		break
	}
	requireEOF(t, brB)

	// A resumes and gets exactly its own remaining messages and its response.
	resp, _ := openGET(t, ts, sid, evA1.id)
	br := bufio.NewReader(resp.Body)
	for _, want := range []string{"a2", "a3", "a4"} {
		ev := requireEvent(t, br)
		assert.Equal(t, want, notificationData(t, ev.data))
	}
	evAR := requireEvent(t, br)
	idA, textA := toolResponse(t, evAR.data)
	assert.Equal(t, 1, idA)
	assert.Equal(t, "done-A", textA)
	requireEOF(t, br)
}

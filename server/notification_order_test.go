package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

const notificationOrderCount = 50

// newNotificationOrderServer returns a server whose "progress" tool sends
// notificationOrderCount progress notifications and then returns.
func newNotificationOrderServer() *MCPServer {
	mcpServer := NewMCPServer("test", "1.0.0")
	mcpServer.AddTool(mcp.NewTool("progress"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		srv := ServerFromContext(ctx)
		for i := range notificationOrderCount {
			if err := srv.SendNotificationToClient(ctx, "notifications/progress", map[string]any{
				"progressToken": "tok",
				"progress":      i,
			}); err != nil {
				return nil, err
			}
		}
		return mcp.NewToolResultText("done"), nil
	})
	return mcpServer
}

const (
	notificationOrderInitialize  = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"c","version":"1"}}}`
	notificationOrderInitialized = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
	notificationOrderCall        = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"progress","_meta":{"progressToken":"tok"}}}`
)

// countNotificationsBeforeResponse reads messages until the one with an id
// and returns how many notifications came before it.
func countNotificationsBeforeResponse(t *testing.T, next func() string) int {
	t.Helper()
	seen := 0
	for {
		var message map[string]any
		require.NoError(t, json.Unmarshal([]byte(next()), &message))
		if _, ok := message["id"]; ok {
			return seen
		}
		seen++
	}
}

func TestStdioServer_NotificationsSentBeforeResponse(t *testing.T) {
	stdioServer := NewStdioServer(newNotificationOrderServer())
	stdioServer.SetErrorLogger(log.New(io.Discard, "", 0))
	stdinR, stdinW := io.Pipe()
	defer stdinW.Close()
	stdoutR, stdoutW := io.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_ = stdioServer.Listen(ctx, stdinR, stdoutW)
		_ = stdoutW.Close()
	}()

	lines := make(chan string, 1000)
	go func() {
		scanner := bufio.NewScanner(stdoutR)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		close(lines)
	}()
	send := func(message string) {
		_, err := fmt.Fprintln(stdinW, message)
		require.NoError(t, err)
	}
	next := func() string {
		select {
		case line, ok := <-lines:
			require.True(t, ok, "stdout closed")
			return line
		case <-time.After(5 * time.Second):
			require.FailNow(t, "timed out waiting for output")
		}
		return ""
	}

	send(notificationOrderInitialize)
	next()
	send(notificationOrderInitialized)
	send(notificationOrderCall)

	require.Equal(t, notificationOrderCount, countNotificationsBeforeResponse(t, next),
		"every notification the handler sent before returning must be written before its response")
}

func TestSSEServer_NotificationsSentBeforeResponse(t *testing.T) {
	ts := httptest.NewServer(NewSSEServer(newNotificationOrderServer()))
	defer ts.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/sse", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	events := make(chan string, 1000)
	go func() {
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			if data, ok := strings.CutPrefix(scanner.Text(), "data:"); ok {
				events <- strings.TrimSpace(data)
			}
		}
		close(events)
	}()
	next := func() string {
		select {
		case event, ok := <-events:
			require.True(t, ok, "stream closed")
			return event
		case <-time.After(5 * time.Second):
			require.FailNow(t, "timed out waiting for an event")
		}
		return ""
	}
	endpoint := next()
	post := func(body string) {
		r, err := http.Post(ts.URL+endpoint, "application/json", strings.NewReader(body))
		require.NoError(t, err)
		_ = r.Body.Close()
	}

	post(notificationOrderInitialize)
	next()
	post(notificationOrderInitialized)
	post(notificationOrderCall)

	require.Equal(t, notificationOrderCount, countNotificationsBeforeResponse(t, next),
		"every notification the handler sent before returning must be queued before its response")
}

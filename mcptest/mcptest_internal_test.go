package mcptest

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The server error logger writes to logBuffer from the server goroutine
// while the client transport exposes the same buffer as its stderr
// reader, so concurrent reads and writes must be safe.
func TestLogBufferConcurrentReadWrite(t *testing.T) {
	srv := NewUnstartedServer(t)
	defer srv.Close()

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 200 {
				_, _ = srv.logBuffer.Write([]byte("log line\n"))
			}
		})
		wg.Go(func() {
			buf := make([]byte, 64)
			for range 200 {
				// EOF just means the buffer was momentarily empty.
				_, _ = srv.logBuffer.Read(buf)
			}
		})
	}
	wg.Wait()
}

func TestCloseReleasesBlockedStart(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})

	srv := NewUnstartedServer(t)
	// Registered after the server's own cleanup, so it runs first.
	t.Cleanup(func() { close(release) })
	srv.errorf = func(string, ...any) {}
	srv.closeTimeout = 50 * time.Millisecond
	srv.AddServerOptions(func(*server.MCPServer) {
		close(entered)
		<-release
	})

	started := make(chan error, 1)
	go func() { started <- srv.Start(t.Context()) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the server option was not called")
	}

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		srv.Close()
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close kept waiting for a Start that is blocked")
	}
	require.Error(t, <-started)
}

// A Close that arrives before Start has set abortStart must still stop it.
func TestCloseStopsStartThatHasNotBegun(t *testing.T) {
	release := make(chan struct{})
	srv := NewUnstartedServer(t)
	t.Cleanup(func() { close(release) })
	srv.errorf = func(string, ...any) {}
	srv.closeTimeout = 50 * time.Millisecond
	srv.AddServerOptions(func(*server.MCPServer) { <-release })

	// Holding lifecycleMu keeps Start ahead of its state check while Close
	// reads abortStart.
	srv.lifecycleMu.Lock()
	started := make(chan error, 1)
	go func() { started <- srv.Start(t.Context()) }()
	time.Sleep(20 * time.Millisecond)
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		srv.Close()
	}()
	closing := assert.Eventually(t, func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		return srv.closing
	}, 5*time.Second, time.Millisecond)
	srv.lifecycleMu.Unlock()
	require.True(t, closing, "Close did not record that it was called")

	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close kept waiting for a Start it could have stopped")
	}
	require.ErrorIs(t, <-started, ErrServerClosed)
}

func TestCloseReportsHandlerThatIgnoresItsContext(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	srv := NewUnstartedServer(t)
	srv.AddTool(mcp.NewTool("stuck"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		close(entered)
		<-release
		return mcp.NewToolResultText("done"), nil
	})
	var reported []string
	srv.errorf = func(format string, args ...any) {
		reported = append(reported, fmt.Sprintf(format, args...))
	}
	srv.closeTimeout = 50 * time.Millisecond
	require.NoError(t, srv.Start(t.Context()))

	c := srv.Client()
	go func() {
		var req mcp.CallToolRequest
		req.Params.Name = "stuck"
		_, _ = c.CallTool(t.Context(), req)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler was not called")
	}

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		srv.Close()
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close kept waiting for a handler that ignores its context")
	}

	require.Len(t, reported, 1)
	require.Contains(t, reported[0], t.Name())
	require.Contains(t, reported[0], "did not stop within 50ms of Close")
}

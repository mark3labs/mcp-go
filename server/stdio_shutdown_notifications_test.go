package server

import (
	"context"
	"io"
	"log"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

type blockingNotificationWriter struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (w *blockingNotificationWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.entered) })
	<-w.release
	return len(p), nil
}

// TestStdioServerListenWaitsForNotificationHandler verifies that Listen does
// not return while a notification is still being written to stdout.
func TestStdioServerListenWaitsForNotificationHandler(t *testing.T) {
	mcpServer := NewMCPServer("test", "1.0.0")
	stdioServer := NewStdioServer(mcpServer)
	stdioServer.SetErrorLogger(log.New(io.Discard, "", 0))

	ready := make(chan ClientSession, 1)
	stdioServer.SetContextFunc(func(ctx context.Context) context.Context {
		ready <- ClientSessionFromContext(ctx)
		return ctx
	})

	reader, input := io.Pipe()
	t.Cleanup(func() {
		_ = reader.Close()
		_ = input.Close()
	})

	output := &blockingNotificationWriter{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	releaseOnce := sync.Once{}
	releaseWriter := func() { releaseOnce.Do(func() { close(output.release) }) }
	t.Cleanup(releaseWriter)

	listenDone := make(chan error, 1)
	go func() {
		listenDone <- stdioServer.Listen(t.Context(), reader, output)
	}()

	var session ClientSession
	select {
	case session = <-ready:
		require.NotNil(t, session)
	case <-time.After(2 * time.Second):
		t.Fatal("Listen did not start")
	}

	session.NotificationChannel() <- mcp.JSONRPCNotification{
		JSONRPC: mcp.JSONRPC_VERSION,
		Notification: mcp.Notification{
			Method: "notifications/message",
		},
	}

	select {
	case <-output.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("notification handler did not begin writing to stdout")
	}

	// Trigger graceful shutdown while handleNotifications is mid-write.
	require.NoError(t, input.Close())

	select {
	case err := <-listenDone:
		releaseWriter()
		t.Fatalf("Listen returned (%v) while handleNotifications was still writing to stdout", err)
	case <-time.After(50 * time.Millisecond):
	}

	releaseWriter()

	select {
	case err := <-listenDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Listen did not return after stdout write completed")
	}
}

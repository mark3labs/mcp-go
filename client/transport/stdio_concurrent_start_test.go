package transport

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// gatedStdio returns a Stdio transport whose CommandFunc blocks until
// release is closed, so a test can hold the first Start inside
// spawnCommand while issuing a concurrent second Start.
func gatedStdio(t *testing.T) (stdio *Stdio, entered <-chan struct{}, release chan struct{}) {
	t.Helper()
	mockServerPath := filepath.Join(t.TempDir(), "mockstdio_server.exe")
	require.NoError(t, compileTestServer(mockServerPath))

	enteredCh := make(chan struct{}, 1)
	release = make(chan struct{})
	cmdFunc := func(ctx context.Context, command string, env []string, args []string) (*exec.Cmd, error) {
		enteredCh <- struct{}{}
		<-release
		cmd := exec.CommandContext(ctx, command, args...)
		cmd.Env = append(os.Environ(), env...)
		return cmd, nil
	}
	return NewStdioWithOptions(mockServerPath, nil, nil, WithCommandFunc(cmdFunc)), enteredCh, release
}

// TestStdio_ConcurrentStartBlocksUntilSpawned verifies that a Start issued
// while another Start is still spawning the subprocess waits for it instead
// of returning nil before the transport is usable.
func TestStdio_ConcurrentStartBlocksUntilSpawned(t *testing.T) {
	stdio, entered, release := gatedStdio(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	firstErr := make(chan error, 1)
	go func() { firstErr <- stdio.Start(ctx) }()
	<-entered // first Start is now blocked inside spawnCommand

	secondErr := make(chan error, 1)
	go func() { secondErr <- stdio.Start(ctx) }()

	select {
	case err := <-secondErr:
		t.Fatalf("second Start returned (%v) while first Start was still spawning", err)
	case <-time.After(300 * time.Millisecond):
	}

	close(release)
	require.NoError(t, <-firstErr)
	require.NoError(t, <-secondErr)
	defer stdio.Close()

	// The transport must be usable immediately after the second Start.
	_, err := stdio.SendRequest(ctx, JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(1)),
		Method:  "ping",
	})
	require.NoError(t, err)
}

// TestStdio_ConcurrentStartContextCancel verifies that a Start waiting on a
// concurrent Start honors its own context cancellation.
func TestStdio_ConcurrentStartContextCancel(t *testing.T) {
	stdio, entered, release := gatedStdio(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	firstErr := make(chan error, 1)
	go func() { firstErr <- stdio.Start(ctx) }()
	<-entered

	waitCtx, waitCancel := context.WithCancel(t.Context())
	secondErr := make(chan error, 1)
	go func() { secondErr <- stdio.Start(waitCtx) }()

	// Give the second Start a chance to reach the wait, then cancel it.
	time.Sleep(100 * time.Millisecond)
	waitCancel()

	select {
	case err := <-secondErr:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("second Start did not return after context cancellation")
	}
	require.False(t, errors.Is(ctx.Err(), context.Canceled))

	close(release)
	require.NoError(t, <-firstErr)
	defer stdio.Close()
}

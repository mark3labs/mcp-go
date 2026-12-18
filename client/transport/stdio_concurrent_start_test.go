package transport

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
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
	return gatedStdioCommand(t, mockServerPath, nil)
}

// gatedStdioCommand is gatedStdio with an explicit command, for tests that
// never send a request and so do not need the compiled mock server (each
// compileTestServer call builds with a fresh cache, which is expensive).
func gatedStdioCommand(t *testing.T, command string, args []string) (stdio *Stdio, entered <-chan struct{}, release chan struct{}) {
	t.Helper()

	enteredCh := make(chan struct{}, 1)
	release = make(chan struct{})
	cmdFunc := func(ctx context.Context, command string, env []string, args []string) (*exec.Cmd, error) {
		enteredCh <- struct{}{}
		<-release
		cmd := exec.CommandContext(ctx, command, args...)
		cmd.Env = append(os.Environ(), env...)
		return cmd, nil
	}
	return NewStdioWithOptions(command, nil, args, WithCommandFunc(cmdFunc)), enteredCh, release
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
	// No request is sent, so any command that can be spawned works. Use
	// the test binary with no tests selected so it exits immediately;
	// without the filter it would recursively run the whole suite.
	stdio, entered, release := gatedStdioCommand(t, os.Args[0], []string{"-test.run=^$"})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	firstErr := make(chan error, 1)
	go func() { firstErr <- stdio.Start(ctx) }()
	<-entered

	waitBase, waitCancel := context.WithCancel(t.Context())
	waitCtx := &waiterSignalContext{
		Context: waitBase,
		waiting: make(chan struct{}),
	}
	secondErr := make(chan error, 1)
	go func() { secondErr <- stdio.Start(waitCtx) }()

	// Wait until the second Start is actually blocked in its waiter
	// select, then cancel it: cancelling earlier would not prove the
	// waiter honors cancellation while waiting.
	select {
	case <-waitCtx.waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("waiting Start never reached the wait")
	}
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

// TestStdio_ConcurrentStartCloseWhileWaiting verifies that a Start waiting
// on a concurrent Start returns ErrTransportClosed when the transport is
// closed, instead of staying blocked until the concurrent Start's command
// factory returns.
func TestStdio_ConcurrentStartCloseWhileWaiting(t *testing.T) {
	// Close lands before the factory is released, so the command is
	// never spawned and its value does not matter.
	stdio, entered, release := gatedStdioCommand(t, "unused-command", nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	var releaseOnce sync.Once
	releaseFactory := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseFactory()

	firstErr := make(chan error, 1)
	go func() { firstErr <- stdio.Start(ctx) }()
	<-entered // first Start is now blocked inside the command factory

	// The waiter's context signals when Start evaluates ctx.Done() in
	// its waiter select, proving the second caller is blocked waiting
	// before Close lands. Without that, a second Start that only ran
	// after Close would return ErrTransportClosed from the initial
	// closed-state check and the test would pass even if the waiter
	// never selected on c.done.
	waitCtx := &waiterSignalContext{
		Context: ctx,
		waiting: make(chan struct{}),
	}
	secondErr := make(chan error, 1)
	go func() { secondErr <- stdio.Start(waitCtx) }()

	select {
	case <-waitCtx.waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("waiting Start never reached the wait")
	}
	require.NoError(t, stdio.Close())

	// The waiting Start must return before the factory is released.
	select {
	case err := <-secondErr:
		require.ErrorIs(t, err, ErrTransportClosed)
	case <-time.After(2 * time.Second):
		t.Fatal("waiting Start did not return after Close while factory was still blocked")
	}

	// Releasing the factory lets the first Start observe the closed
	// transport and fail instead of spawning the subprocess.
	releaseFactory()
	select {
	case err := <-firstErr:
		require.ErrorIs(t, err, ErrTransportClosed)
	case <-time.After(5 * time.Second):
		t.Fatal("first Start did not return after factory release")
	}
	require.NoError(t, stdio.Close())
}

// TestStdio_ConcurrentStartCancelAtCompletion verifies that a Start waiting
// on a concurrent Start returns its context error when the context is
// canceled right as the concurrent Start completes. In that window both
// the startDone channel and ctx.Done() are ready and select picks randomly,
// so Start must re-check ctx.Err() after waking on startDone instead of
// looping around and reporting success.
func TestStdio_ConcurrentStartCancelAtCompletion(t *testing.T) {
	stdio := &Stdio{
		done:      make(chan struct{}),
		starting:  true,
		startDone: make(chan struct{}),
	}
	// The waiter's context reports cancellation through Err() once
	// armed, but its Done() channel does not fire during the test, so
	// the waiter can only wake via startDone - deterministically
	// exercising the re-check, with no scheduling race between
	// completion and cancellation.
	waitCtx := &waiterSignalContext{
		Context: t.Context(),
		waiting: make(chan struct{}),
	}

	secondErr := make(chan error, 1)
	go func() { secondErr <- stdio.Start(waitCtx) }()

	select {
	case <-waitCtx.waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("waiting Start never reached the wait")
	}

	// Arm the cancellation before completing the concurrent Start, so
	// ctx.Err() is already set when the waiter wakes on startDone.
	waitCtx.err.Store(context.Canceled)
	stdio.startedMu.Lock()
	stdio.started = true
	stdio.starting = false
	close(stdio.startDone)
	stdio.startedMu.Unlock()

	select {
	case err := <-secondErr:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("waiting Start did not return")
	}
}

// waiterSignalContext signals waiting the first time Done is called,
// which happens when a waiting Start evaluates ctx.Done() in its
// waiter select, so a test can prove the waiter is blocked before
// acting. Err reports the armed err once set, and otherwise defers to
// the embedded context.
type waiterSignalContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
	err     atomic.Value // stores error
}

func (c *waiterSignalContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func (c *waiterSignalContext) Err() error {
	if err, ok := c.err.Load().(error); ok {
		return err
	}
	return c.Context.Err()
}

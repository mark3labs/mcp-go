package transport

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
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

// TestStdio_ConcurrentStartCancelAtCompletion verifies that a Start waiting
// on a concurrent Start returns its context error when the context is
// canceled right as the concurrent Start completes. In that window both
// the startDone channel and ctx.Done() are ready and select picks randomly,
// so Start must re-check ctx.Err() after waking on startDone instead of
// looping around and reporting success.
func TestStdio_ConcurrentStartCancelAtCompletion(t *testing.T) {
	// Pin to one P so the waiter cannot wake on ctx.Done() on another
	// core before startDone is also closed; both cases must be ready
	// when it runs for the select race to be exercised.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	// Repeated because the pre-fix failure depends on which ready select
	// case wins; post-fix every iteration must return context.Canceled.
	for i := range 50 {
		stdio := &Stdio{
			done:      make(chan struct{}),
			starting:  true,
			startDone: make(chan struct{}),
		}
		baseCtx, waitCancel := context.WithCancel(t.Context())
		// Start evaluates ctx.Done() only when entering the wait
		// select, so this signals the waiter is about to block there
		// (with one P it blocks before this goroutine resumes).
		waiting := make(chan struct{})
		waitCtx := &doneSignalContext{Context: baseCtx, waiting: waiting}

		secondErr := make(chan error, 1)
		go func() { secondErr <- stdio.Start(waitCtx) }()

		select {
		case <-waiting:
		case <-time.After(5 * time.Second):
			t.Fatalf("iteration %d: waiting Start never reached the wait", i)
		}

		// Complete the concurrent Start and cancel the waiter in the
		// same instant, so both select cases are ready when it wakes.
		// startDone closes first because a blocked select returns the
		// case that woke it; closing ctx.Done() first would let the
		// waiter return via that case and never exercise the race.
		stdio.startedMu.Lock()
		stdio.started = true
		stdio.starting = false
		close(stdio.startDone)
		waitCancel()
		stdio.startedMu.Unlock()

		select {
		case err := <-secondErr:
			require.ErrorIs(t, err, context.Canceled, "iteration %d", i)
		case <-time.After(5 * time.Second):
			t.Fatalf("iteration %d: waiting Start did not return", i)
		}
	}
}

// doneSignalContext closes waiting the first time Done is called.
type doneSignalContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *doneSignalContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

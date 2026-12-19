package mcptest_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/mcptest"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
)

func TestServerStartAfterCloseReturnsError(t *testing.T) {
	t.Run("never started", func(t *testing.T) {
		srv := mcptest.NewUnstartedServer(t)
		srv.Close()

		require.ErrorContains(t, srv.Start(t.Context()), "closed")
		require.Nil(t, srv.Client())
	})

	t.Run("started and closed", func(t *testing.T) {
		srv, err := mcptest.NewServer(t)
		require.NoError(t, err)
		srv.Close()

		require.ErrorContains(t, srv.Start(t.Context()), "closed")
		require.Nil(t, srv.Client())
	})

	t.Run("start failed", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		srv := mcptest.NewUnstartedServer(t)
		require.Error(t, srv.Start(ctx))

		require.ErrorContains(t, srv.Start(t.Context()), "closed")
		require.Nil(t, srv.Client())
	})
}

func TestServerSecondStartLeavesFirstRunning(t *testing.T) {
	srv, err := mcptest.NewServer(t, server.ServerTool{
		Tool:    mcp.NewTool("hello"),
		Handler: helloWorldHandler,
	})
	require.NoError(t, err)
	defer srv.Close()
	first := srv.Client()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	require.ErrorContains(t, srv.Start(ctx), "already started")

	require.Same(t, first, srv.Client())
	tools, err := first.ListTools(t.Context(), mcp.ListToolsRequest{})
	require.NoError(t, err)
	require.Len(t, tools.Tools, 1)
}

func TestServerConcurrentStartStartsOnce(t *testing.T) {
	srv := mcptest.NewUnstartedServer(t)
	defer srv.Close()

	const starters = 4
	errs := make(chan error, starters)
	var wg sync.WaitGroup
	for range starters {
		wg.Go(func() { errs <- srv.Start(t.Context()) })
	}
	wg.Wait()
	close(errs)

	var started int
	for err := range errs {
		if err == nil {
			started++
			continue
		}
		require.ErrorContains(t, err, "already started")
	}
	require.Equal(t, 1, started)

	_, err := srv.Client().ListTools(t.Context(), mcp.ListToolsRequest{})
	require.NoError(t, err)
}

func TestServerCloseDuringStart(t *testing.T) {
	for range 50 {
		srv := mcptest.NewUnstartedServer(t)
		var wg sync.WaitGroup
		wg.Go(func() { _ = srv.Start(t.Context()) })
		wg.Go(srv.Close)
		wg.Wait()

		srv.Close()
		require.ErrorContains(t, srv.Start(t.Context()), "closed")
	}
}

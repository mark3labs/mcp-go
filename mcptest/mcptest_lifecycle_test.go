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

		require.ErrorIs(t, srv.Start(t.Context()), mcptest.ErrServerClosed)
		require.Nil(t, srv.Client())
	})

	t.Run("started and closed", func(t *testing.T) {
		srv, err := mcptest.NewServer(t)
		require.NoError(t, err)
		srv.Close()

		require.ErrorIs(t, srv.Start(t.Context()), mcptest.ErrServerClosed)
		require.Nil(t, srv.Client())
	})

	t.Run("start failed", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		srv := mcptest.NewUnstartedServer(t)
		require.Error(t, srv.Start(ctx))

		require.ErrorIs(t, srv.Start(t.Context()), mcptest.ErrServerClosed)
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
	require.ErrorIs(t, srv.Start(ctx), mcptest.ErrServerStarted)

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
		require.ErrorIs(t, err, mcptest.ErrServerStarted)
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
		require.ErrorIs(t, srv.Start(t.Context()), mcptest.ErrServerClosed)
	}
}

func TestServerConfigurationAfterStartOrClosePanics(t *testing.T) {
	methods := []struct {
		name string
		call func(*mcptest.Server)
	}{
		{"AddTools", func(s *mcptest.Server) { s.AddTools(server.ServerTool{Tool: mcp.NewTool("late")}) }},
		{"AddTool", func(s *mcptest.Server) { s.AddTool(mcp.NewTool("late"), helloWorldHandler) }},
		{"AddPrompt", func(s *mcptest.Server) { s.AddPrompt(mcp.NewPrompt("late"), nil) }},
		{"AddPrompts", func(s *mcptest.Server) { s.AddPrompts(server.ServerPrompt{Prompt: mcp.NewPrompt("late")}) }},
		{"AddResource", func(s *mcptest.Server) { s.AddResource(mcp.NewResource("test://late", "late"), nil) }},
		{"AddResources", func(s *mcptest.Server) {
			s.AddResources(server.ServerResource{Resource: mcp.NewResource("test://late", "late")})
		}},
		{"AddResourceTemplate", func(s *mcptest.Server) {
			s.AddResourceTemplate(mcp.NewResourceTemplate("test://late/{id}", "late"), nil)
		}},
		{"AddResourceTemplates", func(s *mcptest.Server) {
			s.AddResourceTemplates(server.ServerResourceTemplate{Template: mcp.NewResourceTemplate("test://late/{id}", "late")})
		}},
		{"AddServerOptions", func(s *mcptest.Server) { s.AddServerOptions(server.WithRecovery()) }},
		{"SetClientInfo", func(s *mcptest.Server) { s.SetClientInfo(mcp.Implementation{Name: "late"}) }},
		{"SetSamplingHandler", func(s *mcptest.Server) { s.SetSamplingHandler(nil) }},
		{"SetElicitationHandler", func(s *mcptest.Server) { s.SetElicitationHandler(nil) }},
		{"SetRootsHandler", func(s *mcptest.Server) { s.SetRootsHandler(nil) }},
	}
	states := []struct {
		name    string
		prepare func(*testing.T, *mcptest.Server)
	}{
		{"Start", func(t *testing.T, s *mcptest.Server) { require.NoError(t, s.Start(t.Context())) }},
		{"Close", func(_ *testing.T, s *mcptest.Server) { s.Close() }},
	}

	for _, state := range states {
		for _, method := range methods {
			t.Run(method.name+" after "+state.name, func(t *testing.T) {
				srv := mcptest.NewUnstartedServer(t)
				state.prepare(t, srv)

				want := "mcptest: " + method.name + " called after " + state.name + "; configure the server before starting it"
				require.PanicsWithValue(t, want, func() { method.call(srv) })
			})
		}
	}
}

func TestServerOptionMayCallConfiguration(t *testing.T) {
	srv := mcptest.NewUnstartedServer(t)
	var recovered any
	srv.AddServerOptions(func(*server.MCPServer) {
		defer func() { recovered = recover() }()
		srv.AddTool(mcp.NewTool("late"), helloWorldHandler)
	})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, srv.Start(ctx))

	require.Equal(t, "mcptest: AddTool called after Start; configure the server before starting it", recovered)
	srv.Close()
}

func TestServerIsClosedWhenItsTestEnds(t *testing.T) {
	var started, unstarted *mcptest.Server
	t.Run("subtest that does not call Close", func(t *testing.T) {
		var err error
		started, err = mcptest.NewServer(t)
		require.NoError(t, err)
		unstarted = mcptest.NewUnstartedServer(t)
	})

	require.Nil(t, started.Client(), "the server was still running after its test ended")
	require.ErrorIs(t, started.Start(t.Context()), mcptest.ErrServerClosed)
	require.ErrorIs(t, unstarted.Start(t.Context()), mcptest.ErrServerClosed)
}

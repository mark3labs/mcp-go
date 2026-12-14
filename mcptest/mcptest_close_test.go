package mcptest_test

import (
	"context"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/mcptest"
	"github.com/stretchr/testify/require"
)

func TestServerCloseIsIdempotent(t *testing.T) {
	srv, err := mcptest.NewServer(t)
	require.NoError(t, err)

	srv.Close()
	require.NotPanics(t, srv.Close)
}

func TestUnstartedServerCloseIsIdempotent(t *testing.T) {
	srv := mcptest.NewUnstartedServer(t)

	srv.Close()
	require.NotPanics(t, srv.Close)
}

func TestServerCloseConcurrent(t *testing.T) {
	srv, err := mcptest.NewServer(t)
	require.NoError(t, err)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			srv.Close()
		}()
	}
	wg.Wait()
}

func TestServerStartFailureCleansUp(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	srv := mcptest.NewUnstartedServer(t)
	err := srv.Start(ctx)
	require.Error(t, err)
	require.Nil(t, srv.Client(), "failed Start should not leave a live client behind")
	require.NotPanics(t, srv.Close)
	require.NotPanics(t, srv.Close)
}

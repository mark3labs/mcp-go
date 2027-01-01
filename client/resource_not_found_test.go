package client

import (
	"net/http/httptest"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
)

// Protocol version 2026-07-28 changed the code for a missing resource. Callers
// recognize the error the same way in both revisions.
func TestReadResource_NotFound(t *testing.T) {
	srv := server.NewMCPServer("test", "1.0.0", server.WithResourceCapabilities(false, false))
	httpServer := httptest.NewServer(server.NewStreamableHTTPServer(srv))
	t.Cleanup(httpServer.Close)

	for _, version := range []string{mcp.LATEST_LEGACY_PROTOCOL_VERSION, mcp.LATEST_PROTOCOL_VERSION} {
		t.Run(version, func(t *testing.T) {
			c, err := NewStreamableHttpClient(httpServer.URL)
			require.NoError(t, err)
			t.Cleanup(func() { _ = c.Close() })
			require.NoError(t, c.Start(t.Context()))

			init := mcp.InitializeRequest{}
			init.Params.ProtocolVersion = version
			result, err := c.Initialize(t.Context(), init)
			require.NoError(t, err)
			require.Equal(t, version, result.ProtocolVersion)

			_, err = c.ReadResource(t.Context(), mcp.ReadResourceRequest{
				Params: mcp.ReadResourceParams{URI: "test://missing"},
			})
			require.ErrorIs(t, err, mcp.ErrResourceNotFound)
		})
	}
}

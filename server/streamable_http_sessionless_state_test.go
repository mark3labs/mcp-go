package server_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func postAsClient(t *testing.T, url, client, body string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("X-Client", client)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(out)
}

// Without a session ID, each request is a session of its own, so one client's
// log level must not change what another client receives.
func TestStreamableHTTP_StatelessLogLevelIsNotShared(t *testing.T) {
	mcpServer := server.NewMCPServer("test", "1.0", server.WithLogging())
	mcpServer.AddTool(mcp.NewTool("work"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		for _, level := range []mcp.LoggingLevel{mcp.LoggingLevelDebug, mcp.LoggingLevelError} {
			if err := mcpServer.SendLogMessageToClient(ctx, mcp.NewLoggingMessageNotification(level, "work", "detail")); err != nil {
				return nil, err
			}
		}
		return mcp.NewToolResultText("done"), nil
	})
	const call = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"work"}}`

	for _, level := range []string{"debug", "emergency"} {
		t.Run(level, func(t *testing.T) {
			ts := httptest.NewServer(server.NewStreamableHTTPServer(mcpServer, server.WithStateLess(true)))
			defer ts.Close()

			before := postAsClient(t, ts.URL, "B", call)
			require.Contains(t, before, "detail")
			set := postAsClient(t, ts.URL, "A", `{"jsonrpc":"2.0","id":1,"method":"logging/setLevel","params":{"level":"`+level+`"}}`)
			require.Contains(t, set, `"result"`)
			assert.Equal(t, before, postAsClient(t, ts.URL, "B", call))
		})
	}
}

// The same holds for the tools, resources and resource templates of a session.
func TestStreamableHTTP_StatelessSessionFeaturesAreNotShared(t *testing.T) {
	mcpServer := server.NewMCPServer("test", "1.0", server.WithToolCapabilities(true), server.WithResourceCapabilities(false, true))
	ts := httptest.NewServer(server.NewStreamableHTTPServer(mcpServer,
		server.WithStateLess(true),
		server.WithHTTPContextFunc(func(ctx context.Context, r *http.Request) context.Context {
			if r.Header.Get("X-Client") == "A" {
				session := server.ClientSessionFromContext(ctx)
				session.(server.SessionWithTools).SetSessionTools(map[string]server.ServerTool{
					"only-for-a": {Tool: mcp.NewTool("only-for-a")},
				})
				session.(server.SessionWithResources).SetSessionResources(map[string]server.ServerResource{
					"test://only-for-a": {Resource: mcp.NewResource("test://only-for-a", "only-for-a")},
				})
				session.(server.SessionWithResourceTemplates).SetSessionResourceTemplates(map[string]server.ServerResourceTemplate{
					"test://only-for-a/{id}": {Template: mcp.NewResourceTemplate("test://only-for-a/{id}", "only-for-a")},
				})
			}
			return ctx
		})))
	defer ts.Close()

	for _, method := range []string{"tools/list", "resources/list", "resources/templates/list"} {
		t.Run(method, func(t *testing.T) {
			list := `{"jsonrpc":"2.0","id":1,"method":"` + method + `"}`
			require.Contains(t, postAsClient(t, ts.URL, "A", list), "only-for-a")
			b := postAsClient(t, ts.URL, "B", list)
			require.Contains(t, b, `"result"`)
			assert.NotContains(t, b, "only-for-a")
		})
	}
}

package server

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

func BenchmarkListToolsPage(b *testing.B) {
	for _, count := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprintf("tools=%d", count), func(b *testing.B) {
			s := NewMCPServer("test", "1", WithPaginationLimit(25))
			tools := make([]ServerTool, count)
			for i := range tools {
				tools[i].Tool = mcp.NewTool(fmt.Sprintf("tool-%05d", i))
			}
			s.AddTools(tools...)
			ctx := s.WithContext(b.Context(), &sessionTestClientWithTools{sessionTools: map[string]ServerTool{}})
			var req mcp.ListToolsRequest
			req.Params.Cursor = encodePageCursor(&tools[count/2].Tool)
			b.ReportAllocs()
			for b.Loop() {
				page, err := s.handleListTools(ctx, 1, req)
				if err != nil || len(page.Tools) != 25 {
					b.Fatal("expected a full page", err)
				}
			}
		})
	}
}

func TestToolPagesFollowRegistryChanges(t *testing.T) {
	s := NewMCPServer("test", "1", WithPaginationLimit(1))
	var req mcp.ListToolsRequest
	page := func() *mcp.ListToolsResult {
		result, err := s.handleListTools(t.Context(), 1, req)
		require.Nil(t, err)
		return result
	}
	require.Equal(t, []mcp.Tool{}, page().Tools)
	s.AddTool(mcp.NewTool("a"), nil)
	s.AddTool(mcp.NewTool("d"), nil)
	first := page()
	require.Equal(t, "a", first.Tools[0].Name)
	require.NotEmpty(t, first.NextCursor)
	first.Tools[0].Name = "mutated"
	require.Equal(t, "a", page().Tools[0].Name)

	req.Params.Cursor = first.NextCursor
	s.AddTaskTool(mcp.NewTool("c"), nil)
	require.Equal(t, "c", page().Tools[0].Name)
	s.AddTool(mcp.NewTool("b"), nil)
	require.Equal(t, "b", page().Tools[0].Name)
	s.AddTool(mcp.NewTool("b", mcp.WithDescription("updated")), nil)
	require.Equal(t, "updated", page().Tools[0].Description)
	s.DeleteTools("b")
	require.Equal(t, "c", page().Tools[0].Name)
	s.SetTools(ServerTool{Tool: mcp.NewTool("b")})
	second := page()
	require.Equal(t, "b", second.Tools[0].Name)
	req.Params.Cursor = second.NextCursor
	last := page()
	require.Equal(t, "c", last.Tools[0].Name)
	require.Empty(t, last.NextCursor)
}

func TestDeleteToolsRemovesTaskTools(t *testing.T) {
	s := NewMCPServer("test", "1", WithPaginationLimit(1))
	s.AddTaskTool(mcp.NewTool("export", mcp.WithTaskSupport(mcp.TaskSupportRequired)), nil)
	s.AddTool(mcp.NewTool("read"), nil)
	ctx := t.Context()
	first, err := s.handleListTools(ctx, 1, mcp.ListToolsRequest{})
	require.Nil(t, err)
	require.Equal(t, "export", first.Tools[0].Name)
	require.NotEmpty(t, first.NextCursor)

	notifications := make(chan mcp.JSONRPCNotification, 2)
	require.NoError(t, s.RegisterSession(ctx, fakeSess{sessionID: "test", notifyChan: notifications}))
	s.DeleteTools("export")
	s.DeleteTools("export")

	page, err := s.handleListTools(ctx, 2, mcp.ListToolsRequest{})
	require.Nil(t, err)
	require.Len(t, page.Tools, 1)
	require.Equal(t, "read", page.Tools[0].Name)
	require.Empty(t, page.NextCursor)
	require.NotContains(t, s.toolHeaderBindings, "export")
	require.Len(t, notifications, 1)
	require.Equal(t, mcp.MethodNotificationToolsListChanged, (<-notifications).Method)

	s.AddTool(mcp.NewTool("export"), nil)
	require.NotNil(t, s.GetTool("export"))
}

func TestToolPagesWithSessionOverridesAndFilters(t *testing.T) {
	s := NewMCPServer("test", "1", WithPaginationLimit(1))
	s.AddTool(mcp.NewTool("a"), nil)
	s.AddTool(mcp.NewTool("c"), nil)
	var req mcp.ListToolsRequest
	first, err := s.handleListTools(t.Context(), 1, req)
	require.Nil(t, err)
	require.Equal(t, "a", first.Tools[0].Name)
	session := &sessionTestClientWithTools{sessionTools: map[string]ServerTool{
		"a": {Tool: mcp.NewTool("a", mcp.WithDescription("override"))},
		"b": {Tool: mcp.NewTool("b")},
	}}
	ctx := s.WithContext(t.Context(), session)
	local, err := s.handleListTools(ctx, 1, req)
	require.Nil(t, err)
	require.Equal(t, "override", local.Tools[0].Description)
	req.Params.Cursor = local.NextCursor
	local, err = s.handleListTools(ctx, 1, req)
	require.Nil(t, err)
	require.Equal(t, "b", local.Tools[0].Name)
	global, err := s.handleListTools(t.Context(), 1, req)
	require.Nil(t, err)
	require.Equal(t, "c", global.Tools[0].Name)

	WithToolFilter(func(_ context.Context, tools []mcp.Tool) []mcp.Tool {
		require.Len(t, tools, 2)
		return tools[1:]
	})(s)
	req.Params.Cursor = ""
	filtered, err := s.handleListTools(t.Context(), 1, req)
	require.Nil(t, err)
	require.Equal(t, "c", filtered.Tools[0].Name)
	require.Empty(t, filtered.NextCursor)
}

func TestToolPagesConcurrentReplacement(t *testing.T) {
	s := NewMCPServer("test", "1", WithPaginationLimit(1))
	a, b := ServerTool{Tool: mcp.NewTool("a")}, ServerTool{Tool: mcp.NewTool("b")}
	s.SetTools(a)
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			s.SetTools(b)
			s.SetTools(a)
		}
	})
	defer wg.Wait()
	for range 100 {
		page, err := s.handleListTools(t.Context(), 1, mcp.ListToolsRequest{})
		require.Nil(t, err)
		require.Len(t, page.Tools, 1)
		require.Contains(t, []string{"a", "b"}, page.Tools[0].Name)
	}
}

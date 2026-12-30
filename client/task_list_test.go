package client

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClient_ListTasksFollowsPagination(t *testing.T) {
	mcpServer := server.NewMCPServer(
		"test-server",
		"1.0.0",
		server.WithTaskCapabilities(true, true, true),
		server.WithPaginationLimit(2),
	)
	mcpServer.AddTool(
		mcp.NewTool("noop", mcp.WithTaskSupport(mcp.TaskSupportRequired)),
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok"), nil
		},
	)

	c, err := NewInProcessClient(mcpServer)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.Start(t.Context()))

	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcp.ProtocolVersion20251125
	initReq.Params.ClientInfo = mcp.Implementation{Name: "test-client", Version: "1.0.0"}
	_, err = c.Initialize(t.Context(), initReq)
	require.NoError(t, err)

	ttl := int64(60000)
	var wantIDs []string
	for i := range 4 {
		created, err := c.CallTool(t.Context(), mcp.CallToolRequest{
			Params: mcp.CallToolParams{Name: "noop", Task: &mcp.TaskParams{TTL: &ttl}},
		})
		require.NoErrorf(t, err, "task %d", i)
		require.NotNil(t, created.Task)
		require.NotEmpty(t, created.Task.TaskId)
		assert.Equal(t, &ttl, created.Task.TTL)
		wantIDs = append(wantIDs, created.Task.TaskId)
	}

	page, err := c.ListTasksByPage(t.Context(), mcp.ListTasksRequest{})
	require.NoError(t, err)
	assert.Len(t, page.Tasks, 2)
	assert.NotEmpty(t, page.NextCursor)

	listed, err := c.ListTasks(t.Context(), mcp.ListTasksRequest{})
	require.NoError(t, err)
	assert.Empty(t, listed.NextCursor)

	var gotIDs []string
	for _, task := range listed.Tasks {
		gotIDs = append(gotIDs, task.TaskId)
	}
	assert.ElementsMatch(t, wantIDs, gotIDs)

	// A second call starts from the caller's cursor, which is still empty.
	again, err := c.ListTasks(t.Context(), mcp.ListTasksRequest{})
	require.NoError(t, err)
	assert.Len(t, again.Tasks, len(wantIDs))
}

func TestCallToolRejectsUnrequestedTask(t *testing.T) {
	tr := &staticResultTransport{method: "tools/call", body: `{"task":{"taskId":"job-1","status":"working"}}`}
	c := NewClient(tr, WithSession())
	_, err := c.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "noop"}})
	require.ErrorContains(t, err, "unexpected task")
}

func TestClient_ListTasksRejectsRepeatedCursor(t *testing.T) {
	tests := []struct {
		name      string
		pages     []mcp.ListTasksResult
		wantCalls int
	}{
		{
			name: "same cursor returned again",
			pages: []mcp.ListTasksResult{
				{Tasks: []mcp.Task{{TaskId: "t1"}}, PaginatedResult: mcp.PaginatedResult{NextCursor: "page-2"}},
				{Tasks: []mcp.Task{{TaskId: "t2"}}, PaginatedResult: mcp.PaginatedResult{NextCursor: "page-2"}},
			},
			wantCalls: 2,
		},
		{
			name: "cursor cycles back to an earlier page",
			pages: []mcp.ListTasksResult{
				{Tasks: []mcp.Task{{TaskId: "t1"}}, PaginatedResult: mcp.PaginatedResult{NextCursor: "page-2"}},
				{Tasks: []mcp.Task{{TaskId: "t2"}}, PaginatedResult: mcp.PaginatedResult{NextCursor: "page-3"}},
				{Tasks: []mcp.Task{{TaskId: "t3"}}, PaginatedResult: mcp.PaginatedResult{NextCursor: "page-2"}},
			},
			wantCalls: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := newListTasksPageTransport(tt.pages)
			c := NewClient(tr, WithSession())

			_, err := c.ListTasks(t.Context(), mcp.ListTasksRequest{})
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrRepeatedTaskListCursor)
			assert.Equal(t, tt.wantCalls, tr.callCount())
		})
	}
}

type listTasksPageTransport struct {
	mu      sync.Mutex
	pages   []mcp.ListTasksResult
	calls   int
	cursors []mcp.Cursor
}

func newListTasksPageTransport(pages []mcp.ListTasksResult) *listTasksPageTransport {
	return &listTasksPageTransport{pages: pages}
}

func (t *listTasksPageTransport) Start(context.Context) error { return nil }

func (t *listTasksPageTransport) SendRequest(
	_ context.Context,
	request transport.JSONRPCRequest,
) (*transport.JSONRPCResponse, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if request.Method != string(mcp.MethodTasksList) {
		return nil, errors.New("unexpected request method")
	}
	if t.calls >= len(t.pages) {
		return nil, errors.New("no scripted tasks/list page")
	}
	params, ok := request.Params.(mcp.PaginatedParams)
	if !ok {
		return nil, errors.New("unexpected tasks/list params")
	}
	t.cursors = append(t.cursors, params.Cursor)
	page := t.pages[t.calls]
	t.calls++
	raw, err := json.Marshal(page)
	if err != nil {
		return nil, err
	}
	return &transport.JSONRPCResponse{Result: raw}, nil
}

func (t *listTasksPageTransport) SendNotification(context.Context, mcp.JSONRPCNotification) error {
	return nil
}

func (t *listTasksPageTransport) SetNotificationHandler(func(mcp.JSONRPCNotification)) {}
func (t *listTasksPageTransport) Close() error                                         { return nil }
func (t *listTasksPageTransport) GetSessionId() string                                 { return "" }

func (t *listTasksPageTransport) callCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.calls
}

func TestIterTasksReadsAllPages(t *testing.T) {
	pages := []mcp.ListTasksResult{
		{PaginatedResult: mcp.PaginatedResult{NextCursor: "middle"}},
		{Tasks: []mcp.Task{{TaskId: "one"}, {TaskId: "two"}}, PaginatedResult: mcp.PaginatedResult{NextCursor: "last"}},
		{Tasks: []mcp.Task{{TaskId: "three"}}},
	}
	tests := []struct {
		name  string
		start mcp.Cursor
	}{
		{name: "from beginning"},
		{name: "from supplied cursor", start: "resume"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := newListTasksPageTransport(pages)
			c := NewClient(tr, WithSession())
			request := mcp.ListTasksRequest{}
			request.Params.Cursor = tt.start
			var ids []string
			for task, err := range c.IterTasks(t.Context(), request) {
				require.NoError(t, err)
				ids = append(ids, task.TaskId)
			}
			assert.Equal(t, []string{"one", "two", "three"}, ids)
			assert.Equal(t, []mcp.Cursor{tt.start, "middle", "last"}, tr.cursors)
		})
	}
}

func TestIterTasksStopsBeforeFetchingNextPage(t *testing.T) {
	pages := []mcp.ListTasksResult{
		{Tasks: []mcp.Task{{TaskId: "first"}}, PaginatedResult: mcp.PaginatedResult{NextCursor: "next"}},
		{Tasks: []mcp.Task{{TaskId: "second"}}},
	}
	tr := newListTasksPageTransport(pages)
	c := NewClient(tr, WithSession())
	for task, err := range c.IterTasks(t.Context(), mcp.ListTasksRequest{}) {
		require.NoError(t, err)
		assert.Equal(t, "first", task.TaskId)
		break
	}
	assert.Equal(t, 1, tr.callCount())
}

func TestIterTasksReportsRepeatedCursor(t *testing.T) {
	page := mcp.ListTasksResult{PaginatedResult: mcp.PaginatedResult{NextCursor: "again"}}
	tr := newListTasksPageTransport([]mcp.ListTasksResult{page, page})
	c := NewClient(tr, WithSession())
	var got error
	for _, err := range c.IterTasks(t.Context(), mcp.ListTasksRequest{}) {
		got = err
	}
	assert.ErrorIs(t, got, ErrRepeatedTaskListCursor)
	assert.Equal(t, 2, tr.callCount())
}

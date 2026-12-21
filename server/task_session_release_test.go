package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

// TestUnregisterSessionReleasesTasks checks that the tasks of an ended session
// are dropped once they are terminal, and that every other task is kept.
func TestUnregisterSessionReleasesTasks(t *testing.T) {
	tests := []struct {
		name string
		// owner is the session that creates the task; "" is no session.
		owner string
		// finishBefore completes the task before the session ends.
		finishBefore bool
		// finishAfter, when set, ends the task after the session ended.
		finishAfter func(t *testing.T, s *MCPServer, entry *taskEntry)
		wantKept    bool
	}{
		{name: "completed task of the ended session", owner: "ended", finishBefore: true},
		{name: "running task of the ended session is kept while it runs", owner: "ended", wantKept: true},
		{
			name:  "running task of the ended session, then completed",
			owner: "ended",
			finishAfter: func(_ *testing.T, s *MCPServer, entry *taskEntry) {
				s.completeTask(entry, mcp.NewToolResultText("done"), nil)
			},
		},
		{
			name:  "running task of the ended session, then cancelled",
			owner: "ended",
			finishAfter: func(t *testing.T, s *MCPServer, entry *taskEntry) {
				require.NoError(t, s.cancelTaskEntry(context.Background(), entry, "Task cancelled by server shutdown"))
			},
		},
		{name: "task of another session", owner: "other", finishBefore: true, wantKept: true},
		{name: "sessionless task", owner: "", finishBefore: true, wantKept: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
			for _, id := range []string{"ended", "other"} {
				require.NoError(t, s.RegisterSession(t.Context(), NewInProcessSession(id, nil)))
			}
			ctx := t.Context()
			if tt.owner != "" {
				ctx = s.WithContext(ctx, NewInProcessSession(tt.owner, nil))
			}
			entry, err := s.createTask(ctx, "task", "work", nil, nil)
			require.NoError(t, err)
			if tt.finishBefore {
				s.completeTask(entry, mcp.NewToolResultText("done"), nil)
			}

			s.UnregisterSession(t.Context(), "ended")
			if tt.finishAfter != nil {
				tt.finishAfter(t, s, entry)
			}

			s.tasksMu.RLock()
			defer s.tasksMu.RUnlock()
			if tt.wantKept {
				assert.Same(t, entry, s.tasks["task"])
			} else {
				assert.Empty(t, s.tasks)
			}
		})
	}
}

// TestUnregisterSessionKeepsTaskTTL checks that a task still running when its
// session ends is still cancelled when its TTL expires.
func TestUnregisterSessionKeepsTaskTTL(t *testing.T) {
	s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
	session := NewInProcessSession("ended", nil)
	require.NoError(t, s.RegisterSession(t.Context(), session))
	entry, err := s.createTask(s.WithContext(t.Context(), session), "task", "work", nil, nil)
	require.NoError(t, err)
	cancelled := false
	s.tasksMu.Lock()
	entry.cancelFunc = func() { cancelled = true }
	s.tasksMu.Unlock()

	s.UnregisterSession(t.Context(), "ended")
	s.scheduleTaskCleanup("task", entry, 1)

	assert.True(t, cancelled, "TTL expiry must cancel the running task")
	s.tasksMu.RLock()
	defer s.tasksMu.RUnlock()
	assert.NotContains(t, s.tasks, "task")
	assert.Contains(t, s.expiredTasks, "task")
}

// TestStreamableHTTPDeleteReleasesTasks runs a task to completion in a
// Streamable HTTP session, deletes the session and checks that the server no
// longer holds the task.
func TestStreamableHTTPDeleteReleasesTasks(t *testing.T) {
	s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
	addTaskWorkTool(s, false, func(context.Context) (string, error) { return "done", nil })
	ts := httptest.NewServer(NewStreamableHTTPServer(s, WithStateful(true)))
	t.Cleanup(ts.Close)

	sessionID := initializeSession(t, ts.URL)
	resp, err := postSessionJSON(ts.URL, sessionID, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "work", "task": map[string]any{}},
	})
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Eventually(t, func() bool {
		s.tasksMu.RLock()
		defer s.tasksMu.RUnlock()
		return len(s.tasks) == 1 && s.activeTasks == 0
	}, 2*time.Second, 5*time.Millisecond, "task did not complete")

	req, err := http.NewRequest(http.MethodDelete, ts.URL, nil)
	require.NoError(t, err)
	req.Header.Set(HeaderKeySessionID, sessionID)
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	s.tasksMu.RLock()
	defer s.tasksMu.RUnlock()
	assert.Empty(t, s.tasks)
}

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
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
				require.NoError(t, s.cancelTaskEntry(t.Context(), entry, "Task cancelled by server shutdown"))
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

// TestUnregisterSessionKeepsReplacementTasks registers a new session under the
// ID of one being unregistered while its unregister hook runs, and checks that
// the new session's task is kept.
func TestUnregisterSessionKeepsReplacementTasks(t *testing.T) {
	hooks := &Hooks{}
	s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true), WithHooks(hooks))
	var replacement *taskEntry
	hooks.AddOnUnregisterSession(func(ctx context.Context, _ ClientSession) {
		session := NewInProcessSession("reused", nil)
		require.NoError(t, s.RegisterSession(ctx, session))
		entry, err := s.createTask(s.WithContext(ctx, session), "replacement", "work", nil, nil)
		require.NoError(t, err)
		s.completeTask(entry, mcp.NewToolResultText("done"), nil)
		replacement = entry
	})
	session := NewInProcessSession("reused", nil)
	require.NoError(t, s.RegisterSession(t.Context(), session))
	old, err := s.createTask(s.WithContext(t.Context(), session), "old", "work", nil, nil)
	require.NoError(t, err)
	s.completeTask(old, mcp.NewToolResultText("done"), nil)

	s.UnregisterSession(t.Context(), "reused")

	s.tasksMu.RLock()
	defer s.tasksMu.RUnlock()
	assert.NotContains(t, s.tasks, "old")
	require.NotNil(t, replacement)
	assert.Same(t, replacement, s.tasks["replacement"])
}

// TestTaskRequestsInFlightWhenSessionEnds covers a tasks/result request of a
// session that ends while the request waits: it still answers with the result,
// although the task is released once terminal.
func TestTaskRequestsInFlightWhenSessionEnds(t *testing.T) {
	t.Run("tasks/result waiting for the task", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
			session := NewInProcessSession("ended", nil)
			require.NoError(t, s.RegisterSession(t.Context(), session))
			ctx := s.WithContext(t.Context(), session)
			entry, err := s.createTask(ctx, "task", "work", nil, nil)
			require.NoError(t, err)

			type answer struct {
				result *mcp.TaskResultResult
				err    *requestError
			}
			answered := make(chan answer, 1)
			go func() {
				result, reqErr := s.handleTaskResult(ctx, 1, mcp.TaskResultRequest{
					Params: mcp.TaskResultParams{TaskId: "task"},
				})
				answered <- answer{result, reqErr}
			}()
			synctest.Wait() // The request is waiting for the task.

			s.UnregisterSession(t.Context(), "ended")
			s.completeTask(entry, mcp.NewToolResultText("done"), nil)

			got := <-answered
			require.Nil(t, got.err)
			require.Len(t, got.result.Content, 1)
			assert.Equal(t, "done", got.result.Content[0].(mcp.TextContent).Text)
			s.tasksMu.RLock()
			defer s.tasksMu.RUnlock()
			assert.Empty(t, s.tasks)
		})
	})
}

// TestReleasedTaskStillReportsTTLExpiry ends a session while its task runs,
// completes the task, and then lets its TTL expire, as can happen between a
// waiting tasks/result being woken and re-fetching the task. The re-fetch must
// report the expiry rather than return the result.
func TestReleasedTaskStillReportsTTLExpiry(t *testing.T) {
	s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
	session := NewInProcessSession("ended", nil)
	require.NoError(t, s.RegisterSession(t.Context(), session))
	ctx := s.WithContext(t.Context(), session)
	entry, err := s.createTask(ctx, "task", "work", nil, nil)
	require.NoError(t, err)
	s.UnregisterSession(t.Context(), "ended")
	s.completeTask(entry, mcp.NewToolResultText("done"), nil)
	require.NoError(t, s.recheckWaitedTask(ctx, entry))

	s.scheduleTaskCleanup("task", entry, 1)

	_, err = s.getTaskEntry(ctx, "task")
	assert.EqualError(t, err, "task has expired")
	assert.EqualError(t, s.recheckWaitedTask(ctx, entry), "task has expired")
}

// TestEndedSessionTaskStatusNotSentToReusedID completes a task after its
// session ended and a new session registered the same ID: the new session
// must not receive the old task's status.
func TestEndedSessionTaskStatusNotSentToReusedID(t *testing.T) {
	s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
	ended := NewInProcessSession("reused", nil)
	require.NoError(t, s.RegisterSession(t.Context(), ended))
	entry, err := s.createTask(s.WithContext(t.Context(), ended), "task", "work", nil, nil)
	require.NoError(t, err)
	s.UnregisterSession(t.Context(), "reused")
	reused := NewInProcessSession("reused", nil)
	reused.Initialize()
	require.NoError(t, s.RegisterSession(t.Context(), reused))

	s.completeTask(entry, mcp.NewToolResultText("done"), nil)

	assert.Empty(t, reused.NotificationChannel())
}

// TestReusedSessionIDDoesNotFindEndedSessionTasks ends a session while its
// task runs, registers a new session under the same ID, and checks that the
// new session can neither read, await, list nor cancel the task.
func TestReusedSessionIDDoesNotFindEndedSessionTasks(t *testing.T) {
	for _, method := range []string{"tasks/get", "tasks/result", "tasks/list", "tasks/cancel"} {
		t.Run(method, func(t *testing.T) {
			s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
			ended := NewInProcessSession("reused", nil)
			require.NoError(t, s.RegisterSession(t.Context(), ended))
			entry, err := s.createTask(s.WithContext(t.Context(), ended), "task", "work", nil, nil)
			require.NoError(t, err)
			s.UnregisterSession(t.Context(), "reused")
			reused := NewInProcessSession("reused", nil)
			require.NoError(t, s.RegisterSession(t.Context(), reused))

			params := map[string]string{}
			if method != "tasks/list" {
				params["taskId"] = "task"
			}
			message, err := json.Marshal(mcp.JSONRPCRequest{
				JSONRPC: mcp.JSONRPC_VERSION,
				ID:      mcp.NewRequestId(1),
				Request: mcp.Request{Method: method},
				Params:  params,
			})
			require.NoError(t, err)
			// Bounded, so that a tasks/result that finds the task fails
			// instead of waiting for it to end.
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			response := s.HandleMessage(s.WithContext(ctx, reused), message)

			if method == "tasks/list" {
				require.IsType(t, mcp.JSONRPCResponse{}, response)
				assert.Empty(t, response.(mcp.JSONRPCResponse).Result.(mcp.ListTasksResult).Tasks)
			} else {
				require.IsType(t, mcp.JSONRPCError{}, response)
				assert.Equal(t, mcp.INVALID_PARAMS, response.(mcp.JSONRPCError).Error.Code)
			}
			s.tasksMu.RLock()
			defer s.tasksMu.RUnlock()
			assert.False(t, entry.completed, "the ended session's task must keep running")
			assert.Same(t, entry, s.tasks["task"])
		})
	}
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

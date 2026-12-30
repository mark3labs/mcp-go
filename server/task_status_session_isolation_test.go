package server

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nonComparableSession is a value-typed ClientSession containing non-comparable
// fields (slice and func) to prove task ownership checks never compare raw
// ClientSession interface values directly.
type nonComparableSession struct {
	sessionID  string
	notifyChan chan mcp.JSONRPCNotification
	tags       []string
	onInit     func()
}

func (s nonComparableSession) SessionID() string {
	return s.sessionID
}

func (s nonComparableSession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	return s.notifyChan
}

func (s nonComparableSession) Initialize() {
	if s.onInit != nil {
		s.onInit()
	}
}

func (s nonComparableSession) Initialized() bool {
	return true
}

func waitTaskExpired(t *testing.T, srv *MCPServer, taskID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		srv.tasksMu.RLock()
		_, exists := srv.tasks[taskID]
		_, expired := srv.expiredTasks[taskID]
		srv.tasksMu.RUnlock()
		if !exists && expired {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("task %q did not expire within timeout", taskID)
}

func TestTaskStatusNotification_SessionRegistrationIsolation(t *testing.T) {
	t.Run("TTL-expired task does not notify later session reusing same ID", func(t *testing.T) {
		tests := []struct {
			name   string
			finish func(srv *MCPServer, ctx context.Context, entry *taskEntry)
		}{
			{
				name: "completed",
				finish: func(srv *MCPServer, _ context.Context, entry *taskEntry) {
					srv.completeTask(entry, mcp.NewToolResultText("old-result"), nil)
				},
			},
			{
				name: "failed",
				finish: func(srv *MCPServer, _ context.Context, entry *taskEntry) {
					srv.completeTask(entry, nil, fmt.Errorf("old-secret-error"))
				},
			},
			{
				name: "cancelled",
				finish: func(srv *MCPServer, ctx context.Context, entry *taskEntry) {
					require.NoError(t, srv.cancelTaskEntry(ctx, entry, "old-cancelled"))
				},
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
				const sessionID = "reused-session-id"

				oldSession := NewInProcessSession(sessionID, nil)
				oldSession.Initialize()
				require.NoError(t, srv.RegisterSession(t.Context(), oldSession))

				oldCtx := srv.WithContext(t.Context(), oldSession)
				ttl := int64(20)
				entry, err := srv.createTask(oldCtx, "expired-task", "slow-tool", &ttl, nil)
				require.NoError(t, err)

				// Wait until TTL cleanup removes the task from s.tasks before unregistering.
				waitTaskExpired(t, srv, "expired-task")

				srv.UnregisterSession(t.Context(), sessionID)

				newSession := NewInProcessSession(sessionID, nil)
				newSession.Initialize()
				require.NoError(t, srv.RegisterSession(t.Context(), newSession))

				// Finish the detached task after the new session registered the same ID.
				tt.finish(srv, oldCtx, entry)

				select {
				case notif := <-newSession.ClientNotifications():
					t.Fatalf("new session received old task status notification: %+v", notif)
				case <-time.After(50 * time.Millisecond):
				}

				// The new session still receives status notifications for its own tasks.
				newCtx := srv.WithContext(t.Context(), newSession)
				newEntry, err := srv.createTask(newCtx, "new-task", "fast-tool", nil, nil)
				require.NoError(t, err)
				srv.completeTask(newEntry, mcp.NewToolResultText("new-result"), nil)

				select {
				case notif := <-newSession.ClientNotifications():
					assert.Equal(t, mcp.MethodNotificationTasksStatus, notif.Method)
					assert.Equal(t, "new-task", notif.Params.AdditionalFields["taskId"])
					assert.Equal(t, mcp.TaskStatusCompleted, notif.Params.AdditionalFields["status"])
				case <-time.After(1 * time.Second):
					t.Fatal("new session did not receive its own task status notification")
				}
			})
		}
	})

	t.Run("live originating session receives status notification", func(t *testing.T) {
		srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
		session := NewInProcessSession("live-session", nil)
		session.Initialize()
		require.NoError(t, srv.RegisterSession(t.Context(), session))

		ctx := srv.WithContext(t.Context(), session)
		entry, err := srv.createTask(ctx, "live-task", "tool", nil, nil)
		require.NoError(t, err)
		srv.completeTask(entry, mcp.NewToolResultText("ok"), nil)

		select {
		case notif := <-session.ClientNotifications():
			assert.Equal(t, mcp.MethodNotificationTasksStatus, notif.Method)
			assert.Equal(t, "live-task", notif.Params.AdditionalFields["taskId"])
			assert.Equal(t, mcp.TaskStatusCompleted, notif.Params.AdditionalFields["status"])
		case <-time.After(1 * time.Second):
			t.Fatal("live session did not receive its task status notification")
		}
	})

	t.Run("non-comparable ClientSession does not panic and stays isolated", func(t *testing.T) {
		srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
		const sessionID = "non-comparable-session"

		firstCh := make(chan mcp.JSONRPCNotification, 4)
		first := nonComparableSession{
			sessionID:  sessionID,
			notifyChan: firstCh,
			tags:       []string{"first"},
			onInit:     func() {},
		}
		require.NoError(t, srv.RegisterSession(t.Context(), first))

		firstCtx := srv.WithContext(t.Context(), first)
		liveEntry, err := srv.createTask(firstCtx, "nc-live", "tool", nil, nil)
		require.NoError(t, err)
		srv.completeTask(liveEntry, mcp.NewToolResultText("ok"), nil)

		select {
		case notif := <-firstCh:
			assert.Equal(t, mcp.MethodNotificationTasksStatus, notif.Method)
			assert.Equal(t, "nc-live", notif.Params.AdditionalFields["taskId"])
		case <-time.After(1 * time.Second):
			t.Fatal("first non-comparable session did not receive its task status notification")
		}

		ttl := int64(20)
		staleEntry, err := srv.createTask(firstCtx, "nc-stale", "slow-tool", &ttl, nil)
		require.NoError(t, err)
		waitTaskExpired(t, srv, "nc-stale")

		srv.UnregisterSession(t.Context(), sessionID)

		secondCh := make(chan mcp.JSONRPCNotification, 4)
		second := nonComparableSession{
			sessionID:  sessionID,
			notifyChan: secondCh,
			tags:       []string{"second"},
			onInit:     func() {},
		}
		require.NoError(t, srv.RegisterSession(t.Context(), second))

		srv.completeTask(staleEntry, nil, fmt.Errorf("stale-error"))

		select {
		case notif := <-secondCh:
			t.Fatalf("second non-comparable session received stale task status: %+v", notif)
		case <-time.After(50 * time.Millisecond):
		}
	})

	t.Run("task created before registration does not notify later session", func(t *testing.T) {
		srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
		const sessionID = "ephemeral-then-registered"

		ephemeral := NewInProcessSession(sessionID, nil)
		ephemeral.Initialize()
		ephemeralCtx := srv.WithContext(t.Context(), ephemeral)
		entry, err := srv.createTask(ephemeralCtx, "ephemeral-task", "tool", nil, nil)
		require.NoError(t, err)

		later := NewInProcessSession(sessionID, nil)
		later.Initialize()
		require.NoError(t, srv.RegisterSession(t.Context(), later))

		srv.completeTask(entry, nil, fmt.Errorf("ephemeral-error"))

		select {
		case notif := <-later.ClientNotifications():
			t.Fatalf("later session received unregistered task status: %+v", notif)
		case <-time.After(50 * time.Millisecond):
		}
	})

	t.Run("nested HandleMessage from expired stdio context does not notify replacement listener", func(t *testing.T) {
		srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
		srv.AddTaskTool(
			mcp.NewTool("nested_slow",
				mcp.WithDescription("slow task"),
				mcp.WithTaskSupport(mcp.TaskSupportRequired),
			),
			func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
				t.Error("expired nested task handler should not execute")
				return &mcp.CreateTaskResult{}, nil
			},
		)

		const sessionID = "stdio"
		oldSession := NewInProcessSession(sessionID, nil)
		oldSession.Initialize()
		require.NoError(t, srv.RegisterSession(t.Context(), oldSession))

		lifetimeCtx, cancelLifetime := context.WithCancel(t.Context())
		oldCtx := withTaskLifetime(srv.WithContext(t.Context(), oldSession), lifetimeCtx)

		// End the old listener and register a replacement session under the same ID.
		cancelLifetime()
		srv.UnregisterSession(t.Context(), sessionID)

		newSession := NewInProcessSession(sessionID, nil)
		newSession.Initialize()
		require.NoError(t, srv.RegisterSession(t.Context(), newSession))

		nestedReq := []byte(`{
			"jsonrpc": "2.0",
			"id": 1,
			"method": "tools/call",
			"params": {
				"name": "nested_slow",
				"arguments": {},
				"task": {}
			}
		}`)
		response := srv.HandleMessage(oldCtx, nestedReq)
		created, ok := response.(mcp.JSONRPCResponse)
		require.True(t, ok, "expected a result response, got %T", response)
		taskRes, ok := created.Result.(*mcp.CreateTaskResult)
		require.True(t, ok, "task creation result: %T", created.Result)
		require.NotEmpty(t, taskRes.Task.TaskId)

		// Wait until the nested task finishes cancelling before checking replacement notifications.
		require.Eventually(t, func() bool {
			srv.tasksMu.RLock()
			entry, exists := srv.tasks[taskRes.Task.TaskId]
			if !exists {
				srv.tasksMu.RUnlock()
				return false
			}
			done := entry.done
			status := entry.task.Status
			srv.tasksMu.RUnlock()
			if status != mcp.TaskStatusCancelled {
				return false
			}
			select {
			case <-done:
				return true
			default:
				return false
			}
		}, 2*time.Second, 5*time.Millisecond, "nested task %q did not cancel within timeout", taskRes.Task.TaskId)

		select {
		case notif := <-newSession.ClientNotifications():
			t.Fatalf("replacement listener received cancellation status from old stdio context: %+v", notif)
		case <-time.After(80 * time.Millisecond):
		}

		// Control: a task started under the replacement session still delivers its status.
		newCtx := srv.WithContext(t.Context(), newSession)
		newEntry, err := srv.createTask(newCtx, "replacement-task", "nested_slow", nil, nil)
		require.NoError(t, err)
		srv.completeTask(newEntry, mcp.NewToolResultText("ok"), nil)

		select {
		case notif := <-newSession.ClientNotifications():
			assert.Equal(t, mcp.MethodNotificationTasksStatus, notif.Method)
			assert.Equal(t, "replacement-task", notif.Params.AdditionalFields["taskId"])
		case <-time.After(1 * time.Second):
			t.Fatal("replacement listener did not receive its own task status notification")
		}
	})
}

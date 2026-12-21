package server

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTaskToolTracerBullet is a comprehensive end-to-end integration test
// that demonstrates the complete flow of task-augmented tools:
//
// 1. Server configuration with task capabilities
// 2. Task tool registration (both Required and Optional modes)
// 3. Tool call with task augmentation (creates task)
// 4. Async task execution with context cancellation support
// 5. Task status polling and notifications
// 6. Result retrieval via tasks/result
// 7. Related task metadata propagation
//
// This test serves as a "tracer bullet" - a complete implementation that
// validates the entire task tool feature from end to end.
func TestTaskToolTracerBullet(t *testing.T) {
	t.Run("complete task tool flow - TaskSupportRequired", func(t *testing.T) {
		// Step 1: Create server with full task capabilities
		server := NewMCPServer(
			"test-task-tool-server",
			"1.0.0",
			WithTaskCapabilities(true, true, true), // list, cancel, toolCallTasks
			WithToolCapabilities(true),             // listChanged
		)

		// Register a test session to receive notifications
		ctx := t.Context()
		notifyChan := make(chan mcp.JSONRPCNotification, 10)
		session := fakeSess{
			sessionID:  "test-session-tracer",
			notifyChan: notifyChan,
		}
		err := server.RegisterSession(ctx, session)
		require.NoError(t, err)

		sessionCtx := server.WithContext(ctx, session)

		// Step 2: Register a task-required tool
		// This tool MUST be called with task augmentation
		longRunningTool := mcp.NewTool("long_operation",
			mcp.WithDescription("A long running operation that processes data"),
			mcp.WithTaskSupport(mcp.TaskSupportRequired),
			mcp.WithString("data", mcp.Description("Data to process"), mcp.Required()),
			mcp.WithNumber("delay_ms", mcp.Description("Processing delay in milliseconds"), mcp.DefaultNumber(100)),
		)

		// Handler that simulates long-running work
		var mu sync.Mutex
		handlerCalled := false
		var receivedData string
		server.AddTaskTool(longRunningTool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
			mu.Lock()
			handlerCalled = true
			receivedData = request.GetString("data", "")
			mu.Unlock()
			delayMs := request.GetFloat("delay_ms", 100)

			// Simulate processing time
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(delayMs) * time.Millisecond):
			}

			// Return successful result
			return &mcp.CreateTaskResult{
				Task: mcp.Task{
					// Task fields managed by server
				},
			}, nil
		})

		// Step 3: Verify tool appears in tools/list with proper task support
		toolsList, listErr := server.handleListTools(sessionCtx, 1, mcp.ListToolsRequest{})
		require.Nil(t, listErr)
		require.NotNil(t, toolsList)
		found := false
		for _, tool := range toolsList.Tools {
			if tool.Name == "long_operation" {
				found = true
				require.NotNil(t, tool.Execution, "Tool should have Execution metadata")
				assert.Equal(t, mcp.TaskSupportRequired, tool.Execution.TaskSupport)
				break
			}
		}
		assert.True(t, found, "Task tool should appear in tools/list")

		// Step 4: Call tool without task param - should fail for TaskSupportRequired
		callRequestNoTask := mcp.CallToolRequest{
			Params: mcp.CallToolParams{
				Name: "long_operation",
				Arguments: map[string]any{
					"data":     "test-data",
					"delay_ms": 50,
				},
			},
		}

		resultNoTask, errNoTask := server.handleToolCall(sessionCtx, 1, callRequestNoTask)
		assert.Nil(t, resultNoTask, "Should fail without task param")
		assert.NotNil(t, errNoTask, "Should return error")
		assert.Equal(t, mcp.METHOD_NOT_FOUND, errNoTask.code)
		assert.Contains(t, errNoTask.err.Error(), "requires task augmentation")
		mu.Lock()
		assert.False(t, handlerCalled, "Handler should not be called without task param")
		mu.Unlock()

		// Step 5: Call tool WITH task augmentation - should succeed
		callRequest := mcp.CallToolRequest{
			Params: mcp.CallToolParams{
				Name: "long_operation",
				Arguments: map[string]any{
					"data":     "test-data-123",
					"delay_ms": 100,
				},
				Task: &mcp.TaskParams{
					TTL: ptrInt64(60000),
				},
			},
		}

		// Clear any initial notifications
		for len(notifyChan) > 0 {
			<-notifyChan
		}

		callResult, callErr := server.handleToolCall(sessionCtx, 2, callRequest)
		if callErr != nil {
			t.Fatalf("Task-augmented call should succeed, got error: %v (code: %d)", callErr.err, callErr.code)
		}
		require.NotNil(t, callResult, "Call result should not be nil")

		// Step 6: Verify CreateTaskResult is returned with task metadata
		createTaskResult, ok := callResult.(*mcp.CreateTaskResult)
		require.True(t, ok, "Result should be CreateTaskResult for task-augmented call")
		require.NotNil(t, createTaskResult.Task, "Task field should not be nil")

		taskID := createTaskResult.Task.TaskId
		require.NotEmpty(t, taskID, "Task ID should not be empty")
		assert.Equal(t, mcp.TaskStatusWorking, createTaskResult.Task.Status)
		assert.NotEmpty(t, createTaskResult.Task.CreatedAt)
		assert.NotEmpty(t, createTaskResult.Task.LastUpdatedAt)

		// Verify TTL is set
		require.NotNil(t, createTaskResult.Task.TTL)
		assert.Equal(t, int64(60000), *createTaskResult.Task.TTL)

		// Step 7: Verify task is in working state and can be retrieved
		task, _, getErr := server.getTask(sessionCtx, taskID)
		require.NoError(t, getErr, "Should be able to get task")
		assert.Equal(t, taskID, task.TaskId)
		assert.Equal(t, mcp.TaskStatusWorking, task.Status)

		// Step 8: Wait for task to complete (poll tasks/get)
		var taskStatus mcp.TaskStatus
		for range 30 {
			task, _, err := server.getTask(sessionCtx, taskID)
			require.NoError(t, err, "getTask should succeed")

			taskStatus = task.Status
			if taskStatus.IsTerminal() {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}

		assert.Equal(t, mcp.TaskStatusCompleted, taskStatus, "Task should complete successfully")
		mu.Lock()
		assert.True(t, handlerCalled, "Handler should have been called")
		assert.Equal(t, "test-data-123", receivedData, "Handler should receive correct data")
		mu.Unlock()

		// Step 9: Verify task status notification was sent
		var statusNotification mcp.JSONRPCNotification
		timeout := time.After(2 * time.Second)
		for {
			select {
			case statusNotification = <-notifyChan:
				params := statusNotification.Params.AdditionalFields
				if params == nil {
					continue
				}
				if params["taskId"] == taskID && params["status"] == mcp.TaskStatusCompleted {
					assert.Equal(t, mcp.MethodNotificationTasksStatus, statusNotification.Method)
					goto notificationReceived
				}
				// Ignore non-matching or working notifications
			case <-timeout:
				t.Fatal("Did not receive task status completed notification")
			}
		}
	notificationReceived:

		// Step 10: Retrieve result via tasks/result
		resultRequest := mcp.TaskResultRequest{
			Params: mcp.TaskResultParams{
				TaskId: taskID,
			},
		}

		taskResult, resultErr := server.handleTaskResult(sessionCtx, 3, resultRequest)
		require.Nil(t, resultErr, "Task result request should succeed")
		require.NotNil(t, taskResult, "Task result should not be nil")

		// Step 11: Verify result contains related task metadata
		require.NotNil(t, taskResult.Meta, "Result meta should not be nil")
		require.NotNil(t, taskResult.Meta.AdditionalFields, "Result meta fields should not be nil")

		relatedTask, ok := taskResult.Meta.AdditionalFields[mcp.RelatedTaskMetaKey]
		require.True(t, ok, "Related task should be in meta")

		relatedTaskMap, ok := relatedTask.(map[string]any)
		require.True(t, ok, "Related task should be a map")
		assert.Equal(t, taskID, relatedTaskMap["taskId"])
	})

	t.Run("task tool with TaskSupportOptional - synchronous execution", func(t *testing.T) {
		// Step 1: Create server
		server := NewMCPServer(
			"test-optional-sync",
			"1.0.0",
			WithTaskCapabilities(true, true, true),
		)

		ctx := t.Context()

		// Step 2: Register a task-optional tool
		optionalTool := mcp.NewTool("flexible_operation",
			mcp.WithDescription("Can run sync or async"),
			mcp.WithTaskSupport(mcp.TaskSupportOptional),
			mcp.WithString("input", mcp.Required()),
		)

		server.AddTool(optionalTool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			input := request.GetString("input", "")
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					mcp.NewTextContent(fmt.Sprintf("Processed: %s", input)),
				},
			}, nil
		})

		// Step 3: Call WITHOUT task param - should execute synchronously
		syncRequest := mcp.CallToolRequest{
			Params: mcp.CallToolParams{
				Name: "flexible_operation",
				Arguments: map[string]any{
					"input": "sync-test",
				},
				// No Task param
			},
		}

		syncResult, syncErr := server.handleToolCall(ctx, 1, syncRequest)
		require.Nil(t, syncErr, "Sync call should succeed")
		require.NotNil(t, syncResult, "Sync result should not be nil")

		// Verify result is CallToolResult (not CreateTaskResult)
		callToolResult, ok := syncResult.(*mcp.CallToolResult)
		require.True(t, ok, "Result should be CallToolResult for sync execution")

		// Verify result content is returned directly (not a task)
		require.Len(t, callToolResult.Content, 1)
		textContent, ok := callToolResult.Content[0].(mcp.TextContent)
		require.True(t, ok)
		assert.Equal(t, "Processed: sync-test", textContent.Text)

		// Should NOT have task metadata
		if callToolResult.Meta != nil && callToolResult.Meta.AdditionalFields != nil {
			_, hasTask := callToolResult.Meta.AdditionalFields["task"]
			assert.False(t, hasTask, "Sync execution should not have task metadata")
		}
	})

	t.Run("AddTaskTool with TaskSupportOptional rejects sync calls without task param", func(t *testing.T) {
		server := NewMCPServer(
			"test-optional-task-only-sync",
			"1.0.0",
			WithTaskCapabilities(true, true, true),
		)

		ctx := t.Context()
		handlerCalled := false

		optionalTool := mcp.NewTool("task_only_optional",
			mcp.WithDescription("Task-only registration with optional task support"),
			mcp.WithTaskSupport(mcp.TaskSupportOptional),
		)

		server.AddTaskTool(optionalTool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
			handlerCalled = true
			return &mcp.CreateTaskResult{
				Task: mcp.Task{TaskId: "task-1", Status: mcp.TaskStatusWorking},
			}, nil
		})

		syncRequest := mcp.CallToolRequest{
			Params: mcp.CallToolParams{
				Name: "task_only_optional",
			},
		}

		var syncResult any
		var syncErr *requestError
		assert.NotPanics(t, func() {
			syncResult, syncErr = server.handleToolCall(ctx, 1, syncRequest)
		})
		require.Nil(t, syncResult, "Sync call should not produce a tool result")
		require.NotNil(t, syncErr, "Sync call should return a request error")
		assert.Equal(t, mcp.METHOD_NOT_FOUND, syncErr.code)
		assert.Contains(t, syncErr.err.Error(), "does not support synchronous execution")
		assert.False(t, handlerCalled, "Task handler should not be called without task augmentation")
	})

	t.Run("task tool with TaskSupportOptional - asynchronous execution", func(t *testing.T) {
		// Step 1: Create server
		server := NewMCPServer(
			"test-optional-async",
			"1.0.0",
			WithTaskCapabilities(true, true, true),
		)

		ctx := t.Context()

		// Step 2: Register a task-optional tool
		optionalTool := mcp.NewTool("flexible_operation",
			mcp.WithDescription("Can run sync or async"),
			mcp.WithTaskSupport(mcp.TaskSupportOptional),
			mcp.WithString("input", mcp.Required()),
		)

		server.AddTool(optionalTool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			input := request.GetString("input", "")
			// Simulate some work
			time.Sleep(50 * time.Millisecond)
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					mcp.NewTextContent(fmt.Sprintf("Processed: %s", input)),
				},
			}, nil
		})

		// Step 3: Call WITH task param - should execute asynchronously
		asyncRequest := mcp.CallToolRequest{
			Params: mcp.CallToolParams{
				Name: "flexible_operation",
				Arguments: map[string]any{
					"input": "async-test",
				},
				Task: &mcp.TaskParams{}, // Task param present
			},
		}

		asyncResult, asyncErr := server.handleToolCall(ctx, 1, asyncRequest)
		require.Nil(t, asyncErr, "Async call should succeed")
		require.NotNil(t, asyncResult, "Async result should not be nil")

		// Verify task result is returned
		createTaskResult, ok := asyncResult.(*mcp.CreateTaskResult)
		require.True(t, ok, "Result should be CreateTaskResult for task-augmented call")
		require.NotNil(t, createTaskResult.Task, "Task field should not be nil")

		taskID := createTaskResult.Task.TaskId
		require.NotEmpty(t, taskID)

		// Wait for completion
		for range 20 {
			task, _, err := server.getTask(ctx, taskID)
			require.NoError(t, err)
			if task.Status.IsTerminal() {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}

		// Retrieve result
		resultRequest := mcp.TaskResultRequest{
			Params: mcp.TaskResultParams{
				TaskId: taskID,
			},
		}

		taskResult, resultErr := server.handleTaskResult(ctx, 2, resultRequest)
		require.Nil(t, resultErr)
		require.NotNil(t, taskResult)

		// Verify result content
		require.Len(t, taskResult.Content, 1)
		textContent, ok := taskResult.Content[0].(mcp.TextContent)
		require.True(t, ok)
		assert.Equal(t, "Processed: async-test", textContent.Text)
	})

	t.Run("task tool cancellation via context", func(t *testing.T) {
		// Step 1: Create server
		server := NewMCPServer(
			"test-cancellation",
			"1.0.0",
			WithTaskCapabilities(true, true, true),
		)

		ctx := t.Context()

		// Step 2: Register a long-running task tool
		started := make(chan struct{})
		cancelled := make(chan struct{})

		cancellableTool := mcp.NewTool("cancellable_operation",
			mcp.WithTaskSupport(mcp.TaskSupportRequired),
		)

		server.AddTaskTool(cancellableTool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
			close(started)
			<-ctx.Done()
			close(cancelled)
			return nil, ctx.Err()
		})

		// Step 3: Call tool with task augmentation
		callRequest := mcp.CallToolRequest{
			Params: mcp.CallToolParams{
				Name: "cancellable_operation",
				Task: &mcp.TaskParams{},
			},
		}

		callResult, callErr := server.handleToolCall(ctx, 1, callRequest)
		require.Nil(t, callErr)
		require.NotNil(t, callResult)

		createTaskResult := callResult.(*mcp.CreateTaskResult)
		taskID := createTaskResult.Task.TaskId

		// Wait for task to start
		<-started

		// Step 4: Cancel the task via tasks/cancel
		cancelErr := server.cancelTask(ctx, taskID, false)
		require.NoError(t, cancelErr)

		// Wait for cancellation to be detected
		select {
		case <-cancelled:
			// Success
		case <-time.After(1 * time.Second):
			t.Fatal("Task did not detect cancellation")
		}

		// Step 5: Verify task status is cancelled
		task, _, err := server.getTask(ctx, taskID)
		require.NoError(t, err)
		assert.Equal(t, mcp.TaskStatusCancelled, task.Status)
	})

	t.Run("task tool error handling", func(t *testing.T) {
		// Step 1: Create server
		server := NewMCPServer(
			"test-error-handling",
			"1.0.0",
			WithTaskCapabilities(true, true, true),
		)

		ctx := t.Context()

		// Step 2: Register a tool that returns an error
		expectedErr := fmt.Errorf("processing failed: invalid input")

		failingTool := mcp.NewTool("failing_operation",
			mcp.WithTaskSupport(mcp.TaskSupportRequired),
		)

		server.AddTaskTool(failingTool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
			return nil, expectedErr
		})

		// Step 3: Call tool with task augmentation
		callRequest := mcp.CallToolRequest{
			Params: mcp.CallToolParams{
				Name: "failing_operation",
				Task: &mcp.TaskParams{},
			},
		}

		callResult, callErr := server.handleToolCall(ctx, 1, callRequest)
		require.Nil(t, callErr)
		require.NotNil(t, callResult)

		createTaskResult := callResult.(*mcp.CreateTaskResult)
		taskID := createTaskResult.Task.TaskId

		// Wait for task to complete (should fail)
		var taskObj mcp.Task
		for range 20 {
			taskResult, _, err := server.getTask(ctx, taskID)
			require.NoError(t, err)
			taskObj = taskResult
			if taskObj.Status.IsTerminal() {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}

		// Step 4: Verify task failed with proper error
		assert.Equal(t, mcp.TaskStatusFailed, taskObj.Status)
		assert.Equal(t, expectedErr.Error(), taskObj.StatusMessage)

		// Step 5: Verify tasks/result returns error
		resultRequest := mcp.TaskResultRequest{
			Params: mcp.TaskResultParams{
				TaskId: taskID,
			},
		}

		taskResult, resultErr := server.handleTaskResult(ctx, 2, resultRequest)
		assert.Nil(t, taskResult, "Result should be nil on error")
		assert.NotNil(t, resultErr, "Error should be returned")
		assert.Equal(t, mcp.INTERNAL_ERROR, resultErr.code)
		assert.Equal(t, expectedErr, resultErr.err)
	})

	t.Run("task tool handler returns context.Canceled before tasks/cancel called", func(t *testing.T) {
		// This test verifies that if a handler detects context cancellation
		// (e.g., from TTL expiry) and returns ctx.Err() before tasks/cancel is
		// explicitly called, the task is still marked as cancelled rather than
		// failed.

		server := NewMCPServer(
			"test-handler-cancellation",
			"1.0.0",
			WithTaskCapabilities(true, true, true),
		)

		// Step 2: Register a task tool that respects context cancellation
		handlerStarted := make(chan struct{})

		selfCancelTool := mcp.NewTool("self_cancel_operation",
			mcp.WithTaskSupport(mcp.TaskSupportRequired),
		)

		server.AddTaskTool(selfCancelTool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
			close(handlerStarted)
			<-ctx.Done()
			return nil, ctx.Err()
		})

		// Step 3: Call tool with task augmentation
		callRequest := mcp.CallToolRequest{
			Params: mcp.CallToolParams{
				Name: "self_cancel_operation",
				Task: &mcp.TaskParams{},
			},
		}

		callResult, callErr := server.handleToolCall(t.Context(), 1, callRequest)
		require.Nil(t, callErr)
		require.NotNil(t, callResult)

		createTaskResult := callResult.(*mcp.CreateTaskResult)
		taskID := createTaskResult.Task.TaskId

		<-handlerStarted

		// Step 4: Cancel the task's context without going through tasks/cancel.
		// The task no longer follows the context of the request that created it.
		entry, err := server.getTaskEntry(t.Context(), taskID)
		require.NoError(t, err)
		server.tasksMu.RLock()
		cancelTask := entry.cancelFunc
		server.tasksMu.RUnlock()
		require.NotNil(t, cancelTask)
		cancelTask()

		// Step 5: Wait for task to complete
		var finalTask mcp.Task
		for range 20 {
			task, _, err := server.getTask(t.Context(), taskID)
			require.NoError(t, err)
			finalTask = task
			if task.Status.IsTerminal() {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}

		// Step 6: Verify task status is cancelled (not failed)
		assert.Equal(t, mcp.TaskStatusCancelled, finalTask.Status)
	})

	t.Run("multiple concurrent task tools", func(t *testing.T) {
		// Step 1: Create server
		server := NewMCPServer(
			"test-concurrent",
			"1.0.0",
			WithTaskCapabilities(true, true, true),
		)

		ctx := t.Context()

		// Step 2: Register a task tool
		concurrentTool := mcp.NewTool("concurrent_operation",
			mcp.WithTaskSupport(mcp.TaskSupportRequired),
			mcp.WithNumber("task_num", mcp.Required()),
		)

		executionOrder := make(chan int, 5)
		server.AddTaskTool(concurrentTool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
			taskNum := int(request.GetFloat("task_num", 0))
			time.Sleep(50 * time.Millisecond)
			executionOrder <- taskNum
			return &mcp.CreateTaskResult{
				Task: mcp.Task{},
			}, nil
		})

		// Step 3: Launch 5 concurrent task tool calls
		taskIDs := make([]string, 5)
		for i := range 5 {
			callRequest := mcp.CallToolRequest{
				Params: mcp.CallToolParams{
					Name: "concurrent_operation",
					Arguments: map[string]any{
						"task_num": float64(i),
					},
					Task: &mcp.TaskParams{},
				},
			}

			callResult, callErr := server.handleToolCall(ctx, i+1, callRequest)
			require.Nil(t, callErr)
			require.NotNil(t, callResult)

			createTaskResult := callResult.(*mcp.CreateTaskResult)
			taskIDs[i] = createTaskResult.Task.TaskId
		}

		// Step 4: Wait for all tasks to complete
		for _, taskID := range taskIDs {
			for range 20 {
				task, _, err := server.getTask(ctx, taskID)
				require.NoError(t, err)
				if task.Status.IsTerminal() {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
		}

		// Step 5: Verify all tasks executed (order may vary due to concurrency)
		close(executionOrder)
		executed := make(map[int]bool)
		for taskNum := range executionOrder {
			executed[taskNum] = true
		}

		assert.Len(t, executed, 5, "All 5 tasks should have executed")
		for i := range 5 {
			assert.True(t, executed[i], "Task %d should have executed", i)
		}
	})
}

// ptrInt64 is a helper to get a pointer to an int64
func ptrInt64(i int64) *int64 {
	return &i
}

func TestTaskTool_ModelImmediateResponse(t *testing.T) {
	// Test that the SDK provides helper functions for model immediate response
	// Note: The current SDK architecture calls task handlers asynchronously,
	// so immediate response metadata would need to be set server-side before
	// the handler is called. This test verifies the helper functions work correctly.

	t.Run("helper function creates correct metadata structure", func(t *testing.T) {
		message := "Processing your request. This may take a few minutes."
		meta := mcp.WithModelImmediateResponse(message)

		require.NotNil(t, meta)
		require.NotNil(t, meta.AdditionalFields)

		immediateResponse, ok := meta.AdditionalFields[mcp.ModelImmediateResponseMetaKey]
		assert.True(t, ok, "Metadata should contain model immediate response key")

		responseMsg, ok := immediateResponse.(string)
		assert.True(t, ok, "Immediate response should be a string")
		assert.Equal(t, message, responseMsg)
	})

	t.Run("CreateTaskResult can include immediate response", func(t *testing.T) {
		task := mcp.NewTask("task-123")
		message := "Your request is being processed."

		result := mcp.CreateTaskResult{
			Task: task,
			Result: mcp.Result{
				Meta: mcp.WithModelImmediateResponse(message),
			},
		}

		assert.NotNil(t, result.Meta)
		assert.NotNil(t, result.Meta.AdditionalFields)

		immediateResponse := result.Meta.AdditionalFields[mcp.ModelImmediateResponseMetaKey]
		assert.Equal(t, message, immediateResponse)
	})
}

// TestTaskToolOnly_ModernRequiresExtension verifies that a task-only tool
// (AddTaskTool) whose Execution does not force TaskSupportRequired is NOT
// routed to task creation for a modern request that has not declared the Tasks
// extension — even if the request carries a stray legacy params.task. Creating
// a task there would strand it: tasks/get and tasks/cancel reject modern
// requests without the extension, so the client could never read or cancel it.
// Because the tool cannot run synchronously and the request cannot be served
// without a CreateTaskResult, SEP-2663 requires MISSING_REQUIRED_CLIENT_CAPABILITY.
func TestTaskToolOnly_ModernRequiresExtension(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true), WithTasksExtension())

	var handlerRan bool
	// Task-only tool with no Execution.TaskSupport set, so the earlier
	// TaskSupportRequired guard does not fire.
	srv.AddTaskTool(
		mcp.NewTool("batch"),
		func(context.Context, mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
			handlerRan = true
			r := mcp.NewCreateTaskResult(mcp.Task{})
			return &r, nil
		})

	// Modern request WITHOUT the tasks extension, carrying a stray legacy task param.
	ctx := WithRequestProtocolInfo(t.Context(), &RequestProtocolInfo{
		Modern:             true,
		ProtocolVersion:    "2026-07-28",
		ClientCapabilities: &mcp.ClientCapabilities{},
	})

	_, reqErr := srv.handleToolCall(ctx, 1, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "batch", Task: &mcp.TaskParams{}},
	})

	require.NotNil(t, reqErr, "modern no-extension request to a task-only tool must be rejected")
	assert.Equal(t, mcp.MISSING_REQUIRED_CLIENT_CAPABILITY, reqErr.code)
	assert.False(t, handlerRan, "handler must not run / no task should be created")

	// Sanity: no task was created.
	srv.tasksMu.RLock()
	n := len(srv.tasks)
	srv.tasksMu.RUnlock()
	assert.Equal(t, 0, n, "no task should have been created")
}

// TestTaskToolOnly_RoutingBeforeValidation checks routing errors take precedence
// while routable task-only calls still validate arguments before dispatch.
func TestTaskToolOnly_RoutingBeforeValidation(t *testing.T) {
	tests := []struct {
		name     string
		modern   bool
		routable bool
		wantCode int
	}{
		{name: "legacy without task", wantCode: mcp.METHOD_NOT_FOUND},
		{name: "modern without extension", modern: true, wantCode: mcp.MISSING_REQUIRED_CLIENT_CAPABILITY},
		{name: "legacy with task", routable: true},
		{name: "modern with extension", modern: true, routable: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewMCPServer("test", "1.0.0",
				WithTaskCapabilities(true, true, true), WithTasksExtension(), WithInputSchemaValidation(),
			)
			var handlerRan atomic.Bool
			srv.AddTaskTool(mcp.NewTool("needs_arg", mcp.WithString("text", mcp.Required())),
				func(context.Context, mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
					handlerRan.Store(true)
					result := mcp.NewCreateTaskResult(mcp.Task{})
					return &result, nil
				})

			ctx := t.Context()
			request := mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "needs_arg"}}
			if tt.modern {
				if tt.routable {
					ctx = buildModernContext(ctx, srv)
				} else {
					ctx = WithRequestProtocolInfo(ctx, &RequestProtocolInfo{
						Modern: true, ProtocolVersion: "2026-07-28",
						ClientCapabilities: &mcp.ClientCapabilities{},
					})
				}
			} else if tt.routable {
				request.Params.Task = &mcp.TaskParams{}
			}

			result, reqErr := srv.handleToolCall(ctx, 1, request)
			if tt.wantCode != 0 {
				require.NotNil(t, reqErr)
				assert.Equal(t, tt.wantCode, reqErr.code)
				assert.Nil(t, result)
				if tt.modern {
					assert.Equal(t, missingExtensionData(mcp.ExtensionTasks), reqErr.data)
				}
			} else {
				require.Nil(t, reqErr)
				callResult, ok := result.(*mcp.CallToolResult)
				require.True(t, ok, "expected validation result, got %T", result)
				assert.True(t, callResult.IsError)
			}
			assert.False(t, handlerRan.Load())
			srv.tasksMu.RLock()
			taskCount := len(srv.tasks)
			srv.tasksMu.RUnlock()
			assert.Zero(t, taskCount)
		})
	}
}

// TestTaskToolOnly_ModernWithExtensionRoutes verifies the positive case: the
// same task-only tool IS routed to task creation when the modern client has
// declared the Tasks extension.
func TestTaskToolOnly_ModernWithExtensionRoutes(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true), WithTasksExtension())

	srv.AddTaskTool(
		mcp.NewTool("batch"),
		func(context.Context, mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
			r := mcp.NewCreateTaskResult(mcp.Task{})
			return &r, nil
		})

	ctx := WithRequestProtocolInfo(t.Context(), &RequestProtocolInfo{
		Modern:          true,
		ProtocolVersion: "2026-07-28",
		ClientCapabilities: &mcp.ClientCapabilities{
			Extensions: map[string]any{mcp.ExtensionTasks: map[string]any{}},
		},
	})

	created, reqErr := srv.handleToolCall(ctx, 1, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "batch"},
	})
	require.Nil(t, reqErr)
	_, ok := created.(*mcp.CreateTaskResult)
	assert.True(t, ok, "expected *CreateTaskResult, got %T", created)
}

// TestTaskToolResultEncoding checks both task execution paths report encoding
// failures as failed tasks and preserve encodable output.
func TestTaskToolResultEncoding(t *testing.T) {
	tests := []struct {
		name        string
		output      any
		wantFailure bool
	}{
		{name: "NaN", output: math.NaN(), wantFailure: true},
		{name: "infinity", output: math.Inf(1), wantFailure: true},
		{name: "channel", output: make(chan int), wantFailure: true},
		{name: "valid", output: map[string]any{"ok": true}},
	}
	for _, taskOnly := range []bool{false, true} {
		for _, sizeLimit := range []int{0, 1024} {
			for _, tt := range tests {
				t.Run(fmt.Sprintf("taskOnly=%t/limit=%d/%s", taskOnly, sizeLimit, tt.name), func(t *testing.T) {
					terminalHook := make(chan TaskMetrics, 1)
					hooks := &TaskHooks{}
					hooks.AddOnTaskCompleted(func(_ context.Context, metrics TaskMetrics) { terminalHook <- metrics })
					hooks.AddOnTaskFailed(func(_ context.Context, metrics TaskMetrics) { terminalHook <- metrics })
					srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true),
						WithTasksExtension(), WithTaskHooks(hooks), WithToolResultSizeLimit(sizeLimit))
					tool := mcp.NewTool("output", mcp.WithTaskSupport(mcp.TaskSupportOptional))
					if taskOnly {
						srv.AddTaskTool(tool, func(context.Context, mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
							return &mcp.CreateTaskResult{StructuredContent: tt.output}, nil
						})
					} else {
						srv.AddTool(tool, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
							return &mcp.CallToolResult{StructuredContent: tt.output}, nil
						})
					}
					ctx := buildModernContext(t.Context(), srv)
					created, reqErr := srv.handleToolCall(ctx, 1, mcp.CallToolRequest{
						Params: mcp.CallToolParams{Name: "output"},
					})
					require.Nil(t, reqErr)
					taskID := created.(*mcp.CreateTaskResult).Task.TaskId
					var metrics TaskMetrics
					select {
					case metrics = <-terminalHook:
					case <-time.After(5 * time.Second):
						t.Fatal("timeout waiting for terminal task hook")
					}
					result, reqErr := srv.handleGetTask(ctx, 2, mcp.GetTaskRequest{
						Params: mcp.GetTaskParams{TaskId: taskID},
					})
					require.Nil(t, reqErr)
					assert.Equal(t, taskID, metrics.TaskID)
					if tt.wantFailure {
						assert.Equal(t, mcp.TaskStatusFailed, result.Status)
						assert.Equal(t, mcp.TaskStatusFailed, metrics.Status)
						require.Error(t, metrics.Error)
						assert.Contains(t, metrics.Error.Error(), "tool result is not JSON-encodable")
						require.NotNil(t, result.TaskError)
						assert.Equal(t, mcp.INTERNAL_ERROR, result.TaskError.Code)
						assert.Contains(t, result.TaskError.Message, "tool result is not JSON-encodable")
						assert.Empty(t, result.TaskResult)
					} else {
						assert.Equal(t, mcp.TaskStatusCompleted, result.Status)
						assert.Equal(t, mcp.TaskStatusCompleted, metrics.Status)
						assert.NoError(t, metrics.Error)
						assert.Nil(t, result.TaskError)
						var output mcp.CallToolResult
						require.NoError(t, json.Unmarshal(result.TaskResult, &output))
						assert.Equal(t, tt.output, output.StructuredContent)
					}
				})
			}
		}
	}
}

// addTaskWorkTool registers a tool named "work" that runs as a task, either
// through AddTaskTool or as a regular tool with optional task support.
func addTaskWorkTool(s *MCPServer, taskTool bool, handle func(ctx context.Context) (string, error)) {
	if taskTool {
		s.AddTaskTool(mcp.NewTool("work", mcp.WithTaskSupport(mcp.TaskSupportRequired)),
			func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
				text, err := handle(ctx)
				if err != nil {
					return nil, err
				}
				return &mcp.CreateTaskResult{Content: []mcp.Content{mcp.NewTextContent(text)}}, nil
			})
		return
	}
	s.AddTool(mcp.NewTool("work", mcp.WithTaskSupport(mcp.TaskSupportOptional)),
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			text, err := handle(ctx)
			if err != nil {
				return nil, err
			}
			return mcp.NewToolResultText(text), nil
		})
}

// callWorkAsTask sends a task-augmented tools/call for "work" through
// HandleMessage and returns the created task's ID.
func callWorkAsTask(ctx context.Context, t *testing.T, s *MCPServer) string {
	t.Helper()
	response := s.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"work","task":{}}}`))
	jsonResp, ok := response.(mcp.JSONRPCResponse)
	require.True(t, ok, "expected JSONRPCResponse, got %T: %+v", response, response)
	created, ok := jsonResp.Result.(*mcp.CreateTaskResult)
	require.True(t, ok, "expected *mcp.CreateTaskResult, got %T", jsonResp.Result)
	return created.Task.TaskId
}

// TestTaskAugmentedToolCall_OutlivesRequest verifies that a task keeps running
// after HandleMessage has returned the CreateTaskResult and the caller has
// cancelled the request context, and that the task still sees that context's
// values.
func TestTaskAugmentedToolCall_OutlivesRequest(t *testing.T) {
	type ctxKey struct{}

	tests := []struct {
		name     string
		taskTool bool
	}{
		{name: "task tool", taskTool: true},
		{name: "regular tool with optional task support", taskTool: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))

			release := make(chan struct{})
			addTaskWorkTool(s, tt.taskTool, func(ctx context.Context) (string, error) {
				<-release
				if err := ctx.Err(); err != nil {
					return "", err
				}
				value, _ := ctx.Value(ctxKey{}).(string)
				return value, nil
			})

			requestCtx, endRequest := context.WithCancel(context.WithValue(t.Context(), ctxKey{}, "request value"))
			taskID := callWorkAsTask(requestCtx, t, s)
			// The request is over once the CreateTaskResult is written.
			endRequest()
			close(release)

			resultCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			response := s.HandleMessage(resultCtx, fmt.Appendf(nil,
				`{"jsonrpc":"2.0","id":2,"method":"tasks/result","params":{"taskId":%q}}`, taskID))
			jsonResp, ok := response.(mcp.JSONRPCResponse)
			require.True(t, ok, "expected JSONRPCResponse, got %T: %+v", response, response)
			result, ok := jsonResp.Result.(mcp.TaskResultResult)
			require.True(t, ok, "expected mcp.TaskResultResult, got %T", jsonResp.Result)

			task, _, err := s.getTask(t.Context(), taskID)
			require.NoError(t, err)
			assert.Equal(t, mcp.TaskStatusCompleted, task.Status, task.StatusMessage)
			require.Len(t, result.Content, 1)
			text, ok := result.Content[0].(mcp.TextContent)
			require.True(t, ok, "expected TextContent, got %T", result.Content[0])
			assert.Equal(t, "request value", text.Text)
		})
	}
}

// TestTaskAugmentedToolCall_TasksCancelStopsHandler verifies that tasks/cancel
// still cancels the context a task runs under.
func TestTaskAugmentedToolCall_TasksCancelStopsHandler(t *testing.T) {
	tests := []struct {
		name     string
		taskTool bool
	}{
		{name: "task tool", taskTool: true},
		{name: "regular tool with optional task support", taskTool: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))

			started := make(chan struct{})
			stopped := make(chan error, 1)
			addTaskWorkTool(s, tt.taskTool, func(ctx context.Context) (string, error) {
				close(started)
				<-ctx.Done()
				stopped <- ctx.Err()
				return "", ctx.Err()
			})

			taskID := callWorkAsTask(t.Context(), t, s)

			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("task handler did not start")
			}

			response := s.HandleMessage(t.Context(), fmt.Appendf(nil,
				`{"jsonrpc":"2.0","id":2,"method":"tasks/cancel","params":{"taskId":%q}}`, taskID))
			_, ok := response.(mcp.JSONRPCResponse)
			require.True(t, ok, "expected JSONRPCResponse, got %T: %+v", response, response)

			select {
			case err := <-stopped:
				assert.ErrorIs(t, err, context.Canceled)
			case <-time.After(2 * time.Second):
				t.Fatal("tasks/cancel did not cancel the task's context")
			}

			task, _, err := s.getTask(t.Context(), taskID)
			require.NoError(t, err)
			assert.Equal(t, mcp.TaskStatusCancelled, task.Status)
			assert.Equal(t, "Task cancelled by request", task.StatusMessage)
		})
	}
}

func TestRegularToolAsTaskChecksStateBeforeRound(t *testing.T) {
	tests := []struct {
		name     string
		status   mcp.TaskStatus
		wantCall bool
	}{
		{name: "live task", status: mcp.TaskStatusCompleted, wantCall: true},
		{name: "cancelled task", status: mcp.TaskStatusCancelled},
		{name: "expired task", status: mcp.TaskStatusCancelled},
		{name: "completed task", status: mcp.TaskStatusCompleted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ready := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			resume := func() { releaseOnce.Do(func() { close(release) }) }
			srv := NewMCPServer("test", "1.0.0", WithTasksExtension(),
				WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
					close(ready)
					<-release
					return next
				}))
			ctx := buildModernContext(t.Context(), srv)
			entry, err := srv.createTask(ctx, "round-guard", "work", nil, nil)
			require.NoError(t, err)
			t.Cleanup(func() {
				_ = srv.cancelTaskEntry(ctx, entry, "test cleanup", false)
				resume()
			})
			var called atomic.Bool
			returned := make(chan struct{})
			go func() {
				defer close(returned)
				srv.executeRegularToolAsTask(ctx, entry, ServerTool{
					Tool: mcp.NewTool("work", mcp.WithTaskSupport(mcp.TaskSupportOptional)),
					Handler: func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						called.Store(true)
						return mcp.NewToolResultText("done"), nil
					},
				}, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "work"}})
			}()
			select {
			case <-ready:
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not reach middleware setup")
			}
			switch tt.name {
			case "cancelled task":
				_, reqErr := srv.handleCancelTask(ctx, 1, mcp.CancelTaskRequest{Params: mcp.CancelTaskParams{TaskId: entry.task.TaskId}})
				require.Nil(t, reqErr)
			case "expired task":
				srv.scheduleTaskCleanup(entry.task.TaskId, entry, 0)
			case "completed task":
				srv.completeTask(entry, mcp.NewToolResultText("already done"), nil)
			}
			resume()
			select {
			case <-returned:
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not exit")
			}
			assert.Equal(t, tt.wantCall, called.Load())
			srv.tasksMu.RLock()
			assert.Equal(t, tt.status, entry.task.Status)
			assert.True(t, entry.completed)
			assert.Zero(t, srv.activeTasks)
			srv.tasksMu.RUnlock()
		})
	}
}

// TestTaskCancelledBeforeWorkerStarts verifies that a task cancelled through
// tasks/cancel before its worker registers a cancel func never runs its handler.
func TestTaskCancelledBeforeWorkerStarts(t *testing.T) {
	for _, taskTool := range []bool{true, false} {
		name := "regular tool"
		if taskTool {
			name = "task tool"
		}
		t.Run(name, func(t *testing.T) {
			s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
			const taskID = "cancel-before-start"
			entry, err := s.createTask(t.Context(), taskID, "work", nil, nil)
			require.NoError(t, err)
			require.NoError(t, s.cancelTask(t.Context(), taskID, false))

			var called atomic.Bool
			request := mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "work"}}
			if taskTool {
				s.executeTaskTool(t.Context(), entry, ServerTaskTool{
					Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
						called.Store(true)
						return &mcp.CreateTaskResult{}, nil
					},
				}, request)
			} else {
				s.executeRegularToolAsTask(t.Context(), entry, ServerTool{
					Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						called.Store(true)
						return mcp.NewToolResultText("done"), nil
					},
				}, request)
			}

			assert.False(t, called.Load(), "handler must not run for a task cancelled before it started")
			task, _, err := s.getTask(t.Context(), taskID)
			require.NoError(t, err)
			assert.Equal(t, mcp.TaskStatusCancelled, task.Status)
			assert.Zero(t, s.activeTasks)
		})
	}
}

func TestTaskExpiredBeforeWorkerStarts(t *testing.T) {
	tests := []struct {
		name     string
		taskTool bool
	}{
		{name: "task tool", taskTool: true},
		{name: "regular tool", taskTool: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true), WithMaxConcurrentTasks(1))
			const taskID = "expire-before-start"
			entry, err := s.createTask(t.Context(), taskID, "work", nil, nil)
			require.NoError(t, err)
			s.scheduleTaskCleanup(taskID, entry, 0)
			require.False(t, entry.completed)

			var called atomic.Bool
			request := mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "work"}}
			if tt.taskTool {
				s.executeTaskTool(t.Context(), entry, ServerTaskTool{
					Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
						called.Store(true)
						return &mcp.CreateTaskResult{}, nil
					},
				}, request)
			} else {
				s.executeRegularToolAsTask(t.Context(), entry, ServerTool{
					Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						called.Store(true)
						return mcp.NewToolResultText("done"), nil
					},
				}, request)
			}

			assert.False(t, called.Load(), "handler must not run for a task expired before it started")
			_, _, err = s.getTask(t.Context(), taskID)
			assert.ErrorContains(t, err, "task has expired")
			select {
			case <-entry.done:
			default:
				t.Error("expired task must unblock result waiters")
			}
			nextEntry, err := s.createTask(t.Context(), "next-task", "work", nil, nil)
			require.NoError(t, err, "expired task must release its concurrent task slot")
			s.completeTask(nextEntry, nil, nil)
		})
	}
}

type cancelHookCtxKey struct{}

func TestTaskWorkerCancelHookGetsDetachedContext(t *testing.T) {
	tests := []struct {
		name          string
		taskTool      bool
		expireFirst   bool
		handlerReturn error
	}{
		{name: "task tool expired before start", taskTool: true, expireFirst: true},
		{name: "regular tool expired before start", taskTool: false, expireFirst: true},
		{name: "task tool handler deadline", taskTool: true, handlerReturn: context.DeadlineExceeded},
		{name: "regular tool handler deadline", taskTool: false, handlerReturn: context.DeadlineExceeded},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			type hookCall struct {
				err   error
				value any
			}
			calls := make(chan hookCall, 1)
			hooks := &TaskHooks{}
			hooks.AddOnTaskCancelled(func(ctx context.Context, metrics TaskMetrics) {
				calls <- hookCall{err: ctx.Err(), value: ctx.Value(cancelHookCtxKey{})}
			})
			s := NewMCPServer("test", "1.0.0", WithTaskHooks(hooks), WithTaskCapabilities(true, true, true))

			// The tools/call request has returned by the time the worker
			// cancels the task.
			requestCtx, endRequest := context.WithCancel(context.WithValue(t.Context(), cancelHookCtxKey{}, "request"))
			const taskID = "cancel-hook-ctx"
			entry, err := s.createTask(requestCtx, taskID, "work", nil, nil)
			require.NoError(t, err)
			endRequest()
			if tt.expireFirst {
				s.scheduleTaskCleanup(taskID, entry, 0)
			}

			request := mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "work"}}
			if tt.taskTool {
				s.executeTaskTool(requestCtx, entry, ServerTaskTool{
					Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
						return nil, tt.handlerReturn
					},
				}, request)
			} else {
				s.executeRegularToolAsTask(requestCtx, entry, ServerTool{
					Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						return nil, tt.handlerReturn
					},
				}, request)
			}

			select {
			case call := <-calls:
				assert.NoError(t, call.err, "cancel hook must not get the ended request's cancellation")
				assert.Equal(t, "request", call.value, "cancel hook must keep the request's values")
			case <-time.After(time.Second):
				t.Fatal("cancel hook did not run")
			}
		})
	}
}

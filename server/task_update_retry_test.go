package server

import (
	"context"
	"encoding/json"
	"maps"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestUpdateTask_DecodesAnswersBeforeCommitting(t *testing.T) {
	elicitationRequest := mcp.NewElicitationInputRequest(mcp.ElicitationParams{Mode: mcp.ElicitationModeForm, Message: "Continue?"})
	tests := []struct {
		name    string
		request mcp.InputRequest
		valid   json.RawMessage
		invalid json.RawMessage
	}{
		{name: "elicitation", request: elicitationRequest,
			valid: json.RawMessage(`{"action":"accept","content":{"approved":true}}`), invalid: json.RawMessage("42")},
		{name: "sampling", request: mcp.NewSamplingInputRequest(mcp.CreateMessageParams{}),
			valid: json.RawMessage(`{"role":"assistant","content":{"type":"text","text":"done"},"model":"test"}`), invalid: json.RawMessage("false")},
		{name: "roots", request: mcp.NewRootsInputRequest(),
			valid: json.RawMessage(`{"roots":[{"uri":"file:///workspace"}]}`), invalid: json.RawMessage(`{"roots":42}`)},
		{name: "null elicitation", request: elicitationRequest,
			valid: json.RawMessage(`{"action":"accept"}`), invalid: json.RawMessage("null")},
		{name: "missing elicitation action", request: elicitationRequest,
			valid: json.RawMessage(`{"action":"accept"}`), invalid: json.RawMessage("{}")},
		{name: "null elicitation action", request: elicitationRequest,
			valid: json.RawMessage(`{"action":"accept"}`), invalid: json.RawMessage(`{"action":null}`)},
		{name: "invalid elicitation action", request: elicitationRequest,
			valid: json.RawMessage(`{"action":"accept"}`), invalid: json.RawMessage(`{"action":"approve"}`)},
		{name: "decline is valid", request: elicitationRequest,
			valid: json.RawMessage(`{"action":"decline"}`), invalid: json.RawMessage("null")},
		{name: "cancel is valid", request: elicitationRequest,
			valid: json.RawMessage(`{"action":"cancel"}`), invalid: json.RawMessage("null")},
	}
	for _, tt := range tests {
		for _, initial := range []string{"no accepted answers", "previously accepted answer"} {
			t.Run(tt.name+"/"+initial, func(t *testing.T) {
				srv := NewMCPServer("test", "1.0.0", WithTasksExtension())
				ctx := buildModernContext(t.Context(), srv)
				entry, err := srv.createTask(ctx, "decode-before-commit", "work", nil, nil)
				require.NoError(t, err)
				t.Cleanup(func() { _ = srv.cancelTaskEntry(ctx, entry, "test cleanup", false) })
				srv.tasksMu.Lock()
				entry.task.Status = mcp.TaskStatusInputRequired
				entry.inputRequests = mcp.InputRequests{"A": tt.request, "B": tt.request}
				if initial == "previously accepted answer" {
					entry.inputResponses = answerFor("prior")
				}
				originalTask := entry.task
				originalRequests := maps.Clone(entry.inputRequests)
				originalResponses := maps.Clone(entry.inputResponses)
				srv.tasksMu.Unlock()
				update := func(responses map[string]json.RawMessage) mcp.JSONRPCMessage {
					wire, err := json.Marshal(map[string]any{
						"jsonrpc": "2.0", "id": 1, "method": mcp.MethodTasksUpdate,
						"params": map[string]any{"taskId": entry.task.TaskId, "_meta": modernTaskMeta(), "inputResponses": responses},
					})
					require.NoError(t, err)
					return srv.HandleMessage(ctx, wire)
				}
				response := update(map[string]json.RawMessage{"A": tt.valid, "B": tt.invalid})
				rejected, ok := response.(mcp.JSONRPCError)
				require.True(t, ok, "malformed update must be rejected, got %T", response)
				assert.Equal(t, mcp.INVALID_PARAMS, rejected.Error.Code)
				assert.Contains(t, rejected.Error.Message, string(tt.request.Method))
				srv.tasksMu.RLock()
				assert.Equal(t, originalTask, entry.task)
				assert.Equal(t, originalRequests, entry.inputRequests)
				assert.Equal(t, originalResponses, entry.inputResponses, "a rejected update must not commit any answer")
				srv.tasksMu.RUnlock()
				select {
				case <-entry.inputReady:
					t.Error("rejected update must not signal resume")
				default:
				}

				response = update(map[string]json.RawMessage{"A": tt.valid, "unknown": tt.invalid})
				require.IsType(t, mcp.JSONRPCResponse{}, response)
				srv.tasksMu.RLock()
				assert.Equal(t, mcp.TaskStatusInputRequired, entry.task.Status)
				assert.Equal(t, mcp.InputRequests{"B": tt.request}, entry.inputRequests)
				accepted := entry.inputResponses["A"]
				assert.NotContains(t, entry.inputResponses, "unknown")
				srv.tasksMu.RUnlock()
				switch tt.request.Method {
				case mcp.MethodElicitationCreate:
					assert.NotNil(t, accepted.Elicitation)
				case mcp.MethodSamplingCreateMessage:
					assert.NotNil(t, accepted.Sampling)
				case mcp.MethodListRoots:
					assert.NotNil(t, accepted.Roots)
				}
				select {
				case <-entry.inputReady:
					t.Error("partial update must not signal resume")
				default:
				}

				response = update(map[string]json.RawMessage{"A": tt.invalid, "B": tt.valid})
				require.IsType(t, mcp.JSONRPCResponse{}, response, "corrected B must be accepted and already-answered A ignored")
				srv.tasksMu.RLock()
				assert.Equal(t, mcp.TaskStatusWorking, entry.task.Status)
				assert.Empty(t, entry.inputRequests)
				assert.Equal(t, accepted, entry.inputResponses["A"], "duplicate must not replace an accepted answer")
				if initial == "previously accepted answer" {
					assert.Equal(t, originalResponses["prior"], entry.inputResponses["prior"])
				}
				srv.tasksMu.RUnlock()
				select {
				case <-entry.inputReady:
				default:
					t.Error("all valid answers must signal resume")
				}
			})
		}
	}
}

func TestUpdateTask_RejectsInvalidTypedElicitation(t *testing.T) {
	tests := []struct {
		name     string
		response mcp.InputResponse
	}{
		{name: "missing variant"},
		{name: "missing action", response: mcp.NewElicitationInputResponse(mcp.ElicitationResult{})},
		{name: "invalid action", response: mcp.NewElicitationInputResponse(mcp.ElicitationResult{
			ElicitationResponse: mcp.ElicitationResponse{Action: "approve"},
		})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewMCPServer("test", "1.0.0", WithTasksExtension())
			ctx := buildModernContext(t.Context(), srv)
			entry, err := srv.createTask(ctx, "typed-answer", "work", nil, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = srv.cancelTaskEntry(ctx, entry, "test cleanup", false) })
			srv.tasksMu.Lock()
			entry.task.Status = mcp.TaskStatusInputRequired
			entry.inputRequests = mcp.InputRequests{"confirm": mcp.NewElicitationInputRequest(mcp.ElicitationParams{Message: "Continue?"})}
			srv.tasksMu.Unlock()
			_, reqErr := srv.handleUpdateTask(ctx, 1, mcp.UpdateTaskRequest{
				Params: mcp.UpdateTaskParams{TaskId: entry.task.TaskId, InputResponses: mcp.InputResponses{"confirm": tt.response}},
			})
			require.NotNil(t, reqErr)
			assert.Equal(t, mcp.INVALID_PARAMS, reqErr.code)
			srv.tasksMu.RLock()
			assert.Equal(t, mcp.TaskStatusInputRequired, entry.task.Status)
			assert.Contains(t, entry.inputRequests, "confirm")
			assert.Nil(t, entry.inputResponses)
			srv.tasksMu.RUnlock()
			_, reqErr = srv.handleUpdateTask(ctx, 2, mcp.UpdateTaskRequest{
				Params: mcp.UpdateTaskParams{TaskId: entry.task.TaskId, InputResponses: answerFor("confirm")},
			})
			require.Nil(t, reqErr, "a corrected typed answer must still be accepted")
			srv.tasksMu.RLock()
			assert.Equal(t, mcp.TaskStatusWorking, entry.task.Status)
			assert.Empty(t, entry.inputRequests)
			srv.tasksMu.RUnlock()
		})
	}
}

func TestUpdateTask_RequiresInputResponsesObject(t *testing.T) {
	tests := []struct {
		name      string
		include   bool
		responses mcp.InputResponses
		wantError bool
	}{
		{name: "omitted", wantError: true},
		{name: "null", include: true, wantError: true},
		{name: "empty object", include: true, responses: mcp.InputResponses{}},
	}
	for _, status := range []mcp.TaskStatus{mcp.TaskStatusWorking, mcp.TaskStatusInputRequired} {
		for _, tt := range tests {
			t.Run(string(status)+"/"+tt.name, func(t *testing.T) {
				var beforeCalls, afterCalls int
				hooks := &Hooks{}
				hooks.AddBeforeUpdateTask(func(context.Context, any, *mcp.UpdateTaskRequest) { beforeCalls++ })
				hooks.AddAfterUpdateTask(func(context.Context, any, *mcp.UpdateTaskRequest, *mcp.UpdateTaskResult) { afterCalls++ })
				srv := NewMCPServer("test", "1.0.0", WithTasksExtension(), WithHooks(hooks))
				ctx := buildModernContext(t.Context(), srv)
				entry, err := srv.createTask(ctx, "task", "tool", nil, nil)
				require.NoError(t, err)
				t.Cleanup(func() { _ = srv.cancelTask(ctx, "task", false) })
				srv.tasksMu.Lock()
				entry.task.Status = status
				if status == mcp.TaskStatusInputRequired {
					entry.inputRequests = mcp.InputRequests{"confirm": mcp.NewRootsInputRequest()}
				}
				srv.tasksMu.Unlock()
				params := map[string]any{"taskId": "task", "_meta": modernTaskMeta()}
				if tt.include {
					params["inputResponses"] = tt.responses
				}
				wire, err := json.Marshal(map[string]any{
					"jsonrpc": "2.0", "id": 1, "method": mcp.MethodTasksUpdate, "params": params,
				})
				require.NoError(t, err)
				response := srv.HandleMessage(ctx, wire)
				if tt.wantError {
					got, ok := response.(mcp.JSONRPCError)
					require.True(t, ok, "got %T", response)
					assert.Equal(t, mcp.INVALID_PARAMS, got.Error.Code)
					assert.Contains(t, got.Error.Message, "inputResponses")
					assert.Zero(t, beforeCalls, "invalid parameters must not reach dispatch hooks")
					assert.Zero(t, afterCalls)
				} else {
					got, ok := response.(mcp.JSONRPCResponse)
					require.True(t, ok, "got %T", response)
					result, ok := got.Result.(mcp.UpdateTaskResult)
					require.True(t, ok, "got %T", got.Result)
					assert.Equal(t, mcp.ResultTypeComplete, result.ResultType)
					assert.Equal(t, 1, beforeCalls)
					assert.Equal(t, 1, afterCalls)
				}
				srv.tasksMu.RLock()
				currentStatus := entry.task.Status
				pending := len(entry.inputRequests)
				accepted := len(entry.inputResponses)
				srv.tasksMu.RUnlock()
				assert.Equal(t, status, currentStatus)
				assert.Zero(t, accepted)
				if status == mcp.TaskStatusInputRequired {
					assert.Equal(t, 1, pending, "an empty update must leave the input outstanding")
				}
			})
		}
	}
}

// TestUpdateTask_AcksWhenNotAwaitingInput retries an accepted answer while the
// task is working and completed, without resuming the handler again.
func TestUpdateTask_AcksWhenNotAwaitingInput(t *testing.T) {
	srv := NewMCPServer("ack-test", "1.0.0", WithTaskCapabilities(true, true, true), WithTasksExtension())
	block := make(chan struct{})
	var calls atomic.Int32
	srv.AddTool(
		mcp.NewTool("slow", mcp.WithTaskSupport(mcp.TaskSupportOptional)),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			calls.Add(1)
			if _, answered := req.Params.InputResponses["confirm"]; !answered {
				return NewInputRequestBuilder("approval").Elicit("confirm", mcp.ElicitationParams{
					Mode:            mcp.ElicitationModeForm,
					Message:         "Proceed?",
					RequestedSchema: map[string]any{"type": "object"},
				}).ToolResult(), nil
			}
			select {
			case <-block:
				return mcp.NewToolResultText("done"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})

	ctx := buildModernContext(t.Context(), srv)
	created, reqErr := srv.handleToolCall(ctx, 1, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "slow"}})
	require.Nil(t, reqErr)
	task, ok := created.(*mcp.CreateTaskResult)
	require.True(t, ok, "got %T", created)
	taskID := task.Task.TaskId
	t.Cleanup(func() { _ = srv.cancelTask(ctx, taskID, false) })

	require.Eventually(t, func() bool {
		got, e := srv.handleGetTask(ctx, 2, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
		return e == nil && got.Status == mcp.TaskStatusInputRequired
	}, 5*time.Second, 10*time.Millisecond)

	update := mcp.UpdateTaskRequest{Params: mcp.UpdateTaskParams{TaskId: taskID, InputResponses: answerFor("confirm")}}
	// Discard the first acknowledgement to model a lost response.
	_, reqErr = srv.handleUpdateTask(ctx, 3, update)
	require.Nil(t, reqErr)
	require.Eventually(t, func() bool {
		got, e := srv.handleGetTask(ctx, 4, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
		return e == nil && got.Status == mcp.TaskStatusWorking && calls.Load() == 2
	}, 5*time.Second, 10*time.Millisecond)

	result, reqErr := srv.handleUpdateTask(ctx, 5, update)
	require.Nil(t, reqErr, "retry on a working task must ack")
	require.NotNil(t, result)
	assert.Equal(t, mcp.ResultTypeComplete, result.GetResultType())
	got, reqErr := srv.handleGetTask(ctx, 6, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
	require.Nil(t, reqErr)
	assert.Equal(t, mcp.TaskStatusWorking, got.Status)

	close(block)
	require.Eventually(t, func() bool {
		got, e := srv.handleGetTask(ctx, 7, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
		return e == nil && got.Status == mcp.TaskStatusCompleted
	}, 5*time.Second, 10*time.Millisecond)
	result, reqErr = srv.handleUpdateTask(ctx, 8, update)
	require.Nil(t, reqErr, "retry on a completed task must ack")
	require.NotNil(t, result)
	assert.Equal(t, mcp.ResultTypeComplete, result.GetResultType())
	got, reqErr = srv.handleGetTask(ctx, 9, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
	require.Nil(t, reqErr)
	assert.Equal(t, mcp.TaskStatusCompleted, got.Status)
	assert.NotNil(t, got.TaskResult)
	assert.Equal(t, int32(2), calls.Load(), "retries must not re-invoke the handler")

	_, reqErr = srv.handleUpdateTask(ctx, 10, mcp.UpdateTaskRequest{Params: mcp.UpdateTaskParams{TaskId: "does-not-exist"}})
	require.NotNil(t, reqErr)
	assert.Equal(t, mcp.INVALID_PARAMS, reqErr.code)
}

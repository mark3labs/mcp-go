package server

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetTaskHookCannotChangeNestedInputs(t *testing.T) {
	tests := []struct {
		name    string
		request mcp.InputRequest
		mutate  func(mcp.InputRequest)
	}{
		{
			name: "elicitation",
			request: mcp.NewElicitationInputRequest(mcp.ElicitationParams{
				Message: "original message",
				Meta: &mcp.Meta{AdditionalFields: map[string]any{
					"tags": []any{"original"}, "sequence": int64(9007199254740993),
				}},
				RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{
					"answer": map[string]any{
						"type": "integer", "enum": []any{int64(9007199254740993)},
						"minimum": int64(-9007199254740993), "maximum": int64(9007199254740993),
						"multipleOf": json.Number("0.12345678901234567890123456789"),
					},
				}},
			}),
			mutate: func(request mcp.InputRequest) {
				request.Elicitation.Message = "changed"
				request.Elicitation.Meta.AdditionalFields["tags"].([]any)[0] = "changed"
				request.Elicitation.Meta.AdditionalFields["sequence"] = json.Number("1")
				properties := request.Elicitation.RequestedSchema.(map[string]any)["properties"].(map[string]any)
				answer := properties["answer"].(map[string]any)
				answer["enum"].([]any)[0] = "changed"
				answer["maximum"] = json.Number("1")
			},
		},
		{
			name: "sampling",
			request: mcp.NewSamplingInputRequest(mcp.CreateMessageParams{
				SystemPrompt: "original",
				Messages: []mcp.SamplingMessage{{Role: mcp.RoleUser, Content: map[string]any{
					"type": "text", "text": "original", "annotations": map[string]any{"audience": []any{"user"}},
				}}},
				ModelPreferences: &mcp.ModelPreferences{Hints: []mcp.ModelHint{{Name: "original"}}},
				StopSequences:    []string{"original"},
				Metadata:         map[string]any{"tags": []any{"original"}},
				Tools: []mcp.Tool{mcp.NewTool("original", mcp.WithNumber("answer",
					func(schema map[string]any) { schema["enum"] = []any{int64(9007199254740993)} },
					mcp.Max(int64(9007199254740993)),
					mcp.Min(int64(-9007199254740993))))},
				ToolChoice: &mcp.ToolChoice{Mode: mcp.ToolChoiceModeAuto},
			}),
			mutate: func(request mcp.InputRequest) {
				request.Sampling.SystemPrompt = "changed"
				request.Sampling.Messages[0].Role = mcp.RoleAssistant
				content := request.Sampling.Messages[0].Content.(map[string]any)
				content["text"] = "changed"
				content["annotations"].(map[string]any)["audience"].([]any)[0] = "assistant"
				request.Sampling.ModelPreferences.Hints[0].Name = "changed"
				request.Sampling.StopSequences[0] = "changed"
				request.Sampling.Metadata.(map[string]any)["tags"].([]any)[0] = "changed"
				request.Sampling.Tools[0].Name = "changed"
				request.Sampling.Tools[0].InputSchema.Properties["answer"].(map[string]any)["enum"] = []any{"changed"}
				request.Sampling.Tools[0].InputSchema.Properties["answer"].(map[string]any)["maximum"] = json.Number("1")
				request.Sampling.ToolChoice.Mode = mcp.ToolChoiceModeNone
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hooks := &Hooks{}
			var hookResult *mcp.GetTaskResult
			hooks.AddAfterGetTask(func(_ context.Context, _ any, _ *mcp.GetTaskRequest, result *mcp.GetTaskResult) {
				hookResult = result
				tt.mutate(result.InputRequests["A"])
			})
			srv := NewMCPServer("test", "1.0.0", WithTasksExtension(), WithHooks(hooks))
			ctx := buildModernContext(t.Context(), srv)
			entry, err := srv.createTask(ctx, "nested-snapshot", "work", nil, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = srv.cancelTaskEntry(ctx, entry, "test cleanup", false) })
			srv.tasksMu.Lock()
			entry.task.Status = mcp.TaskStatusInputRequired
			entry.inputRequests = mcp.InputRequests{"A": tt.request}
			srv.tasksMu.Unlock()
			original, err := json.Marshal(entry.inputRequests)
			require.NoError(t, err)
			earlier, reqErr := srv.handleGetTask(ctx, 1, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: entry.task.TaskId}})
			require.Nil(t, reqErr)
			if tt.name == "elicitation" {
				assert.Equal(t, json.Number("9007199254740993"), earlier.InputRequests["A"].Elicitation.Meta.AdditionalFields["sequence"])
				schema := earlier.InputRequests["A"].Elicitation.RequestedSchema.(map[string]any)
				answer := schema["properties"].(map[string]any)["answer"].(map[string]any)
				assert.Equal(t, json.Number("9007199254740993"), answer["maximum"])
				assert.Equal(t, json.Number("-9007199254740993"), answer["minimum"])
				assert.Equal(t, json.Number("0.12345678901234567890123456789"), answer["multipleOf"])
			} else {
				answer := earlier.InputRequests["A"].Sampling.Tools[0].InputSchema.Properties["answer"].(map[string]any)
				assert.Equal(t, json.Number("9007199254740993"), answer["maximum"])
				assert.Equal(t, json.Number("-9007199254740993"), answer["minimum"])
				assert.Equal(t, json.Number("9007199254740993"), answer["enum"].([]any)[0])
			}
			wire, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0", "id": 2, "method": mcp.MethodTasksGet,
				"params": map[string]any{"taskId": entry.task.TaskId, "_meta": modernTaskMeta()},
			})
			require.NoError(t, err)
			require.IsType(t, mcp.JSONRPCResponse{}, srv.HandleMessage(ctx, wire))
			require.NotNil(t, hookResult)
			modified, err := json.Marshal(hookResult.InputRequests)
			require.NoError(t, err)
			assert.NotEqual(t, string(original), string(modified), "hook must exercise nested mutations")
			for _, snapshot := range []mcp.InputRequests{entry.inputRequests, earlier.InputRequests} {
				encoded, err := json.Marshal(snapshot)
				require.NoError(t, err)
				assert.JSONEq(t, string(original), string(encoded), "task and earlier poll must retain their original parameters")
				assert.Contains(t, string(encoded), "9007199254740993")
				assert.Contains(t, string(encoded), "-9007199254740993")
				if tt.name == "elicitation" {
					assert.Contains(t, string(encoded), "0.12345678901234567890123456789")
				}
			}
		})
	}
}

func TestGetTaskUnencodableInputsReturnError(t *testing.T) {
	cycle := make(map[string]any)
	cycle["self"] = cycle
	tests := []struct {
		name    string
		request mcp.InputRequest
	}{
		{name: "elicitation schema", request: mcp.NewElicitationInputRequest(mcp.ElicitationParams{
			Message: "Continue?", RequestedSchema: func() {},
		})},
		{name: "sampling metadata", request: mcp.NewSamplingInputRequest(mcp.CreateMessageParams{
			Metadata: make(chan struct{}),
		})},
		{name: "cyclic schema", request: mcp.NewElicitationInputRequest(mcp.ElicitationParams{
			Message: "Continue?", RequestedSchema: cycle,
		})},
		{name: "invalid raw schema", request: mcp.NewElicitationInputRequest(mcp.ElicitationParams{
			Message: "Continue?", RequestedSchema: json.RawMessage("{"),
		})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hooks := &Hooks{}
			var afterCalled bool
			hooks.AddAfterGetTask(func(context.Context, any, *mcp.GetTaskRequest, *mcp.GetTaskResult) { afterCalled = true })
			srv := NewMCPServer("test", "1.0.0", WithTasksExtension(), WithHooks(hooks))
			ctx := buildModernContext(t.Context(), srv)
			entry, err := srv.createTask(ctx, "invalid-snapshot", "work", nil, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = srv.cancelTaskEntry(ctx, entry, "test cleanup", false) })
			srv.tasksMu.Lock()
			entry.task.Status = mcp.TaskStatusInputRequired
			entry.inputRequests = mcp.InputRequests{"A": tt.request}
			srv.tasksMu.Unlock()
			wire, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0", "id": 1, "method": mcp.MethodTasksGet,
				"params": map[string]any{"taskId": entry.task.TaskId, "_meta": modernTaskMeta()},
			})
			require.NoError(t, err)
			response, ok := srv.HandleMessage(ctx, wire).(mcp.JSONRPCError)
			require.True(t, ok)
			assert.Equal(t, mcp.INTERNAL_ERROR, response.Error.Code)
			assert.Contains(t, response.Error.Message, "input requests cannot be copied")
			assert.False(t, afterCalled, "an uncopyable response must not expose task parameters to hooks")
			srv.tasksMu.RLock()
			assert.Equal(t, mcp.TaskStatusInputRequired, entry.task.Status)
			assert.Len(t, entry.inputRequests, 1)
			srv.tasksMu.RUnlock()
		})
	}
}

func TestGetTaskHookCannotChangePendingInputs(t *testing.T) {
	hooks := &Hooks{}
	var hookResult *mcp.GetTaskResult
	hooks.AddAfterGetTask(func(_ context.Context, _ any, _ *mcp.GetTaskRequest, result *mcp.GetTaskResult) {
		hookResult = result
		delete(result.InputRequests, "B")
	})
	srv := NewMCPServer("test", "1.0.0", WithTasksExtension(), WithHooks(hooks))
	ctx := buildModernContext(t.Context(), srv)
	entry, err := srv.createTask(ctx, "pending-snapshot", "work", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.cancelTaskEntry(ctx, entry, "test cleanup", false) })
	srv.tasksMu.Lock()
	entry.task.Status = mcp.TaskStatusInputRequired
	entry.inputRequests = mcp.InputRequests{
		"A": mcp.NewElicitationInputRequest(mcp.ElicitationParams{Mode: mcp.ElicitationModeForm, Message: "First answer?"}),
		"B": mcp.NewElicitationInputRequest(mcp.ElicitationParams{Mode: mcp.ElicitationModeForm, Message: "Second answer?"}),
	}
	srv.tasksMu.Unlock()
	wire, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": mcp.MethodTasksGet,
		"params": map[string]any{"taskId": entry.task.TaskId, "_meta": modernTaskMeta()},
	})
	require.NoError(t, err)
	response := srv.HandleMessage(ctx, wire)
	require.IsType(t, mcp.JSONRPCResponse{}, response)
	require.NotNil(t, hookResult)
	assert.Contains(t, hookResult.InputRequests, "A")
	assert.NotContains(t, hookResult.InputRequests, "B")

	_, reqErr := srv.handleUpdateTask(ctx, 2, mcp.UpdateTaskRequest{
		Params: mcp.UpdateTaskParams{TaskId: entry.task.TaskId, InputResponses: answerFor("A")},
	})
	require.Nil(t, reqErr)
	srv.tasksMu.RLock()
	assert.Equal(t, mcp.TaskStatusInputRequired, entry.task.Status)
	assert.Len(t, entry.inputRequests, 1)
	assert.Contains(t, entry.inputRequests, "B", "the hook must not remove a task's outstanding input")
	srv.tasksMu.RUnlock()
	assert.Contains(t, hookResult.InputRequests, "A", "updates must not change the earlier response snapshot")
	select {
	case <-entry.inputReady:
		t.Error("task must not resume until B is answered")
	default:
	}

	_, reqErr = srv.handleUpdateTask(ctx, 3, mcp.UpdateTaskRequest{
		Params: mcp.UpdateTaskParams{TaskId: entry.task.TaskId, InputResponses: answerFor("B")},
	})
	require.Nil(t, reqErr)
	srv.tasksMu.RLock()
	assert.Equal(t, mcp.TaskStatusWorking, entry.task.Status)
	assert.Empty(t, entry.inputRequests)
	srv.tasksMu.RUnlock()
	select {
	case <-entry.inputReady:
	default:
		t.Error("task must resume once both inputs are answered")
	}
}

// TestUpdateTask_InvalidSamplingAnswerKeepsInputsPending verifies invalid
// sampling answers reject the whole update and can be corrected.
func TestUpdateTask_InvalidSamplingAnswerKeepsInputsPending(t *testing.T) {
	tests := []struct {
		name string
		wire string
	}{
		{name: "null", wire: `null`},
		{name: "empty object", wire: `{}`},
		{name: "numeric content", wire: `{"role":"assistant","model":"m","content":42}`},
		{name: "empty content object", wire: `{"role":"assistant","model":"m","content":{}}`},
		{name: "null content block", wire: `{"role":"assistant","model":"m","content":[null]}`},
		{name: "missing text", wire: `{"role":"assistant","model":"m","content":{"type":"text"}}`},
		{name: "embedded resource alias", wire: `{"role":"assistant","model":"m","content":{"type":"tool_result","toolUseId":"i","content":[{"type":"resource","Type":"text","text":"valid"}]}}`},
		{name: "missing model", wire: `{"role":"assistant","content":{"type":"text","text":"ok"}}`},
		{name: "missing role", wire: `{"model":"m","content":{"type":"text","text":"ok"}}`},
		{name: "missing content", wire: `{"role":"assistant","model":"m"}`},
		{name: "null content", wire: `{"role":"assistant","model":"m","content":null}`},
		{name: "invalid role", wire: `{"role":"system","model":"m","content":{}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewMCPServer("test", "1.0.0", WithTasksExtension())
			ctx := buildModernContext(t.Context(), srv)
			entry, err := srv.createTask(ctx, "null-sampling", "work", nil, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = srv.cancelTaskEntry(ctx, entry, "test cleanup", false) })
			srv.tasksMu.Lock()
			entry.task.Status = mcp.TaskStatusInputRequired
			entry.inputReady = make(chan struct{}, 1)
			entry.inputRequests = mcp.InputRequests{
				"confirm": mcp.NewElicitationInputRequest(mcp.ElicitationParams{Message: "Continue?"}),
				"sample":  mcp.NewSamplingInputRequest(mcp.CreateMessageParams{MaxTokens: 10}),
			}
			srv.tasksMu.Unlock()

			responses := answerFor("confirm")
			var sample mcp.InputResponse
			require.NoError(t, json.Unmarshal([]byte(tt.wire), &sample))
			responses["sample"] = sample
			result, reqErr := srv.handleUpdateTask(ctx, 1, mcp.UpdateTaskRequest{
				Params: mcp.UpdateTaskParams{TaskId: entry.task.TaskId, InputResponses: responses},
			})
			require.NotNil(t, reqErr)
			assert.Equal(t, mcp.INVALID_PARAMS, reqErr.code)

			assert.Nil(t, result)
			srv.tasksMu.RLock()
			assert.Equal(t, mcp.TaskStatusInputRequired, entry.task.Status)
			assert.Len(t, entry.inputRequests, 2)
			assert.Empty(t, entry.inputResponses)
			assert.Empty(t, entry.inputReady)
			srv.tasksMu.RUnlock()

			responses["sample"] = mcp.NewSamplingInputResponse(mcp.CreateMessageResult{
				Model:           "test-model",
				SamplingMessage: mcp.SamplingMessage{Role: mcp.RoleAssistant, Content: mcp.NewTextContent("answer")},
			})
			result, reqErr = srv.handleUpdateTask(ctx, 2, mcp.UpdateTaskRequest{
				Params: mcp.UpdateTaskParams{TaskId: entry.task.TaskId, InputResponses: responses},
			})
			require.Nil(t, reqErr)
			require.NotNil(t, result)
			srv.tasksMu.RLock()
			defer srv.tasksMu.RUnlock()
			assert.Equal(t, mcp.TaskStatusWorking, entry.task.Status)
			assert.Empty(t, entry.inputRequests)
			assert.Len(t, entry.inputResponses, 2)
			require.NotNil(t, entry.inputResponses["sample"].Sampling)
			assert.Equal(t, "test-model", entry.inputResponses["sample"].Sampling.Model)
			assert.Len(t, entry.inputReady, 1)

		})
	}
}

// TestUpdateTask_SamplingContentIgnoresCaseAlias checks stored answers use the
// canonical content that was validated, rather than a differently cased field.
func TestUpdateTask_SamplingContentIgnoresCaseAlias(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithTasksExtension())
	ctx := buildModernContext(t.Context(), srv)
	entry, err := srv.createTask(ctx, "sampling-content-alias", "work", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.cancelTaskEntry(ctx, entry, "test cleanup", false) })
	srv.tasksMu.Lock()
	entry.task.Status = mcp.TaskStatusInputRequired
	entry.inputReady = make(chan struct{}, 1)
	entry.inputRequests = mcp.InputRequests{
		"sample": mcp.NewSamplingInputRequest(mcp.CreateMessageParams{MaxTokens: 10}),
	}
	srv.tasksMu.Unlock()
	var responses mcp.InputResponses
	require.NoError(t, json.Unmarshal([]byte(
		`{"sample":{"role":"assistant","model":"m","content":{"type":"text","text":"valid"},"Content":42}}`), &responses))
	result, reqErr := srv.handleUpdateTask(ctx, 1, mcp.UpdateTaskRequest{
		Params: mcp.UpdateTaskParams{TaskId: entry.task.TaskId, InputResponses: responses},
	})
	require.Nil(t, reqErr)
	require.NotNil(t, result)
	srv.tasksMu.RLock()
	defer srv.tasksMu.RUnlock()
	require.NotNil(t, entry.inputResponses["sample"].Sampling)
	assert.Equal(t, mcp.TextContent{Type: mcp.ContentTypeText, Text: "valid"}, entry.inputResponses["sample"].Sampling.Content)
	assert.Equal(t, mcp.TaskStatusWorking, entry.task.Status)
	assert.Empty(t, entry.inputRequests)
	assert.Len(t, entry.inputReady, 1)
}

// taskUpdateLookupContext runs cleanup during the session check, after task
// lookup releases its read lock and before the update acquires its write lock.
type taskUpdateLookupContext struct {
	context.Context
	once    sync.Once
	cleanup func()
}

func (ctx *taskUpdateLookupContext) Value(key any) any {
	if _, ok := key.(clientSessionKey); ok {
		ctx.once.Do(ctx.cleanup)
	}
	return ctx.Context.Value(key)
}

// TestUpdateTask_RechecksRegistration verifies cleanup cannot leave an update
// acknowledging an answer or retry for a removed task.
func TestUpdateTask_RechecksRegistration(t *testing.T) {
	tests := []struct {
		name   string
		status mcp.TaskStatus
		expire bool
	}{
		{name: "registered input", status: mcp.TaskStatusInputRequired},
		{name: "expired input", status: mcp.TaskStatusInputRequired, expire: true},
		{name: "registered retry", status: mcp.TaskStatusWorking},
		{name: "expired retry", status: mcp.TaskStatusWorking, expire: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewMCPServer("test", "1.0.0", WithTasksExtension())
			ctx := buildModernContext(t.Context(), srv)
			entry, err := srv.createTask(ctx, "update-registration", "work", nil, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = srv.cancelTaskEntry(ctx, entry, "test cleanup", false) })
			srv.tasksMu.Lock()
			entry.task.Status = tt.status
			entry.inputReady = make(chan struct{}, 1)
			if tt.status == mcp.TaskStatusInputRequired {
				entry.inputRequests = mcp.InputRequests{
					"confirm": mcp.NewElicitationInputRequest(mcp.ElicitationParams{Message: "Continue?"}),
				}
			}
			srv.tasksMu.Unlock()

			lookupCtx := &taskUpdateLookupContext{Context: ctx, cleanup: func() {
				if tt.expire {
					srv.scheduleTaskCleanup(entry.task.TaskId, entry, 0)
				}
			}}
			result, reqErr := srv.handleUpdateTask(lookupCtx, 1, mcp.UpdateTaskRequest{
				Params: mcp.UpdateTaskParams{TaskId: entry.task.TaskId, InputResponses: answerFor("confirm")},
			})
			if tt.expire {
				require.NotNil(t, reqErr)
				assert.Equal(t, mcp.INVALID_PARAMS, reqErr.code)
				assert.Nil(t, result)
			} else {
				require.Nil(t, reqErr)
				require.NotNil(t, result)
			}
			srv.tasksMu.RLock()
			defer srv.tasksMu.RUnlock()
			if !tt.expire && tt.status == mcp.TaskStatusInputRequired {
				assert.Equal(t, mcp.TaskStatusWorking, entry.task.Status)
				assert.Contains(t, entry.inputResponses, "confirm")
				assert.Empty(t, entry.inputRequests)
				assert.Len(t, entry.inputReady, 1)
			} else {
				assert.Equal(t, tt.status, entry.task.Status)
				assert.Empty(t, entry.inputResponses)
				assert.Empty(t, entry.inputReady)
				if tt.status == mcp.TaskStatusInputRequired {
					assert.Contains(t, entry.inputRequests, "confirm")
				}
			}
		})
	}
}

// taskInputSelectContext pauses select evaluation until the test has queued an
// answer and, optionally, expired the task.
type taskInputSelectContext struct {
	context.Context
	ready   chan struct{}
	release chan struct{}
}

func (ctx *taskInputSelectContext) Done() <-chan struct{} {
	close(ctx.ready)
	<-ctx.release
	return ctx.Context.Done()
}

// TestAwaitTaskInput_BufferedAnswerAfterExpiry verifies that accepting the last
// answer exposes working before the waiter resumes, and that TTL removal prevents
// resumption even if inputReady wins the select.
func TestAwaitTaskInput_BufferedAnswerAfterExpiry(t *testing.T) {
	tests := []struct {
		name   string
		expire bool
	}{
		{name: "registered task resumes"},
		{name: "expired task does not resume", expire: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
			ctx := buildModernContext(t.Context(), srv)
			// Exercise both possible choices when inputReady and Done are ready.
			for i := range 50 {
				t.Run(fmt.Sprintf("attempt-%d", i), func(t *testing.T) {
					taskID := fmt.Sprintf("buffered-answer-%d", i)
					entry, err := srv.createTask(ctx, taskID, "work", nil, nil)
					require.NoError(t, err)
					taskCtx, cancel := context.WithCancel(ctx)
					srv.tasksMu.Lock()
					entry.cancelFunc = cancel
					srv.tasksMu.Unlock()
					gate := &taskInputSelectContext{
						Context: taskCtx, ready: make(chan struct{}), release: make(chan struct{}),
					}
					var releaseOnce sync.Once
					release := func() { releaseOnce.Do(func() { close(gate.release) }) }
					t.Cleanup(func() {
						cancel()
						release()
						_ = srv.cancelTaskEntry(ctx, entry, "test cleanup", false)
					})
					returned := make(chan bool, 1)
					go func() {
						_, ok := srv.awaitTaskInput(gate, entry, mcp.InputRequests{
							"confirm": mcp.NewElicitationInputRequest(mcp.ElicitationParams{
								Mode: mcp.ElicitationModeForm, Message: "Continue?",
							}),
						})
						returned <- ok
					}()
					select {
					case <-gate.ready:
					case <-time.After(time.Second):
						t.Fatal("worker did not park")
					}
					_, reqErr := srv.handleUpdateTask(ctx, 1, mcp.UpdateTaskRequest{
						Params: mcp.UpdateTaskParams{TaskId: taskID, InputResponses: answerFor("confirm")},
					})
					require.Nil(t, reqErr)
					poll, reqErr := srv.handleGetTask(ctx, 2, mcp.GetTaskRequest{
						Params: mcp.GetTaskParams{TaskId: taskID},
					})
					require.Nil(t, reqErr)
					assert.Equal(t, mcp.TaskStatusWorking, poll.Status, "last answer must update status before the waiter resumes")
					wire, err := json.Marshal(poll)
					require.NoError(t, err)
					assert.NotContains(t, string(wire), "inputRequests", "working poll must not expose fulfilled inputs")
					if tt.expire {
						srv.scheduleTaskCleanup(taskID, entry, 0)
						require.ErrorIs(t, taskCtx.Err(), context.Canceled)
						srv.tasksMu.RLock()
						registered := srv.tasks[taskID] == entry
						completed := entry.completed
						srv.tasksMu.RUnlock()
						require.False(t, registered)
						require.False(t, completed, "TTL removal does not mark the entry completed")
					}
					release()
					select {
					case ok := <-returned:
						assert.Equal(t, !tt.expire, ok, "only registered tasks may resume")
					case <-time.After(time.Second):
						t.Fatal("worker did not exit")
					}
				})
			}
		})
	}
}

// TestTaskInputRequired_RegularToolRoundTrip verifies an optional tool run as a
// task (modern, extension declared) that returns input_required.
func TestTaskInputRequired_RegularToolRoundTrip(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true), WithTasksExtension())

	const confirmKey = "confirm"
	srv.AddTool(
		mcp.NewTool("deploy", mcp.WithTaskSupport(mcp.TaskSupportOptional)),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			// Resume, the answer is present on the retry.
			if _, ok := req.Params.InputResponses[confirmKey]; ok {
				return mcp.NewToolResultText("deployed"), nil
			}
			// First call, ask for input.
			return NewInputRequestBuilder("step=1").
				Elicit(confirmKey, mcp.ElicitationParams{
					Mode:    mcp.ElicitationModeForm,
					Message: "Proceed?",
					RequestedSchema: map[string]any{
						"type":       "object",
						"properties": map[string]any{"approve": map[string]any{"type": "boolean"}},
						"required":   []string{"approve"},
					},
				}).ToolResult(), nil
		})

	ctx := buildModernContext(t.Context(), srv)

	created, reqErr := srv.handleToolCall(ctx, 1, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "deploy"},
	})
	require.Nil(t, reqErr)
	task, ok := created.(*mcp.CreateTaskResult)
	require.True(t, ok, "expected *CreateTaskResult, got %T", created)
	taskID := task.Task.TaskId

	// The async executor should park the task in input_required with the
	// pending request surfaced via tasks/get.
	require.Eventually(t, func() bool {
		got, e := srv.handleGetTask(ctx, 2, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
		return e == nil && got.Status == mcp.TaskStatusInputRequired
	}, 5*time.Second, 10*time.Millisecond)

	got, e := srv.handleGetTask(ctx, 3, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
	require.Nil(t, e)
	require.Contains(t, got.InputRequests, confirmKey, "inputRequests must surface the pending request key")

	// Answer via tasks/update.
	_, e = srv.handleUpdateTask(ctx, 4, mcp.UpdateTaskRequest{
		Params: mcp.UpdateTaskParams{
			TaskId: taskID,
			InputResponses: mcp.InputResponses{
				confirmKey: mcp.NewElicitationInputResponse(mcp.ElicitationResult{
					ElicitationResponse: mcp.ElicitationResponse{
						Action:  mcp.ElicitationResponseActionAccept,
						Content: map[string]any{"approve": true},
					},
				}),
			},
		},
	})
	require.Nil(t, e)

	// The task should resume and complete with the real result.
	require.Eventually(t, func() bool {
		got, e := srv.handleGetTask(ctx, 5, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
		return e == nil && got.Status == mcp.TaskStatusCompleted
	}, 5*time.Second, 10*time.Millisecond)

	completed, e := srv.handleGetTask(ctx, 6, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
	require.Nil(t, e)
	require.Equal(t, mcp.TaskStatusCompleted, completed.Status)
	require.NotEmpty(t, completed.TaskResult)
	var result mcp.CallToolResult
	require.NoError(t, json.Unmarshal(completed.TaskResult, &result))
	require.False(t, result.IsError)
	require.Len(t, result.Content, 1)
	text, ok := result.Content[0].(mcp.TextContent)
	require.True(t, ok)
	require.Equal(t, "deployed", text.Text)
}

// TestTaskInputRequired_PartialResponses retains partial answers until all inputs
// arrive or cancellation releases them.
func TestTaskInputRequired_PartialResponses(t *testing.T) {
	tests := []struct {
		name     string
		firstKey string
		lastKey  string
		cancel   bool
	}{
		{name: "first then second", firstKey: "first", lastKey: "second"},
		{name: "second then first", firstKey: "second", lastKey: "first"},
		{name: "cancel after first answer", firstKey: "first", lastKey: "second", cancel: true},
		{name: "cancel after second answer", firstKey: "second", lastKey: "first", cancel: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true), WithTasksExtension())
			var calls atomic.Int32
			resumed := make(chan mcp.MultiRoundTripParams, 1)
			srv.AddTool(
				mcp.NewTool("two_inputs", mcp.WithTaskSupport(mcp.TaskSupportOptional)),
				func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					if calls.Add(1) > 1 {
						resumed <- req.Params.MultiRoundTripParams
						return mcp.NewToolResultText("done"), nil
					}
					return NewInputRequestBuilder("two-inputs").
						Elicit("first", mcp.ElicitationParams{Mode: mcp.ElicitationModeForm, Message: "First?"}).
						Elicit("second", mcp.ElicitationParams{Mode: mcp.ElicitationModeForm, Message: "Second?"}).
						ToolResult(), nil
				})

			ctx := buildModernContext(t.Context(), srv)
			created, reqErr := srv.handleToolCall(ctx, 1, mcp.CallToolRequest{
				Params: mcp.CallToolParams{Name: "two_inputs"},
			})
			require.Nil(t, reqErr)
			task, ok := created.(*mcp.CreateTaskResult)
			require.True(t, ok)
			taskID := task.Task.TaskId
			t.Cleanup(func() {
				_, _ = srv.handleCancelTask(ctx, 2, mcp.CancelTaskRequest{
					Params: mcp.CancelTaskParams{TaskId: taskID},
				})
			})
			require.Eventually(t, func() bool {
				got, e := srv.handleGetTask(ctx, 3, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
				return e == nil && got.Status == mcp.TaskStatusInputRequired && len(got.InputRequests) == 2
			}, 5*time.Second, 10*time.Millisecond)

			initial, e := srv.handleGetTask(ctx, 3, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
			require.Nil(t, e)
			responses := make(mcp.InputResponses)
			for _, key := range []string{"first", "second"} {
				responses[key] = mcp.NewElicitationInputResponse(mcp.ElicitationResult{
					ElicitationResponse: mcp.ElicitationResponse{
						Action:  mcp.ElicitationResponseActionAccept,
						Content: map[string]any{"value": key},
					},
				})
			}
			update, e := srv.handleUpdateTask(ctx, 4, mcp.UpdateTaskRequest{
				Params: mcp.UpdateTaskParams{TaskId: taskID, InputResponses: mcp.InputResponses{
					tt.firstKey: responses[tt.firstKey],
				}},
			})
			require.Nil(t, e)
			require.Equal(t, mcp.ResultTypeComplete, update.GetResultType())
			// Duplicate and unknown answers must not replace accepted input or resume.
			_, e = srv.handleUpdateTask(ctx, 4, mcp.UpdateTaskRequest{
				Params: mcp.UpdateTaskParams{TaskId: taskID, InputResponses: mcp.InputResponses{
					tt.firstKey: responses[tt.lastKey],
					"unknown":   responses[tt.lastKey],
				}},
			})
			require.Nil(t, e)
			select {
			case <-resumed:
				t.Fatal("handler resumed before both inputs were answered")
			case <-time.After(100 * time.Millisecond):
			}
			require.Equal(t, int32(1), calls.Load())
			got, e := srv.handleGetTask(ctx, 5, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
			require.Nil(t, e)
			require.Equal(t, mcp.TaskStatusInputRequired, got.Status)
			require.Len(t, got.InputRequests, 1)
			require.Contains(t, got.InputRequests, tt.lastKey)
			require.Equal(t, initial.InputRequests[tt.lastKey], got.InputRequests[tt.lastKey])
			require.Len(t, initial.InputRequests, 2, "earlier poll results must remain intact")

			if tt.cancel {
				entry, err := srv.getTaskEntry(ctx, taskID)
				require.NoError(t, err)
				srv.tasksMu.RLock()
				accepted := entry.inputResponses[tt.firstKey]
				srv.tasksMu.RUnlock()
				require.Equal(t, responses[tt.firstKey], accepted, "live task must retain the accepted answer")
				_, e = srv.handleCancelTask(ctx, 6, mcp.CancelTaskRequest{
					Params: mcp.CancelTaskParams{TaskId: taskID},
				})
				require.Nil(t, e)
				_, e = srv.handleUpdateTask(ctx, 7, mcp.UpdateTaskRequest{
					Params: mcp.UpdateTaskParams{TaskId: taskID, InputResponses: responses},
				})
				require.Nil(t, e, "updates after cancellation must not restore input payloads")
				srv.tasksMu.RLock()
				inputResponses := entry.inputResponses
				inputRequests := entry.inputRequests
				srv.tasksMu.RUnlock()
				assert.Nil(t, inputResponses, "cancelled task must release accepted answers")
				assert.Nil(t, inputRequests, "cancelled task must release unanswered requests")
				terminal, err := srv.handleGetTask(ctx, 8, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
				require.Nil(t, err)
				assert.Equal(t, mcp.TaskStatusCancelled, terminal.Status)
				assert.Nil(t, terminal.InputRequests)
				assert.Len(t, got.InputRequests, 1, "cancellation must preserve earlier poll snapshots")
				assert.Contains(t, got.InputRequests, tt.lastKey)
				assert.Equal(t, int32(1), calls.Load(), "cancelled task must not resume")
				return
			}

			_, e = srv.handleUpdateTask(ctx, 6, mcp.UpdateTaskRequest{
				Params: mcp.UpdateTaskParams{TaskId: taskID, InputResponses: mcp.InputResponses{
					tt.lastKey: responses[tt.lastKey],
				}},
			})
			require.Nil(t, e)
			select {
			case retry := <-resumed:
				require.Equal(t, responses, retry.InputResponses)
				require.Equal(t, "two-inputs", retry.RequestState)
			case <-time.After(5 * time.Second):
				t.Fatal("handler did not resume after both inputs were answered")
			}
			require.Eventually(t, func() bool {
				got, e := srv.handleGetTask(ctx, 7, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
				return e == nil && got.Status == mcp.TaskStatusCompleted
			}, 5*time.Second, 10*time.Millisecond)
			require.Equal(t, int32(2), calls.Load())
		})
	}
}

// TestTaskInputRequired_CancelWhileParked verifies that cancelling a task that
// is parked in input_required transitions it to cancelled and lets the executor
// goroutine exit cleanly.
func TestTaskInputRequired_CancelWhileParked(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true), WithTasksExtension())

	var resumed atomic.Bool
	srv.AddTool(
		mcp.NewTool("waits", mcp.WithTaskSupport(mcp.TaskSupportOptional)),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if len(req.Params.InputResponses) > 0 {
				resumed.Store(true)
				return mcp.NewToolResultText("done"), nil
			}
			return NewInputRequestBuilder("").
				Elicit("x", mcp.ElicitationParams{Mode: mcp.ElicitationModeForm, Message: "?"}).
				ToolResult(), nil
		})

	ctx := buildModernContext(t.Context(), srv)

	created, reqErr := srv.handleToolCall(ctx, 1, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "waits"},
	})
	require.Nil(t, reqErr)
	taskID := created.(*mcp.CreateTaskResult).Task.TaskId

	require.Eventually(t, func() bool {
		got, e := srv.handleGetTask(ctx, 2, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
		return e == nil && got.Status == mcp.TaskStatusInputRequired
	}, 5*time.Second, 10*time.Millisecond)

	// Cancel while parked.
	_, e := srv.handleCancelTask(ctx, 3, mcp.CancelTaskRequest{Params: mcp.CancelTaskParams{TaskId: taskID}})
	require.Nil(t, e)

	require.Eventually(t, func() bool {
		got, e := srv.handleGetTask(ctx, 4, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
		return e == nil && got.Status == mcp.TaskStatusCancelled
	}, 5*time.Second, 10*time.Millisecond)

	// Give the executor a moment, it must not have resumed the handler.
	time.Sleep(50 * time.Millisecond)
	assert.False(t, resumed.Load(), "handler must not resume after cancellation")
}

// TestTaskInputRequired_SlotFreedOnExpiry verifies that TTL cleanup of a task
// parked in input_required frees its concurrency slot.
func TestTaskInputRequired_SlotFreedOnExpiry(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0",
		WithTaskCapabilities(true, true, true), WithTasksExtension(),
		WithMaxConcurrentTasks(1),
	)

	srv.AddTool(
		mcp.NewTool("ask", mcp.WithTaskSupport(mcp.TaskSupportOptional)),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if len(req.Params.InputResponses) > 0 {
				return mcp.NewToolResultText("done"), nil
			}
			return NewInputRequestBuilder("").
				Elicit("x", mcp.ElicitationParams{Mode: mcp.ElicitationModeForm, Message: "?"}).
				ToolResult(), nil
		})

	ctx := buildModernContext(t.Context(), srv)

	created, reqErr := srv.handleToolCall(ctx, 1, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "ask"},
	})
	require.Nil(t, reqErr)
	task, ok := created.(*mcp.CreateTaskResult)
	require.True(t, ok, "got %T", created)
	taskID := task.Task.TaskId
	entry, err := srv.getTaskEntry(ctx, taskID)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.cancelTaskEntry(ctx, entry, "test cleanup", false) })

	// Wait until parked in input_required (slot is held).
	require.Eventually(t, func() bool {
		got, e := srv.handleGetTask(ctx, 2, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
		return e == nil && got.Status == mcp.TaskStatusInputRequired
	}, 5*time.Second, 10*time.Millisecond)

	// Exercise TTL cleanup immediately, without waiting for a wall-clock timer.
	srv.scheduleTaskCleanup(taskID, entry, 0)
	srv.tasksMu.RLock()
	assert.NotContains(t, srv.tasks, taskID)
	assert.Contains(t, srv.expiredTasks, taskID)
	srv.tasksMu.RUnlock()
	_, reqErr = srv.handleGetTask(ctx, 3, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
	require.NotNil(t, reqErr)
	assert.Contains(t, reqErr.err.Error(), "expired")

	require.Eventually(t, func() bool {
		srv.tasksMu.RLock()
		defer srv.tasksMu.RUnlock()
		return srv.activeTasks == 0
	}, 5*time.Second, 10*time.Millisecond, "TTL cleanup must free the parked task's concurrency slot")
	created, reqErr = srv.handleToolCall(ctx, 4, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "ask"}})
	require.Nil(t, reqErr, "a replacement task must start despite the one-task limit")
	replacement, ok := created.(*mcp.CreateTaskResult)
	require.True(t, ok, "got %T", created)
	assert.NotEmpty(t, replacement.Task.TaskId)
	t.Cleanup(func() { _ = srv.cancelTask(ctx, replacement.Task.TaskId, false) })
}

// TestTaskInputRequired_LegacyFailsCleanly verifies a legacy client on the task
// path whose handler returns input_required fails with a clear error rather
// than hanging (tasks/update is modern-only, so it could never answer).
func TestTaskInputRequired_LegacyFailsCleanly(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))

	srv.AddTool(
		mcp.NewTool("ask", mcp.WithTaskSupport(mcp.TaskSupportOptional)),
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return NewInputRequestBuilder("").
				Elicit("x", mcp.ElicitationParams{Mode: mcp.ElicitationModeForm, Message: "?"}).
				ToolResult(), nil
		})

	// Legacy context (no modern protocol info) with an explicit task param.
	ctx := t.Context()
	created, reqErr := srv.handleToolCall(ctx, 1, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "ask", Task: &mcp.TaskParams{}},
	})
	require.Nil(t, reqErr)
	taskID := created.(*mcp.CreateTaskResult).Task.TaskId

	// The task must reach failed (not input_required).
	require.Eventually(t, func() bool {
		task, _, err := srv.getTask(ctx, taskID)
		return err == nil && task.Status == mcp.TaskStatusFailed
	}, 5*time.Second, 10*time.Millisecond)

	task, _, err := srv.getTask(ctx, taskID)
	require.NoError(t, err)
	assert.Equal(t, mcp.TaskStatusFailed, task.Status)
	assert.Contains(t, task.StatusMessage, "legacy task execution")
}

// TestTaskInputRequired_ValidationBlocksTaskCreation verifies that with
// WithInputSchemaValidation(), a modern call missing a required argument is
// rejected synchronously and no task is created.
func TestTaskInputRequired_ValidationBlocksTaskCreation(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0",
		WithTaskCapabilities(true, true, true), WithTasksExtension(),
		WithInputSchemaValidation(),
	)

	var handlerRan bool
	srv.AddTool(
		mcp.NewTool("needs_arg",
			mcp.WithTaskSupport(mcp.TaskSupportOptional),
			mcp.WithString("text", mcp.Required()),
		),
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			handlerRan = true
			return mcp.NewToolResultText("ok"), nil
		})

	ctx := buildModernContext(t.Context(), srv)

	// Missing the required "text" argument.
	result, reqErr := srv.handleToolCall(ctx, 1, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "needs_arg"},
	})

	// Validation returns a tool execution error result (not a task handle).
	require.Nil(t, reqErr)
	callResult, ok := result.(*mcp.CallToolResult)
	require.True(t, ok, "expected *CallToolResult (validation error), got %T", result)
	assert.True(t, callResult.IsError)

	// No task should have been created, and the handler must not have run.
	assert.False(t, handlerRan)
	srv.tasksMu.RLock()
	n := len(srv.tasks)
	srv.tasksMu.RUnlock()
	assert.Equal(t, 0, n, "no task should be created when input validation fails")
}

// TestTaskGetModern_FailedPreservesErrorDetails verifies a handler that fails
// with an exposed JSON-RPC error (NewHandlerError) keeps its code, message, and
// data through modern tasks/get instead of flattening to INTERNAL_ERROR.
// testHandlerJSONRPCError (request_error_test.go) supplies INVALID_PARAMS,
// "invalid customer ID", data {field: customer_id}.
func TestTaskGetModern_FailedPreservesErrorDetails(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true), WithTasksExtension())

	srv.AddTool(
		mcp.NewTool("fails", mcp.WithTaskSupport(mcp.TaskSupportOptional)),
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return nil, NewHandlerError(testHandlerJSONRPCError{})
		})

	ctx := buildModernContext(t.Context(), srv)

	created, reqErr := srv.handleToolCall(ctx, 1, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "fails"},
	})
	require.Nil(t, reqErr)
	taskID := created.(*mcp.CreateTaskResult).Task.TaskId

	require.Eventually(t, func() bool {
		got, e := srv.handleGetTask(ctx, 2, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
		return e == nil && got.Status == mcp.TaskStatusFailed
	}, 5*time.Second, 10*time.Millisecond)

	got, e := srv.handleGetTask(ctx, 3, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
	require.Nil(t, e)
	require.NotNil(t, got.TaskError, "failed task must carry error details")
	assert.Equal(t, mcp.INVALID_PARAMS, got.TaskError.Code, "original JSON-RPC code must be preserved")
	assert.Equal(t, "invalid customer ID", got.TaskError.Message, "client-facing message must be preserved")
	assert.Equal(t, map[string]any{"field": "customer_id"}, got.TaskError.Data, "error data must be preserved")
}

// TestTaskModern_IgnoresLegacyTaskParam verifies a modern request's legacy
// params.task.ttl is ignored; the TTL comes from the server default
// (WithDefaultTaskTTL), not the removed-in-modern param.
func TestTaskModern_IgnoresLegacyTaskParam(t *testing.T) {
	const serverDefault = int64(60000)
	srv := NewMCPServer("test", "1.0.0",
		WithTaskCapabilities(true, true, true), WithTasksExtension(),
		WithDefaultTaskTTL(serverDefault),
	)
	srv.AddTool(
		mcp.NewTool("work", mcp.WithTaskSupport(mcp.TaskSupportOptional)),
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok"), nil
		})

	ctx := buildModernContext(t.Context(), srv)
	stray := int64(1000)
	created, reqErr := srv.handleToolCall(ctx, 1, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "work", Task: &mcp.TaskParams{TTL: &stray}},
	})
	require.Nil(t, reqErr)
	taskID := created.(*mcp.CreateTaskResult).Task.TaskId

	task, _, err := srv.getTask(ctx, taskID)
	require.NoError(t, err)
	require.NotNil(t, task.TTL)
	assert.Equal(t, serverDefault, *task.TTL,
		"modern request must ignore legacy task.ttl and use the server default")
}

// TestDiscoverModern_OmitsLegacyTaskCapability verifies that with both
// WithTaskCapabilities and WithTasksExtension, modern discover omits the legacy
// Tasks block and advertises the extension, while legacy initialize keeps it.
func TestDiscoverModern_OmitsLegacyTaskCapability(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0",
		WithTaskCapabilities(true, true, true),
		WithTasksExtension(),
	)

	// Modern discover: legacy Tasks block must be absent, extension present.
	modern := srv.serverCapabilitiesSnapshot(true)
	assert.Nil(t, modern.Tasks, "modern discovery must not advertise the legacy tasks capability")
	require.NotNil(t, modern.Extensions)
	_, hasExt := modern.Extensions[mcp.ExtensionTasks]
	assert.True(t, hasExt, "modern discovery must advertise the tasks extension")

	// Legacy initialize: legacy Tasks block must still be advertised.
	legacy := srv.serverCapabilitiesSnapshot(false)
	assert.NotNil(t, legacy.Tasks, "legacy initialize must still advertise the legacy tasks capability")
}

// TestTaskGetModern_URLElicitationMapsToInternal verifies a handler returning a
// URL-elicitation error surfaces INTERNAL_ERROR via modern tasks/get, not the
// legacy URL_ELICITATION_REQUIRED code (modern clients drive elicitation via
// multi round-trips).
func TestTaskGetModern_URLElicitationMapsToInternal(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true), WithTasksExtension())

	srv.AddTool(
		mcp.NewTool("needsURL", mcp.WithTaskSupport(mcp.TaskSupportOptional)),
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return nil, NewHandlerError(mcp.URLElicitationRequiredError{
				Elicitations: []mcp.ElicitationParams{{Message: "authorize at https://example.com/auth"}},
			})
		})

	ctx := buildModernContext(t.Context(), srv)
	created, reqErr := srv.handleToolCall(ctx, 1, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "needsURL"},
	})
	require.Nil(t, reqErr)
	taskID := created.(*mcp.CreateTaskResult).Task.TaskId

	require.Eventually(t, func() bool {
		got, e := srv.handleGetTask(ctx, 2, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
		return e == nil && got.Status == mcp.TaskStatusFailed
	}, 5*time.Second, 10*time.Millisecond)

	got, e := srv.handleGetTask(ctx, 3, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
	require.Nil(t, e)
	require.NotNil(t, got.TaskError)
	assert.Equal(t, mcp.INTERNAL_ERROR, got.TaskError.Code,
		"modern tasks/get must not leak the legacy URL-elicitation code")
	assert.NotEqual(t, mcp.URL_ELICITATION_REQUIRED, got.TaskError.Code)
}

// TestDiscoverModern_OmitsLegacyTaskCapabilityWithoutExtension verifies the
// legacy tasks.* block is suppressed from modern discovery even with
// WithTaskCapabilities ONLY (no extension), it's not modern vocabulary while
// legacy initialize still carries it.
func TestDiscoverModern_OmitsLegacyTaskCapabilityWithoutExtension(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0",
		WithTaskCapabilities(true, true, true),
		// No WithTasksExtension().
	)

	modern := srv.serverCapabilitiesSnapshot(true)
	assert.Nil(t, modern.Tasks,
		"modern discovery must not advertise legacy tasks.* even without the extension")

	legacy := srv.serverCapabilitiesSnapshot(false)
	assert.NotNil(t, legacy.Tasks, "legacy initialize must still advertise the legacy tasks capability")
}

// TestTaskInputRequired_EmptyRequestsFailsFast verifies that an input_required
// result with no input requests (the "retry later" signal) fails the task
// rather than parking it forever for a tasks/update that can't answer.
func TestTaskInputRequired_EmptyRequestsFailsFast(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true), WithTasksExtension())

	srv.AddTool(
		mcp.NewTool("shed", mcp.WithTaskSupport(mcp.TaskSupportOptional)),
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			// input_required with no InputRequests.
			return &mcp.CallToolResult{
				Result: mcp.Result{ResultType: mcp.ResultTypeInputRequired},
			}, nil
		})

	ctx := buildModernContext(t.Context(), srv)
	created, reqErr := srv.handleToolCall(ctx, 1, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "shed"},
	})
	require.Nil(t, reqErr)
	taskID := created.(*mcp.CreateTaskResult).Task.TaskId

	// Must reach failed, not park in input_required.
	require.Eventually(t, func() bool {
		task, _, err := srv.getTask(ctx, taskID)
		return err == nil && task.Status == mcp.TaskStatusFailed
	}, 5*time.Second, 10*time.Millisecond)

	task, _, err := srv.getTask(ctx, taskID)
	require.NoError(t, err)
	assert.Equal(t, mcp.TaskStatusFailed, task.Status)
	assert.Contains(t, task.StatusMessage, "no input requests")
}

// TestTaskCrossOriginIsolation verifies a task created under one protocol
// surface is invisible to the other: a legacy caller cannot enumerate
// (tasks/list) or access (tasks/get) a modern-origin task, and vice versa.
func TestTaskCrossOriginIsolation(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))

	legacyCtx := t.Context()
	modernCtx := buildModernContext(t.Context(), srv)

	// A modern-origin task and a legacy-origin task.
	_, err := srv.createTask(modernCtx, "modern-task", "tool", nil, nil)
	require.NoError(t, err)
	_, err = srv.createTask(legacyCtx, "legacy-task", "tool", nil, nil)
	require.NoError(t, err)

	// Legacy caller: getTask must not reach the modern task, but reaches its own.
	_, _, err = srv.getTask(legacyCtx, "modern-task")
	assert.Error(t, err, "legacy caller must not access a modern-origin task")
	_, _, err = srv.getTask(legacyCtx, "legacy-task")
	assert.NoError(t, err, "legacy caller must access its own task")

	// Modern caller: the reverse.
	_, _, err = srv.getTask(modernCtx, "legacy-task")
	assert.Error(t, err, "modern caller must not access a legacy-origin task")
	_, _, err = srv.getTask(modernCtx, "modern-task")
	assert.NoError(t, err, "modern caller must access its own task")

	// Legacy tasks/list must enumerate only legacy-origin tasks.
	listed := srv.listTasks(legacyCtx)
	var ids []string
	for _, tk := range listed {
		ids = append(ids, tk.TaskId)
	}
	assert.Contains(t, ids, "legacy-task")
	assert.NotContains(t, ids, "modern-task", "legacy tasks/list must not enumerate modern tasks")
}

// TestTaskMissingExtensionErrorData verifies the
// MISSING_REQUIRED_CLIENT_CAPABILITY error for a modern request lacking the
// tasks extension carries the normative requiredCapabilities.extensions data
// identifying io.modelcontextprotocol/tasks.
func TestTaskMissingExtensionErrorData(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0",
		WithTaskCapabilities(true, true, true),
		WithTasksExtension(),
	)

	// Modern request (declares protocol version + capabilities) but WITHOUT
	// the tasks extension, so the dispatcher's capability guard fires.
	meta, _ := json.Marshal(map[string]any{
		"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	})
	msg := `{"jsonrpc":"2.0","id":1,"method":"tasks/get","params":{"taskId":"whatever","_meta":` + string(meta) + `}}`

	response := srv.HandleMessage(t.Context(), []byte(msg))
	errResp, ok := response.(mcp.JSONRPCError)
	require.True(t, ok, "expected JSONRPCError, got %T", response)
	assert.Equal(t, mcp.MISSING_REQUIRED_CLIENT_CAPABILITY, errResp.Error.Code)

	// The error data must carry requiredCapabilities.extensions[tasks].
	data, ok := errResp.Error.Data.(map[string]any)
	require.True(t, ok, "error data must be a structured object, got %T", errResp.Error.Data)
	reqCaps, ok := data["requiredCapabilities"].(map[string]any)
	require.True(t, ok, "data must contain requiredCapabilities")
	exts, ok := reqCaps["extensions"].(map[string]any)
	require.True(t, ok, "requiredCapabilities must contain extensions")
	_, ok = exts[mcp.ExtensionTasks]
	assert.True(t, ok, "extensions must identify %s", mcp.ExtensionTasks)
}

// TestModernTaskStatusNotSentToOtherSessions verifies a modern task does not
// send notifications/tasks/status. Legacy tasks notify only their owning session.
func TestModernTaskStatusNotSentToOtherSessions(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))

	notifyChan := make(chan mcp.JSONRPCNotification, 10)
	require.NoError(t, srv.RegisterSession(t.Context(),
		fakeSess{sessionID: "observer", notifyChan: notifyChan}))
	ownerChan := make(chan mcp.JSONRPCNotification, 10)
	owner := fakeSess{sessionID: "owner", notifyChan: ownerChan}
	require.NoError(t, srv.RegisterSession(t.Context(), owner))
	ownerCtx := srv.WithContext(t.Context(), owner)

	modernCtx := buildModernContext(ownerCtx, srv)
	ttl := int64(60000)
	entry, err := srv.createTask(modernCtx, "modern-task", "tool", &ttl, nil)
	require.NoError(t, err)

	srv.completeTask(entry, &mcp.CallToolResult{
		Content: []mcp.Content{mcp.NewTextContent("secret")},
	}, nil)

	select {
	case n := <-notifyChan:
		t.Fatalf("modern task leaked status broadcast: %s %v", n.Method, n.Params.AdditionalFields)
	case n := <-ownerChan:
		t.Fatalf("modern task sent legacy status notification: %s %v", n.Method, n.Params.AdditionalFields)
	case <-time.After(100 * time.Millisecond):
		// No broadcast — correct.
	}

	legacyEntry, err := srv.createTask(ownerCtx, "legacy-task", "tool", &ttl, nil)
	require.NoError(t, err)
	srv.completeTask(legacyEntry, &mcp.CallToolResult{
		Content: []mcp.Content{mcp.NewTextContent("ok")},
	}, nil)

	select {
	case n := <-ownerChan:
		assert.Equal(t, mcp.MethodNotificationTasksStatus, n.Method)
		assert.Equal(t, "legacy-task", n.Params.AdditionalFields["taskId"])
	case <-time.After(time.Second):
		t.Fatal("expected legacy task status notification for its owner")
	}
	select {
	case n := <-notifyChan:
		t.Fatalf("legacy task leaked status notification: %s %v", n.Method, n.Params.AdditionalFields)
	default:
	}
}

// TestLegacyTerminalCancelRejectsAfterCompletion verifies a legacy cancel of an
// already-terminal task errors (INVALID_PARAMS upstream) even when completion
// raced it, while the modern path acks. Decided under the task lock.
func TestLegacyTerminalCancelRejectsAfterCompletion(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))

	ttl := int64(60000)
	entry, err := srv.createTask(t.Context(), "legacy-terminal", "tool", &ttl, nil)
	require.NoError(t, err)
	srv.completeTask(entry, &mcp.CallToolResult{
		Content: []mcp.Content{mcp.NewTextContent("done")},
	}, nil)

	// Legacy cancel (rejectTerminal=true) of a terminal task must error.
	err = srv.cancelTask(t.Context(), "legacy-terminal", true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "terminal status")

	// Modern cancel (rejectTerminal=false) of the same terminal task acks.
	err = srv.cancelTask(t.Context(), "legacy-terminal", false)
	assert.NoError(t, err)
}

// TestConcurrentUpdateAndComplete checks under the race detector that
// tasks/update reading the task status does not race a concurrent completion.
func TestConcurrentUpdateAndComplete(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
	modernCtx := buildModernContext(t.Context(), srv)

	for i := range 50 {
		entry, err := srv.createTask(modernCtx, fmt.Sprintf("race-%d", i), "tool", nil, nil)
		require.NoError(t, err)
		taskID := entry.task.TaskId

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			// Rejection branch formats the status; must be race-free.
			_, _ = srv.handleUpdateTask(modernCtx, 1, mcp.UpdateTaskRequest{
				Params: mcp.UpdateTaskParams{
					TaskId:         taskID,
					InputResponses: mcp.InputResponses{},
				},
			})
		}()
		go func() {
			defer wg.Done()
			srv.completeTask(entry, &mcp.CallToolResult{
				Content: []mcp.Content{mcp.NewTextContent("x")},
			}, nil)
		}()
		wg.Wait()
	}
}

// TestRegularToolAsTaskRecoversPanic verifies that a panic in a regular tool
// handler run as a task fails the task instead of crashing the process. The
// executor goroutine has no caller to recover it, and WithRecovery is not set.
func TestRegularToolAsTaskRecoversPanic(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true), WithTasksExtension())

	srv.AddTool(
		mcp.NewTool("boom", mcp.WithTaskSupport(mcp.TaskSupportOptional)),
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			panic("handler exploded")
		})

	ctx := buildModernContext(t.Context(), srv)

	created, reqErr := srv.handleToolCall(ctx, 1, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "boom"},
	})
	require.Nil(t, reqErr)
	taskID := created.(*mcp.CreateTaskResult).Task.TaskId

	// The task must reach failed (recovered), not crash the process or hang.
	require.Eventually(t, func() bool {
		got, e := srv.handleGetTask(ctx, 2, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
		return e == nil && got.Status == mcp.TaskStatusFailed
	}, 5*time.Second, 10*time.Millisecond)

	got, e := srv.handleGetTask(ctx, 3, mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: taskID}})
	require.Nil(t, e)
	assert.Contains(t, got.StatusMessage, "handler exploded")
}

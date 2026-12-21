package server

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

type taskSamplingContentMarshaler struct {
	marshal func() ([]byte, error)
}

func (c taskSamplingContentMarshaler) MarshalJSON() ([]byte, error) {
	return c.marshal()
}

func TestUpdateTask_TypedSamplingValidation(t *testing.T) {
	tests := []struct {
		name      string
		content   any
		wantError bool
	}{
		{name: "nil slice", content: []mcp.Content(nil), wantError: true},
		{name: "empty slice", content: []mcp.Content{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewMCPServer("test", "1.0.0", WithTasksExtension())
			ctx := buildModernContext(t.Context(), srv)
			entry, err := srv.createTask(ctx, "typed-sampling", "work", nil, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = srv.cancelTaskEntry(ctx, entry, "test cleanup", false) })
			srv.tasksMu.Lock()
			entry.task.Status = mcp.TaskStatusInputRequired
			entry.inputReady = make(chan struct{}, 1)
			entry.inputRequests = mcp.InputRequests{
				"sample": mcp.NewSamplingInputRequest(mcp.CreateMessageParams{MaxTokens: 10}),
			}
			srv.tasksMu.Unlock()
			responses := mcp.InputResponses{"sample": mcp.NewSamplingInputResponse(mcp.CreateMessageResult{
				Model: "m", SamplingMessage: mcp.SamplingMessage{Role: mcp.RoleAssistant, Content: tt.content},
			})}
			result, reqErr := srv.handleUpdateTask(ctx, 1, mcp.UpdateTaskRequest{
				Params: mcp.UpdateTaskParams{TaskId: entry.task.TaskId, InputResponses: responses},
			})
			if tt.wantError {
				require.NotNil(t, reqErr)
				assert.Equal(t, mcp.INVALID_PARAMS, reqErr.code)
				assert.Nil(t, result)
			} else {
				require.Nil(t, reqErr)
				require.NotNil(t, result)
			}
			srv.tasksMu.RLock()
			if tt.wantError {
				assert.Equal(t, mcp.TaskStatusInputRequired, entry.task.Status)
				assert.Contains(t, entry.inputRequests, "sample")
				assert.Empty(t, entry.inputResponses)
				assert.Empty(t, entry.inputReady)
			} else {
				assert.Equal(t, mcp.TaskStatusWorking, entry.task.Status)
				assert.Empty(t, entry.inputRequests)
				assert.Len(t, entry.inputReady, 1)
			}
			srv.tasksMu.RUnlock()
		})
	}
}

func TestUpdateTask_RechecksAfterTypedSamplingValidation(t *testing.T) {
	tests := []struct{ name string }{
		{name: "unchanged"},
		{name: "expired"},
		{name: "cancelled"},
		{name: "sample answered concurrently"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewMCPServer("test", "1.0.0", WithTasksExtension())
			ctx := buildModernContext(t.Context(), srv)
			entry, err := srv.createTask(ctx, "sampling-recheck", "work", nil, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = srv.cancelTaskEntry(ctx, entry, "test cleanup", false) })
			srv.tasksMu.Lock()
			entry.task.Status = mcp.TaskStatusInputRequired
			entry.inputReady = make(chan struct{}, 1)
			entry.inputRequests = mcp.InputRequests{
				"sample":  mcp.NewSamplingInputRequest(mcp.CreateMessageParams{MaxTokens: 10}),
				"confirm": mcp.NewElicitationInputRequest(mcp.ElicitationParams{Message: "Continue?"}),
			}
			srv.tasksMu.Unlock()
			called := false
			content := taskSamplingContentMarshaler{marshal: func() ([]byte, error) {
				called = true
				if !srv.tasksMu.TryLock() {
					return nil, fmt.Errorf("tasksMu held during custom marshaling")
				}
				srv.tasksMu.Unlock()
				switch tt.name {
				case "expired":
					srv.scheduleTaskCleanup(entry.task.TaskId, entry, 0)
				case "cancelled":
					if err := srv.cancelTaskEntry(ctx, entry, "cancel during validation", false); err != nil {
						return nil, err
					}
				case "sample answered concurrently":
					_, reqErr := srv.handleUpdateTask(ctx, 2, mcp.UpdateTaskRequest{Params: mcp.UpdateTaskParams{
						TaskId: entry.task.TaskId, InputResponses: mcp.InputResponses{"sample": mcp.NewSamplingInputResponse(mcp.CreateMessageResult{
							Model: "other", SamplingMessage: mcp.SamplingMessage{Role: mcp.RoleAssistant, Content: mcp.NewTextContent("first answer")},
						})},
					}})
					if reqErr != nil {
						return nil, reqErr.err
					}
					return []byte(`null`), nil
				}
				return json.Marshal(mcp.NewTextContent("answer"))
			}}
			responses := answerFor("confirm")
			responses["sample"] = mcp.NewSamplingInputResponse(mcp.CreateMessageResult{
				Model: "m", SamplingMessage: mcp.SamplingMessage{Role: mcp.RoleAssistant, Content: content},
			})
			result, reqErr := srv.handleUpdateTask(ctx, 1, mcp.UpdateTaskRequest{Params: mcp.UpdateTaskParams{
				TaskId: entry.task.TaskId, InputResponses: responses,
			}})
			require.True(t, called)
			if tt.name == "expired" {
				require.NotNil(t, reqErr)
				assert.Equal(t, mcp.INVALID_PARAMS, reqErr.code)
				assert.Nil(t, result)
			} else {
				require.Nil(t, reqErr)
				require.NotNil(t, result)
			}
			srv.tasksMu.RLock()
			defer srv.tasksMu.RUnlock()
			switch tt.name {
			case "expired":
				assert.NotContains(t, srv.tasks, entry.task.TaskId)
				assert.Empty(t, entry.inputResponses)
			case "cancelled":
				assert.Equal(t, mcp.TaskStatusCancelled, entry.task.Status)
				assert.Empty(t, entry.inputResponses)
			default:
				assert.Equal(t, mcp.TaskStatusWorking, entry.task.Status)
				assert.Empty(t, entry.inputRequests)
				assert.Len(t, entry.inputResponses, 2)
				assert.Len(t, entry.inputReady, 1)
				if tt.name == "sample answered concurrently" {
					assert.Equal(t, "other", entry.inputResponses["sample"].Sampling.Model)
				}
			}
		})
	}
}

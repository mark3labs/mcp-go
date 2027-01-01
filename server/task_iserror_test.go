package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestTaskToolIsErrorResultFailsTask(t *testing.T) {
	tests := []struct {
		name     string
		register func(s *MCPServer)
	}{
		{
			name: "regular tool run as task",
			register: func(s *MCPServer) {
				s.AddTool(
					mcp.NewTool("fails", mcp.WithTaskSupport(mcp.TaskSupportOptional)),
					func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						return mcp.NewToolResultError("boom"), nil
					},
				)
			},
		},
		{
			name: "task tool",
			register: func(s *MCPServer) {
				s.AddTaskTool(
					mcp.NewTool("fails", mcp.WithTaskSupport(mcp.TaskSupportRequired)),
					func(context.Context, mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
						return &mcp.CreateTaskResult{
							Content: []mcp.Content{mcp.NewTextContent("boom")},
							IsError: true,
						}, nil
					},
				)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
			tt.register(s)
			ctx := t.Context()

			callResult, callErr := s.handleToolCall(ctx, 1, mcp.CallToolRequest{
				Params: mcp.CallToolParams{Name: "fails", Task: &mcp.TaskParams{}},
			})
			require.Nil(t, callErr)
			created, ok := callResult.(*mcp.CreateTaskResult)
			require.True(t, ok)

			result, resultErr := s.handleTaskResult(ctx, 2, mcp.TaskResultRequest{
				Params: mcp.TaskResultParams{TaskId: created.Task.TaskId},
			})
			require.Nil(t, resultErr)
			assert.True(t, result.IsError)

			require.Eventually(t, func() bool {
				task, _, err := s.getTask(ctx, created.Task.TaskId)
				return err == nil && task.Status.IsTerminal()
			}, time.Second, 10*time.Millisecond)
			task, _, err := s.getTask(ctx, created.Task.TaskId)
			require.NoError(t, err)
			assert.Equal(t, mcp.TaskStatusFailed, task.Status)
		})
	}
}

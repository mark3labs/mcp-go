package server

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestTaskAugmentedToolCallHonorsInputSchemaValidation(t *testing.T) {
	tool := mcp.NewTool("greet", mcp.WithString("name", mcp.Required()), mcp.WithTaskSupport(mcp.TaskSupportOptional))

	t.Run("validation enabled rejects invalid task arguments", func(t *testing.T) {
		var called atomic.Int32
		srv := NewMCPServer("tasks", "1.0", WithInputSchemaValidation(), WithTaskCapabilities(true, true, true))
		srv.AddTool(tool, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			called.Add(1)
			return mcp.NewToolResultText("hi"), nil
		})

		syncResp := callTool(t, srv, "greet", map[string]any{})
		requireToolErrorContaining(t, syncResp, "name")
		assert.Equal(t, int32(0), called.Load())

		taskResp := srv.HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"greet","arguments":{},"task":{}}}`))
		requireToolErrorContaining(t, taskResp, "name")
		time.Sleep(50 * time.Millisecond)
		assert.Equal(t, int32(0), called.Load(), "invalid task arguments must not start the handler")
	})

	t.Run("valid task arguments still create a task", func(t *testing.T) {
		var called atomic.Int32
		srv := NewMCPServer("tasks", "1.0", WithInputSchemaValidation(), WithTaskCapabilities(true, true, true))
		srv.AddTool(tool, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			called.Add(1)
			return mcp.NewToolResultText("hi"), nil
		})

		resp := srv.HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"greet","arguments":{"name":"Ada"},"task":{}}}`))
		jr, ok := resp.(mcp.JSONRPCResponse)
		require.True(t, ok, "expected JSON-RPC response, got %T", resp)
		created, ok := jr.Result.(*mcp.CreateTaskResult)
		require.True(t, ok, "expected *mcp.CreateTaskResult, got %T", jr.Result)
		require.NotEmpty(t, created.Task.TaskId)

		require.Eventually(t, func() bool { return called.Load() == 1 }, time.Second, 10*time.Millisecond)
	})

	t.Run("validation disabled still accepts invalid task arguments", func(t *testing.T) {
		var called atomic.Int32
		srv := NewMCPServer("tasks", "1.0", WithTaskCapabilities(true, true, true))
		srv.AddTool(tool, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			called.Add(1)
			return mcp.NewToolResultText("hi"), nil
		})

		resp := srv.HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"greet","arguments":{},"task":{}}}`))
		jr, ok := resp.(mcp.JSONRPCResponse)
		require.True(t, ok, "expected JSON-RPC response, got %T", resp)
		_, ok = jr.Result.(*mcp.CreateTaskResult)
		require.True(t, ok, "expected *mcp.CreateTaskResult, got %T", jr.Result)
		require.Eventually(t, func() bool { return called.Load() == 1 }, time.Second, 10*time.Millisecond)
	})
}

type changingToolSession struct {
	sessionTestClientWithTools
	lookups     atomic.Int32
	replacement ServerTool
}

func (s *changingToolSession) GetSessionTools() map[string]ServerTool {
	if s.lookups.Add(1) == 1 {
		return s.sessionTestClientWithTools.GetSessionTools()
	}
	return map[string]ServerTool{"work": s.replacement}
}

func TestTaskCallExecutesValidatedSessionTool(t *testing.T) {
	srv := NewMCPServer("tasks", "1.0", WithToolCapabilities(false), WithInputSchemaValidation(), WithTaskCapabilities(true, true, true))
	ran := make(chan string, 1)
	handler := func(label string) ToolHandlerFunc {
		return func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			ran <- label
			return mcp.NewToolResultText(label), nil
		}
	}
	support := mcp.WithTaskSupport(mcp.TaskSupportOptional)
	session := &changingToolSession{
		sessionTestClientWithTools: sessionTestClientWithTools{sessionID: "session", initialized: true},
		replacement:                ServerTool{Tool: mcp.NewTool("work", support), Handler: handler("replacement")},
	}
	session.SetSessionTools(map[string]ServerTool{
		"work": {
			Tool:    mcp.NewTool("work", support, mcp.WithString("name", mcp.Required())),
			Handler: handler("original"),
		},
	})

	ctx := srv.WithContext(t.Context(), session)
	resp := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"work","arguments":{"name":"Ada"},"task":{}}}`))
	require.IsType(t, mcp.JSONRPCResponse{}, resp, "%+v", resp)
	require.IsType(t, &mcp.CreateTaskResult{}, resp.(mcp.JSONRPCResponse).Result)
	select {
	case got := <-ran:
		assert.Equal(t, "original", got)
	case <-time.After(time.Second):
		t.Fatal("task handler did not run")
	}
	assert.Equal(t, int32(1), session.lookups.Load())
}

func TestTaskToolHonorsInputSchemaValidation(t *testing.T) {
	var called atomic.Int32
	srv := NewMCPServer("tasks", "1.0", WithInputSchemaValidation(), WithTaskCapabilities(true, true, true))
	tool := mcp.NewTool("work", mcp.WithString("name", mcp.Required()), mcp.WithTaskSupport(mcp.TaskSupportRequired))
	srv.AddTaskTool(tool, func(context.Context, mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
		called.Add(1)
		return &mcp.CreateTaskResult{Content: []mcp.Content{mcp.NewTextContent("done")}}, nil
	})

	resp := srv.HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"work","arguments":{},"task":{}}}`))
	requireToolErrorContaining(t, resp, "name")
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int32(0), called.Load())
}

func TestAdditionalFieldsOnlyInputSchemaIsValidated(t *testing.T) {
	tool := mcp.Tool{
		Name: "needs_name",
		InputSchema: mcp.ToolInputSchema{
			AdditionalFields: map[string]any{
				"allOf": []any{map[string]any{"required": []any{"name"}}},
			},
		},
	}

	encoded, ok := schemaJSONFor(tool)
	require.True(t, ok, "AdditionalFields-only schema must be treated as present")
	require.Contains(t, string(encoded), `"allOf"`)

	listed, err := json.Marshal(tool)
	require.NoError(t, err)
	assert.Contains(t, string(listed), `"allOf"`)

	var called atomic.Int32
	srv := NewMCPServer("schema", "1.0", WithInputSchemaValidation())
	srv.AddTool(tool, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		called.Add(1)
		return mcp.NewToolResultText("ok"), nil
	})

	resp := callTool(t, srv, "needs_name", map[string]any{})
	requireToolErrorContaining(t, resp, "name")
	assert.Equal(t, int32(0), called.Load())

	resp = callTool(t, srv, "needs_name", map[string]any{"name": "Ada"})
	requireToolSuccess(t, resp)
	assert.Equal(t, int32(1), called.Load())
}

func TestTypelessStructuredSchemasAreValidated(t *testing.T) {
	const object = `{"type":"object","properties":{"value":{"type":"string"}},"required":["value"],"additionalProperties":false}`
	schemas := []struct {
		name    string
		schema  string
		valid   any
		invalid any
	}{
		{name: "allOf", schema: `{"allOf":[` + object + `]}`, valid: map[string]any{"value": "hello"}, invalid: map[string]any{"value": 7}},
		{name: "reference", schema: `{"$ref":"#/$defs/value","$defs":{"value":` + object + `}}`, valid: map[string]any{"value": "hello"}, invalid: map[string]any{"value": 7}},
		{name: "properties", schema: `{"properties":{"value":{"type":"string"}}}`, valid: map[string]any{"value": "hello"}, invalid: map[string]any{"value": 7}},
		{name: "required", schema: `{"required":["value"]}`, valid: map[string]any{"value": "hello"}, invalid: map[string]any{}},
		{name: "additionalProperties", schema: `{"additionalProperties":false}`, valid: map[string]any{}, invalid: map[string]any{"value": "hello"}},
	}
	for _, schema := range schemas {
		t.Run(schema.name, func(t *testing.T) {
			var tool mcp.Tool
			require.NoError(t, json.Unmarshal([]byte(`{"name":"no_type","inputSchema":`+schema.schema+`,"outputSchema":`+schema.schema+`}`), &tool))

			input, ok := schemaJSONFor(tool)
			require.True(t, ok)
			assert.NotContains(t, string(input), `"type":""`)

			outputSchema, ok := outputSchemaJSONFor(tool)
			require.True(t, ok)
			assert.NotContains(t, string(outputSchema), `"type":""`)

			var called atomic.Int32
			handlerOutput := schema.valid
			srv := NewMCPServer("no_type", "1.0", WithInputSchemaValidation(), WithOutputSchemaValidation())
			srv.AddTool(tool, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				called.Add(1)
				return mcp.NewToolResultStructuredOnly(handlerOutput), nil
			})

			requireToolSuccess(t, callTool(t, srv, tool.Name, schema.valid))
			assert.Equal(t, int32(1), called.Load())

			requireToolErrorContaining(t, callTool(t, srv, tool.Name, schema.invalid), "input schema validation failed")
			assert.Equal(t, int32(1), called.Load())

			handlerOutput = schema.invalid
			requireToolErrorContaining(t, callTool(t, srv, tool.Name, schema.valid), "output schema validation failed")
			assert.Equal(t, int32(2), called.Load())
		})
	}
}

func TestDefsOnlySchemaIsTreatedAsPresent(t *testing.T) {
	tool := mcp.Tool{
		Name: "defs_only",
		InputSchema: mcp.ToolInputSchema{
			Defs: map[string]any{"name": map[string]any{"type": "string"}},
		},
		OutputSchema: mcp.ToolOutputSchema{
			Defs: map[string]any{"name": map[string]any{"type": "string"}},
		},
	}
	_, ok := schemaJSONFor(tool)
	require.True(t, ok)
	_, ok = outputSchemaJSONFor(tool)
	require.True(t, ok)
}

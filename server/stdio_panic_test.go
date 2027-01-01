package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStdioServer_ToolCallWorkerPanicRecovery(t *testing.T) {
	// Create a server with a tool that panics and one that works
	server := NewMCPServer("test", "1.0.0", WithToolCapabilities(true))
	server.AddTools(
		ServerTool{
			Tool: mcp.Tool{
				Name:        "panic-tool",
				Description: "A tool that panics",
			},
			Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				panic("deliberate panic in stdio handler")
			},
		},
		ServerTool{
			Tool: mcp.Tool{
				Name:        "safe-tool",
				Description: "A tool that works",
			},
			Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("ok"), nil
			},
		},
	)

	stdioServer := NewStdioServer(server)

	// Build input: initialize, then panic tool call, then safe tool call
	var input bytes.Buffer
	initMsg := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`
	panicMsg := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"panic-tool","arguments":{}}}`
	safeMsg := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"safe-tool","arguments":{}}}`
	input.WriteString(initMsg + "\n")
	input.WriteString(panicMsg + "\n")
	input.WriteString(safeMsg + "\n")

	var output bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	err := stdioServer.Listen(ctx, &input, &output)
	// Listen returns nil on EOF (input exhausted)
	require.NoError(t, err)

	// Parse responses
	scanner := bufio.NewScanner(strings.NewReader(output.String()))
	var responses []json.RawMessage
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		responses = append(responses, json.RawMessage(line))
	}

	// Should have at least 3 responses (initialize + panic error + safe result)
	require.GreaterOrEqual(t, len(responses), 3, "expected at least 3 responses, got %d", len(responses))

	// Verify: panic produces an error response AND safe tool gets a result
	var foundPanicError, foundSafeResponse bool
	for _, resp := range responses {
		var msg struct {
			ID     any             `json:"id"`
			Result json.RawMessage `json:"result,omitempty"`
			Error  json.RawMessage `json:"error,omitempty"`
		}
		if err := json.Unmarshal(resp, &msg); err != nil {
			continue
		}

		// The panic recovery sends id:null (request ID not available in recover scope)
		if msg.Error != nil && strings.Contains(string(msg.Error), "internal panic") {
			foundPanicError = true
		}

		// Check for id=3 (safe tool response)
		if id, ok := msg.ID.(float64); ok && int(id) == 3 {
			foundSafeResponse = true
			assert.NotNil(t, msg.Result, "safe tool should have a result")
			assert.Nil(t, msg.Error, "safe tool should not have an error")
		}
	}
	assert.True(t, foundPanicError, "client should receive INTERNAL_ERROR for panicking tool call")
	assert.True(t, foundSafeResponse, "worker should survive panic and process subsequent tool calls")
}

// stdioResponses runs input through a stdio server until EOF, failing the test
// instead of crashing it if Listen panics, and returns the responses by id.
func stdioResponses(t *testing.T, stdioServer *StdioServer, input string) map[float64]json.RawMessage {
	t.Helper()
	var output bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NotPanics(t, func() {
		require.NoError(t, stdioServer.Listen(ctx, strings.NewReader(input), &output))
	})

	responses := map[float64]json.RawMessage{}
	scanner := bufio.NewScanner(&output)
	for scanner.Scan() {
		var msg struct {
			ID any `json:"id"`
		}
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &msg), "output line %q", scanner.Text())
		id, ok := msg.ID.(float64)
		require.True(t, ok, "response without a numeric id: %s", scanner.Text())
		responses[id] = json.RawMessage(scanner.Text())
	}
	return responses
}

func TestStdioServer_PromptPanicFiresErrorHook(t *testing.T) {
	panicErr := errors.New("boom")
	hooks := &Hooks{}
	var calls []string
	var beforeMessage any
	hooks.AddBeforeAny(func(_ context.Context, id any, method mcp.MCPMethod, message any) {
		calls = append(calls, "before")
		assert.Equal(t, float64(7), id)
		assert.Equal(t, mcp.MethodPromptsGet, method)
		beforeMessage = message
	})
	hooks.AddOnSuccess(func(context.Context, any, mcp.MCPMethod, any, any) {
		calls = append(calls, "success")
	})
	hooks.AddOnError(func(_ context.Context, id any, method mcp.MCPMethod, message any, err error) {
		calls = append(calls, "error")
		assert.Equal(t, float64(7), id)
		assert.Equal(t, mcp.MethodPromptsGet, method)
		assert.Same(t, beforeMessage, message)
		assert.ErrorIs(t, err, panicErr)
	})
	s := NewMCPServer("test", "1.0.0", WithHooks(hooks), WithRecovery(), WithResourceRecovery())
	s.AddPrompt(mcp.NewPrompt("boom"), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		panic(panicErr)
	})

	responses := stdioResponses(t, NewStdioServer(s),
		`{"jsonrpc":"2.0","id":7,"method":"prompts/get","params":{"name":"boom"}}`+"\n")
	assert.JSONEq(t, `{"jsonrpc":"2.0","id":7,"error":{"code":-32603,"message":"internal panic: boom"}}`, string(responses[7]))
	assert.Equal(t, []string{"before", "error"}, calls)
}

// Notifications are handled on the read loop. A panicking notification handler
// used to take the whole server down; now it is recovered, and since a
// notification gets no response, nothing is written for it.
func TestStdioServer_NotificationHandlerPanicRecovery(t *testing.T) {
	server := NewMCPServer("test", "1.0.0")
	server.AddNotificationHandler("notifications/boom", func(context.Context, mcp.JSONRPCNotification) {
		panic("deliberate panic in notification handler")
	})

	responses := stdioResponses(t, NewStdioServer(server), strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/boom"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
	}, "\n")+"\n")

	assert.Len(t, responses, 2, "only the two requests get a response")
	assert.Contains(t, responses, float64(2), "the server should still answer after the panic")
}

// TestStdioServer_QueueFullRejectsToolCalls verifies that overloaded requests
// receive errors while accepted panicking calls still receive panic errors.
func TestStdioServer_QueueFullRejectsToolCalls(t *testing.T) {
	server := NewMCPServer("test", "1.0.0", WithToolCapabilities(true))
	server.AddTool(mcp.NewTool("slow-tool"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// Keep the only worker busy until Listen reaches EOF and cancels.
		<-ctx.Done()
		return mcp.NewToolResultText("ok"), nil
	})
	server.AddTool(mcp.NewTool("panic-tool"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		panic("deliberate panic in stdio handler")
	})

	// With one busy worker and two queued slots, the burst rejects at least
	// one call and fits its rejection responses within the backlog limit.
	stdioServer := NewStdioServer(server)
	WithWorkerPoolSize(1)(stdioServer)
	WithQueueSize(2)(stdioServer)
	responses := stdioResponses(t, stdioServer, strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow-tool"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"panic-tool"}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"panic-tool"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"panic-tool"}}`,
	}, "\n")+"\n")

	require.Len(t, responses, 4, "accepted and rejected calls must receive responses")
	rejected := 0
	for _, id := range []float64{2, 3, 4} {
		raw, ok := responses[id]
		require.True(t, ok, "missing response for request %v", id)
		var response mcp.JSONRPCError
		require.NoError(t, json.Unmarshal(raw, &response))
		assert.Equal(t, mcp.INTERNAL_ERROR, response.Error.Code)
		if response.Error.Message == "Tool call queue is full" {
			rejected++
		} else {
			assert.Contains(t, response.Error.Message, "internal panic")
		}
	}
	assert.NotZero(t, rejected, "a full queue must reject overflowing requests")
}

package server

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/tracing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStructuredToolHandlerURLElicitationRequiredError(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "value", err: urlElicitationRequired},
		{name: "pointer", err: &urlElicitationRequired},
		{name: "wrapped value", err: fmt.Errorf("checking access: %w", urlElicitationRequired)},
		{name: "wrapped pointer", err: fmt.Errorf("checking access: %w", &urlElicitationRequired)},
		{name: "joined before a marked error", err: errors.Join(urlElicitationRequired, NewHandlerError(testHandlerJSONRPCError{}))},
		{name: "joined after a marked error", err: errors.Join(NewHandlerError(testHandlerJSONRPCError{}), &urlElicitationRequired)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newHandlerErrorServer()
			srv.AddTool(mcp.NewTool("protected_structured_action"), mcp.NewStructuredToolHandler(
				func(context.Context, mcp.CallToolRequest, struct{}) (struct{}, error) {
					return struct{}{}, tt.err
				},
			))

			errorResponse := handleForError(t, srv, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"protected_structured_action","arguments":{}}}`)
			assert.Equal(t, mcp.URL_ELICITATION_REQUIRED, errorResponse.Error.Code)
			assert.Equal(t, tt.err.Error(), errorResponse.Error.Message)

			var got mcp.URLElicitationRequiredError
			require.ErrorAs(t, errorResponse.Error.AsError(), &got)
			assert.Equal(t, urlElicitationRequired.Elicitations, got.Elicitations)
		})
	}
}

func TestStructuredToolHandlerURLElicitationRequiredErrorForModernClients(t *testing.T) {
	srv := newHandlerErrorServer()
	srv.AddTool(mcp.NewTool("protected_structured_action"), mcp.NewStructuredToolHandler(
		func(context.Context, mcp.CallToolRequest, struct{}) (struct{}, error) {
			return struct{}{}, urlElicitationRequired
		},
	))

	errorResponse := handleForError(t, srv, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{
		"name":"protected_structured_action",
		"arguments":{},
		"_meta":{
			"io.modelcontextprotocol/protocolVersion":"2026-07-28",
			"io.modelcontextprotocol/clientCapabilities":{}
		}
	}}`)
	assert.Equal(t, mcp.INTERNAL_ERROR, errorResponse.Error.Code)
	assert.Nil(t, errorResponse.Error.Data)
}

// foreignMarkedError has a method with the name of the marker method, but
// NewHandlerError did not return it.
type foreignMarkedError struct{ testHandlerJSONRPCError }

// ProtocolHandlerError does not mark the error.
func (foreignMarkedError) ProtocolHandlerError() {}

func TestStructuredToolHandlerMarkedError(t *testing.T) {
	const request = `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"structured_action","arguments":{}}}`

	newServer := func(err error) *MCPServer {
		srv := newHandlerErrorServer()
		srv.AddTool(mcp.NewTool("structured_action"), mcp.NewStructuredToolHandler(
			func(context.Context, mcp.CallToolRequest, struct{}) (struct{}, error) {
				return struct{}{}, err
			},
		))
		return srv
	}

	marked := []struct {
		name string
		err  error
	}{
		{name: "marked", err: NewHandlerError(testHandlerJSONRPCError{})},
		{name: "wrapped", err: fmt.Errorf("validating request: %w", NewHandlerError(testHandlerJSONRPCError{}))},
		{name: "joined", err: errors.Join(errors.New("backend unavailable"), NewHandlerError(testHandlerJSONRPCError{}))},
	}
	for _, tt := range marked {
		t.Run(tt.name, func(t *testing.T) {
			errorResponse := handleForError(t, newServer(tt.err), request)
			assert.Equal(t, mcp.INVALID_PARAMS, errorResponse.Error.Code)
			assert.Equal(t, "invalid customer ID", errorResponse.Error.Message)
			assert.Equal(t, map[string]any{"field": "customer_id"}, errorResponse.Error.Data)
		})
	}

	unmarked := []struct {
		name string
		err  error
	}{
		{name: "foreign error with a method of the same name", err: foreignMarkedError{}},
		{name: "marked error joined with a nil URL elicitation pointer", err: errors.Join(NewHandlerError(testHandlerJSONRPCError{}), (*mcp.URLElicitationRequiredError)(nil))},
		{name: "plain error", err: errors.New("backend unavailable")},
		{name: "unmarked JSON-RPC error", err: testHandlerJSONRPCError{}},
		{name: "upstream protocol error", err: fmt.Errorf("upstream: %w", mcp.UnsupportedProtocolVersionError{Version: "2099-01-01"})},
	}
	for _, tt := range unmarked {
		t.Run(tt.name, func(t *testing.T) {
			response, ok := newServer(tt.err).HandleMessage(t.Context(), []byte(request)).(mcp.JSONRPCResponse)
			require.True(t, ok, "expected a tool error result")
			result, ok := response.Result.(*mcp.CallToolResult)
			require.True(t, ok, "expected a tool result, got %T", response.Result)
			assert.True(t, result.IsError)
			assert.Equal(t, []mcp.Content{mcp.NewTextContent(fmt.Sprintf("tool execution failed: %v", tt.err))}, result.Content)
		})
	}
}

// valueError has a value receiver, so Error panics on a nil *valueError.
type valueError struct{ message string }

// Error returns the message.
func (e valueError) Error() string { return e.message }

func TestMarkedErrorJoinedWithNilPointer(t *testing.T) {
	marked := NewHandlerError(testHandlerJSONRPCError{})
	nilErrors := []struct {
		name string
		err  error
		// structured is false for the pointer that NewStructuredToolHandler
		// keeps as a tool error result.
		structured bool
	}{
		{name: "URL elicitation", err: (*mcp.URLElicitationRequiredError)(nil)},
		{name: "other type", err: (*valueError)(nil), structured: true},
	}
	for _, tt := range nilErrors {
		err := errors.Join(marked, tt.err)
		handlers := map[string]ToolHandlerFunc{
			"plain": func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) { return nil, err },
			"typed": mcp.NewTypedToolHandler(func(context.Context, mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, error) {
				return nil, err
			}),
		}
		if tt.structured {
			handlers["structured"] = mcp.NewStructuredToolHandler(func(context.Context, mcp.CallToolRequest, struct{}) (struct{}, error) {
				return struct{}{}, err
			})
		}
		for kind, handler := range handlers {
			t.Run(tt.name+" "+kind, func(t *testing.T) {
				srv := newHandlerErrorServer()
				srv.AddTool(mcp.NewTool("nil_pointer_action"), handler)
				errorResponse := handleForError(t, srv, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"nil_pointer_action","arguments":{}}}`)
				assert.Equal(t, mcp.INVALID_PARAMS, errorResponse.Error.Code)
				assert.Equal(t, "invalid customer ID", errorResponse.Error.Message)
			})
		}
	}
}

// A task whose error cannot be read must fail without keeping the task lock.
func TestTaskFailsWhenErrorPanics(t *testing.T) {
	err := errors.Join(NewHandlerError(testHandlerJSONRPCError{}), (*valueError)(nil))
	tests := []struct {
		name    string
		execute func(*MCPServer, *taskEntry)
	}{
		{name: "regular tool", execute: func(srv *MCPServer, entry *taskEntry) {
			srv.executeRegularToolAsTask(t.Context(), entry, ServerTool{Handler: func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return nil, err
			}}, mcp.CallToolRequest{})
		}},
		{name: "task tool", execute: func(srv *MCPServer, entry *taskEntry) {
			srv.executeTaskTool(t.Context(), entry, ServerTaskTool{Handler: func(context.Context, mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
				return nil, err
			}}, mcp.CallToolRequest{})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewMCPServer("test", "1", WithTaskCapabilities(true, true, true))
			entry, createErr := srv.createTask(t.Context(), "task", "tool", nil, nil)
			require.NoError(t, createErr)

			go tt.execute(srv, entry)
			select {
			case <-entry.done:
			case <-time.After(5 * time.Second):
				t.Fatal("task did not finish")
			}

			task, _, getErr := srv.getTask(t.Context(), "task")
			require.NoError(t, getErr)
			assert.Equal(t, mcp.TaskStatusFailed, task.Status)
			assert.Contains(t, task.StatusMessage, "panic in ")
		})
	}
}

// errorSpan records errors as the OpenTelemetry SDK does, which reads their
// message.
type errorSpan struct {
	recordingSpan
	status   tracing.StatusCode
	message  string
	recorded []error
	messages []string
}

// SetStatus keeps the status.
func (s *errorSpan) SetStatus(status tracing.StatusCode, message string) {
	s.status, s.message = status, message
}

// RecordError keeps the error and its message.
func (s *errorSpan) RecordError(err error) {
	s.recorded = append(s.recorded, err)
	s.messages = append(s.messages, err.Error())
}

// errorTracer keeps its spans by name.
type errorTracer map[string]*errorSpan

// Start starts a span.
func (e errorTracer) Start(ctx context.Context, name string, _ tracing.SpanKind, _ ...tracing.Attribute) (context.Context, tracing.Span) {
	span := &errorSpan{}
	e[name] = span
	return ctx, span
}

func TestHandlerErrorWithTracer(t *testing.T) {
	const request = `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"action","arguments":{}}}`

	handlers := []struct {
		name   string
		handle func(error) ToolHandlerFunc
	}{
		{name: "plain", handle: func(err error) ToolHandlerFunc {
			return func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) { return nil, err }
		}},
		{name: "typed", handle: func(err error) ToolHandlerFunc {
			return mcp.NewTypedToolHandler(func(context.Context, mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, error) {
				return nil, err
			})
		}},
		{name: "structured", handle: func(err error) ToolHandlerFunc {
			return mcp.NewStructuredToolHandler(func(context.Context, mcp.CallToolRequest, struct{}) (struct{}, error) {
				return struct{}{}, err
			})
		}},
	}
	marked := NewHandlerError(testHandlerJSONRPCError{})
	tests := []struct {
		name       string
		err        error
		unreadable bool
		// toolResult is set if structured handlers report a tool error result.
		toolResult bool
	}{
		{name: "marked", err: marked},
		{name: "marked joined with a nil pointer", err: errors.Join(marked, (*valueError)(nil)), unreadable: true},
		{name: "marked joined with a nil URL elicitation pointer", err: errors.Join(marked, (*mcp.URLElicitationRequiredError)(nil)), unreadable: true, toolResult: true},
	}

	for _, handler := range handlers {
		for _, tt := range tests {
			if handler.name == "structured" && tt.toolResult {
				continue
			}
			for _, recovery := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %s, recovery %t", handler.name, tt.name, recovery), func(t *testing.T) {
					srv := newHandlerErrorServer()
					// Recovery is the outer middleware and would turn a panic
					// in the tracing middleware into an internal error.
					if recovery {
						WithRecovery()(srv)
					}
					tracer := errorTracer{}
					WithTracer(tracer)(srv)
					srv.AddTool(mcp.NewTool("action"), handler.handle(tt.err))

					errorResponse := handleForError(t, srv, request)
					assert.Equal(t, mcp.INVALID_PARAMS, errorResponse.Error.Code)
					assert.Equal(t, "invalid customer ID", errorResponse.Error.Message)
					assert.Equal(t, map[string]any{"field": "customer_id"}, errorResponse.Error.Data)

					span := tracer["tool.action"]
					require.NotNil(t, span)
					assert.Equal(t, tracing.StatusError, span.status)
					require.Len(t, span.recorded, 1)
					assert.Equal(t, []string{span.message}, span.messages)
					if tt.unreadable {
						assert.Contains(t, span.message, "reading the handler error panicked")
					} else {
						assert.Same(t, tt.err, span.recorded[0])
						assert.Equal(t, tt.err.Error(), span.message)
					}
					assert.Equal(t, tracing.StatusError, tracer["mcp.tools/call"].status)
					assert.Equal(t, "invalid customer ID", tracer["mcp.tools/call"].message)
				})
			}
		}
	}

	ordinary := errors.New("backend unavailable")
	for _, handler := range handlers[:2] {
		t.Run(handler.name+", ordinary", func(t *testing.T) {
			srv := newHandlerErrorServer()
			tracer := errorTracer{}
			WithTracer(tracer)(srv)
			srv.AddTool(mcp.NewTool("action"), handler.handle(ordinary))

			errorResponse := handleForError(t, srv, request)
			assert.Equal(t, mcp.INTERNAL_ERROR, errorResponse.Error.Code)
			assert.Equal(t, "backend unavailable", errorResponse.Error.Message)
			span := tracer["tool.action"]
			require.NotNil(t, span)
			assert.Equal(t, tracing.StatusError, span.status)
			assert.Equal(t, "backend unavailable", span.message)
			require.Len(t, span.recorded, 1)
			assert.Same(t, ordinary, span.recorded[0])
		})
	}
	t.Run("structured, ordinary", func(t *testing.T) {
		srv := newHandlerErrorServer()
		tracer := errorTracer{}
		WithTracer(tracer)(srv)
		srv.AddTool(mcp.NewTool("action"), handlers[2].handle(ordinary))

		response, ok := srv.HandleMessage(t.Context(), []byte(request)).(mcp.JSONRPCResponse)
		require.True(t, ok, "expected a tool error result")
		result, ok := response.Result.(*mcp.CallToolResult)
		require.True(t, ok, "expected a tool result, got %T", response.Result)
		assert.True(t, result.IsError)
		span := tracer["tool.action"]
		require.NotNil(t, span)
		assert.Equal(t, "tool returned error result", span.message)
		assert.Empty(t, span.recorded)
	})
}

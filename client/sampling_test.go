package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// mockSamplingHandler implements SamplingHandler for testing
type mockSamplingHandler struct {
	result  *mcp.CreateMessageResult
	err     error
	request mcp.CreateMessageRequest
}

func (m *mockSamplingHandler) CreateMessage(ctx context.Context, request mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error) {
	m.request = request
	if m.err != nil {
		return nil, m.err
	}
	return m.result, nil
}

func TestClient_HandleSamplingRequest(t *testing.T) {
	tests := []struct {
		name          string
		handler       SamplingHandler
		expectedError string
	}{
		{
			name: "successful sampling",
			handler: &mockSamplingHandler{
				result: &mcp.CreateMessageResult{
					SamplingMessage: mcp.SamplingMessage{
						Role: mcp.RoleAssistant,
						Content: mcp.TextContent{
							Type: "text",
							Text: "Hello, world!",
						},
					},
					Model:      "test-model",
					StopReason: "endTurn",
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &Client{samplingHandler: tt.handler}

			request := mcp.CreateMessageRequest{
				CreateMessageParams: mcp.CreateMessageParams{
					Messages: []mcp.SamplingMessage{
						{
							Role:    mcp.RoleUser,
							Content: mcp.TextContent{Type: "text", Text: "Hello"},
						},
					},
					MaxTokens: 100,
				},
			}

			result, err := client.handleIncomingRequest(t.Context(), mockJSONRPCRequest(request))

			if tt.expectedError != "" {
				if err == nil {
					t.Errorf("expected error %q, got nil", tt.expectedError)
				} else if err.Error() != tt.expectedError {
					t.Errorf("expected error %q, got %q", tt.expectedError, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				if result == nil {
					t.Error("expected result, got nil")
				}
			}
		})
	}
}

func TestClient_HandleSamplingRequestArrayContent(t *testing.T) {
	handler := &mockSamplingHandler{
		result: &mcp.CreateMessageResult{
			SamplingMessage: mcp.SamplingMessage{
				Role:    mcp.RoleAssistant,
				Content: mcp.NewTextContent("Paris is warmer than London."),
			},
			Model: "test-model",
		},
	}
	client := &Client{samplingHandler: handler}

	params := json.RawMessage(`{
		"messages": [
			{"role": "user", "content": {"type": "text", "text": "What's the weather like in Paris and London?"}},
			{"role": "assistant", "content": [
				{"type": "tool_use", "id": "call_abc123", "name": "get_weather", "input": {"city": "Paris"}},
				{"type": "tool_use", "id": "call_def456", "name": "get_weather", "input": {"city": "London"}}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "toolUseId": "call_abc123", "content": [{"type": "text", "text": "18°C, partly cloudy"}]},
				{"type": "tool_result", "toolUseId": "call_def456", "content": [{"type": "text", "text": "15°C, rainy"}]}
			]}
		],
		"maxTokens": 1000
	}`)

	_, err := client.handleIncomingRequest(t.Context(), transport.JSONRPCRequest{
		JSONRPC: mcp.JSONRPC_VERSION,
		ID:      mcp.NewRequestId(1),
		Method:  string(mcp.MethodSamplingCreateMessage),
		Params:  params,
	})
	require.NoError(t, err)

	assert.Equal(t, []mcp.SamplingMessage{
		{
			Role:    mcp.RoleUser,
			Content: mcp.NewTextContent("What's the weather like in Paris and London?"),
		},
		{
			Role: mcp.RoleAssistant,
			Content: []mcp.Content{
				mcp.NewToolUseContent("call_abc123", "get_weather", map[string]any{"city": "Paris"}),
				mcp.NewToolUseContent("call_def456", "get_weather", map[string]any{"city": "London"}),
			},
		},
		{
			Role: mcp.RoleUser,
			Content: []mcp.Content{
				mcp.NewToolResultContent("call_abc123", []mcp.Content{mcp.NewTextContent("18°C, partly cloudy")}, false),
				mcp.NewToolResultContent("call_def456", []mcp.Content{mcp.NewTextContent("15°C, rainy")}, false),
			},
		},
	}, handler.request.Messages)
}

func TestStdioSamplingPreservesStructuredContent(t *testing.T) {
	clientPipe, serverPipe := net.Pipe()
	t.Cleanup(func() { _ = serverPipe.Close() })
	require.NoError(t, serverPipe.SetDeadline(time.Now().Add(5*time.Second)))
	handler := &mockSamplingHandler{result: &mcp.CreateMessageResult{
		SamplingMessage: mcp.SamplingMessage{Role: mcp.RoleAssistant, Content: mcp.NewTextContent("OK")},
		Model:           "test-model",
	}}
	client := NewClient(transport.NewIO(clientPipe, clientPipe, nil), WithSamplingHandler(handler))
	require.NoError(t, client.Start(t.Context()))
	t.Cleanup(func() { _ = client.Close() })

	const toolResult = `{"type":"tool_result","toolUseId":"lookup","content":[{"type":"text","text":"found"}],"structuredContent":{"recordId":9007199254740993,"count":2},"StructuredContent":{"recordId":0}}`
	const toolUse = `{"role":"assistant","content":{"type":"tool_use","name":"lookup","id":"lookup","input":{"count":2,"recordId":9007199254740993}}}`
	for _, content := range []string{toolResult, "[" + toolResult + "]"} {
		_, err := fmt.Fprintf(serverPipe, `{"jsonrpc":"2.0","id":1,"method":"sampling/createMessage","params":{"messages":[%s,{"role":"user","content":%s}],"maxTokens":3}}`+"\n", toolUse, content)
		require.NoError(t, err)
		var reply transport.JSONRPCResponse
		require.NoError(t, json.NewDecoder(serverPipe).Decode(&reply))
		require.Nil(t, reply.Error)

		messages := handler.request.Messages
		require.Len(t, messages, 2)
		input := messages[0].Content.(mcp.ToolUseContent).Input.(map[string]any)
		assert.Equal(t, float64(2), input["count"])
		assert.Equal(t, json.Number("9007199254740993"), input["recordId"])
		block := messages[1].Content
		if blocks, ok := block.([]mcp.Content); ok {
			require.Len(t, blocks, 1)
			block = blocks[0]
		}
		result := block.(mcp.ToolResultContent)
		assert.Equal(t, float64(2), result.StructuredContent.(map[string]any)["count"])
		result.StructuredContent.(map[string]any)["count"] = float64(3)
		encoded, err := json.Marshal(result)
		require.NoError(t, err)
		assert.Contains(t, string(encoded), `"recordId":9007199254740993`)
		assert.Contains(t, string(encoded), `"count":2`)

		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(result.RawStructuredContent, &fields))
		fields["count"] = json.RawMessage(`3`)
		result.RawStructuredContent, err = json.Marshal(fields)
		require.NoError(t, err)
		encoded, err = json.Marshal(result)
		require.NoError(t, err)
		var forwarded struct {
			StructuredContent map[string]int64 `json:"structuredContent"`
		}
		require.NoError(t, json.Unmarshal(encoded, &forwarded))
		assert.Equal(t, map[string]int64{"count": 3, "recordId": 9007199254740993}, forwarded.StructuredContent)
	}
}

func TestSamplingHandlerCanEditStructuredContentFromCustomTransport(t *testing.T) {
	handler := &mockSamplingHandler{result: &mcp.CreateMessageResult{}}
	client := &Client{samplingHandler: handler}
	block := mcp.ToolResultContent{
		Type: mcp.ContentTypeToolResult, ToolUseID: "lookup",
		Content: []mcp.Content{mcp.NewEmbeddedResource(mcp.TextResourceContents{
			URI: "file:///records", Text: "found", Meta: map[string]any{"id": int64(9007199254740993)},
		})},
		StructuredContent: map[string]any{"count": 2},
	}
	params := map[string]any{"messages": []mcp.SamplingMessage{
		{Role: mcp.RoleUser, Content: block},
		{Role: mcp.RoleUser, Content: []mcp.Content{block}},
	}}
	reply, err := client.handleIncomingRequest(t.Context(), transport.JSONRPCRequest{
		JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(1), Method: string(mcp.MethodSamplingCreateMessage), Params: params,
	})
	require.NoError(t, err)
	require.Nil(t, reply.Error)
	require.Len(t, handler.request.Messages, 2)
	for _, message := range handler.request.Messages {
		content := message.Content
		if blocks, ok := content.([]mcp.Content); ok {
			require.Len(t, blocks, 1)
			content = blocks[0]
		}
		result := content.(mcp.ToolResultContent)
		result.StructuredContent.(map[string]any)["count"] = 3
		encoded, err := json.Marshal(result)
		require.NoError(t, err)
		assert.Contains(t, string(encoded), `"count":3`)
		assert.Contains(t, string(encoded), `"id":9007199254740993`)
	}
}

func TestWithSamplingHandler(t *testing.T) {
	handler := &mockSamplingHandler{}
	client := &Client{}

	option := WithSamplingHandler(handler)
	option(client)

	if client.samplingHandler != handler {
		t.Error("sampling handler not set correctly")
	}
}

// mockTransport implements transport.Interface for testing
type mockTransport struct {
	requestChan         chan transport.JSONRPCRequest
	responseChan        chan *transport.JSONRPCResponse
	started             bool
	notificationHandler func(notification mcp.JSONRPCNotification)
}

func newMockTransport() *mockTransport {
	return &mockTransport{
		requestChan:  make(chan transport.JSONRPCRequest, 1),
		responseChan: make(chan *transport.JSONRPCResponse, 1),
	}
}

func (m *mockTransport) Start(ctx context.Context) error {
	m.started = true
	return nil
}

func (m *mockTransport) SendRequest(ctx context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	m.requestChan <- request
	select {
	case response := <-m.responseChan:
		return response, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (m *mockTransport) SendNotification(ctx context.Context, notification mcp.JSONRPCNotification) error {
	return nil
}

func (m *mockTransport) SetNotificationHandler(handler func(notification mcp.JSONRPCNotification)) {
	m.notificationHandler = handler
}

func (m *mockTransport) Close() error {
	return nil
}

func (m *mockTransport) GetSessionId() string {
	return "mock-session-id"
}

func TestClient_Initialize_WithSampling(t *testing.T) {
	handler := &mockSamplingHandler{
		result: &mcp.CreateMessageResult{
			SamplingMessage: mcp.SamplingMessage{
				Role: mcp.RoleAssistant,
				Content: mcp.TextContent{
					Type: "text",
					Text: "Test response",
				},
			},
			Model:      "test-model",
			StopReason: "endTurn",
		},
	}

	// Create mock transport
	mockTransport := newMockTransport()

	// Create client with sampling handler and mock transport
	client := &Client{
		transport:       mockTransport,
		samplingHandler: handler,
		// This test exercises the legacy initialize handshake directly.
		legacyOnly: true,
	}

	// Start the client
	ctx := t.Context()
	err := client.Start(ctx)
	if err != nil {
		t.Fatalf("Failed to start client: %v", err)
	}

	// Prepare mock response for initialization
	initResponse := transport.NewJSONRPCResultResponse(
		mcp.NewRequestId(1),
		[]byte(`{"protocolVersion":"2024-11-05","capabilities":{"logging":{},"prompts":{},"resources":{},"tools":{}},"serverInfo":{"name":"test-server","version":"1.0.0"}}`),
	)

	// Send the response in a goroutine
	go func() {
		mockTransport.responseChan <- initResponse
	}()

	// Call Initialize with appropriate parameters
	initRequest := mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
			ClientInfo: mcp.Implementation{
				Name:    "test-client",
				Version: "1.0.0",
			},
			Capabilities: mcp.ClientCapabilities{
				Roots: &struct {
					ListChanged bool `json:"listChanged,omitempty"`
				}{
					ListChanged: true,
				},
			},
		},
	}

	result, err := client.Initialize(ctx, initRequest)
	if err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}

	// Verify the result
	if result == nil {
		t.Fatal("Initialize result should not be nil")
	}

	// Verify that the request was sent through the transport
	select {
	case request := <-mockTransport.requestChan:
		// Verify the request method
		if request.Method != "initialize" {
			t.Errorf("Expected method 'initialize', got '%s'", request.Method)
		}

		// Verify the request has the correct structure
		if request.Params == nil {
			t.Fatal("Request params should not be nil")
		}

		// Parse the params to verify sampling capability is included
		paramsBytes, err := json.Marshal(request.Params)
		if err != nil {
			t.Fatalf("Failed to marshal request params: %v", err)
		}

		var params struct {
			ProtocolVersion string                 `json:"protocolVersion"`
			ClientInfo      mcp.Implementation     `json:"clientInfo"`
			Capabilities    mcp.ClientCapabilities `json:"capabilities"`
		}

		err = json.Unmarshal(paramsBytes, &params)
		if err != nil {
			t.Fatalf("Failed to unmarshal request params: %v", err)
		}

		// Verify sampling capability is included in the request
		if params.Capabilities.Sampling == nil {
			t.Error("Sampling capability should be included in initialization request when handler is configured")
		}

		// Verify other expected fields
		// The handshake cannot negotiate 2026-07-28 or later, so the client
		// asks for the newest revision that still uses it.
		if params.ProtocolVersion != mcp.LATEST_LEGACY_PROTOCOL_VERSION {
			t.Errorf("Expected protocol version '%s', got '%s'", mcp.LATEST_LEGACY_PROTOCOL_VERSION, params.ProtocolVersion)
		}

		if params.ClientInfo.Name != "test-client" {
			t.Errorf("Expected client name 'test-client', got '%s'", params.ClientInfo.Name)
		}

	default:
		t.Error("Expected initialization request to be sent through transport")
	}
}

// Helper function to create a mock JSON-RPC request for testing
func mockJSONRPCRequest(mcpRequest mcp.CreateMessageRequest) transport.JSONRPCRequest {
	return transport.JSONRPCRequest{
		JSONRPC: mcp.JSONRPC_VERSION,
		ID:      mcp.NewRequestId(1),
		Method:  string(mcp.MethodSamplingCreateMessage),
		Params:  mcpRequest.CreateMessageParams,
	}
}

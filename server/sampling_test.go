package server

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestMCPServer_RequestSampling_NoSession(t *testing.T) {
	server := NewMCPServer("test", "1.0.0")
	server.EnableSampling()

	request := mcp.CreateMessageRequest{
		CreateMessageParams: mcp.CreateMessageParams{
			Messages: []mcp.SamplingMessage{
				{Role: mcp.RoleUser, Content: mcp.TextContent{Type: "text", Text: "Test"}},
			},
			MaxTokens: 100,
		},
	}

	_, err := server.RequestSampling(t.Context(), request)

	if err == nil {
		t.Error("expected error when no session available")
	}

	expectedError := "no active session"
	if err.Error() != expectedError {
		t.Errorf("expected error %q, got %q", expectedError, err.Error())
	}
}

// mockSession implements ClientSession for testing
type mockSession struct {
	sessionID string
}

func (m *mockSession) SessionID() string {
	return m.sessionID
}

func (m *mockSession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	return make(chan mcp.JSONRPCNotification, 1)
}

func (m *mockSession) Initialize() {}

func (m *mockSession) Initialized() bool {
	return true
}

// mockSamplingSession implements SessionWithSampling for testing
type mockSamplingSession struct {
	mockSession
	result *mcp.CreateMessageResult
	err    error
}

func (m *mockSamplingSession) RequestSampling(ctx context.Context, request mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error) {
	if m.err != nil {
		return nil, m.err
	}
	return m.result, nil
}

func TestMCPServer_RequestSampling_Success(t *testing.T) {
	server := NewMCPServer("test", "1.0.0")
	server.EnableSampling()

	// Create a mock sampling session
	mockSession := &mockSamplingSession{
		mockSession: mockSession{sessionID: "test-session"},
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

	// Create context with session
	ctx := t.Context()
	ctx = server.WithContext(ctx, mockSession)

	request := mcp.CreateMessageRequest{
		CreateMessageParams: mcp.CreateMessageParams{
			Messages: []mcp.SamplingMessage{
				{Role: mcp.RoleUser, Content: mcp.TextContent{Type: "text", Text: "Test"}},
			},
			MaxTokens: 100,
		},
	}

	result, err := server.RequestSampling(ctx, request)

	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}

	if result == nil {
		t.Error("expected result, got nil")
		return
	}

	if result.Model != "test-model" {
		t.Errorf("expected model %q, got %q", "test-model", result.Model)
	}
}

func TestMCPServer_EnableSampling_SetsCapability(t *testing.T) {
	server := NewMCPServer("test", "1.0.0")

	// Verify sampling capability is not set initially
	ctx := t.Context()
	initRequest := mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ProtocolVersion: "2025-03-26",
			ClientInfo: mcp.Implementation{
				Name:    "test-client",
				Version: "1.0.0",
			},
			Capabilities: mcp.ClientCapabilities{},
		},
	}

	result, err := server.handleInitialize(ctx, 1, initRequest)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Capabilities.Sampling != nil {
		t.Error("sampling capability should not be set before EnableSampling() is called")
	}

	// Enable sampling
	server.EnableSampling()

	// Verify sampling capability is now set
	result, err = server.handleInitialize(ctx, 2, initRequest)
	if err != nil {
		t.Fatalf("unexpected error after EnableSampling(): %v", err)
	}

	if result.Capabilities.Sampling == nil {
		t.Error("sampling capability should be set after EnableSampling() is called")
	}
}

func TestSamplingResponsePreservesStructuredContent(t *testing.T) {
	const toolResult = `{"type":"tool_result","toolUseId":"lookup","content":[],"structuredContent":{"recordId":9007199254740993}}`
	tests := []struct {
		name    string
		content string
	}{
		{"single", toolResult},
		{"array", `[{"type":"text","text":"found"},` + toolResult + `]`},
	}
	for _, tt := range tests {
		result := `{"role":"user","model":"m","content":` + tt.content + `}`
		check := func(t *testing.T, response *mcp.CreateMessageResult) {
			t.Helper()
			require.NotNil(t, response)
			encoded, err := json.Marshal(response.Content)
			require.NoError(t, err)
			require.Contains(t, string(encoded), `"recordId":9007199254740993`)
		}

		t.Run("stdio/"+tt.name, func(t *testing.T) {
			ch := make(chan *samplingResponse, 1)
			session := &stdioSession{pendingRequests: map[int64]chan *samplingResponse{1: ch}}
			wire := `{"jsonrpc":"2.0","id":1,"result":` + result + `}`
			require.True(t, session.handleSamplingResponse(json.RawMessage(wire)))
			require.Len(t, ch, 1)
			response := <-ch
			require.NoError(t, response.err)
			check(t, response.result)
		})

		t.Run("http/"+tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			session := newStreamableHttpSession("test", nil, nil, nil, nil, new(atomic.Int64))
			go func() {
				select {
				case item := <-session.samplingRequestChan:
					item.response <- samplingResponseItem{requestID: item.requestID, result: json.RawMessage(result)}
				case <-ctx.Done():
				}
			}()
			response, err := session.RequestSampling(ctx, mcp.CreateMessageRequest{})
			require.NoError(t, err)
			check(t, response)
		})
	}
}

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

// TestStreamableHTTPServer_SamplingBasic tests basic sampling session functionality
func TestStreamableHTTPServer_SamplingBasic(t *testing.T) {
	// Create MCP server with sampling enabled
	mcpServer := NewMCPServer("test-server", "1.0.0")
	mcpServer.EnableSampling()

	// Create HTTP server
	httpServer := NewStreamableHTTPServer(mcpServer)
	testServer := httptest.NewServer(httpServer)
	defer testServer.Close()

	// Test session creation and interface implementation
	sessionID := "test-session"
	session := newStreamableHttpSession(sessionID, httpServer.sessionTools, httpServer.sessionResources, httpServer.sessionResourceTemplates, httpServer.sessionLogLevels, &httpServer.requestIDCounter)

	// Verify it implements SessionWithSampling
	_, ok := any(session).(SessionWithSampling)
	if !ok {
		t.Error("streamableHttpSession should implement SessionWithSampling")
	}

	// Test that sampling request channels are initialized
	if session.samplingRequestChan == nil {
		t.Error("samplingRequestChan should be initialized")
	}
}

// TestStreamableHTTPServer_SamplingErrorHandling tests error scenarios
func TestStreamableHTTPServer_SamplingErrorHandling(t *testing.T) {
	mcpServer := NewMCPServer("test-server", "1.0.0")
	mcpServer.EnableSampling()

	httpServer := NewStreamableHTTPServer(mcpServer, WithStateLess(true))
	testServer := httptest.NewServer(httpServer)
	defer testServer.Close()

	client := &http.Client{}
	baseURL := testServer.URL

	tests := []struct {
		name           string
		sessionID      string
		body           map[string]any
		expectedStatus int
	}{
		{
			name:      "missing session ID",
			sessionID: "",
			body: map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]any{
					"role": "assistant",
					"content": map[string]any{
						"type": "text",
						"text": "Test response",
					},
				},
			},
			expectedStatus: http.StatusBadRequest,
		},
		{
			name:      "invalid request ID",
			sessionID: "any-session-id",
			body: map[string]any{
				"jsonrpc": "2.0",
				"id":      "invalid-id",
				"result": map[string]any{
					"role": "assistant",
					"content": map[string]any{
						"type": "text",
						"text": "Test response",
					},
				},
			},
			expectedStatus: http.StatusBadRequest,
		},
		{
			name:      "malformed result",
			sessionID: "any-session-id",
			body: map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  "invalid-result",
			},
			expectedStatus: http.StatusNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload, _ := json.Marshal(tt.body)
			req, err := http.NewRequest("POST", baseURL, bytes.NewReader(payload))
			if err != nil {
				t.Errorf("Failed to create request: %v", err)
				return
			}
			req.Header.Set("Content-Type", "application/json")
			if tt.sessionID != "" {
				req.Header.Set("Mcp-Session-Id", tt.sessionID)
			}

			resp, err := client.Do(req)
			if err != nil {
				t.Errorf("Failed to send request: %v", err)
				return
			}
			defer resp.Body.Close()

			if resp.StatusCode != tt.expectedStatus {
				t.Errorf("Expected status %d, got %d", tt.expectedStatus, resp.StatusCode)
			}
		})
	}
}

// TestStreamableHTTPServer_SamplingInterface verifies interface implementation
func TestStreamableHTTPServer_SamplingInterface(t *testing.T) {
	mcpServer := NewMCPServer("test-server", "1.0.0")
	mcpServer.EnableSampling()
	httpServer := NewStreamableHTTPServer(mcpServer)
	testServer := httptest.NewServer(httpServer)
	defer testServer.Close()

	// Create a session
	sessionID := "test-session"
	session := newStreamableHttpSession(sessionID, httpServer.sessionTools, httpServer.sessionResources, httpServer.sessionResourceTemplates, httpServer.sessionLogLevels, &httpServer.requestIDCounter)

	// Verify it implements SessionWithSampling
	_, ok := any(session).(SessionWithSampling)
	if !ok {
		t.Error("streamableHttpSession should implement SessionWithSampling")
	}

	// Test RequestSampling with timeout
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	request := mcp.CreateMessageRequest{
		CreateMessageParams: mcp.CreateMessageParams{
			Messages: []mcp.SamplingMessage{
				{
					Role: mcp.RoleUser,
					Content: mcp.TextContent{
						Type: "text",
						Text: "Test message",
					},
				},
			},
		},
	}

	_, err := session.RequestSampling(ctx, request)
	if err == nil {
		t.Error("Expected timeout error, but got nil")
	}

	if !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Errorf("Expected timeout error, got: %v", err)
	}
}

// TestStreamableHTTPServer_SamplingQueueFull: a full queue no longer fails fast.
func TestStreamableHTTPServer_SamplingQueueFull(t *testing.T) {
	newFilledSession := func() *streamableHttpSession {
		session := newStreamableHttpSession("test-session", nil, nil, nil, nil, new(atomic.Int64))
		// Fill the sampling request queue
		for i := 0; i < cap(session.samplingRequestChan); i++ {
			session.samplingRequestChan <- &samplingRequestItem{
				requestID: int64(i),
				request:   mcp.CreateMessageRequest{},
				response:  make(chan samplingResponseItem, 1),
			}
		}
		return session
	}
	newRequest := func() mcp.CreateMessageRequest {
		return mcp.CreateMessageRequest{
			CreateMessageParams: mcp.CreateMessageParams{
				Messages: []mcp.SamplingMessage{
					{
						Role: mcp.RoleUser,
						Content: mcp.TextContent{
							Type: "text",
							Text: "Test message",
						},
					},
				},
			},
		}
	}

	t.Run("returns context error at deadline when queue stays full", func(t *testing.T) {
		session := newFilledSession()
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()

		_, err := session.RequestSampling(ctx, newRequest())
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Expected context deadline error, got: %v", err)
		}
		if err != nil && strings.Contains(err.Error(), "queue is full") {
			t.Errorf("Expected no fail-fast queue error, got: %v", err)
		}
	})

	t.Run("succeeds once room frees up", func(t *testing.T) {
		session := newFilledSession()
		done := make(chan struct{})
		defer close(done)
		// Drain and answer like the GET stream would.
		go func() {
			for {
				select {
				case item := <-session.samplingRequestChan:
					item.response <- samplingResponseItem{
						requestID: item.requestID,
						result:    json.RawMessage(`{"role":"assistant","content":[{"type":"text","text":"ok"}]}`),
					}
				case <-done:
					return
				}
			}
		}()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		result, err := session.RequestSampling(ctx, newRequest())
		if err != nil {
			t.Fatalf("Expected request to succeed once room freed up, got: %v", err)
		}
		if result.Content == nil {
			t.Error("Expected sampling result content")
		}
	})
}

func TestStreamableHTTPServer_SamplingArrayContent(t *testing.T) {
	session := newStreamableHttpSession("test-session", nil, nil, nil, nil, new(atomic.Int64))

	go func() {
		item := <-session.samplingRequestChan
		item.response <- samplingResponseItem{
			requestID: item.requestID,
			result: json.RawMessage(`{
				"role": "assistant",
				"content": [
					{"type": "tool_use", "id": "call_abc123", "name": "get_weather", "input": {"city": "Paris"}},
					{"type": "tool_use", "id": "call_def456", "name": "get_weather", "input": {"city": "London"}}
				],
				"model": "test-model",
				"stopReason": "toolUse"
			}`),
		}
	}()

	result, err := session.RequestSampling(t.Context(), mcp.CreateMessageRequest{
		CreateMessageParams: mcp.CreateMessageParams{
			Messages: []mcp.SamplingMessage{
				{Role: mcp.RoleUser, Content: mcp.NewTextContent("What's the weather like in Paris and London?")},
			},
			MaxTokens: 1000,
		},
	})
	require.NoError(t, err)
	require.Equal(t, []mcp.Content{
		mcp.NewToolUseContent("call_abc123", "get_weather", map[string]any{"city": "Paris"}),
		mcp.NewToolUseContent("call_def456", "get_weather", map[string]any{"city": "London"}),
	}, result.Content)
}

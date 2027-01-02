package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// startMockStreamableHTTPServer starts a test HTTP server that implements
// a minimal Streamable HTTP server for testing purposes.
// It returns the server URL and a function to close the server.
func startMockStreamableHTTPServer() (string, func()) {
	var sessionID string
	var mu sync.Mutex

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Handle only POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse incoming JSON-RPC request
		var request map[string]any
		decoder := json.NewDecoder(r.Body)
		if err := decoder.Decode(&request); err != nil {
			http.Error(w, fmt.Sprintf("Invalid JSON: %v", err), http.StatusBadRequest)
			return
		}

		method := request["method"]
		switch method {
		case "initialize":
			// Generate a new session ID
			mu.Lock()
			sessionID = fmt.Sprintf("test-session-%d", time.Now().UnixNano())
			mu.Unlock()
			w.Header().Set("Mcp-Session-Id", sessionID)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			if err := json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      request["id"],
				"result":  "initialized",
			}); err != nil {
				http.Error(w, "Failed to encode response", http.StatusInternalServerError)
				return
			}

		case "debug/echo":
			// Check session ID
			if r.Header.Get("Mcp-Session-Id") != sessionID {
				http.Error(w, "Invalid session ID", http.StatusNotFound)
				return
			}

			// Echo back the request as the response result
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			if err := json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      request["id"],
				"result":  request,
				"headers": r.Header,
			}); err != nil {
				http.Error(w, "Failed to encode response", http.StatusInternalServerError)
				return
			}

		case "debug/echo_notification":
			// Check session ID
			if r.Header.Get("Mcp-Session-Id") != sessionID {
				http.Error(w, "Invalid session ID", http.StatusNotFound)
				return
			}

			// Send response and notification
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			notification := map[string]any{
				"jsonrpc": "2.0",
				"method":  "debug/test",
				"params":  request,
			}
			notificationData, _ := json.Marshal(notification)
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", notificationData)
			response := map[string]any{
				"jsonrpc": "2.0",
				"id":      request["id"],
				"result":  request,
			}
			responseData, _ := json.Marshal(response)
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", responseData)

		case "debug/echo_error_string":
			// Check session ID
			if r.Header.Get("Mcp-Session-Id") != sessionID {
				http.Error(w, "Invalid session ID", http.StatusNotFound)
				return
			}

			// Return an error response
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			data, _ := json.Marshal(request)
			if err := json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      request["id"],
				"error": map[string]any{
					"code":    -1,
					"message": string(data),
				},
			}); err != nil {
				http.Error(w, "Failed to encode response", http.StatusInternalServerError)
				return
			}
		case "debug/echo_header":
			// Check session ID
			if r.Header.Get("Mcp-Session-Id") != sessionID {
				http.Error(w, "Invalid session ID", http.StatusNotFound)
				return
			}

			// Echo back the request headers as the response result
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			if err := json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      request["id"],
				"result":  r.Header,
			}); err != nil {
				http.Error(w, "Failed to encode response", http.StatusInternalServerError)
				return
			}
		}
	})

	// Start test server
	testServer := httptest.NewServer(handler)
	return testServer.URL, testServer.Close
}

func TestStreamableHTTP(t *testing.T) {
	// Start mock server
	url, closeF := startMockStreamableHTTPServer()
	defer closeF()

	// Create transport
	trans, err := NewStreamableHTTP(url)
	if err != nil {
		t.Fatal(err)
	}
	defer trans.Close()

	// Initialize the transport first
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	initRequest := JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(0)),
		Method:  "initialize",
	}

	_, err = trans.SendRequest(ctx, initRequest)
	if err != nil {
		t.Fatal(err)
	}

	// Now run the tests
	t.Run("SendRequest", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		params := map[string]any{
			"string": "hello world",
			"array":  []any{1, 2, 3},
		}

		request := JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(1)),
			Method:  "debug/echo",
			Params:  params,
		}

		// Send the request
		response, err := trans.SendRequest(ctx, request)
		if err != nil {
			t.Fatalf("SendRequest failed: %v", err)
		}

		// Parse the result to verify echo
		var result struct {
			JSONRPC string         `json:"jsonrpc"`
			ID      mcp.RequestId  `json:"id"`
			Method  string         `json:"method"`
			Params  map[string]any `json:"params"`
		}

		if err := json.Unmarshal(response.Result, &result); err != nil {
			t.Fatalf("Failed to unmarshal result: %v", err)
		}

		// Verify response data matches what was sent
		if result.JSONRPC != "2.0" {
			t.Errorf("Expected JSONRPC value '2.0', got '%s'", result.JSONRPC)
		}
		idValue, ok := result.ID.Value().(int64)
		if !ok {
			t.Errorf("Expected ID to be int64, got %T", result.ID.Value())
		} else if idValue != 1 {
			t.Errorf("Expected ID 1, got %d", idValue)
		}
		if result.Method != "debug/echo" {
			t.Errorf("Expected method 'debug/echo', got '%s'", result.Method)
		}

		if str, ok := result.Params["string"].(string); !ok || str != "hello world" {
			t.Errorf("Expected string 'hello world', got %v", result.Params["string"])
		}

		if arr, ok := result.Params["array"].([]any); !ok || len(arr) != 3 {
			t.Errorf("Expected array with 3 items, got %v", result.Params["array"])
		}
	})

	t.Run("SendRequestWithHeader", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		params := map[string]any{
			"string": "hello world",
			"array":  []any{1, 2, 3},
		}

		hdr := http.Header{"X-Test-Header": {"test-header-value"}}
		request := JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(1)),
			Method:  "debug/echo_header",
			Params:  params,
			Header:  hdr,
		}

		// Send the request
		response, err := trans.SendRequest(ctx, request)
		if err != nil {
			t.Fatalf("SendRequest failed: %v", err)
		}

		// Parse the result to verify echo
		var result map[string]any
		if err := json.Unmarshal(response.Result, &result); err != nil {
			t.Fatalf("Failed to unmarshal result: %v", err)
		}

		if headerValues, ok := result["X-Test-Header"].([]any); !ok || len(headerValues) == 0 || headerValues[0] != "test-header-value" {
			t.Errorf("Expected X-Test-Header to be ['test-header-value'], got %v", result["X-Test-Header"])
		}

		// Verify system headers are still present
		if contentType, ok := result["Content-Type"].([]any); !ok || len(contentType) == 0 {
			t.Errorf("Expected Content-Type header to be preserved")
		}
	})

	t.Run("SendRequestWithTimeout", func(t *testing.T) {
		// Create a context that's already canceled
		ctx, cancel := context.WithCancel(t.Context())
		cancel() // Cancel the context immediately

		// Prepare a request
		request := JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(3)),
			Method:  "debug/echo",
		}

		// The request should fail because the context is canceled
		_, err := trans.SendRequest(ctx, request)
		if err == nil {
			t.Errorf("Expected context canceled error, got nil")
		} else if !errors.Is(err, context.Canceled) {
			t.Errorf("Expected context.Canceled error, got: %v", err)
		}
	})

	t.Run("SendNotification & NotificationHandler", func(t *testing.T) {
		var wg sync.WaitGroup
		notificationChan := make(chan mcp.JSONRPCNotification, 1)

		// Set notification handler
		trans.SetNotificationHandler(func(notification mcp.JSONRPCNotification) {
			notificationChan <- notification
		})

		// Send a request that triggers a notification
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		request := JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(1)),
			Method:  "debug/echo_notification",
		}

		_, err := trans.SendRequest(ctx, request)
		if err != nil {
			t.Fatalf("SendRequest failed: %v", err)
		}

		wg.Go(func() {
			select {
			case notification := <-notificationChan:
				// We received a notification
				got := notification.Params.AdditionalFields
				if got == nil {
					t.Errorf("Notification handler did not send the expected notification: got nil")
				}
				if int64(got["id"].(float64)) != request.ID.Value().(int64) ||
					got["jsonrpc"] != request.JSONRPC ||
					got["method"] != request.Method {

					responseJson, _ := json.Marshal(got)
					requestJson, _ := json.Marshal(request)
					t.Errorf("Notification handler did not send the expected notification: \ngot %s\nexpect %s", responseJson, requestJson)
				}

			case <-time.After(1 * time.Second):
				t.Errorf("Expected notification, got none")
			}
		})

		wg.Wait()
	})

	t.Run("MultipleRequests", func(t *testing.T) {
		var wg sync.WaitGroup
		const numRequests = 5

		// Send multiple requests concurrently
		mu := sync.Mutex{}
		responses := make([]*JSONRPCResponse, numRequests)
		errors := make([]error, numRequests)

		for i := range numRequests {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()

				// Each request has a unique ID and payload
				request := JSONRPCRequest{
					JSONRPC: "2.0",
					ID:      mcp.NewRequestId(int64(100 + idx)),
					Method:  "debug/echo",
					Params: map[string]any{
						"requestIndex": idx,
						"timestamp":    time.Now().UnixNano(),
					},
				}

				resp, err := trans.SendRequest(ctx, request)
				mu.Lock()
				responses[idx] = resp
				errors[idx] = err
				mu.Unlock()
			}(i)
		}

		wg.Wait()

		// Check results
		for i := range numRequests {
			if errors[i] != nil {
				t.Errorf("Request %d failed: %v", i, errors[i])
				continue
			}

			if responses[i] == nil {
				t.Errorf("Request %d: Response is nil", i)
				continue
			}

			expectedId := int64(100 + i)
			idValue, ok := responses[i].ID.Value().(int64)
			if !ok {
				t.Errorf("Request %d: Expected ID to be int64, got %T", i, responses[i].ID.Value())
				continue
			} else if idValue != expectedId {
				t.Errorf("Request %d: Expected ID %d, got %d", i, expectedId, idValue)
				continue
			}

			// Parse the result to verify echo
			var result struct {
				JSONRPC string         `json:"jsonrpc"`
				ID      mcp.RequestId  `json:"id"`
				Method  string         `json:"method"`
				Params  map[string]any `json:"params"`
			}

			if err := json.Unmarshal(responses[i].Result, &result); err != nil {
				t.Errorf("Request %d: Failed to unmarshal result: %v", i, err)
				continue
			}

			// Verify data matches what was sent
			if result.ID.Value().(int64) != expectedId {
				t.Errorf("Request %d: Expected echoed ID %d, got %d", i, expectedId, result.ID.Value().(int64))
			}

			if result.Method != "debug/echo" {
				t.Errorf("Request %d: Expected method 'debug/echo', got '%s'", i, result.Method)
			}

			// Verify the requestIndex parameter
			if idx, ok := result.Params["requestIndex"].(float64); !ok || int(idx) != i {
				t.Errorf("Request %d: Expected requestIndex %d, got %v", i, i, result.Params["requestIndex"])
			}
		}
	})

	t.Run("ResponseError", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		// Prepare a request
		request := JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(100)),
			Method:  "debug/echo_error_string",
		}

		reps, err := trans.SendRequest(ctx, request)
		if err != nil {
			t.Errorf("SendRequest failed: %v", err)
		}

		if reps.Error == nil {
			t.Errorf("Expected error, got nil")
		}

		var responseError JSONRPCRequest
		if err := json.Unmarshal([]byte(reps.Error.Message), &responseError); err != nil {
			t.Errorf("Failed to unmarshal result: %v", err)
			return
		}

		if responseError.Method != "debug/echo_error_string" {
			t.Errorf("Expected method 'debug/echo_error_string', got '%s'", responseError.Method)
		}
		idValue, ok := responseError.ID.Value().(int64)
		if !ok {
			t.Errorf("Expected ID to be int64, got %T", responseError.ID.Value())
		} else if idValue != 100 {
			t.Errorf("Expected ID 100, got %d", idValue)
		}
		if responseError.JSONRPC != "2.0" {
			t.Errorf("Expected JSONRPC '2.0', got '%s'", responseError.JSONRPC)
		}
	})

	t.Run("SSEEventWithoutEventField", func(t *testing.T) {
		// Test that SSE events with only data field (no event field) are processed correctly
		// This tests the fix for issue #369

		// Create a custom mock server that sends SSE events without event field
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
				return
			}

			// Parse incoming JSON-RPC request
			var request map[string]any
			decoder := json.NewDecoder(r.Body)
			if err := decoder.Decode(&request); err != nil {
				http.Error(w, fmt.Sprintf("Invalid JSON: %v", err), http.StatusBadRequest)
				return
			}

			// Send response via SSE WITHOUT event field (only data field)
			// This should be processed as a "message" event according to SSE spec
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)

			response := map[string]any{
				"jsonrpc": "2.0",
				"id":      request["id"],
				"result":  "test response without event field",
			}
			responseBytes, _ := json.Marshal(response)
			// Note: No "event:" field, only "data:" field
			fmt.Fprintf(w, "data: %s\n\n", responseBytes)
		})

		// Create test server
		testServer := httptest.NewServer(handler)
		defer testServer.Close()

		// Create StreamableHTTP transport
		trans, err := NewStreamableHTTP(testServer.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer trans.Close()

		// Send a request
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		request := JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(1)),
			Method:  "test",
		}

		// This should succeed because the SSE event without event field should be processed
		response, err := trans.SendRequest(ctx, request)
		if err != nil {
			t.Fatalf("SendRequest failed: %v", err)
		}

		require.NotNil(t, response, "Expected response, got nil")

		// Verify the response
		var result string
		if err := json.Unmarshal(response.Result, &result); err != nil {
			t.Fatalf("Failed to unmarshal result: %v", err)
		}

		if result != "test response without event field" {
			t.Errorf("Expected 'test response without event field', got '%s'", result)
		}
	})
}

func TestStreamableHTTP_ResponseID(t *testing.T) {
	const mismatched = `{"jsonrpc":"2.0","id":"1","result":"mismatched"}`
	const matched = `{"jsonrpc":"2.0","id":1,"result":"matched"}`
	tests := []struct {
		name          string
		statusCode    int
		contentType   string
		body          string
		wantErr       string
		wantRPCErr    int
		wantNilRespID bool
	}{
		{
			name:        "JSON mismatched ID",
			contentType: "application/json",
			body:        mismatched,
			wantErr:     "response ID mismatch",
		},
		{
			name:        "HTTP error mismatched ID",
			statusCode:  http.StatusBadRequest,
			contentType: "application/json",
			body:        `{"jsonrpc":"2.0","id":"1","error":{"code":-32600,"message":"mismatched"}}`,
			wantErr:     "response ID mismatch",
		},
		{
			name:        "HTTP error matching ID",
			statusCode:  http.StatusBadRequest,
			contentType: "application/json",
			body:        `{"jsonrpc":"2.0","id":1,"error":{"code":-32600,"message":"invalid request"}}`,
			wantRPCErr:  mcp.INVALID_REQUEST,
		},
		{
			name:          "HTTP error null ID",
			statusCode:    http.StatusBadRequest,
			contentType:   "application/json",
			body:          `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"parse error"}}`,
			wantRPCErr:    mcp.PARSE_ERROR,
			wantNilRespID: true,
		},
		{
			name:        "SSE skips mismatched ID",
			contentType: "text/event-stream",
			body:        "data: " + mismatched + "\n\ndata: " + matched + "\n\n",
		},
		{
			name:        "SSE ends after mismatched ID",
			contentType: "text/event-stream",
			body:        "data: " + mismatched + "\n\n",
			wantErr:     "SSE stream ended without a response",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				if tt.statusCode != 0 {
					w.WriteHeader(tt.statusCode)
				}
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()

			trans, err := NewStreamableHTTP(server.URL)
			require.NoError(t, err)
			defer trans.Close()

			resp, err := trans.SendRequest(t.Context(), JSONRPCRequest{
				JSONRPC: "2.0",
				ID:      mcp.NewRequestId(1.0),
				Method:  "tools/list",
			})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Nil(t, resp)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, resp)
			if tt.wantNilRespID {
				require.True(t, resp.ID.IsNil())
			} else {
				require.Equal(t, int64(1), resp.ID.Value())
			}
			if tt.wantRPCErr != 0 {
				require.NotNil(t, resp.Error)
				require.Equal(t, tt.wantRPCErr, resp.Error.Code)
				return
			}
			require.Equal(t, json.RawMessage(`"matched"`), resp.Result)
		})
	}
}

func TestStreamableHTTPErrors(t *testing.T) {
	t.Run("InvalidURL", func(t *testing.T) {
		// Create a new StreamableHTTP transport with an invalid URL
		_, err := NewStreamableHTTP("://invalid-url")
		if err == nil {
			t.Errorf("Expected error when creating with invalid URL, got nil")
		}
	})

	t.Run("NonExistentURL", func(t *testing.T) {
		// Create a new StreamableHTTP transport with a non-existent URL
		trans, err := NewStreamableHTTP("http://localhost:1")
		if err != nil {
			t.Fatalf("Failed to create StreamableHTTP transport: %v", err)
		}

		// Send request should fail
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		request := JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(1)),
			Method:  "initialize",
		}

		_, err = trans.SendRequest(ctx, request)
		if err == nil {
			t.Errorf("Expected error when sending request to non-existent URL, got nil")
		}
	})

	t.Run("NonJSONRPCErrorBody", func(t *testing.T) {
		tests := []struct {
			name   string
			status int
			body   string
		}{
			{name: "bad gateway problem json", status: http.StatusBadGateway, body: `{"title":"Error 502: Bad gateway","status":502}`},
			{name: "framework detail", status: http.StatusServiceUnavailable, body: `{"detail":"Service Unavailable"}`},
			{name: "rate limited", status: http.StatusTooManyRequests, body: `{"message":"API rate limit exceeded"}`},
			{name: "error object without jsonrpc", status: http.StatusInternalServerError, body: `{"error":{"code":-32603,"message":"boom"}}`},
			{name: "empty error object", status: http.StatusTooManyRequests, body: `{"jsonrpc":"2.0","error":{}}`},
			{name: "error without message", status: http.StatusBadGateway, body: `{"jsonrpc":"2.0","error":{"code":-32603}}`},
			{name: "differently cased error member", status: http.StatusInternalServerError, body: `{"jsonrpc":"2.0","Error":{"code":-32603,"message":"failure"}}`},
			{name: "differently cased jsonrpc member", status: http.StatusInternalServerError, body: `{"JSONRPC":"2.0","error":{"code":-32603,"message":"failure"}}`},
			{name: "differently cased code member", status: http.StatusInternalServerError, body: `{"jsonrpc":"2.0","error":{"Code":-32603,"message":"failure"}}`},
			{name: "null code and message", status: http.StatusInternalServerError, body: `{"jsonrpc":"2.0","error":{"code":null,"message":null}}`},
			{name: "string code", status: http.StatusInternalServerError, body: `{"jsonrpc":"2.0","error":{"code":"-32603","message":"failure"}}`},
			{name: "error cleared by differently cased member", status: http.StatusInternalServerError, body: `{"jsonrpc":"2.0","error":{"code":-32603,"message":"failure"},"Error":null}`},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tt.status)
					_, _ = w.Write([]byte(tt.body))
				}))
				defer server.Close()

				trans, err := NewStreamableHTTP(server.URL)
				require.NoError(t, err)

				resp, err := trans.SendRequest(t.Context(), JSONRPCRequest{
					JSONRPC: "2.0",
					ID:      mcp.NewRequestId(int64(1)),
					Method:  "tools/list",
				})
				require.Nil(t, resp)
				require.ErrorContains(t, err, fmt.Sprintf("request failed with status %d", tt.status))
			})
		}
	})

	t.Run("JSONRPCErrorBody", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"internal error"}}`))
		}))
		defer server.Close()

		trans, err := NewStreamableHTTP(server.URL)
		require.NoError(t, err)

		resp, err := trans.SendRequest(t.Context(), JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(1)),
			Method:  "tools/list",
		})
		require.NoError(t, err)
		require.NotNil(t, resp.Error)
		require.Equal(t, mcp.INTERNAL_ERROR, resp.Error.Code)
	})
}

// ---- continuous listening tests ----

// startMockStreamableWithGETSupport starts a test HTTP server that implements
// a minimal Streamable HTTP server for testing purposes with support for GET requests
// to test the continuous listening feature.
func startMockStreamableWithGETSupport(getSupport bool) (string, func(), chan bool, int) {
	var sessionID string
	var mu sync.Mutex
	disconnectCh := make(chan bool, 1)
	notificationCount := 0
	var notificationMu sync.Mutex

	sendNotification := func() {
		notificationMu.Lock()
		notificationCount++
		notificationMu.Unlock()
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Handle POST requests for initialization
		if r.Method == http.MethodPost {
			// Parse incoming JSON-RPC request
			var request map[string]any
			decoder := json.NewDecoder(r.Body)
			if err := decoder.Decode(&request); err != nil {
				http.Error(w, fmt.Sprintf("Invalid JSON: %v", err), http.StatusBadRequest)
				return
			}

			// Handle client JSON-RPC responses (e.g., ping replies)
			if request["jsonrpc"] == "2.0" && request["id"] != nil && request["method"] == nil {
				if _, hasResult := request["result"]; hasResult {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusAccepted)
					if err := json.NewEncoder(w).Encode(map[string]any{
						"jsonrpc": "2.0",
						"id":      request["id"],
						"result":  "response received",
					}); err != nil {
						http.Error(w, "Failed to encode response acknowledgment", http.StatusInternalServerError)
						return
					}
					return
				}
			}

			method := request["method"]
			if method == "initialize" {
				// Generate a new session ID
				mu.Lock()
				sessionID = fmt.Sprintf("test-session-%d", time.Now().UnixNano())
				mu.Unlock()
				w.Header().Set("Mcp-Session-Id", sessionID)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted)
				if err := json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      request["id"],
					"result":  "initialized",
				}); err != nil {
					http.Error(w, "Failed to encode response", http.StatusInternalServerError)
					return
				}
			}
			return
		}

		// Handle GET requests for continuous listening
		if r.Method == http.MethodGet {
			if !getSupport {
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
				return
			}

			// Check session ID
			if recvSessionID := r.Header.Get("Mcp-Session-Id"); recvSessionID != sessionID {
				http.Error(w, "Invalid session ID", http.StatusNotFound)
				return
			}

			// Setup SSE connection
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "Streaming not supported", http.StatusInternalServerError)
				return
			}

			// Send a notification
			notification := map[string]any{
				"jsonrpc": "2.0",
				"method":  "test/notification",
				"params":  map[string]any{"message": "Hello from server"},
			}
			notificationData, _ := json.Marshal(notification)
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", notificationData)
			flusher.Flush()
			sendNotification()

			// Keep the connection open or disconnect as requested
			select {
			case <-disconnectCh:
				// Force disconnect
				return
			case <-r.Context().Done():
				// Client disconnected
				return
			case <-time.After(50 * time.Millisecond):
				// Send another notification
				notification = map[string]any{
					"jsonrpc": "2.0",
					"method":  "test/notification",
					"params":  map[string]any{"message": "Second notification"},
				}
				notificationData, _ = json.Marshal(notification)
				fmt.Fprintf(w, "event: message\ndata: %s\n\n", notificationData)
				flusher.Flush()
				sendNotification()
			}

			// Keep the connection open, send periodic pings
			pingTicker := time.NewTicker(3 * time.Second)
			defer pingTicker.Stop()

			for {
				select {
				case <-disconnectCh:
					// Force disconnect
					return
				case <-r.Context().Done():
					// Client disconnected
					return
				case <-pingTicker.C:
					// Send ping message according to MCP specification
					pingMessage := map[string]any{
						"jsonrpc": "2.0",
						"id":      fmt.Sprintf("ping-%d", time.Now().UnixNano()),
						"method":  "ping",
					}
					pingData, _ := json.Marshal(pingMessage)
					fmt.Fprintf(w, "event: message\ndata: %s\n\n", pingData)
					flusher.Flush()
				}
			}
		} else {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
	})

	// Start test server
	testServer := httptest.NewServer(handler)

	notificationMu.Lock()
	defer notificationMu.Unlock()

	return testServer.URL, testServer.Close, disconnectCh, notificationCount
}

func TestContinuousListening(t *testing.T) {
	retryInterval = 10 * time.Millisecond
	// Start mock server with GET support
	url, closeServer, disconnectCh, _ := startMockStreamableWithGETSupport(true)

	// Create transport with continuous listening enabled
	trans, err := NewStreamableHTTP(url, WithContinuousListening())
	if err != nil {
		t.Fatal(err)
	}

	// Ensure transport is closed before server to avoid connection refused errors
	defer func() {
		trans.Close()
		closeServer()
	}()

	// Setup notification handler
	notificationReceived := make(chan struct{}, 10)
	trans.SetNotificationHandler(func(notification mcp.JSONRPCNotification) {
		notificationReceived <- struct{}{}
	})

	// Setup ping handler
	pingReceived := make(chan struct{}, 10)

	// Setup request handler for ping requests
	trans.SetRequestHandler(func(ctx context.Context, request JSONRPCRequest) (*JSONRPCResponse, error) {
		if request.Method == "ping" {
			pingReceived <- struct{}{}
			// Return proper ping response according to MCP specification
			return &JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      request.ID,
				Result:  json.RawMessage("{}"),
			}, nil
		}
		return nil, fmt.Errorf("unsupported request method: %s", request.Method)
	})

	// Start the transport - this will launch listenForever in a goroutine
	if err := trans.Start(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Initialize the transport first
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	initRequest := JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(0)),
		Method:  "initialize",
	}

	_, err = trans.SendRequest(ctx, initRequest)
	if err != nil {
		t.Fatal(err)
	}

	// Wait for notifications to be received
	notificationCount := 0
	for notificationCount < 2 {
		select {
		case <-notificationReceived:
			notificationCount++
		case <-time.After(3 * time.Second):
			t.Fatalf("Timed out waiting for notifications, received %d", notificationCount)
			return
		}
	}

	// Test server disconnect and reconnect
	disconnectCh <- true
	time.Sleep(50 * time.Millisecond) // Allow time for reconnection

	// Verify reconnect occurred by receiving more notifications
	reconnectNotificationCount := 0
	for reconnectNotificationCount < 2 {
		select {
		case <-notificationReceived:
			reconnectNotificationCount++
		case <-time.After(3 * time.Second):
			t.Fatalf("Timed out waiting for notifications after reconnect")
			return
		}
	}

	// Wait for at least one ping to be received (should happen within 3 seconds)
	select {
	case <-pingReceived:
		t.Log("Received ping message successfully")
		time.Sleep(10 * time.Millisecond) // Allow time for response
	case <-time.After(5 * time.Second):
		t.Errorf("Expected to receive ping message within 5 seconds, but didn't")
	}
}

func TestContinuousListeningMethodNotAllowed(t *testing.T) {
	// Start a server that doesn't support GET
	url, closeServer, _, _ := startMockStreamableWithGETSupport(false)

	// Setup logger to capture log messages
	logChan := make(chan string, 10)
	testLogger := newTestLogger(logChan)

	// Create transport with continuous listening enabled and custom logger
	trans, err := NewStreamableHTTP(url, WithContinuousListening(), WithLogger(testLogger))
	if err != nil {
		t.Fatal(err)
	}

	// Ensure transport is closed before server to avoid connection refused errors
	defer func() {
		trans.Close()
		closeServer()
	}()

	// Initialize the transport first
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// Start the transport
	if err := trans.Start(t.Context()); err != nil {
		t.Fatal(err)
	}

	initRequest := JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(0)),
		Method:  "initialize",
	}

	_, err = trans.SendRequest(ctx, initRequest)
	if err != nil {
		t.Fatal(err)
	}

	// Wait for the error log message that server doesn't support listening
	select {
	case logMsg := <-logChan:
		if !strings.Contains(logMsg, "server does not support listening") {
			t.Errorf("Expected error log about server not supporting listening, got: %s", logMsg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Timeout waiting for log message")
	}
}

// TestContinuousListeningContentTypeWithCharset verifies that the GET
// listening stream accepts a Content-Type carrying media-type parameters
// (e.g. "text/event-stream; charset=utf-8"). Servers built on frameworks
// that append a charset to text/* responses (such as the Python MCP SDK,
// via Starlette) send exactly this header, and the stream must still be
// treated as SSE rather than rejected as an unexpected content type.
func TestContinuousListeningContentTypeWithCharset(t *testing.T) {
	origRetryInterval := retryInterval
	retryInterval = 10 * time.Millisecond
	defer func() { retryInterval = origRetryInterval }()

	var mu sync.Mutex
	var sessionID string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			var request map[string]any
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, fmt.Sprintf("Invalid JSON: %v", err), http.StatusBadRequest)
				return
			}
			mu.Lock()
			sessionID = "charset-test-session"
			mu.Unlock()
			w.Header().Set("Mcp-Session-Id", sessionID)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			if err := json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      request["id"],
				"result":  "initialized",
			}); err != nil {
				http.Error(w, "Failed to encode response", http.StatusInternalServerError)
			}
		case http.MethodGet:
			mu.Lock()
			expected := sessionID
			mu.Unlock()
			if recvSessionID := r.Header.Get("Mcp-Session-Id"); recvSessionID != expected {
				http.Error(w, "Invalid session ID", http.StatusNotFound)
				return
			}
			// Include a charset parameter, as Starlette-based servers do.
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			flusher, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "Streaming not supported", http.StatusInternalServerError)
				return
			}
			notification := map[string]any{
				"jsonrpc": "2.0",
				"method":  "test/notification",
				"params":  map[string]any{"message": "Hello from server"},
			}
			notificationData, _ := json.Marshal(notification)
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", notificationData)
			flusher.Flush()
			<-r.Context().Done()
		}
	}))

	trans, err := NewStreamableHTTP(server.URL, WithContinuousListening())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		trans.Close()
		server.Close()
	}()

	notificationReceived := make(chan struct{}, 1)
	trans.SetNotificationHandler(func(notification mcp.JSONRPCNotification) {
		select {
		case notificationReceived <- struct{}{}:
		default:
		}
	})

	if err := trans.Start(t.Context()); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	initRequest := JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(0)),
		Method:  "initialize",
	}
	if _, err := trans.SendRequest(ctx, initRequest); err != nil {
		t.Fatal(err)
	}

	// The notification only arrives if the GET stream was accepted despite
	// the charset parameter in the Content-Type header.
	select {
	case <-notificationReceived:
	case <-time.After(3 * time.Second):
		t.Fatal("Timed out waiting for notification: GET stream with " +
			"\"text/event-stream; charset=utf-8\" was not accepted")
	}
}

func TestContinuousListeningSessionTerminated(t *testing.T) {
	// Use a short retry interval so we can verify no retries happen quickly.
	origRetryInterval := retryInterval
	retryInterval = 20 * time.Millisecond
	t.Cleanup(func() { retryInterval = origRetryInterval })

	// Start a server that returns 200 on POST (initialize) but 404 on GET,
	// which the listener takes as a server that doesn't offer the stream.
	sessionID := "test-session-123"
	var getCalls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			// Handle initialize
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(HeaderKeySessionID, sessionID)
			resp := JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      mcp.NewRequestId(int64(0)),
				Result:  json.RawMessage(`{"protocolVersion":"2025-03-26","capabilities":{},"serverInfo":{"name":"test"}}`),
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		if r.Method == http.MethodGet {
			getCalls.Add(1)
			// Simulate session terminated: server restarted, session gone
			w.WriteHeader(http.StatusNotFound)
			return
		}
	}))
	defer server.Close()

	// Setup logger to capture log messages
	logChan := make(chan string, 10)
	testLogger := newTestLogger(logChan)

	// Create transport with continuous listening enabled
	trans, err := NewStreamableHTTP(server.URL, WithContinuousListening(), WithLogger(testLogger))
	if err != nil {
		t.Fatal(err)
	}
	defer trans.Close()

	// Start the transport
	if err := trans.Start(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Initialize
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	initRequest := JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(0)),
		Method:  "initialize",
	}
	_, err = trans.SendRequest(ctx, initRequest)
	if err != nil {
		t.Fatal(err)
	}

	// Wait for the error log message that session was terminated.
	select {
	case logMsg := <-logChan:
		if !strings.Contains(logMsg, "session terminated") {
			t.Errorf("Expected error log about session terminated, got: %s", logMsg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Timeout waiting for session terminated log; listenForever did not stop retrying")
	}

	// Verify no further retries: wait several retry intervals and check GET count.
	time.Sleep(5 * retryInterval)
	calls := getCalls.Load()
	if calls != 1 {
		t.Errorf("Expected exactly 1 GET attempt, got %d (listener retried after session termination)", calls)
	}
}

// channelHandler is a slog.Handler that forwards every ERROR record's
// message into a channel so tests can assert on emitted errors without
// scraping stderr.
type channelHandler struct {
	logChan chan string
}

func (h *channelHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelError
}

func (h *channelHandler) Handle(_ context.Context, r slog.Record) error {
	h.logChan <- r.Message
	return nil
}

func (h *channelHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *channelHandler) WithGroup(_ string) slog.Handler      { return h }

// newTestLogger returns a *slog.Logger that pushes error messages onto the
// given channel; matches the old testLogger semantics.
func newTestLogger(logChan chan string) *slog.Logger {
	return slog.New(&channelHandler{logChan: logChan})
}

func TestStreamableHTTP_Unauthorized_StaticToken(t *testing.T) {
	// Create a test server that always returns 401
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("Unauthorized"))
	}))
	defer server.Close()

	// Create StreamableHTTP with static headers (no OAuth)
	transport, err := NewStreamableHTTP(server.URL, WithHTTPHeaders(map[string]string{
		"Authorization": "Bearer static-token",
	}))
	if err != nil {
		t.Fatalf("Failed to create StreamableHTTP: %v", err)
	}

	// Verify OAuth is not enabled
	if transport.IsOAuthEnabled() {
		t.Errorf("Expected IsOAuthEnabled() to return false")
	}

	// Send a request
	_, err = transport.SendRequest(t.Context(), JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(1),
		Method:  "test",
	})

	// Verify the error is ErrUnauthorized
	if err == nil {
		t.Fatalf("Expected error, got nil")
	}

	if !errors.Is(err, ErrAuthorizationRequired) {
		t.Fatalf("Expected ErrAuthorizationRequired, got %T: %v", err, err)
	}

	// Verify error message
	if !strings.Contains(err.Error(), "authorization required") {
		t.Errorf("Expected error message to contain 'authorization required', got: %v", err)
	}
}

func TestStreamableHTTP_SendNotification_Unauthorized_StaticToken(t *testing.T) {
	// Create a test server that always returns 401
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("Unauthorized"))
	}))
	defer server.Close()

	// Create StreamableHTTP with static headers (no OAuth)
	transport, err := NewStreamableHTTP(server.URL, WithHTTPHeaders(map[string]string{
		"Authorization": "Bearer static-token",
	}))
	if err != nil {
		t.Fatalf("Failed to create StreamableHTTP: %v", err)
	}

	// Start the transport (needed for session initialization)
	if err := transport.Start(t.Context()); err != nil {
		t.Fatalf("Failed to start transport: %v", err)
	}

	// Send a notification
	err = transport.SendNotification(t.Context(), mcp.JSONRPCNotification{
		JSONRPC: "2.0",
		Notification: mcp.Notification{
			Method: "test/notification",
		},
	})

	// Verify the error is ErrUnauthorized
	if err == nil {
		t.Fatalf("Expected error, got nil")
	}

	if !errors.Is(err, ErrAuthorizationRequired) {
		t.Fatalf("Expected ErrAuthorizationRequired, got %T: %v", err, err)
	}
}

// TestStreamableHTTP_SendNotification_Accepts204NoContent verifies that SendNotification
// treats HTTP 204 No Content as a success response per RFC 7231.
// See: https://github.com/mark3labs/mcp-go/issues/700
func TestStreamableHTTP_SendNotification_Accepts204NoContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	transport, err := NewStreamableHTTP(server.URL)
	if err != nil {
		t.Fatalf("Failed to create StreamableHTTP: %v", err)
	}

	if err := transport.Start(t.Context()); err != nil {
		t.Fatalf("Failed to start transport: %v", err)
	}

	err = transport.SendNotification(t.Context(), mcp.JSONRPCNotification{
		JSONRPC: "2.0",
		Notification: mcp.Notification{
			Method: "notifications/initialized",
		},
	})

	if err != nil {
		t.Fatalf("SendNotification should accept 204 No Content, got error: %v", err)
	}
}

// TestStreamableHTTPHostOverride tests Host header override for StreamableHTTP transport
func TestStreamableHTTPHostOverride(t *testing.T) {
	// Create a test server that captures the Host header
	var capturedHost string
	var mu sync.Mutex

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		capturedHost = r.Host
		mu.Unlock()

		// Handle initialize request for StreamableHTTP
		if r.Method == http.MethodPost {
			var request JSONRPCRequest
			decoder := json.NewDecoder(r.Body)
			if err := decoder.Decode(&request); err != nil {
				http.Error(w, fmt.Sprintf("Invalid JSON: %v", err), http.StatusBadRequest)
				return
			}

			switch request.Method {
			case "initialize":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted)
				if err := json.NewEncoder(w).Encode(JSONRPCResponse{
					JSONRPC: request.JSONRPC,
					ID:      request.ID,
					Result:  json.RawMessage(`"initialized"`),
				}); err != nil {
					http.Error(w, "Failed to encode response", http.StatusInternalServerError)
					return
				}
				return
			case "test":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				if err := json.NewEncoder(w).Encode(JSONRPCResponse{
					JSONRPC: request.JSONRPC,
					ID:      request.ID,
					Result:  json.RawMessage(`"test"`),
				}); err != nil {
					http.Error(w, "Failed to encode response", http.StatusInternalServerError)
					return
				}
				return
			}
		}

		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	})

	testServer := httptest.NewServer(handler)
	defer testServer.Close()

	// Parse test server URL to get the actual host
	serverURL, _ := url.Parse(testServer.URL)
	actualHost := serverURL.Host

	t.Run("Default Host (no override)", func(t *testing.T) {
		capturedHost = ""
		trans, err := NewStreamableHTTP(testServer.URL)
		require.NoError(t, err)
		defer trans.Close()

		ctx := t.Context()
		err = trans.Start(ctx)
		require.NoError(t, err)

		// Send a request to trigger Host header capture
		request := JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(1)),
			Method:  "test",
		}

		_, err = trans.SendRequest(ctx, request)
		require.NoError(t, err)

		// Host should match the actual server host
		mu.Lock()
		require.Equal(t, actualHost, capturedHost)
		mu.Unlock()
	})

	t.Run("Custom Host override", func(t *testing.T) {
		capturedHost = ""
		customHost := "api.example.com"

		trans, err := NewStreamableHTTP(testServer.URL, WithStreamableHTTPHost(customHost))
		require.NoError(t, err)
		defer trans.Close()

		ctx := t.Context()
		err = trans.Start(ctx)
		require.NoError(t, err)

		// Send a request to trigger Host header capture
		request := JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(2)),
			Method:  "test",
		}

		_, err = trans.SendRequest(ctx, request)
		require.NoError(t, err)

		// Host should be the custom host, not the actual server host
		mu.Lock()
		require.Equal(t, customHost, capturedHost)
		require.NotEqual(t, actualHost, capturedHost)
		mu.Unlock()
	})

	t.Run("Custom Host with port", func(t *testing.T) {
		capturedHost = ""
		customHost := "backend.internal.com:8443"

		trans, err := NewStreamableHTTP(testServer.URL, WithStreamableHTTPHost(customHost))
		require.NoError(t, err)
		defer trans.Close()

		ctx := t.Context()
		err = trans.Start(ctx)
		require.NoError(t, err)

		// Send a request to trigger Host header capture
		request := JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(3)),
			Method:  "test",
		}

		_, err = trans.SendRequest(ctx, request)
		require.NoError(t, err)

		// Host should be the custom host with port
		mu.Lock()
		require.Equal(t, customHost, capturedHost)
		mu.Unlock()
	})
}

// startMockStatelessSSEServer starts a server that mimics a stateless MCP server
// (e.g. Python FastMCP with stateless_http=True) which responds to POST requests with text/event-stream SSE containing
// a single event, but keeps the HTTP stream open (no EOF). GET requests return 200
// with an SSE stream that never sends any data, simulating the listenForever hang.
func startMockStatelessSSEServer() (string, func()) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			// Stateless server: accept GET SSE but never send data (stream hangs)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			// Block until client disconnects
			<-r.Context().Done()
			return
		}

		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "Invalid JSON", http.StatusBadRequest)
			return
		}

		method, _ := request["method"].(string)

		if method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}

		// Respond with SSE (text/event-stream), send the event, but keep stream open.
		// This simulates servers that use stateless_http=True without json_response=True.
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "Streaming not supported", http.StatusInternalServerError)
			return
		}

		var response map[string]any
		if method == "initialize" {
			response = map[string]any{
				"jsonrpc": "2.0",
				"id":      request["id"],
				"result": map[string]any{
					"protocolVersion": "2025-03-26",
					"capabilities":    map[string]any{},
					"serverInfo":      map[string]any{"name": "test-stateless", "version": "1.0"},
				},
			}
		} else {
			response = map[string]any{
				"jsonrpc": "2.0",
				"id":      request["id"],
				"result":  map[string]any{"data": "ok"},
			}
		}

		responseData, _ := json.Marshal(response)
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", responseData)
		flusher.Flush()

		// Keep the stream open — do NOT return. This is the key behavior that
		// causes hangs if readSSE is not context-aware, because ReadString('\n')
		// blocks indefinitely waiting for more data that never arrives.
		<-r.Context().Done()
	})

	testServer := httptest.NewServer(handler)
	return testServer.URL, testServer.Close
}

// TestReadSSEContextCancellation verifies that readSSE exits promptly when the
// context is cancelled, even if the underlying reader is blocked on I/O.
// This is a regression test for the hang caused by blocking ReadString calls
// that ignored context cancellation.
func TestReadSSEContextCancellation(t *testing.T) {
	// Create a pipe where the writer never writes (simulates idle SSE stream)
	pr, pw := io.Pipe()
	defer pw.Close()

	ctx, cancel := context.WithCancel(t.Context())
	c := &StreamableHTTP{}

	handlerCalled := make(chan struct{}, 1)
	done := make(chan error, 1)

	go func() {
		done <- c.readSSE(ctx, pr, func(event, data string) {
			handlerCalled <- struct{}{}
		})
	}()

	// readSSE should be blocked on ReadString — cancel the context
	time.Sleep(50 * time.Millisecond)
	cancel()

	// readSSE must exit within 1 second after cancellation
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("readSSE did not exit within 2 seconds after context cancellation — blocking I/O is not interrupted")
	}

	select {
	case <-handlerCalled:
		t.Fatal("handler should not have been called on an idle stream")
	default:
	}
}

// TestSendRequestSSEStreamStaysOpen verifies that SendRequest returns the response
// promptly even when the server sends an SSE response and keeps the HTTP stream open.
// This reproduces the exact hang seen with stateless MCP servers (e.g. Python FastMCP) that
// respond with text/event-stream but never close the connection.
func TestSendRequestSSEStreamStaysOpen(t *testing.T) {
	serverURL, closeServer := startMockStatelessSSEServer()
	defer closeServer()

	trans, err := NewStreamableHTTP(serverURL)
	require.NoError(t, err)
	defer trans.Close()

	err = trans.Start(t.Context())
	require.NoError(t, err)

	// Initialize — server responds with SSE event but keeps stream open
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	initReq := JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(1)),
		Method:  "initialize",
	}

	resp, err := trans.SendRequest(ctx, initReq)
	require.NoError(t, err, "Initialize should not hang even though SSE stream stays open")
	require.NotNil(t, resp)

	// Send a second request (simulates ListTools after Initialize) — this is the
	// request that hangs in production because readSSE from the first request's
	// goroutine or the listenForever GET SSE interferes.
	echoReq := JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(2)),
		Method:  "tools/list",
	}

	resp2, err := trans.SendRequest(ctx, echoReq)
	require.NoError(t, err, "Second request should not hang even though SSE streams stay open")
	require.NotNil(t, resp2)
}

// TestContinuousListeningGoroutineExitsOnContextCancel verifies that the goroutine
// spawned by WithContinuousListening exits when the context passed to Start() is
// cancelled, even if Initialize never succeeds.
func TestContinuousListeningGoroutineExitsOnContextCancel(t *testing.T) {
	origRetryInterval := retryInterval
	retryInterval = 10 * time.Millisecond
	t.Cleanup(func() { retryInterval = origRetryInterval })

	// Server that always rejects requests, so Initialize never succeeds.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"jsonrpc":"2.0","id":"1","error":{"code":-32600,"message":"Bad Request"}}`, http.StatusBadRequest)
	}))
	defer srv.Close()

	const cycles = 5
	before := runtime.NumGoroutine()

	for range cycles {
		trans, err := NewStreamableHTTP(srv.URL, WithContinuousListening())
		require.NoError(t, err)

		startCtx, cancel := context.WithCancel(t.Context())

		err = trans.Start(startCtx)
		require.NoError(t, err)

		// Attempt Initialize — it will fail because the server returns 400.
		initReq := JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(1)),
			Method:  "initialize",
		}
		_, err = trans.SendRequest(startCtx, initReq)
		require.Error(t, err)

		// Cancel the context. This should be sufficient to release the goroutine
		// spawned in Start(), without requiring an explicit Close() call.
		cancel()
	}

	// Poll until goroutines settle, to avoid a flaky single-snapshot check.
	allowed := 1
	require.Eventually(t, func() bool {
		runtime.Gosched()
		return runtime.NumGoroutine()-before <= allowed
	}, 5*time.Second, 50*time.Millisecond, "goroutines leaked beyond allowed=%d (ran %d cycles)", allowed, cycles)
}

// TestSendRequestSSEStreamStaysOpenWithContinuousListening is the same as above but
// with WithContinuousListening enabled — the GET SSE connection hangs forever on
// a stateless server, and we verify it doesn't block POST requests.
func TestSendRequestSSEStreamStaysOpenWithContinuousListening(t *testing.T) {
	retryInterval = 10 * time.Millisecond
	serverURL, closeServer := startMockStatelessSSEServer()
	defer closeServer()

	trans, err := NewStreamableHTTP(serverURL, WithContinuousListening())
	require.NoError(t, err)
	defer trans.Close()

	err = trans.Start(t.Context())
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// Initialize — triggers listenForever goroutine which opens a GET SSE
	// that hangs forever against the stateless server
	initReq := JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(1)),
		Method:  "initialize",
	}

	resp, err := trans.SendRequest(ctx, initReq)
	require.NoError(t, err, "Initialize should succeed despite stateless SSE server")
	require.NotNil(t, resp)

	// Give listenForever time to start the GET SSE connection
	time.Sleep(100 * time.Millisecond)

	// Send tools/list — must not hang even though GET SSE stream is blocking
	listReq := JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(2)),
		Method:  "tools/list",
	}

	resp2, err := trans.SendRequest(ctx, listReq)
	require.NoError(t, err, "tools/list should not hang even with continuous listening against stateless server")
	require.NotNil(t, resp2)
}

func TestNextReconnectDelay(t *testing.T) {
	const maxDuration = time.Duration(1<<63 - 1)
	tests := []struct {
		name      string
		current   time.Duration
		baseDelay time.Duration
		maxDelay  time.Duration
		expected  time.Duration
	}{
		{
			name:      "backoff disabled keeps base delay",
			current:   retryInterval,
			baseDelay: retryInterval,
			maxDelay:  0,
			expected:  retryInterval,
		},
		{
			name:      "delay doubles",
			current:   time.Second,
			baseDelay: time.Second,
			maxDelay:  30 * time.Second,
			expected:  2 * time.Second,
		},
		{
			name:      "delay capped at max",
			current:   20 * time.Second,
			baseDelay: time.Second,
			maxDelay:  30 * time.Second,
			expected:  30 * time.Second,
		},
		{
			name:      "delay stays at max",
			current:   30 * time.Second,
			baseDelay: time.Second,
			maxDelay:  30 * time.Second,
			expected:  30 * time.Second,
		},
		{
			name:      "negative maximum keeps base delay",
			current:   maxDuration,
			baseDelay: time.Second,
			maxDelay:  -time.Second,
			expected:  time.Second,
		},
		{
			name:      "disabled backoff ignores overflowing current",
			current:   maxDuration,
			baseDelay: time.Second,
			maxDelay:  0,
			expected:  time.Second,
		},
		{
			name:      "maximum duration saturates",
			current:   maxDuration,
			baseDelay: time.Second,
			maxDelay:  maxDuration,
			expected:  maxDuration,
		},
		{
			name:      "just below half of maximum doubles",
			current:   maxDuration/2 - 1,
			baseDelay: time.Second,
			maxDelay:  maxDuration,
			expected:  maxDuration - 3,
		},
		{
			name:      "half of odd maximum doubles",
			current:   maxDuration / 2,
			baseDelay: time.Second,
			maxDelay:  maxDuration,
			expected:  maxDuration - 1,
		},
		{
			name:      "just above half of maximum saturates",
			current:   maxDuration/2 + 1,
			baseDelay: time.Second,
			maxDelay:  maxDuration,
			expected:  maxDuration,
		},
		{
			name:      "overflowing current saturates at smaller maximum",
			current:   maxDuration,
			baseDelay: time.Second,
			maxDelay:  30 * time.Second,
			expected:  30 * time.Second,
		},
		{
			name:      "half of even maximum reaches cap",
			current:   5 * time.Nanosecond,
			baseDelay: time.Second,
			maxDelay:  10 * time.Nanosecond,
			expected:  10 * time.Nanosecond,
		},
		{
			name:      "above half of odd maximum saturates",
			current:   5 * time.Nanosecond,
			baseDelay: time.Second,
			maxDelay:  9 * time.Nanosecond,
			expected:  9 * time.Nanosecond,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.expected, nextReconnectDelay(tt.current, tt.baseDelay, tt.maxDelay))
		})
	}
}

// TestWithHTTPTimeoutOption checks that the timeout applies to a custom client
// in either option order and that the caller's client stays as it is.
func TestWithHTTPTimeoutOption(t *testing.T) {
	const timeout = 50 * time.Millisecond

	tests := []struct {
		name       string
		options    func(custom *http.Client) []StreamableHTTPCOption
		wantCustom bool
	}{
		{name: "default client", options: func(*http.Client) []StreamableHTTPCOption {
			return []StreamableHTTPCOption{WithHTTPTimeout(timeout)}
		}},
		{name: "before the custom client", wantCustom: true, options: func(custom *http.Client) []StreamableHTTPCOption {
			return []StreamableHTTPCOption{WithHTTPTimeout(timeout), WithHTTPBasicClient(custom)}
		}},
		{name: "after the custom client", wantCustom: true, options: func(custom *http.Client) []StreamableHTTPCOption {
			return []StreamableHTTPCOption{WithHTTPBasicClient(custom), WithHTTPTimeout(timeout)}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A server that does not answer until the test is over.
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				<-release
			}))
			t.Cleanup(server.Close)
			t.Cleanup(func() { close(release) })

			var customUsed atomic.Bool
			custom := &http.Client{
				Timeout: 5 * time.Second,
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					customUsed.Store(true)
					return http.DefaultTransport.RoundTrip(req)
				}),
			}
			trans, err := NewStreamableHTTP(server.URL, tt.options(custom)...)
			require.NoError(t, err)
			t.Cleanup(func() { _ = trans.Close() })

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			start := time.Now()
			_, err = trans.SendRequest(ctx, redirectTestRequest())
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Less(t, time.Since(start), 2*time.Second)
			require.Equal(t, tt.wantCustom, customUsed.Load())
			require.Equal(t, 5*time.Second, custom.Timeout, "the caller's client must not change")
		})
	}
}

// TestWithHTTPTimeoutOptionTakesPrecedence checks that no timeout and a longer
// timeout replace the custom client's own.
func TestWithHTTPTimeoutOptionTakesPrecedence(t *testing.T) {
	custom := &http.Client{Timeout: time.Second}
	for _, timeout := range []time.Duration{0, time.Minute} {
		trans, err := NewStreamableHTTP("http://example.com/mcp",
			WithHTTPTimeout(timeout),
			WithHTTPBasicClient(custom),
		)
		require.NoError(t, err)
		require.Equal(t, timeout, trans.httpClient.Timeout)
	}
}

func TestWithContinuousListeningBackoffOption(t *testing.T) {
	trans, err := NewStreamableHTTP("http://example.com/mcp",
		WithContinuousListening(),
		WithContinuousListeningBackoff(2*time.Second, time.Minute),
	)
	require.NoError(t, err)
	require.Equal(t, 2*time.Second, trans.reconnectInitialDelay)
	require.Equal(t, time.Minute, trans.reconnectMaxDelay)
}

func TestContinuousListeningBackoffIncreasesRetryDelay(t *testing.T) {
	var mu sync.Mutex
	var getTimes []time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(HeaderKeySessionID, "test-session-backoff")
			resp := JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      mcp.NewRequestId(int64(0)),
				Result:  json.RawMessage(`{"protocolVersion":"2025-03-26","capabilities":{},"serverInfo":{"name":"test"}}`),
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		mu.Lock()
		getTimes = append(getTimes, time.Now())
		count := len(getTimes)
		mu.Unlock()
		if count <= 4 {
			// Fail the first four GET attempts so the listener backs off.
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	defer server.Close()

	trans, err := NewStreamableHTTP(server.URL,
		WithContinuousListening(),
		WithContinuousListeningBackoff(40*time.Millisecond, 320*time.Millisecond),
		WithHTTPLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	require.NoError(t, err)
	defer trans.Close()

	require.NoError(t, trans.Start(t.Context()))

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = trans.SendRequest(ctx, JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(0)),
		Method:  "initialize",
	})
	require.NoError(t, err)

	// Wait for five GET attempts (four failures with growing delays).
	var times []time.Time
	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		n := len(getTimes)
		times = append([]time.Time(nil), getTimes...)
		mu.Unlock()
		if n >= 5 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for GET attempts, got %d", n)
		}
		time.Sleep(5 * time.Millisecond)
	}

	interval := func(i, j int) time.Duration { return times[j].Sub(times[i]) }
	// Expected delays between attempts: 40ms, 80ms, 160ms, 320ms.
	// Assert lower bounds slightly below the expected values to tolerate
	// timer granularity, and require the delay to actually grow.
	require.GreaterOrEqual(t, interval(0, 1), 30*time.Millisecond)
	require.GreaterOrEqual(t, interval(1, 2), 60*time.Millisecond)
	require.GreaterOrEqual(t, interval(2, 3), 120*time.Millisecond)
	require.GreaterOrEqual(t, interval(3, 4), 240*time.Millisecond)
	require.Greater(t, interval(2, 3), interval(0, 1))
}

func TestContinuousListeningCleanStreamEndDoesNotAdvanceBackoff(t *testing.T) {
	var mu sync.Mutex
	var getTimes []time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(HeaderKeySessionID, "test-session-clean-eof")
			resp := JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      mcp.NewRequestId(int64(0)),
				Result:  json.RawMessage(`{"protocolVersion":"2025-03-26","capabilities":{},"serverInfo":{"name":"test"}}`),
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		mu.Lock()
		getTimes = append(getTimes, time.Now())
		count := len(getTimes)
		mu.Unlock()
		// Disable keep-alive so the Go transport never silently retries a GET
		// on a race-closed pooled connection, which would skew timing below.
		w.Header().Set("Connection", "close")
		switch count {
		case 1:
			// End the SSE stream cleanly right away (server closes the connection).
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		case 2, 3:
			// Fail the next attempts so the listener backs off from baseDelay again.
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()

	trans, err := NewStreamableHTTP(server.URL,
		WithContinuousListening(),
		WithContinuousListeningBackoff(40*time.Millisecond, 320*time.Millisecond),
		WithHTTPLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	require.NoError(t, err)
	defer trans.Close()

	require.NoError(t, trans.Start(t.Context()))

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = trans.SendRequest(ctx, JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(0)),
		Method:  "initialize",
	})
	require.NoError(t, err)

	// Wait for four GET attempts: clean EOF, two failures, then stop.
	var times []time.Time
	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		n := len(getTimes)
		times = append([]time.Time(nil), getTimes...)
		mu.Unlock()
		if n >= 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for GET attempts, got %d", n)
		}
		time.Sleep(5 * time.Millisecond)
	}

	interval := func(i, j int) time.Duration { return times[j].Sub(times[i]) }
	// A clean EOF is a success: the listener reconnects after baseDelay (40ms).
	require.GreaterOrEqual(t, interval(0, 1), 30*time.Millisecond)
	require.Less(t, interval(0, 1), 75*time.Millisecond)
	// The first failure after a success also waits baseDelay (the delay is
	// advanced only after the wait), then the backoff grows from baseDelay:
	// the second failure waits 80ms.
	require.GreaterOrEqual(t, interval(1, 2), 30*time.Millisecond)
	require.Less(t, interval(1, 2), 75*time.Millisecond)
	require.GreaterOrEqual(t, interval(2, 3), 60*time.Millisecond)
	require.Greater(t, interval(2, 3), interval(1, 2))
}

func TestStreamableHTTP_SendRequestDoesNotMutateCallerHeader(t *testing.T) {
	url, closeF := startMockStreamableHTTPServer()
	defer closeF()

	trans, err := NewStreamableHTTP(url, WithHTTPHeaders(map[string]string{
		"Authorization": "Bearer secret",
	}))
	require.NoError(t, err)
	defer trans.Close()

	shared := http.Header{"X-Tenant": []string{"acme"}}

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			resp, err := trans.SendRequest(t.Context(), JSONRPCRequest{
				JSONRPC: "2.0",
				ID:      mcp.NewRequestId(int64(i)),
				Method:  "debug/echo_header",
				Header:  shared,
			})
			if assert.NoError(t, err) {
				assert.Contains(t, string(resp.Result), "acme")
			}
		})
	}
	wg.Wait()

	require.Equal(t, http.Header{"X-Tenant": []string{"acme"}}, shared)
}

func TestStreamableHTTP_PreservesSSEReadErrors(t *testing.T) {
	readErr := errors.New("broken SSE stream")
	for _, resumed := range []bool{false, true} {
		t.Run(fmt.Sprintf("resumed=%t", resumed), func(t *testing.T) {
			gets := 0
			trans, err := NewStreamableHTTP("http://example.com/mcp", WithHTTPBasicClient(&http.Client{
				Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
					gets++
					assert.Equal(t, http.MethodGet, request.Method)
					assert.Equal(t, "1", request.Header.Get("Last-Event-ID"))
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body:       io.NopCloser(iotest.ErrReader(readErr)),
					}, nil
				}),
			}), WithHTTPLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
			require.NoError(t, err)
			trans.SetProtocolVersion(mcp.ProtocolVersion20251125)

			reader := iotest.ErrReader(readErr)
			if resumed {
				reader = strings.NewReader("id: 1\nretry: 0\n\n")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			requestID := mcp.NewRequestId(int64(1))
			_, err = trans.handleSSEResponse(ctx, ctx, io.NopCloser(reader), &requestID, &sseCursor{})
			require.ErrorIs(t, err, readErr)
			if resumed {
				assert.Equal(t, 1, gets)
			} else {
				assert.Zero(t, gets)
			}
		})
	}
}

// TestReadSSEEventTypeResetsAfterDatalessEvent verifies a stale event type
// does not leak into the next event when the previous event carried no data.
func TestReadSSEEventTypeResetsAfterDatalessEvent(t *testing.T) {
	c := &StreamableHTTP{}
	var events []string
	body := "event: ping\n\n" +
		"data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n\n"
	err := c.readSSE(t.Context(), io.NopCloser(strings.NewReader(body)), func(event, data string) {
		events = append(events, event)
	})
	require.NoError(t, err)
	require.Equal(t, []string{"message"}, events)
}

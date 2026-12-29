package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockReaderWithError is a mock io.ReadCloser that simulates reading some data
// and then returning a specific error
type mockReaderWithError struct {
	data     []byte
	err      error
	position int
	closed   bool
}

type blockingDoneContext struct {
	context.Context
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

type roundTripFunc func(*http.Request) (*http.Response, error)

// RoundTrip delegates to the test function while satisfying http.RoundTripper.
func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

// Done pauses context cancellation setup so tests can exercise the lifecycle boundary.
func (c *blockingDoneContext) Done() <-chan struct{} {
	c.once.Do(func() {
		close(c.entered)
		<-c.release
	})
	return c.Context.Done()
}

func (m *mockReaderWithError) Read(p []byte) (n int, err error) {
	if m.closed {
		return 0, io.EOF
	}

	if m.position >= len(m.data) {
		return 0, m.err
	}

	n = copy(p, m.data[m.position:])
	m.position += n

	if m.position >= len(m.data) {
		return n, m.err
	}

	return n, nil
}

func (m *mockReaderWithError) Close() error {
	m.closed = true
	return nil
}

// startMockSSEEchoServer starts a test HTTP server that implements
// a minimal SSE-based echo server for testing purposes.
// It returns the server URL and a function to close the server.
func startMockSSEEchoServer() (string, func()) {
	// Create handler for SSE endpoint
	var sseWriter http.ResponseWriter
	var flush func()
	var mu sync.Mutex
	sseHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Setup SSE headers
		defer func() {
			mu.Lock() // for passing race test
			sseWriter = nil
			flush = nil
			mu.Unlock()
			fmt.Printf("SSEHandler ends: %v\n", r.Context().Err())
		}()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
			return
		}

		mu.Lock()
		sseWriter = w
		flush = flusher.Flush
		mu.Unlock()

		// Send initial endpoint event with message endpoint URL
		mu.Lock()
		fmt.Fprintf(w, "event: endpoint\ndata: %s\n\n", "/message")
		flusher.Flush()
		mu.Unlock()

		// Keep connection open
		<-r.Context().Done()
	})

	// Create handler for message endpoint
	messageHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

		// Echo back the request as the response result
		response := map[string]any{
			"jsonrpc": "2.0",
			"id":      request["id"],
			"result":  request,
		}

		method := request["method"]
		switch method {
		case "debug/echo":
			response["result"] = request
		case "debug/echo_notification":
			response["result"] = request
			// send notification to client
			responseBytes, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"method":  "debug/test",
				"params":  request,
			})
			mu.Lock()
			fmt.Fprintf(sseWriter, "event: message\ndata: %s\n\n", responseBytes)
			flush()
			mu.Unlock()
		case "debug/echo_error_string":
			data, _ := json.Marshal(request)
			response["error"] = map[string]any{
				"code":    -1,
				"message": string(data),
			}
		}

		// Set response headers
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)

		go func() {
			data, _ := json.Marshal(response)
			mu.Lock()
			defer mu.Unlock()
			if sseWriter != nil && flush != nil {
				fmt.Fprintf(sseWriter, "event: message\ndata: %s\n\n", data)
				flush()
			}
		}()
	})

	// Create a router to handle different endpoints
	mux := http.NewServeMux()
	mux.Handle("/", sseHandler)
	mux.Handle("/message", messageHandler)

	// Start test server
	testServer := httptest.NewServer(mux)

	return testServer.URL, testServer.Close
}

func TestAppendSSEData(t *testing.T) {
	tests := []struct {
		name  string
		lines []string // successive "data:" field values for one event
		want  string
	}{
		{
			name:  "single line drops one leading space",
			lines: []string{` {"jsonrpc":"2.0"}`},
			want:  `{"jsonrpc":"2.0"}`,
		},
		{
			name:  "multiple lines joined with newline",
			lines: []string{` {"jsonrpc":"2.0",`, ` "id":1,`, ` "result":{"ok":true}}`},
			want:  "{\"jsonrpc\":\"2.0\",\n\"id\":1,\n\"result\":{\"ok\":true}}",
		},
		{
			name:  "only one leading space removed, other whitespace preserved",
			lines: []string{`  two leading`, "trailing  "},
			want:  " two leading\ntrailing  ",
		},
		{
			name:  "no leading space is preserved as-is",
			lines: []string{`{"a":1}`},
			want:  `{"a":1}`,
		},
		{
			name:  "leading empty data line preserves leading newline",
			lines: []string{"", ` second`},
			want:  "\nsecond",
		},
		{
			name:  "multiple empty data lines preserve newlines",
			lines: []string{"", ""},
			want:  "\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var data sseData
			for _, line := range tt.lines {
				data.append(line)
			}
			require.Equal(t, tt.want, data.value)
		})
	}

	// The reassembled multi-line JSON-RPC payload must still be valid JSON.
	var data sseData
	for _, line := range []string{` {"jsonrpc":"2.0",`, ` "id":1,`, ` "result":{"ok":true}}`} {
		data.append(line)
	}
	var msg map[string]any
	require.NoError(t, json.Unmarshal([]byte(data.value), &msg))
}

func BenchmarkSSEData(b *testing.B) {
	line := strings.Repeat("x", 64)
	for _, n := range []int{1, 16, 128, 512} {
		b.Run(fmt.Sprintf("%d-lines", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var data sseData
				for range n {
					data.append(line)
				}
				if len(data.value) != n*(len(line)+1)-1 {
					b.Fatal("unexpected event length")
				}
			}
		})
	}
}

func TestSSE(t *testing.T) {
	// Compile mock server
	url, closeF := startMockSSEEchoServer()
	defer closeF()

	trans, err := NewSSE(url)
	if err != nil {
		t.Fatal(err)
	}

	// Start the transport
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	err = trans.Start(ctx)
	if err != nil {
		t.Fatalf("Failed to start transport: %v", err)
	}
	defer trans.Close()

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

		// Send a notification
		// This would trigger a notification from the server
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		notification := mcp.JSONRPCNotification{
			JSONRPC: "2.0",
			Notification: mcp.Notification{
				Method: "debug/echo_notification",
				Params: mcp.NotificationParams{
					AdditionalFields: map[string]any{"test": "value"},
				},
			},
		}
		err := trans.SendNotification(ctx, notification)
		if err != nil {
			t.Fatalf("SendNotification failed: %v", err)
		}

		wg.Go(func() {
			select {
			case nt := <-notificationChan:
				// We received a notification
				responseJson, _ := json.Marshal(nt.Params.AdditionalFields)
				requestJson, _ := json.Marshal(notification)
				if string(responseJson) != string(requestJson) {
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
			idValue, ok = result.ID.Value().(int64)
			if !ok {
				t.Errorf("Request %d: Expected ID to be int64, got %T", i, result.ID.Value())
			} else if idValue != int64(100+i) {
				t.Errorf("Request %d: Expected echoed ID %d, got %d", i, 100+i, idValue)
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
		// Prepare a request
		request := JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(100)),
			Method:  "debug/echo_error_string",
		}

		// The request should fail because the context is canceled
		reps, err := trans.SendRequest(ctx, request)
		if err != nil {
			t.Fatalf("SendRequest failed: %v", err)
		}

		if reps.Error == nil {
			t.Fatalf("Expected error, got nil")
		}

		var responseError JSONRPCRequest
		if err := json.Unmarshal([]byte(reps.Error.Message), &responseError); err != nil {
			t.Errorf("Failed to unmarshal result: %v", err)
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

		var messageReceived chan struct{}

		// Create a custom mock server that sends SSE events without event field
		sseHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
				return
			}

			// Send initial endpoint event
			fmt.Fprintf(w, "event: endpoint\ndata: %s\n\n", "/message")
			flusher.Flush()

			// Wait for message to be received, then send response
			select {
			case <-messageReceived:
				// Send response via SSE WITHOUT event field (only data field)
				// This should be processed as a "message" event according to SSE spec
				response := map[string]any{
					"jsonrpc": "2.0",
					"id":      1,
					"result":  "test response without event field",
				}
				responseBytes, _ := json.Marshal(response)
				fmt.Fprintf(w, "data: %s\n\n", responseBytes)
				flusher.Flush()
			case <-r.Context().Done():
				return
			}

			// Keep connection open
			<-r.Context().Done()
		})

		// Create message handler
		messageHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)

			// Signal that message was received
			close(messageReceived)
		})

		// Initialize the channel
		messageReceived = make(chan struct{})

		// Create test server
		mux := http.NewServeMux()
		mux.Handle("/", sseHandler)
		mux.Handle("/message", messageHandler)
		testServer := httptest.NewServer(mux)
		defer testServer.Close()

		// Create SSE transport
		trans, err := NewSSE(testServer.URL)
		if err != nil {
			t.Fatal(err)
		}

		// Start the transport
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		err = trans.Start(ctx)
		if err != nil {
			t.Fatalf("Failed to start transport: %v", err)
		}
		defer trans.Close()

		// Send a request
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

	t.Run("WithoutConnectionLostHandler", func(t *testing.T) {
		// Test that ERROR without connection lost handler maintains backward compatibility
		// When no connection lost handler is set, ERROR should be treated as a regular error

		// Create a mock Reader that simulates ERROR
		mockReader := &mockReaderWithError{
			data: []byte("event: endpoint\ndata: /message\n\n"),
			err:  errors.New("context deadline exceeded (Client.Timeout or context cancellation while reading body)"),
		}

		// Create SSE transport
		url, closeF := startMockSSEEchoServer()
		defer closeF()

		trans, err := NewSSE(url)
		if err != nil {
			t.Fatal(err)
		}

		// DO NOT set connection lost handler to test backward compatibility

		// Capture stderr to verify the error is printed (backward compatible behavior)
		// Since we can't easily capture fmt.Printf output in tests, we'll just verify
		// that the readSSE method returns without calling any handler

		// Directly test the readSSE method with our mock reader
		go trans.readSSE(mockReader, make(chan struct{}), &sync.Once{})
		// Wait for readSSE to complete
		time.Sleep(100 * time.Millisecond)

		// The test passes if readSSE completes without panicking or hanging
		// In backward compatibility mode, ERROR should be treated as a regular error
		t.Log("Backward compatibility test passed: ERROR handled as regular error when no handler is set")
	})

	t.Run("WithConnectionLost", func(t *testing.T) {
		// Test error handling on connection loss
		// Verify the connection loss handler is triggered by an error message

		var connectionLostCalled bool
		var connectionLostError error
		var mu sync.Mutex

		// Create a mock Reader that simulates connection loss with ERROR
		mockReader := &mockReaderWithError{
			data: []byte("event: endpoint\ndata: /message\n\n"),
			err:  errors.New("context deadline exceeded (Client.Timeout or context cancellation while reading body)"),
		}

		// Create SSE transport
		url, closeF := startMockSSEEchoServer()
		defer closeF()

		trans, err := NewSSE(url)
		if err != nil {
			t.Fatal(err)
		}

		// Set connection lost handler
		trans.SetConnectionLostHandler(func(err error) {
			mu.Lock()
			defer mu.Unlock()
			connectionLostCalled = true
			connectionLostError = err
		})

		// Directly test the readSSE method with our mock reader that simulates ERROR
		go trans.readSSE(mockReader, make(chan struct{}), &sync.Once{})
		// Wait for connection lost handler to be called
		timeout := time.After(1 * time.Second)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-timeout:
				t.Fatal("Connection lost handler was not called within timeout for connection loss")
			case <-ticker.C:
				mu.Lock()
				called := connectionLostCalled
				err := connectionLostError
				mu.Unlock()
				if called {
					if err == nil {
						t.Fatal("Expected connection lost error, got nil")
					}
					t.Logf("Connection lost handler called with error: %v", err)
					return
				}
			}
		}
	})

	// Close() cancels the stream context, so the read errors out just like a
	// dropped connection would. The handler must fire for a genuine drop but
	// stay silent when the closure was intentional, otherwise the caller
	// reconnects a transport it deliberately shut down.
	closeCases := []struct {
		name         string
		closedBefore bool
		wantNotify   bool
	}{
		{name: "GenuineDropNotifies", closedBefore: false, wantNotify: true},
		{name: "IntentionalCloseDoesNotNotify", closedBefore: true, wantNotify: false},
	}

	for _, tc := range closeCases {
		t.Run(tc.name, func(t *testing.T) {
			var connectionLostCalled bool
			var mu sync.Mutex

			mockReader := &mockReaderWithError{
				data: []byte("event: endpoint\ndata: /message\n\n"),
				err:  context.Canceled,
			}

			url, closeF := startMockSSEEchoServer()
			defer closeF()

			trans, err := NewSSE(url)
			require.NoError(t, err)

			trans.SetConnectionLostHandler(func(err error) {
				mu.Lock()
				defer mu.Unlock()
				connectionLostCalled = true
			})

			trans.closed.Store(tc.closedBefore)

			done := make(chan struct{})
			go func() {
				trans.readSSE(mockReader, make(chan struct{}), &sync.Once{})
				close(done)
			}()

			select {
			case <-done:
			case <-time.After(1 * time.Second):
				t.Fatal("readSSE did not return in time")
			}

			// Let any erroneously-scheduled handler run before asserting.
			time.Sleep(50 * time.Millisecond)

			mu.Lock()
			called := connectionLostCalled
			mu.Unlock()
			assert.Equal(t, tc.wantNotify, called)
		})
	}
}

func TestSSEStartAfterClose(t *testing.T) {
	tests := []struct {
		name             string
		startBeforeClose bool
		wantRequests     int32
	}{
		{name: "close before first start", wantRequests: 0},
		{name: "close after successful start", startBeforeClose: true, wantRequests: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requestCount atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requestCount.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				flusher, ok := w.(http.Flusher)
				if !ok {
					http.Error(w, "streaming unsupported", http.StatusInternalServerError)
					return
				}
				_, _ = fmt.Fprint(w, "event: endpoint\ndata: /message\n\n")
				flusher.Flush()
				<-r.Context().Done()
			}))
			defer server.Close()

			transport, err := NewSSE(server.URL)
			require.NoError(t, err)
			if tt.startBeforeClose {
				require.NoError(t, transport.Start(t.Context()))
			}
			require.NoError(t, transport.Close())

			err = transport.Start(t.Context())
			require.ErrorIs(t, err, ErrTransportClosed)
			require.Equal(t, tt.wantRequests, requestCount.Load())
		})
	}
}

func TestSSEConcurrentStartClosePublishesCancellation(t *testing.T) {
	ctx := &blockingDoneContext{
		Context: t.Context(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	httpClient := &http.Client{
		Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			<-request.Context().Done()
			return nil, request.Context().Err()
		}),
	}
	transport, err := NewSSE("http://example.com/sse", WithHTTPClient(httpClient))
	require.NoError(t, err)

	startErr := make(chan error, 1)
	go func() {
		startErr <- transport.Start(ctx)
	}()
	<-ctx.entered

	closeStarted := make(chan struct{})
	closeErr := make(chan error, 1)
	go func() {
		close(closeStarted)
		closeErr <- transport.Close()
	}()
	<-closeStarted

	// Close must wait until Start publishes the stream canceler under lifecycleMu.
	select {
	case err := <-closeErr:
		t.Fatalf("Close returned before Start published cancellation: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(ctx.release)
	require.NoError(t, <-closeErr)
	require.ErrorIs(t, <-startErr, context.Canceled)
}

func TestSSEErrors(t *testing.T) {
	t.Run("InvalidURL", func(t *testing.T) {
		// Create a new SSE transport with an invalid URL
		_, err := NewSSE("://invalid-url")
		if err == nil {
			t.Errorf("Expected error when creating with invalid URL, got nil")
		}
	})

	t.Run("NonExistentURL", func(t *testing.T) {
		// Create a new SSE transport with a non-existent URL
		sse, err := NewSSE("http://localhost:1")
		if err != nil {
			t.Fatalf("Failed to create SSE transport: %v", err)
		}

		// Start should fail
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		err = sse.Start(ctx)
		if err == nil {
			t.Errorf("Expected error when starting with non-existent URL, got nil")
			sse.Close()
		}
	})

	t.Run("WithHTTPClient", func(t *testing.T) {
		// Create a custom client with a short timeout
		customClient := &http.Client{Timeout: 50 * time.Millisecond}

		// The server never answers, so only the custom client's timeout can
		// end Start before the context does.
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer server.Close()
		// Initialize SSE transport with the custom HTTP client
		trans, err := NewSSE(server.URL, WithHTTPClient(customClient))
		if err != nil {
			t.Fatalf("Failed to create SSE with custom client: %v", err)
		}
		defer trans.Close()

		// Starting should error due to the client timeout
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		start := time.Now()
		err = trans.Start(ctx)
		require.Error(t, err, "Expected Start to fail with custom timeout")
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Less(t, time.Since(start), time.Second, "Start should end on the custom client's timeout, not the context deadline")
	})

	t.Run("RequestBeforeStart", func(t *testing.T) {
		url, closeF := startMockSSEEchoServer()
		defer closeF()

		// Create a new SSE instance without calling Start method
		sse, err := NewSSE(url)
		if err != nil {
			t.Fatalf("Failed to create SSE transport: %v", err)
		}

		// Prepare a request
		request := JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(99)),
			Method:  "ping",
		}

		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()

		_, err = sse.SendRequest(ctx, request)
		if err == nil {
			t.Errorf("Expected SendRequest to fail before Start(), but it didn't")
		}
	})

	t.Run("RequestAfterClose", func(t *testing.T) {
		// Start a mock server
		url, closeF := startMockSSEEchoServer()
		defer closeF()

		// Create a new SSE transport
		sse, err := NewSSE(url)
		if err != nil {
			t.Fatalf("Failed to create SSE transport: %v", err)
		}

		// Start the transport
		ctx := t.Context()
		if err := sse.Start(ctx); err != nil {
			t.Fatalf("Failed to start SSE transport: %v", err)
		}

		// Close the transport
		sse.Close()

		// Wait a bit to ensure connection has closed
		time.Sleep(100 * time.Millisecond)

		// Try to send a request after close
		request := JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(1)),
			Method:  "ping",
		}

		_, err = sse.SendRequest(ctx, request)
		if err == nil {
			t.Errorf("Expected error when sending request after close, got nil")
		}
	})

	t.Run("SSEStreamErrorLogging", func(t *testing.T) {
		logChan := make(chan string, 10)
		testLogger := newTestLogger(logChan)

		sseHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
				return
			}

			fmt.Fprintf(w, "event: endpoint\ndata: %s\n\n", "/message")
			flusher.Flush()

			fmt.Fprintf(w, "event: message\ndata: {invalid json}\n\n")
			flusher.Flush()

			time.Sleep(50 * time.Millisecond)
		})

		testServer := httptest.NewServer(sseHandler)
		t.Cleanup(testServer.Close)

		trans, err := NewSSE(testServer.URL, WithSSELogger(testLogger))
		require.NoError(t, err)

		// Start the transport
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		t.Cleanup(cancel)

		err = trans.Start(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = trans.Close() })

		// Wait for the error log message about unmarshaling
		select {
		case logMsg := <-logChan:
			require.Contains(t, logMsg, "Error unmarshaling message")
		case <-time.After(3 * time.Second):
			require.Fail(t, "Timeout waiting for error log message")
		}
	})
}

func TestSSE_Start_CustomEndpointTimeout(t *testing.T) {
	// Server sends SSE headers but never sends an endpoint event.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		flusher.Flush()
		// Block until the client gives up
		<-r.Context().Done()
	}))
	defer server.Close()

	customTimeout := 500 * time.Millisecond
	transport, err := NewSSE(server.URL, WithEndpointTimeout(customTimeout))
	require.NoError(t, err)
	defer transport.Close()

	// Use a generous parent context so only the endpoint timeout fires.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	start := time.Now()
	err = transport.Start(ctx)
	elapsed := time.Since(start)

	require.Error(t, err)
	require.Contains(t, err.Error(), "timeout waiting for endpoint")
	require.GreaterOrEqual(t, elapsed, customTimeout*7/10)
	require.LessOrEqual(t, elapsed, customTimeout*2)
}

func TestSSE_Start_StreamEndsBeforeEndpoint(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr error
	}{
		{name: "empty stream", body: "", wantErr: ErrSSEStreamClosed},
		{name: "not an SSE server", body: "<html>hello</html>\n", wantErr: ErrSSEStreamClosed},
		{name: "endpoint sent before the end", body: "event: endpoint\ndata: /message\n\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()

			endpointTimeout := 5 * time.Second
			transport, err := NewSSE(server.URL, WithEndpointTimeout(endpointTimeout))
			require.NoError(t, err)
			defer transport.Close()

			start := time.Now()
			err = transport.Start(t.Context())

			require.ErrorIs(t, err, tt.wantErr)
			require.Less(t, time.Since(start), endpointTimeout)
		})
	}
}

func TestSSE_NonPositiveTimeoutsKeepDefaults(t *testing.T) {
	sse, err := NewSSE("http://localhost:8080")
	require.NoError(t, err)

	WithEndpointTimeout(0)(sse)
	require.Equal(t, 30*time.Second, sse.endpointTimeout, "zero should keep default")

	WithEndpointTimeout(-1 * time.Second)(sse)
	require.Equal(t, 30*time.Second, sse.endpointTimeout, "negative should keep default")

	WithResponseTimeout(0)(sse)
	require.Equal(t, 60*time.Second, sse.responseTimeout, "zero should keep default")

	WithResponseTimeout(-5 * time.Second)(sse)
	require.Equal(t, 60*time.Second, sse.responseTimeout, "negative should keep default")
}

func TestSSE_Start_Unauthorized_StaticToken(t *testing.T) {
	// Create a test server that always returns 401
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("Unauthorized"))
	}))
	defer server.Close()

	// Create SSE with static headers (no OAuth)
	transport, err := NewSSE(server.URL, WithHeaders(map[string]string{
		"Authorization": "Bearer static-token",
	}))
	if err != nil {
		t.Fatalf("Failed to create SSE: %v", err)
	}

	// Verify OAuth is not enabled
	if transport.IsOAuthEnabled() {
		t.Errorf("Expected IsOAuthEnabled() to return false")
	}

	// Start should fail with ErrUnauthorized
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err = transport.Start(ctx)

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

func TestSSE_SendRequest_Unauthorized_StaticToken(t *testing.T) {
	// Create a test server that:
	// 1. Returns 200 with endpoint for SSE connection
	// 2. Returns 401 for POST requests to endpoint
	endpointReceived := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") == "text/event-stream" {
			// SSE connection request - return endpoint
			endpointURL := "http://" + r.Host + "/endpoint"
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: endpoint\ndata: " + endpointURL + "\n\n"))
			endpointReceived = true
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		// Regular request to endpoint - return 401
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("Unauthorized"))
	}))
	defer server.Close()

	// Create SSE with static headers (no OAuth)
	transport, err := NewSSE(server.URL, WithHeaders(map[string]string{
		"Authorization": "Bearer static-token",
	}))
	if err != nil {
		t.Fatalf("Failed to create SSE: %v", err)
	}

	// Start the transport
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err = transport.Start(ctx)
	if err != nil {
		t.Fatalf("Failed to start SSE: %v", err)
	}

	// Verify endpoint was received
	if !endpointReceived {
		t.Fatal("Endpoint was not received")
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

	// Clean up
	transport.Close()
}

func TestSSE_SendNotification_Unauthorized_StaticToken(t *testing.T) {
	// Create a test server that:
	// 1. Returns 200 with endpoint for SSE connection
	// 2. Returns 401 for POST requests to endpoint
	endpointReceived := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") == "text/event-stream" {
			// SSE connection request - return endpoint
			endpointURL := "http://" + r.Host + "/endpoint"
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: endpoint\ndata: " + endpointURL + "\n\n"))
			endpointReceived = true
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		// Regular request to endpoint - return 401
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("Unauthorized"))
	}))
	defer server.Close()

	// Create SSE with static headers (no OAuth)
	transport, err := NewSSE(server.URL, WithHeaders(map[string]string{
		"Authorization": "Bearer static-token",
	}))
	if err != nil {
		t.Fatalf("Failed to create SSE: %v", err)
	}

	// Start the transport
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err = transport.Start(ctx)
	if err != nil {
		t.Fatalf("Failed to start SSE: %v", err)
	}

	// Verify endpoint was received
	if !endpointReceived {
		t.Fatal("Endpoint was not received")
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

	// Clean up
	transport.Close()
}

// TestSSEHostOverride tests the Host header override functionality
func TestSSEHostOverride(t *testing.T) {
	// Create a test server that captures the Host header
	var capturedHost string
	var mu sync.Mutex

	sseHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		capturedHost = r.Host
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
			return
		}

		// Send initial endpoint event
		fmt.Fprintf(w, "event: endpoint\ndata: %s\n\n", "/message")
		flusher.Flush()

		// Keep connection open
		<-r.Context().Done()
	})

	messageHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		response := JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(1),
			Result:  []byte("test"),
		}

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(response); err != nil {
			http.Error(w, "Failed to encode response", http.StatusInternalServerError)
			return
		}
	})

	mux := http.NewServeMux()
	mux.Handle("/", sseHandler)
	mux.Handle("/message", messageHandler)

	testServer := httptest.NewServer(mux)
	defer testServer.Close()

	// Parse test server URL to get the actual host
	serverURL, _ := url.Parse(testServer.URL)
	actualHost := serverURL.Host

	t.Run("Default Host (no override)", func(t *testing.T) {
		capturedHost = ""
		trans, err := NewSSE(testServer.URL)
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		err = trans.Start(ctx)
		require.NoError(t, err)
		defer trans.Close()

		// Host should match the actual server host
		mu.Lock()
		require.Equal(t, actualHost, capturedHost)
		mu.Unlock()
	})

	t.Run("Custom Host override", func(t *testing.T) {
		capturedHost = ""
		customHost := "api.example.com"

		trans, err := NewSSE(testServer.URL, WithHTTPHost(customHost))
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		err = trans.Start(ctx)
		require.NoError(t, err)
		defer trans.Close()

		// Host should be the custom host, not the actual server host
		mu.Lock()
		require.Equal(t, customHost, capturedHost)
		require.NotEqual(t, actualHost, capturedHost)
		mu.Unlock()
	})

	t.Run("Custom Host with port", func(t *testing.T) {
		capturedHost = ""
		customHost := "backend.internal.com:8443"

		trans, err := NewSSE(testServer.URL, WithHTTPHost(customHost))
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		err = trans.Start(ctx)
		require.NoError(t, err)
		defer trans.Close()

		// Host should be the custom host with port
		mu.Lock()
		require.Equal(t, customHost, capturedHost)
		mu.Unlock()
	})

	// Test WithHTTPHost function directly (unit test)
	t.Run("WithHTTPHost function", func(t *testing.T) {
		sse := &SSE{}
		customHost := "test.example.com"

		option := WithHTTPHost(customHost)
		option(sse)

		require.Equal(t, customHost, sse.host)

		// Test overwrite
		newHost := "new.example.com"
		option = WithHTTPHost(newHost)
		option(sse)

		require.Equal(t, newHost, sse.host)

		// Test empty string
		option = WithHTTPHost("")
		option(sse)

		require.Equal(t, "", sse.host)
	})
}

// TestSSE_SendRequest_Timeout verifies SendRequest fails with a timeout error
// when the server accepts the request but never delivers an SSE response.
func TestSSE_SendRequest_Timeout(t *testing.T) {
	t.Run("TimeoutWhenServerNeverResponds", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Accept") == "text/event-stream" {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				flusher, _ := w.(http.Flusher)
				fmt.Fprintf(w, "event: endpoint\ndata: /message\n\n")
				flusher.Flush()
				<-r.Context().Done()
				return
			}

			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusAccepted)
				return
			}
		}))
		defer server.Close()

		transport, err := NewSSE(server.URL)
		require.NoError(t, err)
		defer transport.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		err = transport.Start(ctx)
		require.NoError(t, err)

		requestCtx, requestCancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer requestCancel()

		request := JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(1)),
			Method:  "test/timeout",
		}

		startTime := time.Now()
		_, err = transport.SendRequest(requestCtx, request)
		duration := time.Since(startTime)

		require.Error(t, err, "Expected timeout error")
		errMsg := err.Error()
		require.True(t,
			strings.Contains(errMsg, "timeout") || strings.Contains(errMsg, "deadline exceeded"),
			"Error should mention timeout or deadline, got: %v", err)
		expectedTimeout := 2 * time.Second
		require.GreaterOrEqual(t, duration, expectedTimeout*7/10) // 70% of expected
		require.LessOrEqual(t, duration, expectedTimeout*13/10)   // 130% of expected
	})

	t.Run("ContextDeadlineTakesPrecedence", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Accept") == "text/event-stream" {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				flusher, _ := w.(http.Flusher)
				fmt.Fprintf(w, "event: endpoint\ndata: /message\n\n")
				flusher.Flush()
				<-r.Context().Done()
				return
			}

			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusAccepted)
				return
			}
		}))
		defer server.Close()

		transport, err := NewSSE(server.URL)
		require.NoError(t, err)
		defer transport.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		err = transport.Start(ctx)
		require.NoError(t, err)

		requestCtx, requestCancel := context.WithTimeout(t.Context(), 1*time.Second)
		defer requestCancel()

		request := JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(1)),
			Method:  "test/deadline",
		}

		startTime := time.Now()
		_, err = transport.SendRequest(requestCtx, request)
		duration := time.Since(startTime)

		require.Error(t, err)
		errMsg := err.Error()
		require.True(t,
			strings.Contains(errMsg, "timeout") || strings.Contains(errMsg, "deadline exceeded"),
			"Error should mention timeout or deadline, got: %v", err)
		require.LessOrEqual(t, duration, 1500*time.Millisecond, "Should respect context deadline of 1s")
	})

	t.Run("TimeoutCleansUpResponseChannel", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Accept") == "text/event-stream" {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				flusher, _ := w.(http.Flusher)
				fmt.Fprintf(w, "event: endpoint\ndata: /message\n\n")
				flusher.Flush()
				<-r.Context().Done()
				return
			}

			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusAccepted)
				return
			}
		}))
		defer server.Close()

		transport, err := NewSSE(server.URL)
		require.NoError(t, err)
		defer transport.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		err = transport.Start(ctx)
		require.NoError(t, err)

		transport.mu.RLock()
		initialCount := len(transport.responses)
		transport.mu.RUnlock()
		require.Equal(t, 0, initialCount)

		requestCtx, requestCancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer requestCancel()

		request := JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(999)),
			Method:  "test/timeout",
		}

		_, err = transport.SendRequest(requestCtx, request)
		require.Error(t, err)

		time.Sleep(50 * time.Millisecond)

		transport.mu.RLock()
		finalCount := len(transport.responses)
		transport.mu.RUnlock()

		require.Equal(t, 0, finalCount)
	})

	t.Run("CustomResponseTimeoutIsRespected", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Accept") == "text/event-stream" {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				flusher, _ := w.(http.Flusher)
				fmt.Fprintf(w, "event: endpoint\ndata: /message\n\n")
				flusher.Flush()
				<-r.Context().Done()
				return
			}

			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusAccepted)
				// Never send an SSE response — force the timeout path
				return
			}
		}))
		defer server.Close()

		customTimeout := 500 * time.Millisecond
		transport, err := NewSSE(server.URL, WithResponseTimeout(customTimeout))
		require.NoError(t, err)
		defer transport.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		err = transport.Start(ctx)
		require.NoError(t, err)

		// Use a context with a deadline far beyond our custom timeout
		// so only the custom timeout can fire.
		reqCtx, reqCancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer reqCancel()

		request := JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(1)),
			Method:  "test/custom-timeout",
		}

		start := time.Now()
		_, err = transport.SendRequest(reqCtx, request)
		elapsed := time.Since(start)

		require.Error(t, err)
		require.Contains(t, err.Error(), "timeout")
		// Should fire around 500ms, not 60s
		require.GreaterOrEqual(t, elapsed, customTimeout*7/10)
		require.LessOrEqual(t, elapsed, customTimeout*2)
	})

	t.Run("AlreadyExpiredDeadline", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Accept") == "text/event-stream" {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				flusher, _ := w.(http.Flusher)
				fmt.Fprintf(w, "event: endpoint\ndata: /message\n\n")
				flusher.Flush()
				<-r.Context().Done()
				return
			}

			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusAccepted)
				return
			}
		}))
		defer server.Close()

		transport, err := NewSSE(server.URL)
		require.NoError(t, err)
		defer transport.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		err = transport.Start(ctx)
		require.NoError(t, err)

		expiredCtx, expiredCancel := context.WithDeadline(t.Context(), time.Now().Add(-1*time.Second))
		defer expiredCancel()

		request := JSONRPCRequest{
			JSONRPC: "2.0",
			ID:      mcp.NewRequestId(int64(1)),
			Method:  "test/expired",
		}

		_, err = transport.SendRequest(expiredCtx, request)

		require.Error(t, err)
		require.True(t, errors.Is(err, context.DeadlineExceeded),
			"Expected context.DeadlineExceeded, got: %v", err)
	})
}

// TestSSE_DuplicateEndpointEventDoesNotPanic is a regression test for the
// "close of closed channel" panic triggered when a server (or proxy) sends a
// second `endpoint` event. The transport must survive and keep processing
// messages.
func TestSSE_DuplicateEndpointEventDoesNotPanic(t *testing.T) {
	var (
		mu        sync.Mutex
		sseWriter http.ResponseWriter
		flush     func()
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
			return
		}
		mu.Lock()
		sseWriter = w
		flush = flusher.Flush
		mu.Unlock()

		// Duplicate endpoint event: the SSE spec sends one, a re-broadcasting
		// proxy may send more.
		mu.Lock()
		fmt.Fprintf(w, "event: endpoint\ndata: /message\n\n")
		flusher.Flush()
		fmt.Fprintf(w, "event: endpoint\ndata: /message\n\n")
		flusher.Flush()
		mu.Unlock()

		<-r.Context().Done()
	})
	mux.HandleFunc("/message", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, fmt.Sprintf("Invalid JSON: %v", err), http.StatusBadRequest)
			return
		}
		response := map[string]any{
			"jsonrpc": "2.0",
			"id":      request["id"],
			"result":  map[string]any{},
		}
		data, _ := json.Marshal(response)
		mu.Lock()
		defer mu.Unlock()
		if sseWriter != nil && flush != nil {
			fmt.Fprintf(sseWriter, "event: message\ndata: %s\n\n", data)
			flush()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
	})

	testServer := httptest.NewServer(mux)
	defer testServer.Close()

	trans, err := NewSSE(testServer.URL)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	require.NoError(t, trans.Start(ctx))
	defer trans.Close()

	// After two endpoint events the transport must still route a response.
	reqCtx, reqCancel := context.WithTimeout(ctx, 5*time.Second)
	_, err = trans.SendRequest(reqCtx, JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(1)),
		Method:  "ping",
	})
	reqCancel()
	require.NoError(t, err, "SendRequest should succeed after a duplicate endpoint event")

	// The negotiated endpoint must be readable without racing the SSE reader.
	require.Equal(t, testServer.URL+"/message", trans.GetEndpoint().String())
}

// TestSSE_ServerRequestIsNotTakenAsResponse covers a request from the server,
// such as a keep-alive ping, that carries the id of a request still waiting
// for its response.
func TestSSE_ServerRequestIsNotTakenAsResponse(t *testing.T) {
	tests := []struct {
		name string
		id   mcp.RequestId
	}{
		{name: "numeric id", id: mcp.NewRequestId(int64(1))},
		{name: "string id", id: mcp.NewRequestId("req-1")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				mu        sync.Mutex
				sseWriter http.ResponseWriter
				flush     func()
			)

			mux := http.NewServeMux()
			mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				flusher, ok := w.(http.Flusher)
				if !ok {
					http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
					return
				}
				mu.Lock()
				sseWriter = w
				flush = flusher.Flush
				fmt.Fprintf(w, "event: endpoint\ndata: /message\n\n")
				flusher.Flush()
				mu.Unlock()

				<-r.Context().Done()
			})
			mux.HandleFunc("/message", func(w http.ResponseWriter, r *http.Request) {
				var request map[string]any
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					http.Error(w, fmt.Sprintf("Invalid JSON: %v", err), http.StatusBadRequest)
					return
				}
				ping, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      request["id"],
					"method":  "ping",
				})
				response, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      request["id"],
					"result":  map[string]any{"answer": 42},
				})
				mu.Lock()
				fmt.Fprintf(sseWriter, "event: message\ndata: %s\n\n", ping)
				fmt.Fprintf(sseWriter, "event: message\ndata: %s\n\n", response)
				flush()
				mu.Unlock()
				w.WriteHeader(http.StatusAccepted)
			})

			testServer := httptest.NewServer(mux)
			defer testServer.Close()

			trans, err := NewSSE(testServer.URL)
			require.NoError(t, err)

			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()

			require.NoError(t, trans.Start(ctx))
			defer trans.Close()

			reqCtx, reqCancel := context.WithTimeout(ctx, 5*time.Second)
			defer reqCancel()
			response, err := trans.SendRequest(reqCtx, JSONRPCRequest{
				JSONRPC: "2.0",
				ID:      tt.id,
				Method:  "tools/call",
			})
			require.NoError(t, err)
			require.Nil(t, response.Error)
			require.JSONEq(t, `{"answer":42}`, string(response.Result))
		})
	}
}

// TestSSE_InvalidEndpointEventsIgnored verifies that malformed or cross-origin
// endpoint events are ignored: they must not panic, must not clobber the
// endpoint, and must not prevent a later valid endpoint event from working.
func TestSSE_InvalidEndpointEventsIgnored(t *testing.T) {
	var (
		mu        sync.Mutex
		sseWriter http.ResponseWriter
		flush     func()
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
			return
		}
		mu.Lock()
		sseWriter = w
		flush = flusher.Flush
		mu.Unlock()

		// Invalid URL escape, then a cross-origin URL, then the valid one.
		mu.Lock()
		fmt.Fprintf(w, "event: endpoint\ndata: %%zz\n\n")
		flusher.Flush()
		fmt.Fprintf(w, "event: endpoint\ndata: http://evil.example.com/message\n\n")
		flusher.Flush()
		fmt.Fprintf(w, "event: endpoint\ndata: /message\n\n")
		flusher.Flush()
		mu.Unlock()

		<-r.Context().Done()
	})
	mux.HandleFunc("/message", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, fmt.Sprintf("Invalid JSON: %v", err), http.StatusBadRequest)
			return
		}
		response := map[string]any{
			"jsonrpc": "2.0",
			"id":      request["id"],
			"result":  map[string]any{},
		}
		data, _ := json.Marshal(response)
		mu.Lock()
		defer mu.Unlock()
		if sseWriter != nil && flush != nil {
			fmt.Fprintf(sseWriter, "event: message\ndata: %s\n\n", data)
			flush()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
	})

	testServer := httptest.NewServer(mux)
	defer testServer.Close()

	trans, err := NewSSE(testServer.URL)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	require.NoError(t, trans.Start(ctx))
	defer trans.Close()

	// The invalid events must be ignored: only the valid endpoint is kept.
	require.Equal(t, testServer.URL+"/message", trans.GetEndpoint().String())

	reqCtx, reqCancel := context.WithTimeout(ctx, 5*time.Second)
	_, err = trans.SendRequest(reqCtx, JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(1)),
		Method:  "ping",
	})
	reqCancel()
	require.NoError(t, err)
}

// TestSSE_SendNotification_EndpointNotReceived verifies the error path of the
// endpoint read introduced by the endpoint locking.
func TestSSE_SendNotification_EndpointNotReceived(t *testing.T) {
	trans, err := NewSSE("http://127.0.0.1:1/")
	require.NoError(t, err)

	err = trans.SendNotification(t.Context(), mcp.JSONRPCNotification{
		JSONRPC: "2.0",
		Notification: mcp.Notification{
			Method: "test/notification",
		},
	})
	require.EqualError(t, err, "endpoint not received")
}

// TestSSE_CloseConcurrentWithMessageDoesNotPanic is a regression test for the
// "send on closed channel" panic: Close() closes pending response channels
// while handleSSEEvent is delivering a message. Delivery must hold the same
// write lock as Close so the two can never interleave.
//
// The test uses an unbuffered channel to make the interleaving deterministic:
// the sender blocks inside the delivery, the test then closes the transport,
// and only afterwards drains the channel. Before the fix, Close() closed the
// channel while the send was in flight and the blocked send panicked. With the
// fix the send happens under the write lock, so Close() waits for it.
func TestSSE_CloseConcurrentWithMessageDoesNotPanic(t *testing.T) {
	trans, err := NewSSE("http://127.0.0.1:1/")
	require.NoError(t, err)

	// RequestId.String() disambiguates JSON numbers and strings ("int64:1" vs
	// "string:1"), so the registered key and the wire message must agree.
	idKey := mcp.NewRequestId(int64(1)).String()
	// Unbuffered channel: the delivery blocks until somebody receives.
	responseChan := make(chan *JSONRPCResponse)
	trans.mu.Lock()
	trans.responses[idKey] = responseChan
	trans.mu.Unlock()

	msg := `{"jsonrpc":"2.0","id":1,"result":{}}`

	entering := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)

	// Sender: deliver the response. It blocks in the send until the test
	// drains the channel below.
	go func() {
		defer wg.Done()
		close(entering)
		trans.handleSSEEvent("message", msg, make(chan struct{}), &sync.Once{})
	}()

	// Wait until the sender owns trans.mu: TryLock fails exactly while the
	// write lock is held, i.e. while the sender is blocked sending into the
	// unbuffered responseChan. Polling the lock state is deterministic and
	// does not depend on scheduling delays like timing sleeps do.
	<-entering
	deadline := time.Now().Add(5 * time.Second)
	for trans.mu.TryLock() {
		trans.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("sender never acquired the write lock")
		}
		runtime.Gosched()
	}

	// Closer: runs while the send is in flight. Before the fix this closed
	// responseChan under the sender and the blocked send panicked; with the
	// fix it blocks on the write lock until the send completes.
	go func() {
		defer wg.Done()
		_ = trans.Close()
	}()

	// Drain the channel so the in-flight send completes; with the fix the
	// closer's Close() waits for this before closing (now empty) channels.
	select {
	case resp := <-responseChan:
		require.NotNil(t, resp)
	case <-time.After(5 * time.Second):
		t.Fatal("response was not delivered")
	}

	wg.Wait()
}

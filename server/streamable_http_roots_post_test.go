package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

// scopedRequestClient bounds each exchange, so a server request that never
// reaches the POST stream fails the test instead of hanging it.
var scopedRequestClient = &http.Client{Timeout: 10 * time.Second}

// postToolCall sends a tools/call for name on sessionID and returns the open
// SSE response, failing if the server did not upgrade it to a stream.
func postToolCall(t *testing.T, url, sessionID, name string) (*http.Response, *bufio.Reader) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 7, "method": "tools/call",
		"params": map[string]any{"name": name},
	})
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(HeaderKeySessionID, sessionID)
	resp, err := scopedRequestClient.Do(req)
	if err != nil {
		t.Fatalf("tools/call request failed: %v", err)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		resp.Body.Close()
		t.Fatalf("expected SSE response, got Content-Type %q", ct)
	}
	return resp, bufio.NewReader(resp.Body)
}

// answerServerRequest posts result as the response to the server request id.
func answerServerRequest(t *testing.T, url, sessionID string, id json.RawMessage, result any) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(HeaderKeySessionID, sessionID)
	resp, err := scopedRequestClient.Do(req)
	if err != nil {
		t.Fatalf("server request response failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 for the response, got %d", resp.StatusCode)
	}
}

// readToolResultText reads the final tools/call response for request 7.
func readToolResultText(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	var final struct {
		ID     int64 `json:"id"`
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	readSSEData(t, reader, &final)
	if final.ID != 7 || len(final.Result.Content) == 0 {
		t.Fatalf("unexpected final response: %+v", final)
	}
	return final.Result.Content[0].Text
}

// A roots/list issued while a POST request is being handled must be delivered
// on that POST's SSE stream, before the final response, as elicitation is
// (#932). A client that holds no standalone GET stream otherwise never
// receives it, and the tool call waits out its timeout.
func TestStreamableHTTPServer_ListRootsOnOriginatingPOSTStream(t *testing.T) {
	mcpServer := NewMCPServer("test-server", "1.0.0", WithRoots())
	mcpServer.AddTool(
		mcp.NewTool("workspace"),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			result, err := mcpServer.RequestRoots(ctx, mcp.ListRootsRequest{})
			if err != nil {
				return nil, err
			}
			var uris []string
			for _, r := range result.Roots {
				uris = append(uris, r.URI)
			}
			return mcp.NewToolResultText(strings.Join(uris, ",")), nil
		},
	)
	testServer := httptest.NewServer(NewStreamableHTTPServer(mcpServer))
	defer testServer.Close()
	sessionID := initializeSession(t, testServer.URL)

	resp, reader := postToolCall(t, testServer.URL, sessionID, "workspace")
	defer resp.Body.Close()

	var request struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	readSSEData(t, reader, &request)
	if request.Method != string(mcp.MethodListRoots) {
		t.Fatalf("expected first SSE event to be %s, got %q", mcp.MethodListRoots, request.Method)
	}
	answerServerRequest(t, testServer.URL, sessionID, request.ID,
		map[string]any{"roots": []map[string]any{{"uri": "file:///w", "name": "w"}}})

	if got := readToolResultText(t, reader); got != "file:///w" {
		t.Fatalf("unexpected tool result %q", got)
	}
}

// A sampling request issued while a POST request is being handled goes on
// that POST's SSE stream too.
func TestStreamableHTTPServer_SamplingOnOriginatingPOSTStream(t *testing.T) {
	mcpServer := NewMCPServer("test-server", "1.0.0")
	mcpServer.EnableSampling()
	mcpServer.AddTool(
		mcp.NewTool("summarize"),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			result, err := mcpServer.RequestSampling(ctx, mcp.CreateMessageRequest{
				CreateMessageParams: mcp.CreateMessageParams{
					Messages:  []mcp.SamplingMessage{{Role: mcp.RoleUser, Content: mcp.NewTextContent("hi")}},
					MaxTokens: 10,
				},
			})
			if err != nil {
				return nil, err
			}
			return mcp.NewToolResultText("model=" + result.Model), nil
		},
	)
	testServer := httptest.NewServer(NewStreamableHTTPServer(mcpServer))
	defer testServer.Close()
	sessionID := initializeSession(t, testServer.URL)

	resp, reader := postToolCall(t, testServer.URL, sessionID, "summarize")
	defer resp.Body.Close()

	var request struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	readSSEData(t, reader, &request)
	if request.Method != string(mcp.MethodSamplingCreateMessage) {
		t.Fatalf("expected first SSE event to be %s, got %q", mcp.MethodSamplingCreateMessage, request.Method)
	}
	answerServerRequest(t, testServer.URL, sessionID, request.ID, map[string]any{
		"role": "assistant", "model": "m1",
		"content": map[string]any{"type": "text", "text": "ok"},
	})

	if got := readToolResultText(t, reader); got != "model=m1" {
		t.Fatalf("unexpected tool result %q", got)
	}
}

// Without a request-scoped stream in the context, roots/list and sampling
// still go to the standalone GET stream path.
func TestStreamableHttpSession_ListRootsAndSamplingFallBackToSessionChannel(t *testing.T) {
	session := newStreamableHttpSession("s1", nil, nil, nil, nil, new(atomic.Int64))
	go func() {
		item := <-session.rootsRequestChan
		item.response <- samplingResponseItem{
			requestID: item.requestID,
			result:    json.RawMessage(`{"roots":[{"uri":"file:///fallback","name":"f"}]}`),
		}
	}()
	go func() {
		item := <-session.samplingRequestChan
		item.response <- samplingResponseItem{
			requestID: item.requestID,
			result:    json.RawMessage(`{"role":"assistant","model":"fallback","content":{"type":"text","text":"ok"}}`),
		}
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	roots, err := session.ListRoots(ctx, mcp.ListRootsRequest{})
	if err != nil {
		t.Fatalf("ListRoots failed: %v", err)
	}
	if len(roots.Roots) != 1 || roots.Roots[0].URI != "file:///fallback" {
		t.Fatalf("unexpected roots: %+v", roots.Roots)
	}
	sample, err := session.RequestSampling(ctx, mcp.CreateMessageRequest{
		CreateMessageParams: mcp.CreateMessageParams{
			Messages:  []mcp.SamplingMessage{{Role: mcp.RoleUser, Content: mcp.NewTextContent("hi")}},
			MaxTokens: 10,
		},
	})
	if err != nil {
		t.Fatalf("RequestSampling failed: %v", err)
	}
	if sample.Model != "fallback" {
		t.Fatalf("expected model fallback, got %q", sample.Model)
	}
}

// sseMessage is any JSON-RPC message on an SSE stream: a server request
// (Method set) or a response (Result set).
type sseMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
}

// nextSSEMessage reads the next data event from an SSE stream.
func nextSSEMessage(reader *bufio.Reader) (sseMessage, error) {
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return sseMessage{}, err
		}
		if data, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "data: "); ok {
			var msg sseMessage
			return msg, json.Unmarshal([]byte(data), &msg)
		}
	}
}

// postServerResponse answers a server request without failing the test from
// a goroutine.
func postServerResponse(url, sessionID string, id json.RawMessage, result any) error {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(HeaderKeySessionID, sessionID)
	resp, err := scopedRequestClient.Do(req)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// A task that outlives its tools/call (a detached context) can issue
// roots/list while the POST stream is finishing. A request the POST stream
// queued but never wrote must reach the client on the standalone GET stream,
// not be dropped with the POST: otherwise the task waits for a response that
// cannot come.
func TestStreamableHTTPServer_RequestQueuedAsPOSTEndsFallsBackToGET(t *testing.T) {
	const calls, tasksPerCall = 20, 8
	roots := map[string]any{"roots": []map[string]any{{"uri": "file:///w", "name": "w"}}}

	mcpServer := NewMCPServer("test-server", "1.0.0", WithRoots())
	results := make(chan error, calls*tasksPerCall)
	mcpServer.AddTool(
		mcp.NewTool("spawn"),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			for range tasksPerCall {
				go func() {
					taskCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
					defer cancel()
					_, err := mcpServer.RequestRoots(taskCtx, mcp.ListRootsRequest{})
					results <- err
				}()
			}
			return mcp.NewToolResultText("spawned"), nil
		},
	)
	testServer := httptest.NewServer(NewStreamableHTTPServer(mcpServer))
	defer testServer.Close()
	sessionID := initializeSession(t, testServer.URL)

	// The standalone GET stream answers every request that reaches it.
	getCtx, stopGet := context.WithCancel(t.Context())
	defer stopGet()
	getReq, _ := http.NewRequestWithContext(getCtx, http.MethodGet, testServer.URL, nil)
	getReq.Header.Set("Accept", "text/event-stream")
	getReq.Header.Set(HeaderKeySessionID, sessionID)
	getResp, err := http.DefaultClient.Do(getReq)
	if err != nil {
		t.Fatalf("GET stream failed: %v", err)
	}
	defer getResp.Body.Close()
	getErr := make(chan error, 1)
	go func() {
		reader := bufio.NewReader(getResp.Body)
		for {
			msg, err := nextSSEMessage(reader)
			if err != nil {
				return
			}
			if msg.Method == "" {
				continue
			}
			if err := postServerResponse(testServer.URL, sessionID, msg.ID, roots); err != nil {
				select {
				case getErr <- err:
				default:
				}
			}
		}
	}()

	// Each tools/call comes back either as plain JSON, when no task's
	// request reached the POST stream, or as an SSE stream carrying the
	// requests that did, followed by the response. Answer the former.
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 7, "method": "tools/call",
		"params": map[string]any{"name": "spawn"},
	})
	for range calls {
		req, _ := http.NewRequest(http.MethodPost, testServer.URL, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set(HeaderKeySessionID, sessionID)
		resp, err := scopedRequestClient.Do(req)
		if err != nil {
			t.Fatalf("tools/call request failed: %v", err)
		}
		if resp.Header.Get("Content-Type") != "text/event-stream" {
			resp.Body.Close()
			continue
		}
		reader := bufio.NewReader(resp.Body)
		for {
			msg, err := nextSSEMessage(reader)
			if err != nil {
				t.Fatalf("reading POST stream: %v", err)
			}
			if msg.Method == "" {
				break // the tools/call response ends the POST stream
			}
			answerServerRequest(t, testServer.URL, sessionID, msg.ID, roots)
		}
		resp.Body.Close()
	}

	for range calls * tasksPerCall {
		if err := <-results; err != nil {
			t.Fatalf("a roots/list issued as its POST ended got no response: %v", err)
		}
	}
	select {
	case err := <-getErr:
		t.Fatalf("answering a roots/list on the GET stream: %v", err)
	default:
	}
}

func TestStreamableHTTPServer_RootsQueueFullWithoutReader(t *testing.T) {
	session := newStreamableHttpSession("roots-full", nil, nil, nil, nil, new(atomic.Int64))
	for i := 0; i < cap(session.rootsRequestChan); i++ {
		session.rootsRequestChan <- rootsRequestItem{
			requestID: int64(i),
			response:  make(chan samplingResponseItem, 1),
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	started := time.Now()
	_, err := session.ListRoots(ctx, mcp.ListRootsRequest{})
	if time.Since(started) > 200*time.Millisecond {
		t.Fatal("ListRoots blocked on a full queue with no reader")
	}
	if err == nil || !strings.Contains(err.Error(), "queue is full") {
		t.Fatalf("expected overload error, got %v", err)
	}
}

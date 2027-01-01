package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestStreamableHTTPSession_LateServerRequestFailsAfterCleanup(t *testing.T) {
	for _, tt := range serverRequestQueueCases() {
		for _, full := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/full queue %t", tt.name, full), func(t *testing.T) {
				srv := NewStreamableHTTPServer(NewMCPServer("test-server", "1.0.0"))
				session := srv.newSession("session-1")
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()

				if full {
					_, capacity := tt.queue(session)
					queued := make(chan error, capacity)
					fillServerRequestQueue(t, ctx, tt, session, queued)
					defer func() {
						for range capacity {
							assert.ErrorContains(t, <-queued, "was terminated")
						}
					}()
				}
				srv.cleanupSessionState(ctx, session.SessionID())

				late := make(chan error, 1)
				go func() { late <- tt.send(ctx, session) }()
				select {
				case err := <-late:
					require.ErrorContains(t, err, "was terminated")
				case <-time.After(time.Second):
					t.Fatal("request started after session cleanup is still waiting")
				}
			})
		}
	}
}

func TestStreamableHTTPSession_ReusedIDIsLiveAfterCleanup(t *testing.T) {
	for _, tt := range serverRequestQueueCases() {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewStreamableHTTPServer(NewMCPServer("test-server", "1.0.0"))
			ended := srv.newSession("session-1")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			srv.cleanupSessionState(ctx, "session-1")

			live := srv.newSession("session-1")
			go tt.answer(ctx, live)
			require.NoError(t, tt.send(ctx, live))
			require.ErrorContains(t, tt.send(ctx, ended), "was terminated")
		})
	}
}

func TestStreamableHTTPServer_LateServerRequestFailsAfterDelete(t *testing.T) {
	entered := make(chan struct{})
	deleted := make(chan struct{})
	result := make(chan error, 1)
	mcpServer := NewMCPServer("test-server", "1.0.0")
	mcpServer.AddTool(mcp.NewTool("late"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		close(entered)
		select {
		case <-deleted:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		_, err := mcpServer.RequestElicitation(ctx, mcp.ElicitationRequest{
			Params: mcp.ElicitationParams{Message: "Proceed?", RequestedSchema: map[string]any{"type": "object"}},
		})
		result <- err
		return mcp.NewToolResultText("done"), nil
	})
	testServer := httptest.NewServer(NewStreamableHTTPServer(mcpServer, WithStateful(true)))
	defer testServer.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	post := func(sessionID string, body map[string]any) (*http.Response, error) {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, testServer.URL, bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set(HeaderKeySessionID, sessionID)
		return http.DefaultClient.Do(req)
	}

	sessionID := initializeSession(t, testServer.URL)
	called := make(chan error, 1)
	go func() {
		resp, err := post(sessionID, map[string]any{
			"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": map[string]any{"name": "late"},
		})
		if err == nil {
			_, err = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		called <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("the tool was not called")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, testServer.URL, nil)
	require.NoError(t, err)
	req.Header.Set(HeaderKeySessionID, sessionID)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	close(deleted)

	select {
	case err := <-result:
		require.ErrorContains(t, err, "was terminated")
	case <-time.After(3 * time.Second):
		t.Fatal("request started after DELETE is still waiting")
	}
	require.NoError(t, <-called)
}

func TestStreamableHTTPSession_PostStreamRequestOutlivesGetStream(t *testing.T) {
	for _, tt := range serverRequestQueueCases() {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewStreamableHTTPServer(NewMCPServer("test-server", "1.0.0"))
			session := srv.newSession("session-1")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			srv.activeSessions.Store(session.SessionID(), session)

			onGET := make(chan error, 1)
			go func() { onGET <- tt.send(ctx, session) }()
			require.Eventually(t, func() bool {
				length, _ := tt.queue(session)
				return length == 1
			}, 5*time.Second, time.Millisecond)

			requests := make(chan *scopedRequest)
			scoped := &requestScopedSSE{session: session, requests: requests, done: make(chan struct{})}
			sent := make(chan error, 1)
			go func() { sent <- tt.send(context.WithValue(ctx, requestScopedSSEKey{}, scoped), session) }()
			select {
			case item := <-requests:
				item.delivered <- true
			case err := <-sent:
				t.Fatalf("request was not written to the POST stream: %v", err)
			}
			srv.disconnectGETStream(ctx, session.SessionID())
			require.Error(t, <-onGET)
			requireStillWaiting(t, sent)
			srv.cleanupSessionState(ctx, session.SessionID())
			require.ErrorContains(t, <-sent, "was terminated")
		})
	}
}

func TestStreamableHTTPServer_GETDisconnectKeepsRequestSentOnPOST(t *testing.T) {
	for _, tt := range []struct {
		name  string
		owner string
		opts  []StreamableHTTPOption
	}{
		{name: "plain"},
		{name: "owned", owner: "alice", opts: []StreamableHTTPOption{WithSessionOwner(headerSessionOwner)}},
		{name: "event store", opts: []StreamableHTTPOption{WithEventStore(NewInMemoryEventStore())}},
	} {
		for _, end := range []string{"answer", "delete"} {
			t.Run(tt.name+"/"+end, func(t *testing.T) {
				result := make(chan error, 1)
				mcpServer := NewMCPServer("test-server", "1.0.0", WithElicitation())
				mcpServer.AddTool(mcp.NewTool("ask"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					_, err := mcpServer.RequestElicitation(ctx, mcp.ElicitationRequest{
						Params: mcp.ElicitationParams{Message: "Proceed?", RequestedSchema: map[string]any{"type": "object"}},
					})
					result <- err
					return mcp.NewToolResultText("done"), nil
				})
				opts := slices.Clone(tt.opts)
				if end == "delete" {
					// The default session manager refuses DELETE with 405.
					opts = append(opts, WithStateful(true))
				}
				srv := NewStreamableHTTPServer(mcpServer, opts...)
				testServer := httptest.NewServer(srv)
				defer testServer.Close()
				defer testServer.CloseClientConnections()

				_, disconnect := openOwnerGET(t, testServer.URL, "", tt.owner, "")
				var sessionID string
				srv.activeSessions.Range(func(key, _ any) bool {
					sessionID, _ = key.(string)
					return false
				})
				require.NotEmpty(t, sessionID)
				call := postOwnerJSON(t, testServer.URL, sessionID, tt.owner, map[string]any{
					"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": map[string]any{"name": "ask"},
				})
				stream := bufio.NewReader(call.Body)
				var elicitation struct {
					ID     int64  `json:"id"`
					Method string `json:"method"`
				}
				readSSEData(t, stream, &elicitation)
				require.Equal(t, string(mcp.MethodElicitationCreate), elicitation.Method)

				disconnect()
				require.Eventually(t, func() bool {
					_, active := srv.activeSessions.Load(sessionID)
					return !active
				}, 5*time.Second, time.Millisecond)
				requireStillWaiting(t, result)

				if end == "delete" {
					req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, testServer.URL, nil)
					require.NoError(t, err)
					req.Header.Set(HeaderKeySessionID, sessionID)
					req.Header.Set(sessionOwnerHeader, tt.owner)
					resp, err := http.DefaultClient.Do(req)
					require.NoError(t, err)
					resp.Body.Close()
					require.Equal(t, http.StatusOK, resp.StatusCode)
					require.ErrorContains(t, <-result, "was terminated")
					require.Zero(t, ownerRecordCount(srv.sessionOwners))
					return
				}
				answer := postOwnerJSON(t, testServer.URL, sessionID, tt.owner, map[string]any{
					"jsonrpc": "2.0", "id": elicitation.ID, "result": map[string]any{"action": "accept", "content": map[string]any{}},
				})
				require.Equal(t, http.StatusAccepted, answer.StatusCode)
				require.NoError(t, <-result)
				var final struct {
					ID int64 `json:"id"`
				}
				readSSEData(t, stream, &final)
				require.Equal(t, int64(7), final.ID)
			})
		}
	}
}

// The servers here have no idle sweeper and get no DELETE, so only the POST
// itself can release what was kept for it.
func TestStreamableHTTPServer_RetainedStateIsReleasedAfterPOST(t *testing.T) {
	type elicitation struct {
		ID     int64  `json:"id"`
		Method string `json:"method"`
	}
	for _, tt := range []struct {
		name       string
		eventStore bool
		hangUp     bool
		reconnect  bool
	}{
		{name: "answered"},
		{name: "answered with event store", eventStore: true},
		{name: "client hangs up", hangUp: true},
		{name: "new GET stream", reconnect: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const owner = "alice"
			mcpServer := NewMCPServer("test-server", "1.0.0", WithElicitation())
			mcpServer.AddTool(mcp.NewTool("ask twice"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				for range 2 {
					if _, err := mcpServer.RequestElicitation(ctx, mcp.ElicitationRequest{
						Params: mcp.ElicitationParams{Message: "Proceed?", RequestedSchema: map[string]any{"type": "object"}},
					}); err != nil {
						return nil, err
					}
				}
				return mcp.NewToolResultText("done"), nil
			})
			opts := []StreamableHTTPOption{WithSessionOwner(headerSessionOwner)}
			if tt.eventStore {
				opts = append(opts, WithEventStore(NewInMemoryEventStore()))
			}
			srv := NewStreamableHTTPServer(mcpServer, opts...)
			testServer := httptest.NewServer(srv)
			defer testServer.Close()
			defer testServer.CloseClientConnections()

			active := func(sessionID string) bool {
				_, ok := srv.activeSessions.Load(sessionID)
				return ok
			}
			requireReleased := func() {
				require.Eventually(t, func() bool {
					streams := 0
					srv.resumableStreams.Range(func(_, _ any) bool { streams++; return true })
					return ownerRecordCount(srv.sessionOwners) == 0 && streams == 0
				}, 5*time.Second, time.Millisecond)
			}

			_, disconnect := openOwnerGET(t, testServer.URL, "", owner, "")
			var sessionID string
			srv.activeSessions.Range(func(key, _ any) bool {
				sessionID, _ = key.(string)
				return false
			})
			require.NotEmpty(t, sessionID)
			call := postOwnerJSON(t, testServer.URL, sessionID, owner, map[string]any{
				"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": map[string]any{"name": "ask twice"},
			})
			stream := bufio.NewReader(call.Body)
			var question elicitation
			readSSEData(t, stream, &question)
			disconnect()
			require.Eventually(t, func() bool { return !active(sessionID) }, 5*time.Second, time.Millisecond)

			if tt.hangUp {
				require.Equal(t, 1, ownerRecordCount(srv.sessionOwners))
				require.NoError(t, call.Body.Close())
				requireReleased()
				return
			}
			if tt.reconnect {
				_, disconnect = openOwnerGET(t, testServer.URL, sessionID, owner, "")
				require.True(t, active(sessionID))
			}
			for i := range 2 {
				if i > 0 {
					question = elicitation{}
					readSSEData(t, stream, &question)
				}
				require.Equal(t, string(mcp.MethodElicitationCreate), question.Method)
				answer := postOwnerJSON(t, testServer.URL, sessionID, owner, map[string]any{
					"jsonrpc": "2.0", "id": question.ID, "result": map[string]any{"action": "accept", "content": map[string]any{}},
				})
				require.Equal(t, http.StatusAccepted, answer.StatusCode)
			}
			var final struct {
				ID int64 `json:"id"`
			}
			readSSEData(t, stream, &final)
			require.Equal(t, int64(7), final.ID)

			if tt.reconnect {
				_, err := io.Copy(io.Discard, stream)
				require.NoError(t, err)
				require.Never(t, func() bool { return ownerRecordCount(srv.sessionOwners) == 0 }, 50*time.Millisecond, 5*time.Millisecond)
				disconnect()
			}
			requireReleased()
		})
	}
}

func TestStreamableHTTPServer_GETDisconnectBeforeFirstRequestOnPOST(t *testing.T) {
	for _, tt := range []struct {
		name   string
		ask    func(context.Context, *MCPServer) error
		result map[string]any // nil when the tool asks nothing
	}{
		{
			name: "sampling",
			ask: func(ctx context.Context, s *MCPServer) error {
				_, err := s.RequestSampling(ctx, mcp.CreateMessageRequest{})
				return err
			},
			result: map[string]any{"role": "assistant", "content": map[string]any{"type": "text", "text": "hi"}, "model": "m"},
		},
		{
			name: "elicitation",
			ask: func(ctx context.Context, s *MCPServer) error {
				_, err := s.RequestElicitation(ctx, mcp.ElicitationRequest{
					Params: mcp.ElicitationParams{Message: "Proceed?", RequestedSchema: map[string]any{"type": "object"}},
				})
				return err
			},
			result: map[string]any{"action": "accept", "content": map[string]any{}},
		},
		{
			name: "roots",
			ask: func(ctx context.Context, s *MCPServer) error {
				_, err := s.RequestRoots(ctx, mcp.ListRootsRequest{})
				return err
			},
			result: map[string]any{"roots": []any{}},
		},
		{
			name: "no request",
			ask:  func(context.Context, *MCPServer) error { return nil },
		},
	} {
		for _, eventStore := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/event store %t", tt.name, eventStore), func(t *testing.T) {
				const owner = "alice"
				started, proceed := make(chan struct{}), make(chan struct{})
				asked := make(chan error, 1)
				mcpServer := NewMCPServer("test-server", "1.0.0", WithElicitation(), WithRoots())
				mcpServer.EnableSampling()
				mcpServer.AddTool(mcp.NewTool("ask"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					close(started)
					<-proceed
					asked <- tt.ask(ctx, mcpServer)
					return mcp.NewToolResultText("done"), nil
				})
				opts := []StreamableHTTPOption{WithSessionOwner(headerSessionOwner)}
				if eventStore {
					opts = append(opts, WithEventStore(NewInMemoryEventStore()))
				}
				srv := NewStreamableHTTPServer(mcpServer, opts...)
				testServer := httptest.NewServer(srv)
				defer testServer.Close()
				defer testServer.CloseClientConnections()

				_, disconnect := openOwnerGET(t, testServer.URL, "", owner, "")
				var sessionID string
				srv.activeSessions.Range(func(key, _ any) bool {
					sessionID, _ = key.(string)
					return false
				})
				require.NotEmpty(t, sessionID)

				calls := make(chan *http.Response, 1)
				go func() {
					defer close(calls)
					calls <- postOwnerJSON(t, testServer.URL, sessionID, owner, map[string]any{
						"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": map[string]any{"name": "ask"},
					})
				}()
				<-started
				disconnect()
				require.Eventually(t, func() bool {
					_, active := srv.activeSessions.Load(sessionID)
					return !active
				}, 5*time.Second, time.Millisecond)
				close(proceed)

				call := <-calls
				require.NotNil(t, call)
				if tt.result != nil {
					stream := bufio.NewReader(call.Body)
					var question struct {
						ID     int64  `json:"id"`
						Method string `json:"method"`
					}
					readSSEData(t, stream, &question)
					require.NotEmpty(t, question.Method, "the tool call ended without asking")
					answer := postOwnerJSON(t, testServer.URL, sessionID, owner, map[string]any{
						"jsonrpc": "2.0", "id": question.ID, "result": tt.result,
					})
					require.Equal(t, http.StatusAccepted, answer.StatusCode)
					var final struct {
						ID int64 `json:"id"`
					}
					readSSEData(t, stream, &final)
					require.Equal(t, int64(7), final.ID)
				}
				require.NoError(t, <-asked)
				require.Eventually(t, func() bool {
					streams := 0
					srv.resumableStreams.Range(func(_, _ any) bool { streams++; return true })
					return ownerRecordCount(srv.sessionOwners) == 0 && streams == 0
				}, 5*time.Second, time.Millisecond)
			})
		}
	}
}

func TestPendingRequestTable_DropsUnusedLifetimes(t *testing.T) {
	table := newPendingRequestTable(nil)
	for i := range 100 {
		table.lifetime(fmt.Sprintf("session-%d", i))
	}
	require.Eventually(t, func() bool {
		runtime.GC()
		table.mu.Lock()
		defer table.mu.Unlock()
		return len(table.lifetimes) == 0
	}, 5*time.Second, 10*time.Millisecond)
}

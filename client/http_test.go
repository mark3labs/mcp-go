package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	servertest "github.com/mark3labs/mcp-go/server/servertest"
	"github.com/stretchr/testify/require"
)

func TestHTTPClient(t *testing.T) {
	hooks := &server.Hooks{}
	hooks.AddAfterCallTool(func(ctx context.Context, id any, message *mcp.CallToolRequest, result any) {
		clientSession := server.ClientSessionFromContext(ctx)
		// wait until all the notifications are handled
		for len(clientSession.NotificationChannel()) > 0 {
		}
		time.Sleep(time.Millisecond * 50)
	})

	// Create MCP server with capabilities
	mcpServer := server.NewMCPServer(
		"test-server",
		"1.0.0",
		server.WithToolCapabilities(true),
		server.WithHooks(hooks),
	)

	mcpServer.AddTool(
		mcp.NewTool("notify"),
		func(
			ctx context.Context,
			request mcp.CallToolRequest,
		) (*mcp.CallToolResult, error) {
			server := server.ServerFromContext(ctx)
			err := server.SendNotificationToClient(
				ctx,
				"notifications/progress",
				map[string]any{
					"progress":      10,
					"total":         10,
					"progressToken": 0,
				},
			)
			if err != nil {
				return nil, fmt.Errorf("failed to send notification: %w", err)
			}

			return mcp.NewToolResultText("notification sent successfully"), nil
		},
	)

	addServerToolfunc := func(name string) {
		mcpServer.AddTool(
			mcp.NewTool(name),
			func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				server := server.ServerFromContext(ctx)
				server.SendNotificationToAllClients("helloToEveryone", map[string]any{
					"message": "hello",
				})
				return mcp.NewToolResultText("done"), nil
			},
		)
	}

	testServer := servertest.NewTestStreamableHTTPServer(mcpServer)
	defer testServer.Close()

	initRequest := mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
			ClientInfo: mcp.Implementation{
				Name:    "test-client2",
				Version: "1.0.0",
			},
		},
	}

	t.Run("Can Configure a server with a pre-existing session", func(t *testing.T) {
		sessionID := uuid.NewString()
		client, err := NewStreamableHttpClient(testServer.URL, transport.WithSession(sessionID))
		if err != nil {
			t.Fatalf("create client failed %v", err)
		}
		if client.IsInitialized() != true {
			t.Fatalf("Client is not initialized")
		}
	})

	t.Run("Can receive notification from server", func(t *testing.T) {
		client, err := NewStreamableHttpClient(testServer.URL)
		if err != nil {
			t.Fatalf("create client failed %v", err)
			return
		}

		notificationNum := NewSafeMap()
		client.OnNotification(func(notification mcp.JSONRPCNotification) {
			notificationNum.Increment(notification.Method)
		})

		ctx := t.Context()

		if err := client.Start(ctx); err != nil {
			t.Fatalf("Failed to start client: %v", err)
			return
		}

		// Initialize
		_, err = client.Initialize(ctx, initRequest)
		if err != nil {
			t.Fatalf("Failed to initialize: %v\n", err)
		}

		t.Run("Can receive notifications related to the request", func(t *testing.T) {
			request := mcp.CallToolRequest{}
			request.Params.Name = "notify"
			result, err := client.CallTool(ctx, request)
			if err != nil {
				t.Fatalf("CallTool failed: %v", err)
			}

			if len(result.Content) != 1 {
				t.Errorf("Expected 1 content item, got %d", len(result.Content))
			}

			if n := notificationNum.Get("notifications/progress"); n != 1 {
				t.Errorf("Expected 1 progross notification item, got %d", n)
			}
			if n := notificationNum.Len(); n != 1 {
				t.Errorf("Expected 1 type of notification, got %d", n)
			}
		})

		t.Run("Can not receive global notifications from server by default", func(t *testing.T) {
			addServerToolfunc("hello1")
			time.Sleep(time.Millisecond * 50)

			helloNotifications := notificationNum.Get("hello1")
			if helloNotifications != 0 {
				t.Errorf("Expected 0 notification item, got %d", helloNotifications)
			}
		})

		t.Run("Can receive global notifications from server when WithContinuousListening enabled", func(t *testing.T) {

			client, err := NewStreamableHttpClient(testServer.URL,
				transport.WithContinuousListening())
			if err != nil {
				t.Fatalf("create client failed %v", err)
				return
			}
			defer client.Close()

			notificationNum := NewSafeMap()
			client.OnNotification(func(notification mcp.JSONRPCNotification) {
				notificationNum.Increment(notification.Method)
			})

			ctx := t.Context()

			if err := client.Start(ctx); err != nil {
				t.Fatalf("Failed to start client: %v", err)
				return
			}

			// Initialize
			_, err = client.Initialize(ctx, initRequest)
			if err != nil {
				t.Fatalf("Failed to initialize: %v\n", err)
			}

			// can receive normal notification
			request := mcp.CallToolRequest{}
			request.Params.Name = "notify"
			_, err = client.CallTool(ctx, request)
			if err != nil {
				t.Fatalf("CallTool failed: %v", err)
			}

			if n := notificationNum.Get("notifications/progress"); n != 1 {
				t.Errorf("Expected 1 progross notification item, got %d", n)
			}
			if n := notificationNum.Len(); n != 1 {
				t.Errorf("Expected 1 type of notification, got %d", n)
			}

			// can receive global notification
			addServerToolfunc("hello2")
			time.Sleep(time.Millisecond * 50) // wait for the notification to be sent as upper action is async

			n := notificationNum.Get("notifications/tools/list_changed")
			if n != 1 {
				t.Errorf("Expected 1 notification item, got %d, %v", n, notificationNum)
			}
		})

	})
}

type taskInputHandler struct {
	roots, sampling, elicitation *mcp.Meta
}

func (h *taskInputHandler) ListRoots(_ context.Context, req mcp.ListRootsRequest) (*mcp.ListRootsResult, error) {
	h.roots = req.Params.Meta
	return &mcp.ListRootsResult{Roots: []mcp.Root{{URI: "file:///reports"}}}, nil
}

func (h *taskInputHandler) CreateMessage(_ context.Context, req mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error) {
	h.sampling = req.Params.Meta
	return &mcp.CreateMessageResult{
		SamplingMessage: mcp.SamplingMessage{Role: mcp.RoleAssistant, Content: mcp.NewTextContent("ok")},
		Model:           "test-model",
	}, nil
}

func (h *taskInputHandler) Elicit(_ context.Context, req mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	h.elicitation = req.Params.Meta
	return &mcp.ElicitationResult{ElicitationResponse: mcp.ElicitationResponse{Action: mcp.ElicitationResponseActionAccept}}, nil
}

func TestStreamableHTTPTaskInputOnResultStream(t *testing.T) {
	srv := server.NewMCPServer("test", "1", server.WithTaskCapabilities(true, true, true))
	release := make(chan struct{})
	meta := mcp.NewMetaFromMap(map[string]any{"trace": "original"})
	srv.AddTool(mcp.NewTool("find", mcp.WithTaskSupport(mcp.TaskSupportOptional)),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if answer := server.RootsResponse(req.Params.InputResponses, "folders"); answer != nil {
				return mcp.NewToolResultText(answer.Roots[0].URI), nil
			}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return server.NewInputRequestBuilder("choose").
				Roots("folders").
				Sample("sample", mcp.CreateMessageParams{
					Messages: []mcp.SamplingMessage{{Role: mcp.RoleUser, Content: mcp.NewTextContent("hi")}}, MaxTokens: 10,
				}).
				Elicit("confirm", mcp.ElicitationParams{
					Message: "Continue?", RequestedSchema: map[string]any{"type": "object"}, Meta: meta,
				}).ToolResult(), nil
		})
	httpServer := servertest.NewTestStreamableHTTPServer(srv)
	defer httpServer.Close()
	tr, err := transport.NewStreamableHTTP(httpServer.URL)
	require.NoError(t, err)
	handler := &taskInputHandler{}
	c := NewClient(tr, WithProtocolVersion(mcp.ProtocolVersion20251125),
		WithRootsHandler(handler), WithSamplingHandler(handler), WithElicitationHandler(handler))
	defer c.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, c.Start(ctx))
	_, err = c.Initialize(ctx, mcp.InitializeRequest{Params: mcp.InitializeParams{
		ProtocolVersion: mcp.ProtocolVersion20251125, ClientInfo: mcp.Implementation{Name: "test", Version: "1"},
	}})
	require.NoError(t, err)
	created, err := c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "find", Task: &mcp.TaskParams{}}})
	require.NoError(t, err)
	close(release)
	require.NotNil(t, created.Task)
	id := created.Task.TaskId
	get := mcp.GetTaskRequest{Params: mcp.GetTaskParams{TaskId: id}}
	require.Eventually(t, func() bool {
		task, err := c.GetTask(ctx, get)
		return err == nil && task.Status == mcp.TaskStatusInputRequired
	}, 2*time.Second, 10*time.Millisecond)
	final, err := c.WaitForTask(ctx, get, 10*time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, mcp.TaskStatusCompleted, final.Status)
	result, err := c.TaskResult(ctx, mcp.TaskResultRequest{Params: mcp.TaskResultParams{TaskId: id}})
	require.NoError(t, err)
	require.Len(t, result.Content, 1)
	require.Equal(t, "file:///reports", result.Content[0].(mcp.TextContent).Text)
	for _, received := range []*mcp.Meta{handler.roots, handler.sampling, handler.elicitation} {
		require.Equal(t, mcp.RelatedTaskMeta(id), received.GetMetaField(mcp.RelatedTaskMetaKey))
	}
	require.Equal(t, "original", handler.elicitation.GetMetaField("trace"))
	require.Nil(t, meta.GetMetaField(mcp.RelatedTaskMetaKey))
}

type forwardSamplingResult struct{}

func (forwardSamplingResult) CreateMessage(_ context.Context, request mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error) {
	if len(request.Messages) != 2 {
		return nil, fmt.Errorf("expected tool use and result, got %d messages", len(request.Messages))
	}
	encoded, err := json.Marshal(request.Messages[1].Content)
	if err != nil {
		return nil, err
	}
	return &mcp.CreateMessageResult{
		SamplingMessage: mcp.SamplingMessage{Role: mcp.RoleAssistant, Content: mcp.NewTextContent(string(encoded))},
		Model:           "test-model",
	}, nil
}

func TestStreamableHTTPSamplingPreservesStructuredContent(t *testing.T) {
	const recordID int64 = 9007199254740993
	mcpServer := server.NewMCPServer("sampling", "1.0.0")
	mcpServer.EnableSampling()
	mcpServer.AddTool(mcp.NewTool("forward"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		result := mcp.NewToolResultContent("call", []mcp.Content{mcp.NewTextContent("found")}, false)
		result.StructuredContent = map[string]int64{"recordId": recordID}
		sample, err := mcpServer.RequestSampling(ctx, mcp.CreateMessageRequest{CreateMessageParams: mcp.CreateMessageParams{
			Messages: []mcp.SamplingMessage{
				{Role: mcp.RoleAssistant, Content: mcp.NewToolUseContent("call", "lookup", map[string]any{})},
				{Role: mcp.RoleUser, Content: result},
			},
			MaxTokens: 10,
		}})
		if err != nil {
			return nil, err
		}
		return mcp.NewToolResultText(mcp.GetTextFromContent(sample.Content)), nil
	})
	httpServer := servertest.NewTestStreamableHTTPServer(mcpServer)
	defer httpServer.Close()
	tr, err := transport.NewStreamableHTTP(httpServer.URL)
	require.NoError(t, err)
	c := NewClient(tr, WithProtocolVersion(mcp.ProtocolVersion20251125), WithSamplingHandler(forwardSamplingResult{}))
	defer c.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, c.Start(ctx))
	init, err := c.Initialize(ctx, mcp.InitializeRequest{Params: mcp.InitializeParams{
		ProtocolVersion: mcp.ProtocolVersion20251125, ClientInfo: mcp.Implementation{Name: "test-client", Version: "1.0.0"},
	}})
	require.NoError(t, err)
	require.Equal(t, mcp.ProtocolVersion20251125, init.ProtocolVersion)

	result, err := c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "forward"}})
	require.NoError(t, err)
	require.False(t, result.IsError)
	require.Len(t, result.Content, 1)
	var forwarded struct {
		StructuredContent map[string]int64 `json:"structuredContent"`
	}
	require.NoError(t, json.Unmarshal([]byte(mcp.GetTextFromContent(result.Content[0])), &forwarded))
	require.Equal(t, recordID, forwarded.StructuredContent["recordId"])
}

func TestHTTPClientDoesNotForwardServerReceivedHeaders(t *testing.T) {
	backendServer := server.NewMCPServer(
		"backend",
		"1.0.0",
		server.WithToolCapabilities(true),
	)

	var received http.Header
	backendServer.AddTool(
		mcp.NewTool("echo"),
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			received = request.Header.Clone()
			return mcp.NewToolResultText("ok"), nil
		},
	)

	backendHTTP := servertest.NewTestStreamableHTTPServer(backendServer)
	defer backendHTTP.Close()

	backendClient, err := NewStreamableHttpClient(backendHTTP.URL)
	require.NoError(t, err)
	defer backendClient.Close()
	require.NoError(t, backendClient.Start(t.Context()))
	_, err = backendClient.Initialize(t.Context(), mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
			ClientInfo: mcp.Implementation{
				Name:    "proxy-client",
				Version: "1.0.0",
			},
		},
	})
	require.NoError(t, err)

	proxyServer := server.NewMCPServer(
		"proxy",
		"1.0.0",
		server.WithToolCapabilities(true),
	)
	proxyServer.AddTool(
		mcp.NewTool("echo"),
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return backendClient.CallTool(ctx, request)
		},
	)
	proxyHTTP := servertest.NewTestStreamableHTTPServer(proxyServer)
	defer proxyHTTP.Close()

	endClient, err := NewStreamableHttpClient(proxyHTTP.URL)
	require.NoError(t, err)
	defer endClient.Close()
	require.NoError(t, endClient.Start(t.Context()))
	_, err = endClient.Initialize(t.Context(), mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
			ClientInfo: mcp.Implementation{
				Name:    "end-client",
				Version: "1.0.0",
			},
		},
	})
	require.NoError(t, err)

	_, err = endClient.CallTool(t.Context(), mcp.CallToolRequest{
		Header: http.Header{
			"Accept-Encoding": {"gzip, deflate"},
			"Authorization":   {"Bearer inbound-token"},
			"Cookie":          {"session=inbound"},
			"X-Proxy-Auth":    {"proxy-secret"},
		},
		Params: mcp.CallToolParams{
			Name: "echo",
		},
	})
	require.NoError(t, err)

	require.NotContains(t, received.Values("Accept-Encoding"), "gzip, deflate")
	require.Empty(t, received.Values("Authorization"))
	require.Empty(t, received.Values("Cookie"))
	require.Empty(t, received.Values("X-Proxy-Auth"))
	require.Equal(t, "application/json", received.Get("Content-Type"))

	explicitRequest := mcp.CallToolRequest{
		Header: http.Header{
			"X-Backend-Auth": {"allowed"},
		},
		Params: mcp.CallToolParams{
			Name: "echo",
		},
	}

	_, err = backendClient.CallTool(t.Context(), explicitRequest)
	require.NoError(t, err)
	require.Equal(t, "allowed", received.Get("X-Backend-Auth"))
}

type SafeMap struct {
	mu   sync.RWMutex
	data map[string]int
}

func NewSafeMap() *SafeMap {
	return &SafeMap{
		data: make(map[string]int),
	}
}

func (sm *SafeMap) Increment(key string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.data[key]++
}

func (sm *SafeMap) Get(key string) int {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.data[key]
}

func (sm *SafeMap) Len() int {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return len(sm.data)
}

// After the server ends a session, the caller re-initializes, and the
// server/discover probe finds a server on protocol version 2026-07-28, which
// has no sessions. Requests go out again.
func TestStreamableHTTP_ReinitializeOnTheModernProtocol(t *testing.T) {
	mcpServer := server.NewMCPServer("test-server", "1.0.0", server.WithToolCapabilities(true))
	httpServer := servertest.NewTestStreamableHTTPServer(mcpServer, server.WithStateful(true))
	defer httpServer.Close()
	c, err := NewStreamableHttpClient(httpServer.URL)
	require.NoError(t, err)
	defer c.Close()
	ctx := t.Context()
	require.NoError(t, c.Start(ctx))

	legacy := mcp.InitializeRequest{}
	legacy.Params.ProtocolVersion = mcp.LATEST_LEGACY_PROTOCOL_VERSION
	legacy.Params.ClientInfo = mcp.Implementation{Name: "test-client", Version: "1.0.0"}
	_, err = c.Initialize(ctx, legacy)
	require.NoError(t, err)
	sessionID := c.GetSessionId()
	require.NotEmpty(t, sessionID)

	// End the session, as the server does when it expires one.
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, httpServer.URL, nil)
	require.NoError(t, err)
	req.Header.Set(transport.HeaderKeySessionID, sessionID)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	_, err = c.ListTools(ctx, mcp.ListToolsRequest{})
	require.ErrorIs(t, err, transport.ErrSessionTerminated)

	modern := mcp.InitializeRequest{}
	modern.Params.ClientInfo = mcp.Implementation{Name: "test-client", Version: "1.0.0"}
	result, err := c.Initialize(ctx, modern)
	require.NoError(t, err)
	require.Equal(t, mcp.ProtocolVersion20260728, result.ProtocolVersion)
	_, err = c.ListTools(ctx, mcp.ListToolsRequest{})
	require.NoError(t, err)
}

func TestHTTPClientContinuousListeningThroughLoggingTransport(t *testing.T) {
	mcpServer := server.NewMCPServer("test-server", "1.0.0", server.WithToolCapabilities(true))
	streamable := server.NewStreamableHTTPServer(mcpServer)
	listening := make(chan struct{})
	var listenOnce sync.Once
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			listenOnce.Do(func() { close(listening) })
		}
		streamable.ServeHTTP(w, r)
	}))
	defer testServer.Close()

	inner, err := transport.NewStreamableHTTP(testServer.URL, transport.WithContinuousListening())
	require.NoError(t, err)
	client := NewClient(transport.NewLogging(inner, slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer client.Close()

	notifications := make(chan string, 10)
	client.OnNotification(func(notification mcp.JSONRPCNotification) {
		notifications <- notification.Method
	})

	ctx := t.Context()
	require.NoError(t, client.Start(ctx))
	_, err = client.Initialize(ctx, mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ClientInfo: mcp.Implementation{Name: "test-client", Version: "1.0.0"},
		},
	})
	require.NoError(t, err)

	// Continuous listening needs the standalone GET stream, so the wrapped
	// transport must keep the client on a legacy protocol version.
	require.False(t, mcp.IsModernProtocol(client.ProtocolVersion()), "negotiated %s", client.ProtocolVersion())

	// The session is registered at initialize and buffers notifications, so
	// once the GET has reached the server the broadcast cannot be missed.
	select {
	case <-listening:
	case <-time.After(2 * time.Second):
		t.Fatal("client never opened the continuous listening stream")
	}
	mcpServer.AddTool(mcp.NewTool("late"), func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})

	select {
	case method := <-notifications:
		require.Equal(t, "notifications/tools/list_changed", method)
	case <-time.After(2 * time.Second):
		t.Fatal("no notification received over the continuous listening stream")
	}
}

package client

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// promptly is shorter than the time one handler call can hold back a response.
const promptly = 800 * time.Millisecond

func startInProcessOrderClient(t *testing.T, s *server.MCPServer) *Client {
	t.Helper()
	c, err := NewInProcessClient(s)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.Start(t.Context()))
	init := mcp.InitializeRequest{}
	init.Params.ProtocolVersion = mcp.LATEST_LEGACY_PROTOCOL_VERSION
	_, err = c.Initialize(t.Context(), init)
	require.NoError(t, err)
	return c
}

func callTool(t *testing.T, c *Client, name string) {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Name = name
	_, err := c.CallTool(t.Context(), req)
	require.NoError(t, err)
}

func TestInProcessClient_RequestNotificationsArriveBeforeResult(t *testing.T) {
	s := server.NewMCPServer("test", "1")
	s.AddTool(mcp.NewTool("work"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		for i := 1; i <= 5; i++ {
			err := server.ServerFromContext(ctx).SendNotificationToClient(ctx, string(mcp.MethodNotificationProgress), map[string]any{"progressToken": "p", "progress": i})
			if err != nil {
				return nil, err
			}
		}
		return mcp.NewToolResultText("done"), nil
	})
	c := startInProcessOrderClient(t, s)

	var mu sync.Mutex
	var got []any
	c.OnNotification(func(n mcp.JSONRPCNotification) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, n.Params.AdditionalFields["progress"])
	})

	for range 50 {
		mu.Lock()
		got = nil
		mu.Unlock()

		callTool(t, c, "work")

		mu.Lock()
		require.Equal(t, []any{1, 2, 3, 4, 5}, got)
		mu.Unlock()
	}
}

func TestInProcessClient_NotificationArrivesWhileToolRuns(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseTool := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseTool)

	s := server.NewMCPServer("test", "1")
	s.AddTool(mcp.NewTool("work"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		err := server.ServerFromContext(ctx).SendNotificationToClient(ctx, string(mcp.MethodNotificationProgress), map[string]any{"progressToken": "p", "progress": 1})
		if err != nil {
			return nil, err
		}
		<-release
		return mcp.NewToolResultText("done"), nil
	})
	c := startInProcessOrderClient(t, s)

	got := make(chan struct{}, 1)
	c.OnNotification(func(mcp.JSONRPCNotification) { got <- struct{}{} })

	called := make(chan error, 1)
	go func() {
		req := mcp.CallToolRequest{}
		req.Params.Name = "work"
		_, err := c.CallTool(t.Context(), req)
		called <- err
	}()

	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("progress did not reach the client while the tool was running")
	}
	releaseTool()
	select {
	case err := <-called:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("CallTool did not return")
	}
}

func TestInProcessClient_NotificationHandlerCanCallServer(t *testing.T) {
	s := server.NewMCPServer("test", "1")
	s.AddTool(mcp.NewTool("work"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		err := server.ServerFromContext(ctx).SendNotificationToClient(ctx, string(mcp.MethodNotificationProgress), map[string]any{"progressToken": "p", "progress": 1})
		return mcp.NewToolResultText("done"), err
	})
	c := startInProcessOrderClient(t, s)

	listed := make(chan error, 1)
	c.OnNotification(func(mcp.JSONRPCNotification) {
		_, err := c.ListTools(t.Context(), mcp.ListToolsRequest{})
		listed <- err
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		callTool(t, c, "work")
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("CallTool did not return")
	}
	select {
	case err := <-listed:
		require.NoError(t, err)
	default:
		t.Fatal("notification handler did not run before CallTool returned")
	}
}

func TestInProcessClient_NotificationHandlerCanSendForSameRequest(t *testing.T) {
	progress := func(ctx context.Context, n int) error {
		return server.ServerFromContext(ctx).SendNotificationToClient(ctx, string(mcp.MethodNotificationProgress), map[string]any{"progressToken": "p", "progress": n})
	}
	requestCtx := make(chan context.Context, 1)
	handlerSent := make(chan struct{})
	s := server.NewMCPServer("test", "1")
	s.AddTool(mcp.NewTool("work"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		requestCtx <- ctx
		if err := progress(ctx, 1); err != nil {
			return nil, err
		}
		select {
		case <-handlerSent:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return mcp.NewToolResultText("done"), progress(ctx, 4)
	})
	c := startInProcessOrderClient(t, s)

	var mu sync.Mutex
	var got []any
	var sendErrs []error
	c.OnNotification(func(n mcp.JSONRPCNotification) {
		mu.Lock()
		got = append(got, n.Params.AdditionalFields["progress"])
		first := len(got) == 1
		mu.Unlock()
		if !first {
			return
		}
		ctx := <-requestCtx
		for _, next := range []int{2, 3} {
			err := progress(ctx, next)
			mu.Lock()
			sendErrs = append(sendErrs, err)
			mu.Unlock()
		}
		close(handlerSent)
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		callTool(t, c, "work")
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("CallTool did not return after the handler sent for the same request")
	}

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []error{nil, nil}, sendErrs)
	require.Equal(t, []any{1, 2, 3, 4}, got)
}

func TestInProcessClient_BlockedNotificationHandlerDoesNotOutliveContext(t *testing.T) {
	s := server.NewMCPServer("test", "1")
	s.AddTool(mcp.NewTool("work"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		err := server.ServerFromContext(ctx).SendNotificationToClient(ctx, string(mcp.MethodNotificationProgress), map[string]any{"progressToken": "p", "progress": 1})
		return mcp.NewToolResultText("done"), err
	})
	c := startInProcessOrderClient(t, s)

	callReturned := make(chan struct{})
	var unblockOnce sync.Once
	unblock := func() { unblockOnce.Do(func() { close(callReturned) }) }
	t.Cleanup(unblock)
	handled := make(chan struct{})
	c.OnNotification(func(mcp.JSONRPCNotification) {
		<-callReturned
		close(handled)
	})

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		req := mcp.CallToolRequest{}
		req.Params.Name = "work"
		_, _ = c.CallTool(ctx, req)
	}()
	select {
	case <-done:
	case <-time.After(promptly):
		t.Fatal("CallTool waited for a blocked notification handler after its context was done")
	}

	unblock()
	select {
	case <-handled:
	case <-time.After(5 * time.Second):
		t.Fatal("the notification handler did not finish")
	}
}

func TestInProcessClient_NotificationHandlerIsNotCalledConcurrently(t *testing.T) {
	const calls, each = 8, 5
	s := server.NewMCPServer("test", "1")
	s.AddTool(mcp.NewTool("work"), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		for i := range each {
			err := server.ServerFromContext(ctx).SendNotificationToClient(ctx, string(mcp.MethodNotificationProgress), map[string]any{"progressToken": req.GetInt("call", -1), "progress": i})
			if err != nil {
				return nil, err
			}
		}
		return mcp.NewToolResultText("done"), nil
	})
	c := startInProcessOrderClient(t, s)

	var running atomic.Int32
	var overlapped atomic.Bool
	handled := make(chan map[string]any, calls*each)
	c.OnNotification(func(n mcp.JSONRPCNotification) {
		if running.Add(1) != 1 {
			overlapped.Store(true)
		}
		time.Sleep(time.Millisecond)
		running.Add(-1)
		handled <- n.Params.AdditionalFields
	})

	errs := make(chan error, calls)
	for call := range calls {
		go func() {
			req := mcp.CallToolRequest{}
			req.Params.Name = "work"
			req.Params.Arguments = map[string]any{"call": call}
			_, err := c.CallTool(t.Context(), req)
			errs <- err
		}()
	}
	for range calls {
		require.NoError(t, <-errs)
	}
	next := make(map[any]int)
	for range calls * each {
		select {
		case n := <-handled:
			token := n["progressToken"]
			require.Equal(t, next[token], n["progress"], "call %v", token)
			next[token]++
		case <-time.After(5 * time.Second):
			t.Fatal("not every notification was delivered")
		}
	}
	require.False(t, overlapped.Load(), "the handler ran on two goroutines at once")
}

func TestInProcessClient_SlowNotificationHandlerIsBounded(t *testing.T) {
	const sends = 1000
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseHandler)

	s := server.NewMCPServer("test", "1")
	refused := make(chan int, 1)
	s.AddTool(mcp.NewTool("work"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		send := func() error {
			return server.ServerFromContext(ctx).SendNotificationToClient(ctx, "notifications/test", nil)
		}
		if err := send(); err != nil {
			return nil, err
		}
		<-entered
		count := 0
		for range sends {
			if err := send(); errors.Is(err, server.ErrNotificationChannelBlocked) {
				count++
			}
		}
		refused <- count
		return mcp.NewToolResultText("done"), nil
	})
	c := startInProcessOrderClient(t, s)

	var delivered atomic.Int32
	c.OnNotification(func(mcp.JSONRPCNotification) {
		if delivered.Add(1) == 1 {
			close(entered)
			<-release
		}
	})

	called := make(chan error, 1)
	go func() {
		req := mcp.CallToolRequest{}
		req.Params.Name = "work"
		_, err := c.CallTool(t.Context(), req)
		called <- err
	}()

	var count int
	select {
	case count = <-refused:
	case <-time.After(5 * time.Second):
		t.Fatal("sending waited for the blocked handler")
	}
	require.Positive(t, count, "the queue grew without a bound")
	select {
	case err := <-called:
		t.Fatalf("CallTool returned before its notifications were delivered: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	releaseHandler()
	select {
	case err := <-called:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("CallTool did not return")
	}
	require.Equal(t, int32(1+sends-count), delivered.Load())
}

func TestInProcessClient_NotificationHandlerCanCallToolThatNotifies(t *testing.T) {
	notify := func(ctx context.Context, method string) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("done"), server.ServerFromContext(ctx).SendNotificationToClient(ctx, method, nil)
	}
	s := server.NewMCPServer("test", "1")
	s.AddTool(mcp.NewTool("outer"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return notify(ctx, "notifications/outer")
	})
	s.AddTool(mcp.NewTool("inner"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return notify(ctx, "notifications/inner")
	})
	c := startInProcessOrderClient(t, s)

	got := make(chan string, 4)
	c.OnNotification(func(n mcp.JSONRPCNotification) {
		if n.Method == "notifications/outer" {
			req := mcp.CallToolRequest{}
			req.Params.Name = "inner"
			if _, err := c.CallTool(context.WithoutCancel(t.Context()), req); err != nil {
				got <- err.Error()
			}
		}
		got <- n.Method
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		callTool(t, c, "outer")
	}()
	select {
	case <-done:
	case <-time.After(promptly):
		t.Fatal("a tool call made by the notification handler did not return")
	}
	for _, want := range []string{"notifications/outer", "notifications/inner"} {
		select {
		case method := <-got:
			require.Equal(t, want, method)
		case <-time.After(5 * time.Second):
			t.Fatalf("%s was not delivered", want)
		}
	}
}

func TestInProcessClient_HandlerCanWaitForRequestAlreadyNotified(t *testing.T) {
	first := make(chan struct{})
	second := make(chan struct{})
	s := server.NewMCPServer("test", "1")
	s.AddTool(mcp.NewTool("work"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if err := server.ServerFromContext(ctx).SendNotificationToClient(ctx, "notifications/first", nil); err != nil {
			return nil, err
		}
		select {
		case <-second:
		case <-ctx.Done():
		}
		return mcp.NewToolResultText("done"), nil
	})
	c := startInProcessOrderClient(t, s)

	called := make(chan struct{})
	c.OnNotification(func(n mcp.JSONRPCNotification) {
		switch n.Method {
		case "notifications/first":
			close(first)
		case "notifications/second":
			close(second)
			select {
			case <-called:
			case <-t.Context().Done():
			}
		}
	})
	go func() {
		defer close(called)
		req := mcp.CallToolRequest{}
		req.Params.Name = "work"
		_, _ = c.CallTool(t.Context(), req)
	}()
	select {
	case <-first:
	case <-time.After(5 * time.Second):
		t.Fatal("the first notification was not delivered")
	}
	s.SendNotificationToAllClients("notifications/second", nil)
	select {
	case <-called:
	case <-time.After(promptly):
		t.Fatal("CallTool waited for a handler call that is not for its notification")
	}
}

func TestInProcessClient_HandlerCanWaitForRequestInProgress(t *testing.T) {
	for _, waitsOn := range []string{"notifications/own", "notifications/other"} {
		t.Run(waitsOn, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := server.NewMCPServer("test", "1")
				s.AddTool(mcp.NewTool("work"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					s.SendNotificationToAllClients("notifications/other", nil)
					for _, method := range []string{"notifications/own", "notifications/last"} {
						if err := s.SendNotificationToClient(ctx, method, nil); err != nil {
							return nil, err
						}
					}
					return mcp.NewToolResultText("done"), nil
				})
				c := startInProcessOrderClient(t, s)

				called := make(chan error, 1)
				var callErr error
				got := make(chan string, 3)
				c.OnNotification(func(n mcp.JSONRPCNotification) {
					if n.Method == waitsOn {
						select {
						case callErr = <-called:
						case <-time.After(time.Minute):
							callErr = errors.New("CallTool waited for the handler that waits for it")
						}
					}
					got <- n.Method
				})
				go func() {
					req := mcp.CallToolRequest{}
					req.Params.Name = "work"
					_, err := c.CallTool(t.Context(), req)
					called <- err
				}()
				for _, want := range []string{"notifications/other", "notifications/own", "notifications/last"} {
					require.Equal(t, want, <-got)
				}
				require.NoError(t, callErr)
			})
		})
	}
}

func TestInProcessClient_RequestCompletesWhenItsNotificationIsReadElsewhere(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := server.NewMCPServer("test", "1")
		s.AddTool(mcp.NewTool("work"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			s.SendNotificationToAllClients("notifications/first", nil)
			synctest.Wait()
			if err := s.SendNotificationToClient(ctx, "notifications/own", nil); err != nil {
				return nil, err
			}
			session := server.ClientSessionFromContext(ctx).(*server.InProcessSession)
			n := <-session.ClientNotifications()
			return mcp.NewToolResultText(n.Method), nil
		})
		c := startInProcessOrderClient(t, s)
		c.OnNotification(func(mcp.JSONRPCNotification) { time.Sleep(100 * time.Millisecond) })

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		req := mcp.CallToolRequest{}
		req.Params.Name = "work"
		res, err := c.CallTool(ctx, req)
		require.NoError(t, err)
		require.NoError(t, ctx.Err())
		require.Equal(t, "notifications/own", res.Content[0].(mcp.TextContent).Text)
	})
}

func TestInProcessClient_SlowNotificationHandlersKeepOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const sends = 5
		s := server.NewMCPServer("test", "1")
		s.AddTool(mcp.NewTool("work"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			for range sends {
				if err := s.SendNotificationToClient(ctx, "notifications/test", nil); err != nil {
					return nil, err
				}
			}
			return mcp.NewToolResultText("done"), nil
		})
		c := startInProcessOrderClient(t, s)
		var handled atomic.Int32
		c.OnNotification(func(mcp.JSONRPCNotification) {
			time.Sleep(900 * time.Millisecond)
			handled.Add(1)
		})

		callTool(t, c, "work")
		require.Equal(t, int32(sends), handled.Load())
	})
}

func TestInProcessClient_RequestDuringRegistrationKeepsOrder(t *testing.T) {
	var c *Client
	var got []string
	var callErr error
	var atReturn int
	hooks := &server.Hooks{}
	hooks.AddOnRegisterSession(func(ctx context.Context, _ server.ClientSession) {
		_, callErr = c.GetTransport().SendRequest(ctx, transport.JSONRPCRequest{
			JSONRPC: mcp.JSONRPC_VERSION,
			ID:      mcp.NewRequestId(int64(1)),
			Method:  string(mcp.MethodPing),
		})
		atReturn = len(got)
	})
	hooks.AddBeforePing(func(ctx context.Context, _ any, _ *mcp.PingRequest) {
		session := server.ClientSessionFromContext(ctx).(*server.InProcessSession)
		session.Initialize()
		_ = server.ServerFromContext(ctx).SendNotificationToClient(ctx, "notifications/test", nil)
	})
	s := server.NewMCPServer("test", "1", server.WithHooks(hooks))
	c, err := NewInProcessClient(s)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	c.GetTransport().SetNotificationHandler(func(n mcp.JSONRPCNotification) {
		time.Sleep(5 * time.Millisecond)
		got = append(got, n.Method)
	})

	require.NoError(t, c.Start(t.Context()))
	require.NoError(t, callErr)
	require.Equal(t, 1, atReturn, "the response came before its notification")
}

func TestInProcessClient_CloseReleasesRequestWaitingForHandler(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	s := server.NewMCPServer("test", "1")
	s.AddTool(mcp.NewTool("work"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("done"), server.ServerFromContext(ctx).SendNotificationToClient(ctx, "notifications/test", nil)
	})
	c := startInProcessOrderClient(t, s)
	c.OnNotification(func(mcp.JSONRPCNotification) {
		close(entered)
		<-release
	})

	called := make(chan struct{})
	go func() {
		defer close(called)
		req := mcp.CallToolRequest{}
		req.Params.Name = "work"
		_, _ = c.CallTool(t.Context(), req)
	}()
	<-entered
	require.NoError(t, c.Close())
	select {
	case <-called:
	case <-time.After(promptly):
		t.Fatal("CallTool kept waiting for the handler after Close")
	}
}

func TestInProcessClient_NotificationAfterRequestEndsIsQueued(t *testing.T) {
	release := make(chan struct{})
	s := server.NewMCPServer("test", "1")
	s.AddTool(mcp.NewTool("work"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		srv := server.ServerFromContext(ctx)
		later := context.WithoutCancel(ctx)
		go func() {
			<-release
			_ = srv.SendNotificationToClient(later, "notifications/late", nil)
		}()
		return mcp.NewToolResultText("done"), nil
	})
	c := startInProcessOrderClient(t, s)

	got := make(chan string, 1)
	c.OnNotification(func(n mcp.JSONRPCNotification) { got <- n.Method })

	callTool(t, c, "work")
	close(release)

	select {
	case method := <-got:
		require.Equal(t, "notifications/late", method)
	case <-time.After(5 * time.Second):
		t.Fatal("notification sent after the request ended was not delivered")
	}
}

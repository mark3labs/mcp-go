package server

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

// rateLimitTestServer builds a server with the limiter installed and one
// counting tool named "ping".
func rateLimitTestServer(t *testing.T, opts RateLimitOpts) (*MCPServer, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	s := NewMCPServer("rate-limit-test", "1.0.0", WithRateLimit(opts))
	s.AddTool(mcp.NewTool("ping"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		calls.Add(1)
		return mcp.NewToolResultText("pong"), nil
	})
	return s, &calls
}

// rateLimitSessionContext returns a context carrying a client session. The
// server argument is accepted so call sites read like MCPServer.WithContext.
func rateLimitSessionContext(_ *MCPServer, sessionID string) context.Context {
	return context.WithValue(context.Background(), clientSessionKey{}, fakeSession{
		sessionID:           sessionID,
		notificationChannel: make(chan mcp.JSONRPCNotification, 1),
		initialized:         true,
	})
}

// callRateLimitedTool invokes the counting tool through the real tool dispatch
// path, which composes the rate-limit middleware exactly as production does.
func callRateLimitedTool(t *testing.T, s *MCPServer, ctx context.Context, id int) (*mcp.CallToolResult, *requestError) {
	t.Helper()
	result, reqErr := s.handleToolCall(ctx, id, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "ping"},
	})
	if reqErr != nil {
		return nil, reqErr
	}
	callResult, ok := result.(*mcp.CallToolResult)
	require.Truef(t, ok, "expected *mcp.CallToolResult, got %T", result)
	return callResult, nil
}

func TestWithRateLimit_DeniesAfterBurst(t *testing.T) {
	const burst = 3
	s, calls := rateLimitTestServer(t, RateLimitOpts{
		PerSessionRPS:   rate.Limit(0.0001), // no meaningful refill during the test
		PerSessionBurst: burst,
	})
	ctx := rateLimitSessionContext(s, "sess-burst")

	for i := range burst {
		result, reqErr := callRateLimitedTool(t, s, ctx, i)
		require.Nilf(t, reqErr, "call %d should be allowed", i+1)
		require.False(t, result.IsError)
	}
	require.Equal(t, int64(burst), calls.Load(), "exactly the burst should reach the handler")

	result, reqErr := callRateLimitedTool(t, s, ctx, burst)
	require.Nil(t, result, "a denied call produces no tool result")
	require.NotNil(t, reqErr, "call burst+1 should be denied")
	assert.Equal(t, RateLimitExceededCode, reqErr.code)
	assert.Contains(t, reqErr.Error(), "rate limit exceeded")
	assert.Equal(t, int64(burst), calls.Load(), "the denied call must not reach the handler")
}

func TestWithRateLimit_PerSessionIsolation(t *testing.T) {
	const burst = 2
	s, calls := rateLimitTestServer(t, RateLimitOpts{
		PerSessionRPS:   rate.Limit(0.0001),
		PerSessionBurst: burst,
	})
	ctxA := rateLimitSessionContext(s, "session-a")
	ctxB := rateLimitSessionContext(s, "session-b")

	for i := range burst {
		_, reqErr := callRateLimitedTool(t, s, ctxA, i)
		require.Nilf(t, reqErr, "A call %d", i+1)
	}
	_, reqErr := callRateLimitedTool(t, s, ctxA, burst)
	require.NotNil(t, reqErr, "session A should be exhausted")

	for i := range burst {
		result, reqErr := callRateLimitedTool(t, s, ctxB, i)
		require.Nilf(t, reqErr, "B call %d must not be affected by A's exhaustion", i+1)
		require.False(t, result.IsError)
	}
	assert.Equal(t, int64(2*burst), calls.Load())
}

func TestWithRateLimit_GlobalCeiling(t *testing.T) {
	const globalBurst = 2
	s, calls := rateLimitTestServer(t, RateLimitOpts{
		PerSessionRPS:   rate.Limit(1000),
		PerSessionBurst: 100,
		GlobalRPS:       rate.Limit(0.0001),
		GlobalBurst:     globalBurst,
	})

	for i := range globalBurst {
		_, reqErr := callRateLimitedTool(t, s, rateLimitSessionContext(s, "global-"+string(rune('a'+i))), i)
		require.Nilf(t, reqErr, "call %d should pass the global ceiling", i+1)
	}

	for i := globalBurst; i < globalBurst+3; i++ {
		_, reqErr := callRateLimitedTool(t, s, rateLimitSessionContext(s, "global-"+string(rune('a'+i))), i)
		require.NotNil(t, reqErr, "call %d should be denied by the global ceiling", i+1)
		assert.Equal(t, RateLimitExceededCode, reqErr.code)
	}
	assert.Equal(t, int64(globalBurst), calls.Load())
}

func TestWithRateLimit_CustomKeyAndDeny(t *testing.T) {
	const burst = 1
	var handlerCalls atomic.Int64
	var denyKeysMu sync.Mutex
	var denyKeys []string

	s := NewMCPServer("rate-limit-test", "1.0.0", WithRateLimit(RateLimitOpts{
		PerSessionRPS:   rate.Limit(0.0001),
		PerSessionBurst: burst,
		KeyFunc: func(context.Context, mcp.CallToolRequest) string {
			return "shared-key"
		},
		OnDeny: func(_ context.Context, _ mcp.CallToolRequest, key string) (*mcp.CallToolResult, error) {
			denyKeysMu.Lock()
			denyKeys = append(denyKeys, key)
			denyKeysMu.Unlock()
			return mcp.NewToolResultText("custom denial"), nil
		},
	}))
	s.AddTool(mcp.NewTool("ping"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		handlerCalls.Add(1)
		return mcp.NewToolResultText("pong"), nil
	})

	_, reqErr := callRateLimitedTool(t, s, rateLimitSessionContext(s, "first"), 1)
	require.Nil(t, reqErr)

	// A different session still hits the constant KeyFunc's bucket.
	result, reqErr := callRateLimitedTool(t, s, rateLimitSessionContext(s, "second"), 2)
	require.Nil(t, reqErr, "custom OnDeny returns a result, not an error")
	require.NotNil(t, result)
	assert.False(t, result.IsError)
	require.Len(t, result.Content, 1)
	text, ok := result.Content[0].(mcp.TextContent)
	require.True(t, ok)
	assert.Equal(t, "custom denial", text.Text)

	denyKeysMu.Lock()
	assert.Equal(t, []string{"shared-key"}, denyKeys)
	denyKeysMu.Unlock()
	assert.Equal(t, int64(1), handlerCalls.Load(), "the denied call must not reach the handler")
}

func TestWithRateLimit_CustomOnDenyError(t *testing.T) {
	sentinel := errors.New("custom denied")
	s, _ := rateLimitTestServer(t, RateLimitOpts{
		PerSessionRPS:   rate.Limit(0.0001),
		PerSessionBurst: 1,
		OnDeny: func(context.Context, mcp.CallToolRequest, string) (*mcp.CallToolResult, error) {
			return nil, sentinel
		},
	})
	ctx := rateLimitSessionContext(s, "deny-error")

	_, reqErr := callRateLimitedTool(t, s, ctx, 1)
	require.Nil(t, reqErr)
	_, reqErr = callRateLimitedTool(t, s, ctx, 2)
	require.NotNil(t, reqErr)
	assert.ErrorIs(t, reqErr, sentinel)
	assert.Equal(t, mcp.INTERNAL_ERROR, reqErr.code,
		"an unmarked custom error is an internal error; use NewHandlerError for a code")
}

func TestWithRateLimit_NoSessionUsesSharedFallback(t *testing.T) {
	s, calls := rateLimitTestServer(t, RateLimitOpts{
		PerSessionRPS:   rate.Limit(0.0001),
		PerSessionBurst: 1,
	})
	noSession := t.Context()

	_, reqErr := callRateLimitedTool(t, s, noSession, 1)
	require.Nil(t, reqErr, "the first anonymous call should be allowed")
	_, reqErr = callRateLimitedTool(t, s, noSession, 2)
	require.NotNil(t, reqErr, "anonymous calls share one bucket and cannot bypass the limit")

	// A real session has an independent bucket.
	_, reqErr = callRateLimitedTool(t, s, rateLimitSessionContext(s, "real-session"), 3)
	require.Nil(t, reqErr)
	assert.Equal(t, int64(2), calls.Load())
}

func TestWithRateLimit_EmptyCustomKeyUsesFallback(t *testing.T) {
	s, _ := rateLimitTestServer(t, RateLimitOpts{
		PerSessionRPS:   rate.Limit(0.0001),
		PerSessionBurst: 1,
		KeyFunc: func(context.Context, mcp.CallToolRequest) string {
			return ""
		},
	})

	_, reqErr := callRateLimitedTool(t, s, rateLimitSessionContext(s, "one"), 1)
	require.Nil(t, reqErr)
	_, reqErr = callRateLimitedTool(t, s, rateLimitSessionContext(s, "two"), 2)
	require.NotNil(t, reqErr, "empty keys share the fallback bucket instead of bypassing the limit")
}

func TestWithRateLimit_ConcurrentCalls(t *testing.T) {
	const (
		burst      = 5
		sessions   = 4
		perSession = 40
	)
	s, calls := rateLimitTestServer(t, RateLimitOpts{
		PerSessionRPS:   rate.Limit(0.0001),
		PerSessionBurst: burst,
	})

	var allowed [sessions]atomic.Int64
	var handlerMismatches atomic.Int64
	var wg sync.WaitGroup

	for sessionIndex := range sessions {
		ctx := rateLimitSessionContext(s, "concurrent-"+string(rune('a'+sessionIndex)))
		for callIndex := range perSession {
			wg.Add(1)
			go func(sessionIndex, callIndex int) {
				defer wg.Done()
				result, reqErr := s.handleToolCall(ctx, callIndex, mcp.CallToolRequest{
					Params: mcp.CallToolParams{Name: "ping"},
				})
				if reqErr != nil {
					return
				}
				if result == nil {
					handlerMismatches.Add(1)
					return
				}
				allowed[sessionIndex].Add(1)
			}(sessionIndex, callIndex)
		}
	}
	wg.Wait()

	var totalAllowed int64
	for sessionIndex := range sessions {
		got := allowed[sessionIndex].Load()
		assert.LessOrEqualf(t, got, int64(burst),
			"session %d allowed %d calls, more than its burst %d", sessionIndex, got, burst)
		totalAllowed += got
	}
	assert.Zero(t, handlerMismatches.Load(), "allowed calls must return a tool result")
	assert.Equal(t, totalAllowed, calls.Load(), "every allowed call and only those reach the handler")
}

func TestWithRateLimit_TaskOnlyToolIsLimited(t *testing.T) {
	s := NewMCPServer("rate-limit-task-test", "1.0.0", WithRateLimit(RateLimitOpts{
		PerSessionRPS:   rate.Limit(0.0001),
		PerSessionBurst: 1,
	}))
	ran := make(chan struct{})
	s.AddTaskTool(mcp.NewTool("work", mcp.WithTaskSupport(mcp.TaskSupportRequired)),
		func(context.Context, mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
			close(ran)
			return &mcp.CreateTaskResult{}, nil
		})
	ctx := rateLimitSessionContext(s, "task-session")
	request := mcp.CallToolRequest{Params: mcp.CallToolParams{
		Name: "work",
		Task: &mcp.TaskParams{},
	}}

	result, reqErr := s.handleToolCall(ctx, 1, request)
	require.Nil(t, reqErr)
	require.IsType(t, &mcp.CreateTaskResult{}, result)
	select {
	case <-ran:
	case <-time.After(time.Second):
		t.Fatal("task-only tool did not execute")
	}

	result, reqErr = s.handleToolCall(ctx, 2, request)
	require.Nil(t, result, "a denied task call must not create another task")
	require.NotNil(t, reqErr)
	assert.Equal(t, RateLimitExceededCode, reqErr.code)
}

func TestWithRateLimit_OnDenyNilNilUsesDefault(t *testing.T) {
	st := newRateLimitStore(RateLimitOpts{
		PerSessionRPS:   rate.Limit(0.0001),
		PerSessionBurst: 1,
		ReapInterval:    -1,
		OnDeny: func(context.Context, mcp.CallToolRequest, string) (*mcp.CallToolResult, error) {
			return nil, nil
		},
	}, nil)
	ctx := rateLimitSessionContext(nil, "default-deny")
	request := mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "ping"}}

	result, reqErr := st.admit(ctx, 1, request)
	require.Nil(t, result)
	require.Nil(t, reqErr)
	result, reqErr = st.admit(ctx, 2, request)
	require.Nil(t, result)
	require.NotNil(t, reqErr)
	assert.Equal(t, RateLimitExceededCode, reqErr.code)
	assert.Contains(t, reqErr.Error(), "rate limit exceeded")
}

func TestWithRateLimit_GlobalInfDoesNotRequireBurst(t *testing.T) {
	require.NotPanics(t, func() {
		WithRateLimit(RateLimitOpts{
			PerSessionRPS:   1,
			PerSessionBurst: 1,
			GlobalRPS:       rate.Inf,
		})
	})
	st := newRateLimitStore(RateLimitOpts{
		PerSessionRPS:   1,
		PerSessionBurst: 1,
		GlobalRPS:       rate.Inf,
	}, nil)
	assert.Nil(t, st.global, "rate.Inf disables the global ceiling")
}

func TestWithRateLimit_ReaperTickerEvictsAndStops(t *testing.T) {
	st := newRateLimitStore(RateLimitOpts{
		PerSessionRPS:   rate.Limit(0.0001),
		PerSessionBurst: 1,
		ReapInterval:    50 * time.Millisecond,
		ReapTTL:         time.Nanosecond,
	}, nil)

	allowed, _ := st.allow("ticker-key")
	require.True(t, allowed)
	st.mu.Lock()
	done := st.reaperDone
	st.mu.Unlock()
	require.NotNil(t, done)

	require.Eventually(t, func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return len(st.entries) == 0
	}, 2*time.Second, 5*time.Millisecond, "the reaper ticker must evict the idle key")
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the reaper did not stop after the store drained")
	}
}

func TestWithRateLimit_GlobalDenialRefreshesExistingKey(t *testing.T) {
	clock := time.Unix(1_000_000, 0)
	st := newRateLimitStore(RateLimitOpts{
		PerSessionRPS:   rate.Limit(1000),
		PerSessionBurst: 10,
		GlobalRPS:       rate.Limit(0.0001),
		GlobalBurst:     1,
		ReapInterval:    -1,
		ReapTTL:         time.Minute,
	}, nil)
	st.now = func() time.Time { return clock }

	allowed, _ := st.allow("global-refresh")
	require.True(t, allowed)
	clock = clock.Add(2 * time.Minute)

	allowed, scope := st.allow("global-refresh")
	require.False(t, allowed)
	assert.Equal(t, rateLimitScopeGlobal, scope)
	st.mu.Lock()
	entry := st.entries["global-refresh"]
	st.mu.Unlock()
	require.NotNil(t, entry)
	assert.Equal(t, clock, entry.lastSeen, "a global denial must refresh an existing key")
}

func TestWithRateLimit_ReaperEvictsIdleKeyAndRestoresFullBurst(t *testing.T) {
	const burst = 3
	clock := time.Unix(1_000_000, 0)
	st := newRateLimitStore(RateLimitOpts{
		PerSessionRPS:   rate.Limit(0.0001),
		PerSessionBurst: burst,
		ReapInterval:    time.Hour, // the test drives sweeps directly
		ReapTTL:         time.Minute,
	}, nil)
	st.now = func() time.Time { return clock }

	for range burst {
		allowed, _ := st.allow("idle-key")
		require.True(t, allowed)
	}
	allowed, scope := st.allow("idle-key")
	require.False(t, allowed)
	require.Equal(t, rateLimitScopeSession, scope)

	st.mu.Lock()
	done := st.reaperDone
	st.mu.Unlock()
	require.NotNil(t, done, "the reaper should be running while keys exist")

	clock = clock.Add(2 * time.Minute)
	require.True(t, st.sweep(), "all idle keys should be evicted")
	st.mu.Lock()
	require.Empty(t, st.entries)
	require.Nil(t, st.reaperCancel, "a drained store must stop its reaper")
	st.mu.Unlock()
	select {
	case <-done:
	case <-time.After(time.Second):
		require.Fail(t, "the reaper goroutine did not stop after the store drained")
	}

	// A reaped key starts with a brand-new full bucket, not a single token.
	for i := range burst {
		allowed, _ := st.allow("idle-key")
		require.Truef(t, allowed, "restored burst token %d", i+1)
	}
	allowed, _ = st.allow("idle-key")
	require.False(t, allowed)

	// Stop the reaper started by the restored key so the test leaves no
	// goroutine behind.
	st.mu.Lock()
	done = st.reaperDone
	st.mu.Unlock()
	clock = clock.Add(2 * time.Minute)
	require.True(t, st.sweep())
	select {
	case <-done:
	case <-time.After(time.Second):
		require.Fail(t, "the reaper goroutine did not stop during cleanup")
	}
}

func TestWithRateLimit_ReaperDisabled(t *testing.T) {
	st := newRateLimitStore(RateLimitOpts{
		PerSessionRPS:   rate.Limit(0.0001),
		PerSessionBurst: 2,
		ReapInterval:    -1,
		ReapTTL:         time.Minute,
	}, nil)
	st.now = func() time.Time { return time.Unix(1_000_000, 0) }

	allowed, _ := st.allow("kept")
	require.True(t, allowed)
	st.mu.Lock()
	require.Nil(t, st.reaperCancel, "a negative ReapInterval must not start a reaper")
	require.Nil(t, st.reaperDone)
	require.Len(t, st.entries, 1)
	st.mu.Unlock()

	// Time passing without a reaper does not evict the key.
	st.mu.Lock()
	st.now = func() time.Time { return time.Unix(1_000_000, 0).Add(24 * time.Hour) }
	st.mu.Unlock()
	allowed, _ = st.allow("kept")
	require.True(t, allowed, "the second burst token is still available")
	allowed, _ = st.allow("kept")
	require.False(t, allowed, "the bucket is not reset without a reaper")
}

func TestWithRateLimit_GlobalDenialDoesNotAllocatePerKeyState(t *testing.T) {
	st := newRateLimitStore(RateLimitOpts{
		PerSessionRPS:   rate.Limit(1000),
		PerSessionBurst: 100,
		GlobalRPS:       rate.Limit(0.0001),
		GlobalBurst:     1,
		ReapInterval:    -1,
	}, nil)

	allowed, _ := st.allow("first-key")
	require.True(t, allowed)
	allowed, scope := st.allow("second-key")
	require.False(t, allowed)
	require.Equal(t, rateLimitScopeGlobal, scope)

	st.mu.Lock()
	defer st.mu.Unlock()
	require.Len(t, st.entries, 1, "a global denial must not allocate a per-key bucket")
	_, hasFirst := st.entries["first-key"]
	_, hasSecond := st.entries["second-key"]
	require.True(t, hasFirst)
	require.False(t, hasSecond)
}

func TestWithRateLimit_InvalidConfigPanics(t *testing.T) {
	tests := []struct {
		name string
		opts RateLimitOpts
	}{
		{
			name: "zero per-session RPS",
			opts: RateLimitOpts{PerSessionRPS: 0, PerSessionBurst: 1},
		},
		{
			name: "negative per-session RPS",
			opts: RateLimitOpts{PerSessionRPS: -1, PerSessionBurst: 1},
		},
		{
			name: "zero per-session burst",
			opts: RateLimitOpts{PerSessionRPS: 1, PerSessionBurst: 0},
		},
		{
			name: "negative global RPS",
			opts: RateLimitOpts{PerSessionRPS: 1, PerSessionBurst: 1, GlobalRPS: -1},
		},
		{
			name: "global RPS without burst",
			opts: RateLimitOpts{PerSessionRPS: 1, PerSessionBurst: 1, GlobalRPS: 1},
		},
		{
			name: "negative global burst",
			opts: RateLimitOpts{PerSessionRPS: 1, PerSessionBurst: 1, GlobalRPS: 1, GlobalBurst: -1},
		},
		{
			name: "negative reap TTL",
			opts: RateLimitOpts{PerSessionRPS: 1, PerSessionBurst: 1, ReapTTL: -time.Second},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Panics(t, func() { WithRateLimit(tc.opts) })
		})
	}

	require.NotPanics(t, func() {
		WithRateLimit(RateLimitOpts{
			PerSessionRPS:   1,
			PerSessionBurst: 1,
			ReapInterval:    -1,
		})
	}, "a negative ReapInterval is the documented way to disable eviction")
}

func TestWithRateLimit_DefaultDenyIsJSONRPCRateLimitError(t *testing.T) {
	s, _ := rateLimitTestServer(t, RateLimitOpts{
		PerSessionRPS:   rate.Limit(0.0001),
		PerSessionBurst: 1,
	})
	ctx := rateLimitSessionContext(s, "jsonrpc-code")
	call := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ping"}}`)

	first := s.HandleMessage(ctx, call)
	_, ok := first.(mcp.JSONRPCResponse)
	require.Truef(t, ok, "first call should succeed, got %T", first)

	second := s.HandleMessage(ctx, call)
	errorResponse, ok := second.(mcp.JSONRPCError)
	require.Truef(t, ok, "denied call should be a JSON-RPC error, got %T", second)
	assert.Equal(t, RateLimitExceededCode, errorResponse.Error.Code)
	assert.Equal(t, "rate limit exceeded", errorResponse.Error.Message)
}

func TestWithRateLimit_LogsDeniedCalls(t *testing.T) {
	tests := []struct {
		name        string
		opts        RateLimitOpts
		firstKey    string
		secondKey   string
		wantScope   string
		wantDenyKey string
	}{
		{
			name: "per-session denial",
			opts: RateLimitOpts{
				PerSessionRPS:   rate.Limit(0.0001),
				PerSessionBurst: 1,
				ReapInterval:    -1,
			},
			firstKey:    "log-session",
			secondKey:   "log-session",
			wantScope:   rateLimitScopeSession,
			wantDenyKey: "log-session",
		},
		{
			name: "global denial",
			opts: RateLimitOpts{
				PerSessionRPS:   rate.Limit(1000),
				PerSessionBurst: 10,
				GlobalRPS:       rate.Limit(0.0001),
				GlobalBurst:     1,
				ReapInterval:    -1,
			},
			firstKey:    "global-a",
			secondKey:   "global-b",
			wantScope:   rateLimitScopeGlobal,
			wantDenyKey: "global-b",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			tc.opts.Logger = newLoggerCapturingTo(&buf)
			st := newRateLimitStore(tc.opts, nil)
			request := mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "ping"}}

			result, reqErr := st.admit(rateLimitSessionContext(nil, tc.firstKey), 1, request)
			require.Nil(t, result)
			require.Nil(t, reqErr)
			result, reqErr = st.admit(rateLimitSessionContext(nil, tc.secondKey), 2, request)
			require.Nil(t, result)
			require.NotNil(t, reqErr)

			lines := decodeLines(t, &buf)
			line := findLine(lines, logMessageRateLimitDenied)
			require.NotNilf(t, line, "expected a %s line in %v", logMessageRateLimitDenied, lines)
			assert.Equal(t, tc.wantDenyKey, line[logKeyRateLimitKey])
			assert.Equal(t, tc.wantScope, line[logKeyRateLimitScope])
			assert.Equal(t, "ping", line[logKeyToolName])
			assert.Equal(t, tc.secondKey, line[logKeySessionID])
			assert.Equal(t, "WARN", line["level"])
		})
	}
}

func TestWithRateLimit_UsesServerLoggerWhenOptsLoggerIsNil(t *testing.T) {
	var buf bytes.Buffer
	s, _ := rateLimitTestServer(t, RateLimitOpts{
		PerSessionRPS:   rate.Limit(0.0001),
		PerSessionBurst: 1,
		ReapInterval:    -1,
	})
	// Apply WithLogger after WithRateLimit to prove the lookup is dynamic.
	WithLogger(newLoggerCapturingTo(&buf))(s)

	ctx := rateLimitSessionContext(s, "server-logger")
	_, reqErr := callRateLimitedTool(t, s, ctx, 1)
	require.Nil(t, reqErr)
	_, reqErr = callRateLimitedTool(t, s, ctx, 2)
	require.NotNil(t, reqErr)

	line := findLine(decodeLines(t, &buf), logMessageRateLimitDenied)
	require.NotNil(t, line)
	assert.Equal(t, "server-logger", line[logKeyRateLimitKey])
}

func TestWithRateLimit_ReaperIsLazyAndSelfStopping(t *testing.T) {
	st := newRateLimitStore(RateLimitOpts{
		PerSessionRPS:   rate.Limit(1),
		PerSessionBurst: 1,
		ReapInterval:    time.Hour,
		ReapTTL:         time.Minute,
	}, nil)
	clock := time.Unix(1_000_000, 0)
	st.now = func() time.Time { return clock }

	st.mu.Lock()
	require.Nil(t, st.reaperCancel, "constructing the store must not start a goroutine")
	require.Nil(t, st.reaperDone)
	st.mu.Unlock()

	allowed, _ := st.allow("lazy")
	require.True(t, allowed)

	st.mu.Lock()
	firstDone := st.reaperDone
	require.NotNil(t, st.reaperCancel, "the first admitted key starts the reaper")
	st.mu.Unlock()

	clock = clock.Add(2 * time.Minute)
	require.True(t, st.sweep())
	select {
	case <-firstDone:
	case <-time.After(time.Second):
		require.Fail(t, "reaper did not stop after the store drained")
	}

	allowed, _ = st.allow("lazy-again")
	require.True(t, allowed)
	st.mu.Lock()
	secondDone := st.reaperDone
	require.NotNil(t, st.reaperCancel, "new traffic restarts the reaper")
	st.mu.Unlock()

	clock = clock.Add(2 * time.Minute)
	require.True(t, st.sweep())
	select {
	case <-secondDone:
	case <-time.After(time.Second):
		require.Fail(t, "reaper did not stop during cleanup")
	}
}

func TestWithRateLimit_Defaults(t *testing.T) {
	st := newRateLimitStore(RateLimitOpts{
		PerSessionRPS:   1,
		PerSessionBurst: 1,
	}, nil)
	assert.Equal(t, DefaultRateLimitReapInterval, st.reapInterval)
	assert.Equal(t, DefaultRateLimitReapTTL, st.reapTTL)
	st.mu.Lock()
	assert.Nil(t, st.reaperCancel, "default construction must not start the reaper")
	st.mu.Unlock()
}

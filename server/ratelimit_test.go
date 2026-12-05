package server

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

func TestWithRateLimit_RejectsInvalidOpts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		opts RateLimitOpts
	}{
		{name: "nonpositive rps", opts: RateLimitOpts{PerSessionRPS: 0, PerSessionBurst: 1}},
		{name: "burst", opts: RateLimitOpts{PerSessionRPS: 1, PerSessionBurst: 0}},
		{name: "negative global", opts: RateLimitOpts{PerSessionRPS: 1, PerSessionBurst: 1, GlobalRPS: -1}},
		{
			name: "global burst",
			opts: RateLimitOpts{PerSessionRPS: 1, PerSessionBurst: 1, GlobalRPS: 1, GlobalBurst: 0},
		},
		{
			name: "negative reap interval",
			opts: RateLimitOpts{PerSessionRPS: 1, PerSessionBurst: 1, ReapInterval: -time.Second},
		},
		{
			name: "negative reap ttl",
			opts: RateLimitOpts{PerSessionRPS: 1, PerSessionBurst: 1, ReapTTL: -time.Second},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Panics(t, func() { WithRateLimit(tt.opts) })
		})
	}
}

func TestRateLimit_PerSessionIsolationAndNoSession(t *testing.T) {
	t.Parallel()

	srv := newRateLimitServer(t, RateLimitOpts{
		PerSessionRPS:   rate.Limit(1e-6),
		PerSessionBurst: 1,
	})
	ctx := t.Context()

	_, err := callLimitedTool(srv, ctx, "a")
	require.Nil(t, err)
	denied := mustDeny(t, srv, ctx, "a")
	assert.Equal(t, RateLimitExceededCode, denied.code)
	assert.ErrorIs(t, denied.err, RateLimitExceededError{})

	_, err = callLimitedTool(srv, ctx, "b")
	require.Nil(t, err)

	_, err = callLimitedTool(srv, ctx, "")
	require.Nil(t, err)
	emptySession := srv.WithContext(ctx, fakeSession{sessionID: ""})
	denied = mustDeny(t, srv, emptySession, "")
	assert.Equal(t, RateLimitExceededCode, denied.code)
	assert.Equal(t, 3, srv.rateLimit.entryCount())
}

func TestRateLimit_GlobalDenyDoesNotCreateKeys(t *testing.T) {
	t.Parallel()

	srv := newRateLimitServer(t, RateLimitOpts{
		PerSessionRPS:   rate.Limit(100),
		PerSessionBurst: 10,
		GlobalRPS:       rate.Limit(1e-9),
		GlobalBurst:     1,
	})
	ctx := t.Context()

	_, err := callLimitedTool(srv, ctx, "session-a")
	require.Nil(t, err)
	for i, id := range []string{"session-b", "session-c", "session-d"} {
		denied := mustDeny(t, srv, ctx, id)
		assert.Equal(t, RateLimitExceededCode, denied.code, "call %d", i)
	}
	assert.Equal(t, 1, srv.rateLimit.entryCount())
}

func TestRateLimit_TaskAndSyncCalls(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	srv := NewMCPServer("limited", "1.0.0",
		WithRateLimit(RateLimitOpts{
			PerSessionRPS:   rate.Limit(1e-6),
			PerSessionBurst: 1,
		}),
		WithTaskCapabilities(true, true, true),
	)
	srv.AddTool(
		mcp.NewTool("ping", mcp.WithTaskSupport(mcp.TaskSupportOptional)),
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			calls.Add(1)
			return mcp.NewToolResultText("ok"), nil
		},
	)
	ctx := srv.WithContext(t.Context(), fakeSession{
		sessionID:           "task-session",
		notificationChannel: make(chan mcp.JSONRPCNotification, 4),
		initialized:         true,
	})

	syncResult, syncErr := srv.handleToolCall(ctx, 1, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "ping"},
	})
	require.Nil(t, syncErr)
	require.NotNil(t, syncResult)
	assert.Equal(t, int32(1), calls.Load())

	denied := mustDeny(t, srv, ctx, "task-session")
	assert.Equal(t, RateLimitExceededCode, denied.code)
	assert.Equal(t, int32(1), calls.Load())

	srv.rateLimit.mu.Lock()
	srv.rateLimit.entries = map[string]*rateLimitEntry{}
	srv.rateLimit.mu.Unlock()

	ttl := int64(60000)
	created, reqErr := srv.handleToolCall(ctx, 2, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "ping", Task: &mcp.TaskParams{TTL: &ttl}},
	})
	require.Nil(t, reqErr)
	_, ok := created.(*mcp.CreateTaskResult)
	require.True(t, ok)
	require.Eventually(t, func() bool { return calls.Load() == 2 }, time.Second, 5*time.Millisecond)

	denied = mustDeny(t, srv, ctx, "task-session")
	assert.Equal(t, RateLimitExceededCode, denied.code)
	assert.Equal(t, int32(2), calls.Load())
	srv.tasksMu.RLock()
	taskCount := len(srv.tasks)
	srv.tasksMu.RUnlock()
	assert.Equal(t, 1, taskCount)
}

func TestRateLimit_OnDenyKeyFuncAndLogger(t *testing.T) {
	t.Parallel()

	logs := &logCapture{}
	srv := NewMCPServer("limited", "1.0.0",
		WithLogger(slog.New(logs)),
		WithRateLimit(RateLimitOpts{
			PerSessionRPS:   rate.Limit(1e-6),
			PerSessionBurst: 1,
			KeyFunc: func(context.Context, mcp.CallToolRequest) string {
				return "tenant"
			},
			OnDeny: func(context.Context, mcp.CallToolRequest, string) error {
				return NewHandlerError(mcp.UnsupportedProtocolVersionError{Version: "0"})
			},
		}),
	)
	srv.AddTool(mcp.NewTool("ping"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	ctx := t.Context()
	_, err := callLimitedTool(srv, ctx, "a")
	require.Nil(t, err)
	denied := mustDeny(t, srv, ctx, "b")
	assert.Equal(t, mcp.UNSUPPORTED_PROTOCOL_VERSION, denied.code)
	assert.Equal(t, 1, srv.rateLimit.entryCount())

	require.Eventually(t, func() bool { return logs.count() >= 1 }, time.Second, 5*time.Millisecond)
	msg, attrs := logs.last()
	assert.Equal(t, "mcp.rate_limit.denied", msg)
	assert.Equal(t, "ping", attrValue(attrs, "mcp.tool.name"))
	assert.Equal(t, "tenant", attrValue(attrs, "mcp.rate_limit.key"))
	assert.Equal(t, "b", attrValue(attrs, "mcp.session.id"))
}

func TestRateLimit_DefaultDenyWhenOnDenyReturnsNil(t *testing.T) {
	t.Parallel()

	srv := newRateLimitServer(t, RateLimitOpts{
		PerSessionRPS:   rate.Limit(1e-6),
		PerSessionBurst: 1,
		OnDeny: func(context.Context, mcp.CallToolRequest, string) error {
			return nil
		},
	})
	ctx := srv.WithContext(t.Context(), fakeSession{sessionID: "s"})
	_, err := callLimitedTool(srv, ctx, "s")
	require.Nil(t, err)
	denied := mustDeny(t, srv, ctx, "s")
	assert.Equal(t, RateLimitExceededCode, denied.code)
}

func TestRateLimit_PlainOnDenyIsInternalError(t *testing.T) {
	t.Parallel()

	srv := newRateLimitServer(t, RateLimitOpts{
		PerSessionRPS:   rate.Limit(1e-6),
		PerSessionBurst: 1,
		OnDeny: func(context.Context, mcp.CallToolRequest, string) error {
			return errors.New("slow down")
		},
	})
	ctx := t.Context()
	_, err := callLimitedTool(srv, ctx, "s")
	require.Nil(t, err)
	denied := mustDeny(t, srv, ctx, "s")
	assert.Equal(t, mcp.INTERNAL_ERROR, denied.code)
	assert.ErrorContains(t, denied.err, "slow down")
}

func TestRateLimit_DoesNotEvictActiveKey(t *testing.T) {
	t.Parallel()

	entered := make(chan struct{})
	hold := make(chan struct{})
	srv := NewMCPServer("limited", "1.0.0", WithRateLimit(RateLimitOpts{
		PerSessionRPS:   rate.Inf,
		PerSessionBurst: 1,
		ReapTTL:         time.Minute,
		ReapInterval:    time.Hour,
	}))
	srv.AddTool(mcp.NewTool("ping"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		close(entered)
		<-hold
		return mcp.NewToolResultText("ok"), nil
	})
	now := time.Now()
	srv.rateLimit.now = func() time.Time { return now }

	ctx := srv.WithContext(t.Context(), fakeSession{sessionID: "active"})
	done := make(chan *requestError, 1)
	go func() {
		_, reqErr := srv.handleToolCall(ctx, 1, mcp.CallToolRequest{
			Params: mcp.CallToolParams{Name: "ping"},
		})
		done <- reqErr
	}()

	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("handler did not start")
	}
	now = now.Add(time.Hour)
	assert.False(t, srv.rateLimit.sweep())
	assert.Equal(t, 1, srv.rateLimit.entryCount())

	close(hold)
	require.Nil(t, <-done)
	now = now.Add(time.Hour)
	assert.True(t, srv.rateLimit.sweep())
	assert.Equal(t, 0, srv.rateLimit.entryCount())
}

func TestRateLimit_ConcurrentAdmitAndSweep(t *testing.T) {
	t.Parallel()

	srv := newRateLimitServer(t, RateLimitOpts{
		PerSessionRPS:   rate.Limit(1e-6),
		PerSessionBurst: 8,
		ReapTTL:         time.Minute,
		ReapInterval:    time.Hour,
	})
	ctx := t.Context()
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 20 {
				_, _ = callLimitedTool(srv, ctx, "race")
				srv.rateLimit.sweep()
			}
		})
	}
	wg.Wait()
}

func TestRateLimit_OptionDoesNotShareStore(t *testing.T) {
	t.Parallel()

	opt := WithRateLimit(RateLimitOpts{
		PerSessionRPS:   rate.Limit(1e-6),
		PerSessionBurst: 1,
	})
	first := NewMCPServer("limited", "1.0.0", opt)
	second := NewMCPServer("limited", "1.0.0", opt)
	for _, srv := range []*MCPServer{first, second} {
		srv.AddTool(mcp.NewTool("ping"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok"), nil
		})
	}
	ctx := t.Context()

	_, err := callLimitedTool(first, ctx, "a")
	require.Nil(t, err)
	_, err = callLimitedTool(second, ctx, "a")
	require.Nil(t, err)
	assert.NotSame(t, first.rateLimit, second.rateLimit)
}

func TestRateLimit_PerKeyDenyDoesNotSpendGlobal(t *testing.T) {
	t.Parallel()

	srv := newRateLimitServer(t, RateLimitOpts{
		PerSessionRPS:   rate.Limit(1e-6),
		PerSessionBurst: 1,
		GlobalRPS:       rate.Limit(1e-9),
		GlobalBurst:     2,
	})
	ctx := t.Context()

	_, err := callLimitedTool(srv, ctx, "a")
	require.Nil(t, err)
	denied := mustDeny(t, srv, ctx, "a")
	assert.Equal(t, RateLimitExceededCode, denied.code)

	_, err = callLimitedTool(srv, ctx, "b")
	require.Nil(t, err)
	assert.Equal(t, 2, srv.rateLimit.entryCount())
}

func TestRateLimit_DoesNotEvictBeforeRefill(t *testing.T) {
	t.Parallel()

	srv := newRateLimitServer(t, RateLimitOpts{
		PerSessionRPS:   rate.Every(time.Hour),
		PerSessionBurst: 1,
		ReapTTL:         time.Minute,
		ReapInterval:    time.Hour,
	})
	now := time.Now()
	srv.rateLimit.now = func() time.Time { return now }
	ctx := t.Context()

	_, err := callLimitedTool(srv, ctx, "slow")
	require.Nil(t, err)

	now = now.Add(15 * time.Minute)
	assert.False(t, srv.rateLimit.sweep())
	assert.Equal(t, 1, srv.rateLimit.entryCount())

	now = now.Add(2 * time.Hour)
	assert.True(t, srv.rateLimit.sweep())
	assert.Equal(t, 0, srv.rateLimit.entryCount())
}

// A call must not reserve with a timestamp older than one already applied to
// its bucket. Moving a limiter's clock backwards credits the same refill
// interval twice, so more calls are admitted at one instant than the burst
// allows. Key resolution is caller code and runs before the lock, which is
// where a call can be delayed; the timestamp must be sampled after it.
func TestRateLimit_SamplesTimeAfterKeyResolution(t *testing.T) {
	t.Parallel()

	srv := newRateLimitServer(t, RateLimitOpts{
		PerSessionRPS:   rate.Limit(1),
		PerSessionBurst: 2,
	})
	st := srv.rateLimit
	now := time.Unix(0, 0)
	st.now = func() time.Time { return now }

	var keyCalls atomic.Int32
	keyEntered := make(chan struct{})
	releaseKey := make(chan struct{})
	st.keyFunc = func(context.Context, mcp.CallToolRequest) string {
		if keyCalls.Add(1) == 1 {
			close(keyEntered)
			<-releaseKey
		}
		return "session"
	}

	request := mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "ping"}}
	ctx := t.Context()

	// The first call is held while resolving its key.
	first := make(chan error, 1)
	go func() {
		_, err := st.admit(ctx, request, nil)
		first <- err
	}()
	<-keyEntered

	// A second call runs to completion at time 10 and takes one token.
	now = now.Add(10 * time.Second)
	_, err := st.admit(ctx, request, nil)
	require.NoError(t, err)

	// The first call resumes at time 10, not at the time it started.
	close(releaseKey)
	require.NoError(t, <-first)

	// Both tokens of the burst are spent at time 10, so neither of the next
	// two calls may be admitted.
	for i := range 2 {
		_, err := st.admit(ctx, request, nil)
		require.Error(t, err, "call %d was admitted beyond the burst", i)
	}
}

func newRateLimitServer(t *testing.T, opts RateLimitOpts) *MCPServer {
	t.Helper()
	srv := NewMCPServer("limited", "1.0.0", WithRateLimit(opts))
	srv.AddTool(mcp.NewTool("ping"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	return srv
}

func callLimitedTool(srv *MCPServer, ctx context.Context, sessionID string) (any, *requestError) {
	if sessionID != "" {
		ctx = srv.WithContext(ctx, fakeSession{sessionID: sessionID, initialized: true})
	}
	return srv.handleToolCall(ctx, 1, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "ping"},
	})
}

func mustDeny(t *testing.T, srv *MCPServer, ctx context.Context, sessionID string) *requestError {
	t.Helper()
	result, err := callLimitedTool(srv, ctx, sessionID)
	require.Nil(t, result)
	require.NotNil(t, err)
	return err
}

type logCapture struct {
	mu    sync.Mutex
	msgs  []string
	attrs [][]slog.Attr
}

func (h *logCapture) Enabled(context.Context, slog.Level) bool { return true }

func (h *logCapture) Handle(_ context.Context, record slog.Record) error {
	var attrs []slog.Attr
	record.Attrs(func(attr slog.Attr) bool {
		attrs = append(attrs, attr)
		return true
	})
	h.mu.Lock()
	h.msgs = append(h.msgs, record.Message)
	h.attrs = append(h.attrs, attrs)
	h.mu.Unlock()
	return nil
}

func (h *logCapture) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *logCapture) WithGroup(string) slog.Handler      { return h }

func (h *logCapture) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.msgs)
}

func (h *logCapture) last() (string, []slog.Attr) {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := len(h.msgs)
	return h.msgs[n-1], h.attrs[n-1]
}

func attrValue(attrs []slog.Attr, key string) string {
	for _, attr := range attrs {
		if attr.Key == key {
			return attr.Value.String()
		}
	}
	return ""
}

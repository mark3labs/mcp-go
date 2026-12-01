package server

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/mark3labs/mcp-go/mcp"
)

const (
	// DefaultRateLimitReapInterval is how often the rate-limit reaper sweeps
	// idle keys when [RateLimitOpts.ReapInterval] is left at zero.
	DefaultRateLimitReapInterval = 5 * time.Minute

	// DefaultRateLimitReapTTL is how long a key may stay idle before the
	// rate-limit reaper evicts its limiter when [RateLimitOpts.ReapTTL] is
	// left at zero.
	DefaultRateLimitReapTTL = 10 * time.Minute

	// RateLimitExceededCode is the JSON-RPC server-error code used by the
	// default denial: -32029 ("rate limit exceeded"). It falls inside the
	// -32000..-32099 range that JSON-RPC 2.0 reserves for server-defined
	// errors.
	RateLimitExceededCode = -32029

	// rateLimitFallbackKey is the bucket used when no client session is
	// available, or when a custom [RateLimitKeyFunc] returns an empty key.
	// Sharing one bucket keeps an anonymous caller from bypassing the limit.
	rateLimitFallbackKey = "\x00no-session"

	rateLimitScopeSession = "session"
	rateLimitScopeGlobal  = "global"
)

// RateLimitKeyFunc derives the rate-limit bucket key for a tool call.
//
// An empty key is treated as the anonymous fallback bucket, which is shared by
// every caller without a key, so returning "" cannot bypass the limiter.
type RateLimitKeyFunc func(ctx context.Context, request mcp.CallToolRequest) string

// RateLimitDenyFunc produces the response for a denied tool call.
//
// Returning a non-nil result sends it to the client unchanged; returning a
// non-nil error makes the call fail. When both are non-nil the error wins. To
// keep a typed JSON-RPC error such as [RateLimitExceededError], wrap it with
// [NewHandlerError]; an unwrapped error is reported as INTERNAL_ERROR (-32603).
// Returning neither selects the default -32029 error.
type RateLimitDenyFunc func(ctx context.Context, request mcp.CallToolRequest, key string) (*mcp.CallToolResult, error)

// RateLimitOpts configures the per-session token-bucket rate limiter installed
// by [WithRateLimit].
//
// Each tool call consumes one token from the caller's bucket. The caller is
// identified by [RateLimitOpts.KeyFunc], which defaults to the client session
// ID from [ClientSessionFromContext]. Calls without a session share one
// fallback bucket, so they cannot bypass limiting. An optional global bucket
// caps the aggregate rate across all keys.
//
// Only tools/call is limited. Other JSON-RPC methods, including tools/list,
// resources/read, and prompts/get, are not rate limited by this option.
type RateLimitOpts struct {
	// PerSessionRPS is the sustained per-key request rate in tokens per
	// second. It is required and must be greater than zero; [rate.Inf]
	// effectively disables per-key throttling.
	PerSessionRPS rate.Limit

	// PerSessionBurst is the per-key bucket capacity. It is required and must
	// be at least 1.
	PerSessionBurst int

	// GlobalRPS is the optional ceiling on the aggregate request rate across
	// all keys. Zero disables the global bucket; a negative value is invalid.
	// [rate.Inf] admits any rate and therefore also disables the ceiling.
	//
	// The global bucket is checked before the per-key bucket, so an allowed
	// call consumes a global token even when its per-key bucket then denies
	// it. A global denial does not create per-key state.
	GlobalRPS rate.Limit

	// GlobalBurst is the bucket capacity for the global ceiling. It is
	// required when GlobalRPS is greater than zero and must be at least 1.
	GlobalBurst int

	// KeyFunc derives the bucket key for a call. When nil, the key is the
	// client session ID, falling back to a shared anonymous bucket for calls
	// without a session. An empty returned key selects the same fallback.
	KeyFunc RateLimitKeyFunc

	// OnDeny produces the response for a denied call. When nil, the call
	// fails with a [RateLimitExceededError], which the server surfaces as
	// JSON-RPC error -32029. See [RateLimitDenyFunc] for the return-value
	// contract.
	OnDeny RateLimitDenyFunc

	// ReapInterval is how often idle keys are swept. Zero selects
	// [DefaultRateLimitReapInterval]. A negative value disables eviction, so
	// per-key limiters live for the lifetime of the server; use it only when
	// the key space is bounded.
	//
	// The reaper is lazy: no goroutine is created until the first key is
	// admitted, and the goroutine stops itself once every key has been
	// evicted, so an idle server holds no extra goroutine.
	ReapInterval time.Duration

	// ReapTTL is how long a key may stay idle before the reaper evicts it.
	// Zero selects [DefaultRateLimitReapTTL]. A negative value is invalid and
	// panics in [WithRateLimit]. Eviction is checked once per ReapInterval, so
	// an idle key disappears on the first sweep after ReapTTL.
	ReapTTL time.Duration

	// Logger receives one WARN line per denied call with attributes
	// mcp.rate_limit.key, mcp.rate_limit.scope (session|global),
	// mcp.tool.name, and mcp.session.id when the call has a session. When
	// nil, the logger installed by [WithLogger] is used; if neither is set,
	// denials are not logged.
	Logger *slog.Logger
}

// RateLimitExceededError is the default denial returned by [WithRateLimit]. It
// implements [JSONRPCErrorProvider] so a tool handler surfaces it as JSON-RPC
// error -32029 rather than INTERNAL_ERROR.
type RateLimitExceededError struct{}

// Error returns the rate-limit error message.
func (RateLimitExceededError) Error() string {
	return "rate limit exceeded"
}

// JSONRPCError returns the JSON-RPC form of the error.
func (RateLimitExceededError) JSONRPCError() mcp.JSONRPCError {
	return mcp.JSONRPCError{
		JSONRPC: mcp.JSONRPC_VERSION,
		Error:   mcp.NewJSONRPCErrorDetails(RateLimitExceededCode, RateLimitExceededError{}.Error(), nil),
	}
}

// WithRateLimit installs a per-key (by default per-session) token-bucket and
// denies tool calls that exceed it. The limit is checked at tools/call
// admission, before synchronous handlers, task creation, or task-only handlers
// run, so all tool-call paths are covered. The default denial is JSON-RPC
// error -32029; see [RateLimitOpts.OnDeny].
//
// Only tools/call is limited. Other JSON-RPC methods pass through unthrottled:
// the request hooks that run before dispatch cannot return a typed JSON-RPC
// error, so limiting them would report a misleading INVALID_REQUEST denial.
//
// Per-key limiters are created lazily and evicted after
// [RateLimitOpts.ReapTTL] of inactivity by a single reaper goroutine. The
// reaper starts with the first key and exits when the key set drains, so an
// unused or idle server holds no reaper goroutine.
//
// WithRateLimit panics when the configuration is invalid: PerSessionRPS must
// be > 0, PerSessionBurst must be >= 1, GlobalRPS must be >= 0, GlobalBurst
// must be >= 1 when GlobalRPS is finite and positive, and ReapTTL must not be
// negative.
func WithRateLimit(opts RateLimitOpts) ServerOption {
	validateRateLimitOpts(opts)

	return func(s *MCPServer) {
		st := newRateLimitStore(opts, s)
		s.toolMiddlewareMu.Lock()
		s.toolCallRateLimit = st
		s.toolMiddlewareMu.Unlock()
	}
}

// validateRateLimitOpts panics when opts cannot produce a working limiter.
func validateRateLimitOpts(opts RateLimitOpts) {
	if opts.PerSessionRPS <= 0 {
		panic(fmt.Sprintf("server.WithRateLimit: PerSessionRPS must be > 0, got %v", opts.PerSessionRPS))
	}
	if opts.PerSessionBurst < 1 {
		panic(fmt.Sprintf("server.WithRateLimit: PerSessionBurst must be >= 1, got %d", opts.PerSessionBurst))
	}
	if opts.GlobalRPS < 0 {
		panic(fmt.Sprintf("server.WithRateLimit: GlobalRPS must be >= 0, got %v", opts.GlobalRPS))
	}
	if opts.GlobalRPS > 0 && opts.GlobalRPS != rate.Inf && opts.GlobalBurst < 1 {
		panic(fmt.Sprintf("server.WithRateLimit: GlobalBurst must be >= 1 when GlobalRPS is finite and > 0, got %d", opts.GlobalBurst))
	}
	if opts.ReapTTL < 0 {
		panic(fmt.Sprintf("server.WithRateLimit: ReapTTL must be >= 0, got %v", opts.ReapTTL))
	}
}

// rateLimitEntry is one key's token bucket and the last time it was used.
type rateLimitEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// rateLimitStore owns the per-key limiters, the optional shared global
// limiter, and the lazily started idle-key reaper.
//
// Concurrency: mu guards entries, reaperCancel, and reaperDone. It is held
// while a request is admitted, so a limiter cannot be evicted between lookup
// and token consumption. The *rate.Limiter values are themselves safe for
// concurrent use and are only accessed while mu is held.
type rateLimitStore struct {
	perSessionRPS   rate.Limit
	perSessionBurst int
	keyFunc         RateLimitKeyFunc
	onDeny          RateLimitDenyFunc
	logger          *slog.Logger
	server          *MCPServer
	reapInterval    time.Duration
	reapTTL         time.Duration
	global          *rate.Limiter
	now             func() time.Time

	mu           sync.Mutex
	entries      map[string]*rateLimitEntry
	reaperCancel context.CancelFunc
	reaperDone   chan struct{}
}

// newRateLimitStore builds a store from opts. When s is non-nil, its WithLogger
// logger is used as a fallback for opts.Logger. No goroutine is started here.
func newRateLimitStore(opts RateLimitOpts, s *MCPServer) *rateLimitStore {
	st := &rateLimitStore{
		perSessionRPS:   opts.PerSessionRPS,
		perSessionBurst: opts.PerSessionBurst,
		keyFunc:         opts.KeyFunc,
		onDeny:          opts.OnDeny,
		logger:          opts.Logger,
		server:          s,
		reapInterval:    opts.ReapInterval,
		reapTTL:         opts.ReapTTL,
		entries:         make(map[string]*rateLimitEntry),
		now:             time.Now,
	}
	if st.keyFunc == nil {
		st.keyFunc = defaultRateLimitKey
	}
	if st.onDeny == nil {
		st.onDeny = defaultRateLimitDeny
	}
	if st.reapInterval == 0 {
		st.reapInterval = DefaultRateLimitReapInterval
	}
	if st.reapTTL == 0 {
		st.reapTTL = DefaultRateLimitReapTTL
	}
	if opts.GlobalRPS > 0 && opts.GlobalRPS != rate.Inf {
		st.global = rate.NewLimiter(opts.GlobalRPS, opts.GlobalBurst)
	}
	return st
}

// defaultRateLimitKey keys on the client session ID and falls back to one
// shared anonymous bucket when no session is available.
func defaultRateLimitKey(ctx context.Context, _ mcp.CallToolRequest) string {
	if session := ClientSessionFromContext(ctx); session != nil {
		if id := session.SessionID(); id != "" {
			return id
		}
	}
	return rateLimitFallbackKey
}

// defaultRateLimitDeny returns the -32029 error.
func defaultRateLimitDeny(context.Context, mcp.CallToolRequest, string) (*mcp.CallToolResult, error) {
	return nil, NewHandlerError(RateLimitExceededError{})
}

// admit enforces the limiter for one tools/call before dispatch. It returns
// nil, nil when the call may proceed. A denial either returns a custom result
// from OnDeny or a request error carrying the configured JSON-RPC code.
func (st *rateLimitStore) admit(
	ctx context.Context,
	id any,
	request mcp.CallToolRequest,
) (any, *requestError) {
	key := st.keyFunc(ctx, request)
	if key == "" {
		key = rateLimitFallbackKey
	}

	allowed, scope := st.allow(key)
	if allowed {
		return nil, nil
	}

	st.logDenied(ctx, request, key, scope)
	result, err := st.onDeny(ctx, request, key)
	if err != nil {
		return nil, handlerError(ctx, id, err)
	}
	if result != nil {
		return result, nil
	}
	return nil, handlerError(ctx, id, NewHandlerError(RateLimitExceededError{}))
}

// allow admits or denies one call for key. The global bucket is checked
// first; a global denial does not create per-key state. The returned scope
// names the bucket that denied the call and is empty when the call is allowed.
func (st *rateLimitStore) allow(key string) (allowed bool, scope string) {
	if st.global != nil && !st.global.Allow() {
		st.touchExisting(key)
		return false, rateLimitScopeGlobal
	}

	st.mu.Lock()
	defer st.mu.Unlock()

	entry := st.entries[key]
	if entry == nil {
		entry = &rateLimitEntry{limiter: rate.NewLimiter(st.perSessionRPS, st.perSessionBurst)}
		st.entries[key] = entry
		st.startReaperLocked()
	}
	entry.lastSeen = st.now()
	if !entry.limiter.Allow() {
		return false, rateLimitScopeSession
	}
	return true, ""
}

// touchExisting refreshes lastSeen for an existing entry without allocating a
// new one. It is used when the global bucket denies, so an active key is not
// evicted while it is being throttled globally.
func (st *rateLimitStore) touchExisting(key string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if entry := st.entries[key]; entry != nil {
		entry.lastSeen = st.now()
	}
}

// startReaperLocked starts the idle-key reaper if eviction is enabled and no
// reaper is running. The caller must hold st.mu.
func (st *rateLimitStore) startReaperLocked() {
	if st.reapInterval < 0 || st.reaperCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	st.reaperCancel = cancel
	st.reaperDone = done
	go func() {
		defer close(done)
		st.reap(ctx)
	}()
}

// reap periodically sweeps idle keys until ctx is cancelled or the store
// drains.
func (st *rateLimitStore) reap(ctx context.Context) {
	ticker := time.NewTicker(st.reapInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if st.sweep() {
				return
			}
		}
	}
}

// sweep evicts entries idle for at least reapTTL and reports whether the store
// is now empty. When it empties the store it cancels the running reaper; the
// next admitted call starts a fresh one.
func (st *rateLimitStore) sweep() (drained bool) {
	st.mu.Lock()
	defer st.mu.Unlock()

	cutoff := st.now().Add(-st.reapTTL)
	for key, entry := range st.entries {
		if entry.lastSeen.Before(cutoff) {
			delete(st.entries, key)
		}
	}
	if len(st.entries) == 0 {
		if st.reaperCancel != nil {
			st.reaperCancel()
			st.reaperCancel = nil
			st.reaperDone = nil
		}
		return true
	}
	return false
}

// logDenied emits the documented denial log line when a logger is available.
func (st *rateLimitStore) logDenied(ctx context.Context, request mcp.CallToolRequest, key, scope string) {
	logger := st.logger
	if logger == nil && st.server != nil {
		logger = st.server.requestLogger
	}
	if logger == nil {
		return
	}

	attrs := []slog.Attr{
		slog.String(logKeyRateLimitKey, key),
		slog.String(logKeyRateLimitScope, scope),
		slog.String(logKeyToolName, request.Params.Name),
	}
	if session := ClientSessionFromContext(ctx); session != nil {
		if id := session.SessionID(); id != "" {
			attrs = append(attrs, slog.String(logKeySessionID, id))
		}
	}
	logger.LogAttrs(ctx, slog.LevelWarn, logMessageRateLimitDenied, attrs...)
}

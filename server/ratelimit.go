package server

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"github.com/mark3labs/mcp-go/mcp"
)

const (
	defaultReapInterval = 5 * time.Minute
	defaultReapTTL      = 10 * time.Minute

	// rateLimitSharedKey buckets every call that has no session and every
	// KeyFunc result that is empty, so a missing key cannot bypass the limit.
	rateLimitSharedKey = "\x00nosession"
	rateLimitSharedLog = "nosession"

	rateLimitDeniedMessage = "mcp.rate_limit.denied"
	logKeyRateLimit        = "mcp.rate_limit.key"
)

// RateLimitExceededCode is the JSON-RPC code returned when WithRateLimit
// denies a tools/call. -32029 is the community "rate limit exceeded" code.
const RateLimitExceededCode = -32029

// RateLimitExceededError is the default denial from WithRateLimit.
type RateLimitExceededError struct{}

// Error returns the denial text sent as the JSON-RPC error message.
func (RateLimitExceededError) Error() string {
	return "rate limit exceeded"
}

// JSONRPCError renders the denial as a JSON-RPC error with
// [RateLimitExceededCode].
func (RateLimitExceededError) JSONRPCError() mcp.JSONRPCError {
	return mcp.JSONRPCError{
		JSONRPC: mcp.JSONRPC_VERSION,
		Error: mcp.JSONRPCErrorDetails{
			Code:    RateLimitExceededCode,
			Message: "rate limit exceeded",
		},
	}
}

// RateLimitOpts configures the per-session tool-call limiter installed by
// [WithRateLimit].
type RateLimitOpts struct {
	// PerSessionRPS is the sustained rate for one key, in tokens per second.
	// It must be greater than zero. [rate.Inf] admits every per-key call.
	PerSessionRPS rate.Limit

	// PerSessionBurst is the per-key bucket size. It must be at least 1.
	PerSessionBurst int

	// GlobalRPS caps the aggregate rate of calls that have already passed
	// their per-key limiter. A call rejected by its own key does not spend
	// global capacity. Zero disables the global bucket. A negative value
	// is rejected.
	GlobalRPS rate.Limit

	// GlobalBurst is the global bucket size. It must be at least 1 when
	// GlobalRPS is greater than zero.
	GlobalBurst int

	// ReapInterval is how often idle keys are considered for eviction. Zero
	// selects 5 minutes. A negative value is rejected.
	ReapInterval time.Duration

	// ReapTTL is how long a key may stay idle before the reaper may evict
	// it. Zero selects 10 minutes. A negative value is rejected: it would
	// place the idle cutoff in the future and delete every key. An idle
	// key is kept until its bucket has refilled, so eviction cannot turn
	// a spent bucket into a fresh burst.
	ReapTTL time.Duration

	// KeyFunc derives the limiter key. Nil uses the client session ID from
	// [ClientSessionFromContext]. An empty result, and a call with no
	// session, share one bucket.
	KeyFunc func(ctx context.Context, request mcp.CallToolRequest) string

	// OnDeny builds the error for a denied tools/call. Nil, and a nil
	// return, use [RateLimitExceededError]. Return [NewHandlerError] to
	// choose a JSON-RPC code; a plain error is reported as -32603.
	OnDeny func(ctx context.Context, request mcp.CallToolRequest, key string) error
}

// WithRateLimit limits tools/call, including synchronous tools and
// task-augmented tool calls. A denied call returns JSON-RPC
// [RateLimitExceededCode] ("rate limit exceeded") and does not run the tool
// or create a task.
//
// The check lives in the tools/call dispatch path rather than a tool-handler
// middleware. Middleware on a task-augmented call runs only after the task
// has been created, inside the async handler, so it cannot reject the
// tools/call itself with a JSON-RPC error. Other methods are not limited.
//
// When [WithLogger] is installed, each denial emits one Warn line,
// "mcp.rate_limit.denied", with mcp.tool.name, mcp.rate_limit.key (the
// session id, the KeyFunc result, or "nosession"), and mcp.session.id when
// the call has a session whose id is non-empty.
//
// The idle-key reaper runs until every key has been evicted. Call
// [MCPServer.Close] when the server is no longer used to stop it without
// waiting for refill.
//
// WithRateLimit panics if PerSessionRPS is not positive, PerSessionBurst is
// less than 1, GlobalRPS is negative, GlobalBurst is less than 1 while
// GlobalRPS is positive, or ReapInterval or ReapTTL is negative.
func WithRateLimit(opts RateLimitOpts) ServerOption {
	if err := validateRateLimitOpts(opts); err != nil {
		panic(err.Error())
	}
	return func(s *MCPServer) {
		// One store per server. Reusing the same option value must not
		// make two servers share a bucket.
		s.rateLimit = newRateLimitStore(opts)
	}
}

func validateRateLimitOpts(opts RateLimitOpts) error {
	if opts.PerSessionRPS <= 0 || math.IsNaN(float64(opts.PerSessionRPS)) {
		return fmt.Errorf("server.WithRateLimit: PerSessionRPS must be > 0, got %v", opts.PerSessionRPS)
	}
	if opts.PerSessionBurst < 1 {
		return fmt.Errorf("server.WithRateLimit: PerSessionBurst must be >= 1, got %d", opts.PerSessionBurst)
	}
	if opts.GlobalRPS < 0 || math.IsNaN(float64(opts.GlobalRPS)) {
		return fmt.Errorf("server.WithRateLimit: GlobalRPS must be >= 0, got %v", opts.GlobalRPS)
	}
	if opts.GlobalRPS > 0 && opts.GlobalBurst < 1 {
		return fmt.Errorf("server.WithRateLimit: GlobalBurst must be >= 1 when GlobalRPS > 0, got %d", opts.GlobalBurst)
	}
	if opts.ReapInterval < 0 {
		return fmt.Errorf("server.WithRateLimit: ReapInterval must be >= 0, got %s", opts.ReapInterval)
	}
	if opts.ReapTTL < 0 {
		return fmt.Errorf("server.WithRateLimit: ReapTTL must be >= 0, got %s", opts.ReapTTL)
	}
	return nil
}

// rateLimitEntry is one key's token bucket. inFlight keeps the reaper from
// deleting a key that an admitted call is still using.
type rateLimitEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
	inFlight int
}

// rateLimitStore holds per-key limiters, the optional global limiter, and
// the idle-key reaper. It is safe for concurrent use.
type rateLimitStore struct {
	rps   rate.Limit
	burst int

	keyFunc func(ctx context.Context, request mcp.CallToolRequest) string
	onDeny  func(ctx context.Context, request mcp.CallToolRequest, key string) error

	reapInterval time.Duration
	reapTTL      time.Duration

	global *rate.Limiter

	mu       sync.Mutex
	entries  map[string]*rateLimitEntry
	reaperOn bool
	closed   bool
	now      func() time.Time

	// stop ends the reaper when the owning server is closed, independently of
	// whether any bucket has refilled. reapers lets close wait for the
	// goroutine to exit; liveReapers is the number of running reapers, which
	// tests use to observe that a closed store left none behind.
	stop        chan struct{}
	reapers     sync.WaitGroup
	liveReapers atomic.Int32
}

func newRateLimitStore(opts RateLimitOpts) *rateLimitStore {
	st := &rateLimitStore{
		rps:          opts.PerSessionRPS,
		burst:        opts.PerSessionBurst,
		keyFunc:      opts.KeyFunc,
		onDeny:       opts.OnDeny,
		reapInterval: opts.ReapInterval,
		reapTTL:      opts.ReapTTL,
		entries:      make(map[string]*rateLimitEntry),
		now:          time.Now,
		stop:         make(chan struct{}),
	}
	if st.keyFunc == nil {
		st.keyFunc = defaultRateLimitKey
	}
	if st.reapInterval == 0 {
		st.reapInterval = defaultReapInterval
	}
	if st.reapTTL == 0 {
		st.reapTTL = defaultReapTTL
	}
	if opts.GlobalRPS > 0 {
		st.global = rate.NewLimiter(opts.GlobalRPS, opts.GlobalBurst)
	}
	return st
}

func defaultRateLimitKey(ctx context.Context, _ mcp.CallToolRequest) string {
	if session := ClientSessionFromContext(ctx); session != nil {
		return session.SessionID()
	}
	return ""
}

// admitToolCall consumes one token for the call when a limiter is installed.
// The release function drops the key's in-flight count and must be called
// after an admitted call finishes. A nil limiter admits every call.
func (s *MCPServer) admitToolCall(ctx context.Context, request mcp.CallToolRequest) (func(), error) {
	if s.rateLimit == nil {
		return nil, nil
	}
	return s.rateLimit.admit(ctx, request, s.requestLogger)
}

// admit reports whether the call may run. The per-key limiter is checked
// before the global bucket, and a per-key denial does not spend a global
// token. When the global bucket is already empty, no new per-key limiter is
// created. Admitted calls hold the key until release returns, so the reaper
// cannot evict it mid-request.
//
// The key is resolved before the lock because KeyFunc is caller code. Time is
// then sampled, and the per-key reservation, the global check and any
// cancellation run, under one store lock: a timestamp older than one already
// applied to a limiter would move that limiter's clock backwards, and the
// next call would credit the same refill interval again.
func (st *rateLimitStore) admit(
	ctx context.Context,
	request mcp.CallToolRequest,
	logger *slog.Logger,
) (func(), error) {
	bucket, logKey := st.resolveKey(ctx, request)

	st.mu.Lock()
	now := st.now()
	if st.global != nil && st.global.TokensAt(now) < 1 {
		// The global cap is already exhausted. Refresh an existing key but do
		// not allocate one for a call that cannot run.
		if entry, ok := st.entries[bucket]; ok {
			entry.lastSeen = now
		}
		st.mu.Unlock()
		return nil, st.denial(ctx, request, logKey, logger)
	}

	entry, ok := st.entries[bucket]
	if !ok {
		entry = &rateLimitEntry{limiter: rate.NewLimiter(st.rps, st.burst)}
		st.entries[bucket] = entry
		st.maybeStartReaperLocked()
	}
	entry.inFlight++
	entry.lastSeen = now

	reservation := entry.limiter.ReserveN(now, 1)
	if !reservation.OK() || reservation.DelayFrom(now) > 0 {
		reservation.CancelAt(now)
		entry.inFlight--
		st.mu.Unlock()
		return nil, st.denial(ctx, request, logKey, logger)
	}
	if st.global != nil && !st.global.AllowN(now, 1) {
		reservation.CancelAt(now)
		entry.inFlight--
		st.mu.Unlock()
		return nil, st.denial(ctx, request, logKey, logger)
	}
	st.mu.Unlock()

	// The handler runs outside the lock; only the hold on the key is kept.
	release := func() {
		st.mu.Lock()
		defer st.mu.Unlock()
		entry.inFlight--
		entry.lastSeen = st.now()
	}
	return release, nil
}

func (st *rateLimitStore) resolveKey(ctx context.Context, request mcp.CallToolRequest) (bucket, logKey string) {
	raw := st.keyFunc(ctx, request)
	if raw == "" {
		return rateLimitSharedKey, rateLimitSharedLog
	}
	return raw, raw
}

func (st *rateLimitStore) denial(
	ctx context.Context,
	request mcp.CallToolRequest,
	logKey string,
	logger *slog.Logger,
) error {
	st.logDenial(ctx, request, logKey, logger)
	if st.onDeny != nil {
		if err := st.onDeny(ctx, request, logKey); err != nil {
			return err
		}
	}
	return NewHandlerError(RateLimitExceededError{})
}

func (st *rateLimitStore) logDenial(
	ctx context.Context,
	request mcp.CallToolRequest,
	logKey string,
	logger *slog.Logger,
) {
	if logger == nil {
		return
	}
	attrs := []slog.Attr{
		slog.String(logKeyToolName, request.Params.Name),
		slog.String(logKeyRateLimit, logKey),
	}
	if session := ClientSessionFromContext(ctx); session != nil {
		if id := session.SessionID(); id != "" {
			attrs = append(attrs, slog.String(logKeySessionID, id))
		}
	}
	logger.LogAttrs(ctx, slog.LevelWarn, rateLimitDeniedMessage, attrs...)
}

// maybeStartReaperLocked starts the idle-key reaper if it is not already
// running and the store has not been closed.
func (st *rateLimitStore) maybeStartReaperLocked() {
	if st.reaperOn || st.closed {
		return
	}
	st.reaperOn = true
	st.reapers.Add(1)
	go func() {
		st.liveReapers.Add(1)
		defer st.reapers.Done()
		defer st.liveReapers.Add(-1)
		st.reap()
	}()
}

// reap evicts idle keys until the map drains or the store is closed. The next
// admission that creates a key starts another reaper after a drain.
func (st *rateLimitStore) reap() {
	ticker := time.NewTicker(st.reapInterval)
	defer ticker.Stop()
	for {
		select {
		case <-st.stop:
			return
		case <-ticker.C:
			if st.sweep() {
				return
			}
		}
	}
}

// close stops the reaper and waits for it to exit. It is idempotent, does not
// evict any bucket, and does not wait for in-flight calls. Closing is
// independent of refill: a depleted bucket that would take days to refill no
// longer keeps a goroutine alive.
func (st *rateLimitStore) close() {
	st.mu.Lock()
	if !st.closed {
		st.closed = true
		close(st.stop)
	}
	st.mu.Unlock()
	st.reapers.Wait()
}

// sweep drops keys that are idle past ReapTTL, not in a call, and whose
// bucket has refilled. A depleted bucket stays, because a new limiter would
// start with a full burst. It reports whether the map is now empty.
func (st *rateLimitStore) sweep() (drained bool) {
	st.mu.Lock()
	defer st.mu.Unlock()

	now := st.now()
	cutoff := now.Add(-st.reapTTL)
	for key, entry := range st.entries {
		if entry.inFlight > 0 || !entry.lastSeen.Before(cutoff) {
			continue
		}
		if !rateLimitBucketFull(entry.limiter, now) {
			continue
		}
		delete(st.entries, key)
	}
	if len(st.entries) == 0 {
		st.reaperOn = false
		return true
	}
	return false
}

// rateLimitBucketFull reports whether lim could be replaced by a new
// limiter without granting an extra burst. rate.Inf is always full.
func rateLimitBucketFull(lim *rate.Limiter, at time.Time) bool {
	if lim.Limit() == rate.Inf {
		return true
	}
	burst := lim.Burst()
	if burst <= 0 {
		return true
	}
	return lim.TokensAt(at)+1e-6 >= float64(burst)
}

func (st *rateLimitStore) entryCount() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.entries)
}

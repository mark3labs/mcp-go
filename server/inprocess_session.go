package server

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

// SamplingHandler defines the interface for handling sampling requests from servers.
type SamplingHandler interface {
	CreateMessage(ctx context.Context, request mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error)
}

// ElicitationHandler defines the interface for handling elicitation requests from servers.
type ElicitationHandler interface {
	Elicit(ctx context.Context, request mcp.ElicitationRequest) (*mcp.ElicitationResult, error)
}

// RootsHandler defines the interface for handling roots list requests from servers.
type RootsHandler interface {
	ListRoots(ctx context.Context, request mcp.ListRootsRequest) (*mcp.ListRootsResult, error)
}

type InProcessSession struct {
	clientInfoStore // provides Get/SetClientInfo and Get/SetClientCapabilities via method promotion

	sessionID              string
	notifications          chan mcp.JSONRPCNotification
	initialized            atomic.Bool
	loggingLevel           atomic.Value
	samplingHandler        SamplingHandler
	elicitationHandler     ElicitationHandler
	rootsHandler           RootsHandler
	subscriptionFilter     mcp.SubscriptionFilter
	subscriptionGeneration uint64
	subscriptionID         any
	mu                     sync.RWMutex
}

func NewInProcessSession(sessionID string, samplingHandler SamplingHandler) *InProcessSession {
	return &InProcessSession{
		sessionID:       sessionID,
		notifications:   make(chan mcp.JSONRPCNotification, 100),
		samplingHandler: samplingHandler,
	}
}

func NewInProcessSessionWithHandlers(sessionID string, samplingHandler SamplingHandler, elicitationHandler ElicitationHandler, rootsHandler RootsHandler) *InProcessSession {
	return &InProcessSession{
		sessionID:          sessionID,
		notifications:      make(chan mcp.JSONRPCNotification, 100),
		samplingHandler:    samplingHandler,
		elicitationHandler: elicitationHandler,
		rootsHandler:       rootsHandler,
	}
}

// isInProcess marks this session as dispatching server-initiated requests as
// direct in-process function calls rather than protocol messages, which is why
// they remain available on connections using protocol version 2026-07-28 or
// later.
func (s *InProcessSession) isInProcess() {}

func (s *InProcessSession) SessionID() string {
	return s.sessionID
}

func (s *InProcessSession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	return s.notifications
}

// ClientNotifications returns the receive-only endpoint of the session's
// notification channel. In-process transports use this to drain
// server-to-client notifications (progress, list-changed, resource
// updates, etc.) queued via NotificationChannel and forward them to the
// client's registered notification handler.
func (s *InProcessSession) ClientNotifications() <-chan mcp.JSONRPCNotification {
	return s.notifications
}

type inProcessRequestKey struct{}

// inProcessRequest delivers the notifications of one client message in the
// order they were sent. deliver runs on a goroutine of its own, never on a
// sender's and never with mu held, so a sender does not wait for deliver and
// deliver may send another notification for the same request. pending has no
// limit, so a sender is never refused: it holds what was sent and not yet
// delivered, and nothing more once the request's deliveries are done. mu
// guards the fields below it.
type inProcessRequest struct {
	session   ClientSession
	deliver   func(mcp.JSONRPCNotification)
	cancelled <-chan struct{}

	mu        sync.Mutex
	pending   []mcp.JSONRPCNotification
	accepted  uint64
	delivered uint64
	draining  bool
	ended     bool
	// caughtUp is closed once delivered reaches target, for end to wait on.
	caughtUp chan struct{}
	target   uint64
}

// RequestContext returns a context for handling one client message on s and
// a function that ends it. Until end is called, notifications sent to s with
// the returned context are passed to deliver instead of being queued on the
// notification channel, so the client receives them before the response they
// relate to. deliver is called for one notification at a time, in the order
// the notifications were sent, on a goroutine other than the sender's. A
// notification that deliver itself sends is delivered after deliver returns.
//
// end returns once every notification sent before it has been delivered, or
// when ctx is done, whichever comes first. A notification that is still
// pending when ctx ends is delivered afterwards. A notification sent after
// end while earlier ones are still being delivered joins them and keeps its
// place in that order. Any other notification sent after end is queued on the
// notification channel.
func (s *InProcessSession) RequestContext(ctx context.Context, deliver func(mcp.JSONRPCNotification)) (context.Context, func()) {
	r := &inProcessRequest{session: s, deliver: deliver, cancelled: ctx.Done()}
	return context.WithValue(ctx, inProcessRequestKey{}, r), r.end
}

// end waits for the notifications accepted so far, not for ones accepted
// later, so a sender that outlives the request cannot hold the response back.
// It stops waiting when the request's context is done, so a deliver call that
// blocks cannot hold a caller that gave up.
func (r *inProcessRequest) end() {
	r.mu.Lock()
	r.ended = true
	if r.delivered >= r.accepted {
		r.mu.Unlock()
		return
	}
	if r.caughtUp == nil {
		r.caughtUp = make(chan struct{})
		r.target = r.accepted
	}
	caughtUp := r.caughtUp
	r.mu.Unlock()

	select {
	case <-caughtUp:
	case <-r.cancelled:
	}
}

// tryDeliver accepts notification for in-order delivery and returns without
// waiting for it. It reports false once the request has ended and nothing is
// being delivered.
func (r *inProcessRequest) tryDeliver(notification mcp.JSONRPCNotification) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ended && !r.draining {
		return false
	}
	r.pending = append(r.pending, notification)
	r.accepted++
	if !r.draining {
		r.draining = true
		go r.drain()
	}
	return true
}

// drain delivers the pending notifications until none are left. Only one
// drain runs at a time, which is what keeps the order. mu is not deferred, so
// a panic in deliver surfaces as that panic.
func (r *inProcessRequest) drain() {
	r.mu.Lock()
	for len(r.pending) > 0 {
		next := r.pending[0]
		r.pending[0] = mcp.JSONRPCNotification{}
		r.pending = r.pending[1:]
		r.mu.Unlock()
		r.deliver(next)
		r.mu.Lock()
		r.delivered++
		if r.caughtUp != nil && r.delivered >= r.target {
			close(r.caughtUp)
			r.caughtUp = nil
		}
	}
	r.pending = nil
	r.draining = false
	r.mu.Unlock()
}

func (s *InProcessSession) Initialize() {
	s.loggingLevel.Store(mcp.LoggingLevelError)
	s.initialized.Store(true)
}

func (s *InProcessSession) Initialized() bool {
	return s.initialized.Load()
}

func (s *InProcessSession) SetLogLevel(level mcp.LoggingLevel) {
	s.loggingLevel.Store(level)
}

func (s *InProcessSession) GetLogLevel() mcp.LoggingLevel {
	level := s.loggingLevel.Load()
	if level == nil {
		return mcp.LoggingLevelError
	}
	return level.(mcp.LoggingLevel)
}

// SetSubscriptionFilter records the notification types requested by subscriptions/listen.
// Passing the zero filter clears the subscription. It is safe for concurrent use.
func (s *InProcessSession) SetSubscriptionFilter(filter mcp.SubscriptionFilter) {
	s.setOwnedSubscriptionFilter(context.Background(), nil, filter)
}

func (s *InProcessSession) setOwnedSubscriptionFilter(ctx context.Context, id any, filter mcp.SubscriptionFilter) func() {
	clear, _ := s.activateSubscription(ctx, id, filter, func() error { return nil })
	return clear
}

// activateSubscription queues the acknowledgement and installs its filter under
// the same lock used to prepare subscription notifications.
func (s *InProcessSession) activateSubscription(ctx context.Context, id any, filter mcp.SubscriptionFilter, acknowledge func() error) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return func() {}, err
	}
	if err := acknowledge(); err != nil {
		return func() {}, err
	}
	s.subscriptionGeneration++
	generation := s.subscriptionGeneration
	filter.ResourceSubscriptions = slices.Clone(filter.ResourceSubscriptions)
	s.subscriptionFilter = filter
	s.subscriptionID = id

	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.subscriptionGeneration == generation {
			s.subscriptionFilter = mcp.SubscriptionFilter{}
			s.subscriptionID = nil
		}
	}, nil
}

// SubscriptionFilter returns a snapshot of the requested notification types and
// whether a subscription is active. Sessions without a subscription remain unfiltered.
func (s *InProcessSession) SubscriptionFilter() (mcp.SubscriptionFilter, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	filter := s.subscriptionFilter
	filter.ResourceSubscriptions = slices.Clone(filter.ResourceSubscriptions)
	return filter, !filter.IsEmpty()
}

// subscriptionNotification reads the filter and its correlation ID together so
// a replacement cannot associate a notification with the wrong subscription.
func (s *InProcessSession) subscriptionNotification(notification mcp.JSONRPCNotification) (mcp.JSONRPCNotification, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.subscriptionFilter.IsEmpty() {
		return notification, true
	}
	if !subscriptionFilterAllowsNotification(s.subscriptionFilter, notification.Method) {
		return notification, false
	}
	if s.subscriptionID != nil {
		notification.Params.Meta = maps.Clone(notification.Params.Meta)
		if notification.Params.Meta == nil {
			notification.Params.Meta = make(map[string]any)
		}
		notification.Params.Meta[mcp.MetaKeySubscriptionID] = s.subscriptionID
	}
	return notification, true
}

func (s *InProcessSession) RequestSampling(ctx context.Context, request mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error) {
	s.mu.RLock()
	handler := s.samplingHandler
	s.mu.RUnlock()

	if handler == nil {
		return nil, fmt.Errorf("no sampling handler available")
	}

	return handler.CreateMessage(ctx, request)
}

func (s *InProcessSession) RequestElicitation(ctx context.Context, request mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	s.mu.RLock()
	handler := s.elicitationHandler
	s.mu.RUnlock()

	if handler == nil {
		return nil, fmt.Errorf("no elicitation handler available")
	}

	return handler.Elicit(ctx, request)
}

// ListRoots sends a list roots request to the client and waits for the response.
// Returns an error if no roots handler is available.
func (s *InProcessSession) ListRoots(ctx context.Context, request mcp.ListRootsRequest) (*mcp.ListRootsResult, error) {
	s.mu.RLock()
	handler := s.rootsHandler
	s.mu.RUnlock()

	if handler == nil {
		return nil, fmt.Errorf("no roots handler available")
	}

	return handler.ListRoots(ctx, request)
}

// inProcessSessionCounter numbers in-process sessions: the wall clock alone
// repeats, as it moves in microseconds on some platforms.
var inProcessSessionCounter atomic.Uint64

// GenerateInProcessSessionID generates a unique session ID for inprocess clients
func GenerateInProcessSessionID() string {
	return fmt.Sprintf("inprocess-%d-%d", time.Now().UnixNano(), inProcessSessionCounter.Add(1))
}

// Ensure interface compliance
var (
	_ ClientSession                 = (*InProcessSession)(nil)
	_ SessionWithLogging            = (*InProcessSession)(nil)
	_ SessionWithClientInfo         = (*InProcessSession)(nil)
	_ SessionWithSampling           = (*InProcessSession)(nil)
	_ SessionWithElicitation        = (*InProcessSession)(nil)
	_ SessionWithRoots              = (*InProcessSession)(nil)
	_ SessionWithSubscriptionFilter = (*InProcessSession)(nil)
)

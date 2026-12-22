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
	forwarded              chan forwardedNotification // used instead of notifications while forwarding
	forwardMu              sync.RWMutex               // guards forwarding and forwardStopped
	forwarding             bool
	forwardStopped         bool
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
	return NewInProcessSessionWithHandlers(sessionID, samplingHandler, nil, nil)
}

func NewInProcessSessionWithHandlers(sessionID string, samplingHandler SamplingHandler, elicitationHandler ElicitationHandler, rootsHandler RootsHandler) *InProcessSession {
	return &InProcessSession{
		sessionID:          sessionID,
		notifications:      make(chan mcp.JSONRPCNotification, 100),
		forwarded:          make(chan forwardedNotification, 100),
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

// forwardedNotification is a notification on its way to the function given to
// ForwardNotifications. tracker is nil when it does not belong to a request.
type forwardedNotification struct {
	notification mcp.JSONRPCNotification
	tracker      *notificationTracker
}

// ForwardNotifications starts a goroutine that passes the notifications of s
// to deliver, one at a time and in the order they were sent, until ctx is
// done. It replaces reading ClientNotifications and must be called at most
// once, before s is registered with a server. As with the channel, a limited
// number of notifications can wait while deliver runs, and sending another
// one fails with ErrNotificationChannelBlocked. Notifications that are pending
// when ctx is done, or sent after that, are dropped.
func (s *InProcessSession) ForwardNotifications(ctx context.Context, deliver func(mcp.JSONRPCNotification)) {
	s.forwardMu.Lock()
	s.forwarding = true
	s.forwardMu.Unlock()
	go func() {
		defer s.stopForwarding()
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
			case item := <-s.forwarded:
				deliver(item.notification)
				if item.tracker != nil {
					item.tracker.done()
				}
			case notification := <-s.notifications:
				// Sent straight to NotificationChannel, not by the server.
				deliver(notification)
			}
		}
	}()
}

// stopForwarding drops what is pending, so that no request keeps waiting for
// its delivery. No notification is queued once forwardStopped is set.
func (s *InProcessSession) stopForwarding() {
	s.forwardMu.Lock()
	s.forwardStopped = true
	s.forwardMu.Unlock()
	for {
		select {
		case item := <-s.forwarded:
			if item.tracker != nil {
				item.tracker.done()
			}
		default:
			return
		}
	}
}

// queueNotification queues the notification for session without blocking and
// reports whether there was room.
func queueNotification(ctx context.Context, session ClientSession, notification mcp.JSONRPCNotification) bool {
	if s, ok := session.(*InProcessSession); ok {
		s.forwardMu.RLock()
		defer s.forwardMu.RUnlock()
		if s.forwarding {
			return s.queueForwarded(ctx, notification)
		}
	}
	select {
	case session.NotificationChannel() <- notification:
		return true
	default:
		return false
	}
}

// queueForwarded queues the notification for the ForwardNotifications
// goroutine. The caller must hold forwardMu.
func (s *InProcessSession) queueForwarded(ctx context.Context, notification mcp.JSONRPCNotification) bool {
	if s.forwardStopped {
		return true
	}
	tracker, _ := ctx.Value(notificationTrackerKey{}).(*notificationTracker)
	if tracker != nil && tracker.session != s {
		tracker = nil
	}
	if tracker != nil {
		// Held across the send, so the notification is counted before its
		// delivery is.
		tracker.mu.Lock()
		defer tracker.mu.Unlock()
	}
	select {
	case s.forwarded <- forwardedNotification{notification: notification, tracker: tracker}:
		if tracker != nil {
			tracker.accepted++
		}
		return true
	default:
		return false
	}
}

type notificationTrackerKey struct{}

// notificationTracker counts the notifications sent to session with the
// context that carries it. They are delivered in the order they were
// accepted, so the counts tell which ones have been delivered.
type notificationTracker struct {
	session *InProcessSession

	mu        sync.Mutex
	accepted  int
	delivered int
	// caughtUp is closed once delivered reaches target.
	caughtUp chan struct{}
	target   int
}

// TrackNotifications returns a context for handling one client request on s
// and a function to call once when the request has been handled. That function
// returns a channel that is closed when every notification sent to s with the
// context before the call has been delivered by ForwardNotifications.
func (s *InProcessSession) TrackNotifications(ctx context.Context) (context.Context, func() <-chan struct{}) {
	t := &notificationTracker{session: s}
	return context.WithValue(ctx, notificationTrackerKey{}, t), t.wait
}

func (t *notificationTracker) done() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.delivered++
	if t.caughtUp != nil && t.delivered == t.target {
		close(t.caughtUp)
	}
}

func (t *notificationTracker) wait() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	caughtUp := make(chan struct{})
	if t.delivered >= t.accepted {
		close(caughtUp)
		return caughtUp
	}
	t.caughtUp, t.target = caughtUp, t.accepted
	return caughtUp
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

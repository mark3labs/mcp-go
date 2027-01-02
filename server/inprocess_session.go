package server

import (
	"context"
	"fmt"
	"maps"
	"reflect"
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
	trackMu                sync.Mutex            // guards tracked and forwardStopped
	tracked                []trackedNotification // in the order they were queued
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

// ForwardNotifications starts a goroutine that passes the notifications of s
// to deliver, one at a time and in the order they were queued, until ctx is
// done or the channel is closed. It reads the same channel as
// ClientNotifications, so another reader takes notifications away from it. It
// must be called at most once.
func (s *InProcessSession) ForwardNotifications(ctx context.Context, deliver func(mcp.JSONRPCNotification)) {
	go func() {
		defer s.stopForwarding()
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
			case notification, ok := <-s.notifications:
				if !ok {
					return
				}
				tracker := s.takeTracked(notification)
				deliver(notification)
				if tracker != nil {
					s.trackMu.Lock()
					tracker.done()
					s.trackMu.Unlock()
				}
			}
		}
	}()
}

// stopForwarding releases the requests that wait for a delivery.
func (s *InProcessSession) stopForwarding() {
	s.trackMu.Lock()
	defer s.trackMu.Unlock()
	s.forwardStopped = true
	s.dropTracked(len(s.tracked))
}

// queueNotification reports whether the session accepted the notification
// without waiting for the client to read it.
func queueNotification(ctx context.Context, session ClientSession, notification mcp.JSONRPCNotification) bool {
	if s, ok := session.(*InProcessSession); ok {
		if tracker, ok := ctx.Value(notificationTrackerKey{}).(*notificationTracker); ok && tracker.session == s {
			return s.queueTracked(tracker, notification)
		}
	}
	ch := session.NotificationChannel()
	select {
	case ch <- notification:
		return true
	default:
		// The GET pump always drains, but may be between receives. Match
		// the channel through HTTP context wrappers. A cancellation can
		// itself be sent on an already cancelled context.
		if post, ok := ctx.Value(notificationPostKey{}).(*notificationPost); ok && post.session != nil && ch == post.session.getNotificationInput {
			return sendWhileOpen(context.WithoutCancel(ctx), post.session.done, ch, notification)
		}
		return false
	}
}

// trackedNotification is a queued notification that a request may wait for.
// The channel carries nothing but the notification, so its own copy of the
// fields map tells it apart.
type trackedNotification struct {
	fields  map[string]any
	tracker *notificationTracker
}

func (s *InProcessSession) queueTracked(tracker *notificationTracker, notification mcp.JSONRPCNotification) bool {
	fields := make(map[string]any, len(notification.Params.AdditionalFields))
	maps.Copy(fields, notification.Params.AdditionalFields)
	notification.Params.AdditionalFields = fields

	// Held across the send, so that tracked has the order of the channel and
	// the notification is in it before it is delivered.
	s.trackMu.Lock()
	defer s.trackMu.Unlock()
	select {
	case s.notifications <- notification:
	default:
		return false
	}
	if s.forwardStopped || tracker.caughtUp != nil {
		return true
	}
	s.tracked = append(s.tracked, trackedNotification{fields: fields, tracker: tracker})
	tracker.pending++
	// At most a full channel and the one being delivered can be pending, so
	// anything beyond that went to another reader of the channel.
	s.dropTracked(len(s.tracked) - cap(s.notifications) - 1)
	return true
}

// takeTracked returns the tracker of a notification received from the
// channel, or nil if it has none. Those queued before it went to another
// reader, so their requests stop waiting for them.
func (s *InProcessSession) takeTracked(notification mcp.JSONRPCNotification) *notificationTracker {
	s.trackMu.Lock()
	defer s.trackMu.Unlock()
	fields := reflect.ValueOf(notification.Params.AdditionalFields).Pointer()
	i := slices.IndexFunc(s.tracked, func(t trackedNotification) bool {
		return reflect.ValueOf(t.fields).Pointer() == fields
	})
	if i < 0 {
		return nil
	}
	s.dropTracked(i)
	tracker := s.tracked[0].tracker
	s.tracked = slices.Delete(s.tracked, 0, 1)
	return tracker
}

// dropTracked marks the first n tracked notifications as done. The caller must
// hold trackMu.
func (s *InProcessSession) dropTracked(n int) {
	if n <= 0 {
		return
	}
	for _, t := range s.tracked[:n] {
		t.tracker.done()
	}
	s.tracked = slices.Delete(s.tracked, 0, n)
}

type notificationTrackerKey struct{}

// notificationTracker counts the notifications sent to session with the
// context that carries it that are not delivered yet. It is guarded by the
// session's trackMu.
type notificationTracker struct {
	session  *InProcessSession
	pending  int
	caughtUp chan struct{} // set once the request has been handled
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
	t.pending--
	if t.caughtUp != nil && t.pending == 0 {
		close(t.caughtUp)
	}
}

func (t *notificationTracker) wait() <-chan struct{} {
	t.session.trackMu.Lock()
	defer t.session.trackMu.Unlock()
	t.caughtUp = make(chan struct{})
	if t.pending == 0 {
		close(t.caughtUp)
	}
	return t.caughtUp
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

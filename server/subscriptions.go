package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/mark3labs/mcp-go/mcp"
)

// subscriptionsListenKey carries the JSON-RPC ID of the subscriptions/listen
// request that opened the current notification stream.
type subscriptionsListenKey struct{}

// WithSubscriptionID returns a context tagged with the JSON-RPC ID of the
// subscriptions/listen request that opened the current stream.
func WithSubscriptionID(ctx context.Context, id any) context.Context {
	return context.WithValue(ctx, subscriptionsListenKey{}, id)
}

// SubscriptionIDFromContext returns the JSON-RPC ID of the
// subscriptions/listen request that opened the current stream, or nil when the
// request is not a subscription stream.
func SubscriptionIDFromContext(ctx context.Context) any {
	return ctx.Value(subscriptionsListenKey{})
}

// SessionWithSubscriptionFilter is implemented by sessions that can record
// which notification types a client opted in to through subscriptions/listen.
//
// Protocol version 2026-07-28 makes every server-to-client notification
// opt-in: a server MUST NOT deliver a notification type the client did not
// explicitly request (SEP-2575).
//
// Implementations must be safe for concurrent use: the filter is written by
// the goroutine serving the subscriptions/listen request and read by the
// notification fan-out running on independent goroutines.
type SessionWithSubscriptionFilter interface {
	ClientSession
	// SetSubscriptionFilter records the notification types the client opted
	// in to. Passing the zero filter clears the subscription.
	SetSubscriptionFilter(filter mcp.SubscriptionFilter)
	// SubscriptionFilter returns the notification types the client opted in
	// to, and whether a subscription is currently active.
	SubscriptionFilter() (mcp.SubscriptionFilter, bool)
}

// sessionWithOwnedSubscriptionFilter keeps a returning request from clearing a
// filter installed by its replacement without changing the public session API.
type sessionWithOwnedSubscriptionFilter interface {
	SessionWithSubscriptionFilter
	activateSubscription(ctx context.Context, id any, filter mcp.SubscriptionFilter, acknowledge func() error) (func(), error)
	subscriptionNotification(mcp.JSONRPCNotification) (mcp.JSONRPCNotification, bool)
}

// handleSubscriptionsListen serves the subscriptions/listen RPC introduced in
// protocol version 2026-07-28 (SEP-2575).
//
// It replaces the standalone HTTP GET stream and the
// resources/subscribe and resources/unsubscribe RPCs with a single long-lived
// response stream. The server intersects the client's requested filter with
// its own capabilities, acknowledges the result, and then blocks, delivering
// notifications on the stream until the client cancels the request or
// disconnects.
func (s *MCPServer) handleSubscriptionsListen(
	ctx context.Context,
	id any,
	request mcp.SubscriptionsListenRequest,
) (*mcp.SubscriptionsListenResult, *requestError) {
	if id == nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_REQUEST,
			err:  errors.New("subscriptions/listen requires a request ID"),
		}
	}

	session := ClientSessionFromContext(ctx)
	if session == nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INTERNAL_ERROR,
			err:  errors.New("subscriptions/listen requires an active session"),
		}
	}

	allowed := s.allowedSubscriptions(request.Params.Notifications)

	owned, ownsFilter := session.(sessionWithOwnedSubscriptionFilter)
	filtered, hasFilter := session.(SessionWithSubscriptionFilter)
	var registration *listenRegistration
	if !ownsFilter && (hasFilter || len(allowed.ResourceSubscriptions) > 0) {
		registration = &listenRegistration{id: id, filter: allowed, done: ctx.Done()}
		registration.filter.ResourceSubscriptions = slices.Clone(allowed.ResourceSubscriptions)
		untrack := s.trackSubscription(session, registration)
		defer untrack()
	}

	// Also register the URIs with sessions that maintain a resource subscription store.
	if subs, ok := session.(SessionWithResourceSubscriptions); ok {
		// Track what actually took effect, and arm the cleanup before
		// subscribing: a failure partway through the list must not leave the
		// earlier URIs subscribed for the life of the session.
		var established []string
		defer func() {
			for _, uri := range established {
				subs.UnsubscribeFromResource(uri)
			}
		}()

		for _, uri := range allowed.ResourceSubscriptions {
			if errSubs, ok := session.(SessionWithResourceSubscriptionsErr); ok {
				if err := errSubs.SubscribeToResourceErr(uri); err != nil {
					return nil, &requestError{
						id:   id,
						code: mcp.INVALID_PARAMS,
						err:  fmt.Errorf("subscribing to %q: %w", uri, err),
					}
				}
				established = append(established, uri)
				continue
			}
			subs.SubscribeToResource(uri)
			established = append(established, uri)
		}
	}

	if hasFilter && !ownsFilter {
		filtered.SetSubscriptionFilter(allowed)
		defer filtered.SetSubscriptionFilter(mcp.SubscriptionFilter{})
	}

	// Acknowledge the subscription so the client learns which of its requested
	// notification types were actually established. Every message on the
	// stream, including this one, is tagged with the subscription ID so the
	// client can correlate it.
	ack := mcp.JSONRPCNotification{
		JSONRPC: mcp.JSONRPC_VERSION,
		Notification: mcp.Notification{
			Method: mcp.MethodNotificationSubscriptionsAcknowledged,
			Params: mcp.NotificationParams{
				Meta:             map[string]any{mcp.MetaKeySubscriptionID: id},
				AdditionalFields: map[string]any{"notifications": allowed},
			},
		},
	}
	acknowledge := func() error {
		return s.sendNotificationToSpecificClient(notificationTarget{session: session}, ack)
	}
	var ackErr error
	if ownsFilter {
		var clear func()
		clear, ackErr = owned.activateSubscription(ctx, id, allowed, acknowledge)
		defer clear()
	} else if registration != nil {
		ackErr = s.activateSubscription(ctx, session, registration, ack)
	} else {
		ackErr = acknowledge()
	}
	if ackErr != nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INTERNAL_ERROR,
			err:  fmt.Errorf("sending subscriptions/acknowledged: %w", ackErr),
		}
	}

	// Hold the stream open for as long as anything was subscribed. When the
	// filter is empty there is nothing to deliver, so close immediately.
	if !allowed.IsEmpty() {
		<-ctx.Done()
	}

	result := &mcp.SubscriptionsListenResult{}
	meta := result.EnsureResultMeta()
	meta.SetSubscriptionID(id)
	return result, nil
}

// Session IDs can be reused before the previous listen request returns.
type subscriptionKey struct {
	session    ClientSession
	id         string
	ch         chan<- mcp.JSONRPCNotification
	generation uint64
}

// pendingSubscription covers only sessions already registered when the
// listen started. Once SessionID returns we can narrow it to one registration.
type pendingSubscription struct {
	session    ClientSession
	generation uint64
	id         string
}

func (p pendingSubscription) matches(key subscriptionKey, session ClientSession) bool {
	if p.session == nil {
		return key.id == p.id && key.generation == p.generation
	}
	// SessionID itself can re-enter delivery. Exclude registrations created
	// after this listen started before comparing the session values.
	return key.generation <= p.generation && sameSessionValue(reflect.ValueOf(session), reflect.ValueOf(p.session))
}

// canKeyBySession excludes values that cannot be compared or retrieved from
// a map using their own key, such as structs containing NaN.
func canKeyBySession(session ClientSession) bool {
	v := reflect.ValueOf(session)
	return v.Comparable() && v.Equal(v)
}

// A custom session exposes only one filter, but each listen request has its
// own acknowledgement and ID. A nil channel means it is still registering.
type listenRegistration struct {
	id     any
	filter mcp.SubscriptionFilter
	done   <-chan struct{}
	ch     chan<- mcp.JSONRPCNotification
}

// trackSubscription keeps pending requests visible so broadcasts cannot
// fall back to unfiltered legacy delivery while registration is in progress.
func (s *MCPServer) trackSubscription(session ClientSession, sub *listenRegistration) func() {
	key := subscriptionKey{session: session}
	if !canKeyBySession(session) {
		// Both callbacks can broadcast or replace the registered session.
		s.subscriptionsMu.Lock()
		start := s.lastSessionGeneration
		s.resolvingSubscriptions[sub] = pendingSubscription{session: session, generation: start}
		s.subscriptionsMu.Unlock()
		defer func() {
			s.subscriptionsMu.Lock()
			delete(s.resolvingSubscriptions, sub)
			s.subscriptionsMu.Unlock()
		}()
		id := session.SessionID()
		s.subscriptionsMu.Lock()
		generation := s.sessionGenerations[id]
		if generation > start {
			// The ID was reused inside SessionID. This request belongs to the old session.
			generation = 0
		}
		s.resolvingSubscriptions[sub] = pendingSubscription{id: id, generation: generation}
		s.subscriptionsMu.Unlock()
		key = subscriptionKey{id: id, ch: session.NotificationChannel(), generation: generation}
	}

	s.subscriptionsMu.Lock()
	s.subscriptions[key] = append(s.subscriptions[key], sub)
	s.subscriptionsMu.Unlock()

	return func() {
		s.subscriptionsMu.Lock()
		defer s.subscriptionsMu.Unlock()
		subs := s.subscriptions[key]
		if len(subs) == 1 {
			delete(s.subscriptions, key)
		} else {
			i := slices.Index(subs, sub)
			s.subscriptions[key] = slices.Delete(subs, i, i+1)
		}
	}
}

// subscriptionsFor prefers an acknowledged listener over an in-flight lookup
// for the same session. The caller must hold subscriptionsMu.
func (s *MCPServer) subscriptionsFor(key subscriptionKey, session ClientSession) []*listenRegistration {
	if subs := s.subscriptions[key]; len(subs) > 0 || key.session != nil {
		return subs
	}
	for sub, pending := range s.resolvingSubscriptions {
		if pending.matches(key, session) {
			return []*listenRegistration{sub}
		}
	}
	return nil
}

// sameSessionValue checks for a possible match while SessionID is unknown.
// Compare references without reading mutable contents.
func sameSessionValue(a, b reflect.Value) bool {
	if a.Type() != b.Type() {
		return false
	}
	switch a.Kind() {
	case reflect.Interface:
		if a.IsNil() || b.IsNil() {
			return a.IsNil() && b.IsNil()
		}
		return sameSessionValue(a.Elem(), b.Elem())
	case reflect.Struct:
		for i := range a.NumField() {
			if !sameSessionValue(a.Field(i), b.Field(i)) {
				return false
			}
		}
	case reflect.Array:
		for i := range a.Len() {
			if !sameSessionValue(a.Index(i), b.Index(i)) {
				return false
			}
		}
	case reflect.Slice:
		return a.Pointer() == b.Pointer() && a.Len() == b.Len() && a.Cap() == b.Cap()
	case reflect.Map:
		return a.Pointer() == b.Pointer()
	case reflect.Func:
		// Unexported fields cannot be extracted from a copied session.
		if !a.CanInterface() || !b.CanInterface() {
			return a.IsNil() == b.IsNil()
		}
		// Compare the closures, not their shared code pointer or the
		// addresses of fields in separate copies of a value session.
		return reflect.ValueOf(a.Interface()) == reflect.ValueOf(b.Interface())
	case reflect.Float32, reflect.Float64:
		return cmp.Compare(a.Float(), b.Float()) == 0
	case reflect.Complex64, reflect.Complex128:
		x, y := a.Complex(), b.Complex()
		return cmp.Compare(real(x), real(y)) == 0 && cmp.Compare(imag(x), imag(y)) == 0
	default:
		return a.Equal(b)
	}
	return true
}

func (s *MCPServer) activateSubscription(ctx context.Context, session ClientSession, sub *listenRegistration, ack mcp.JSONRPCNotification) error {
	// Resolve the channel before locking: a session callback can broadcast.
	sessionID, ch := session.SessionID(), notificationChannel(session)
	s.subscriptionsMu.Lock()
	defer s.subscriptionsMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.enqueueNotification(sessionID, ch, ack); err != nil {
		return err
	}
	sub.ch = ch
	return nil
}

// sendCustomSubscriptionNotification serializes delivery with the acknowledgement.
// Custom session callbacks must run outside the lock because they can broadcast.
func (s *MCPServer) sendCustomSubscriptionNotification(target notificationTarget, notification mcp.JSONRPCNotification) error {
	session := target.session
	id := session.SessionID()
	key := subscriptionKey{session: session}
	if !canKeyBySession(session) {
		key = subscriptionKey{id: id, ch: session.NotificationChannel(), generation: target.generation}
	}
	var fallback chan<- mcp.JSONRPCNotification
	s.subscriptionsMu.RLock()
	subs := s.subscriptionsFor(key, session)
	if len(subs) == 0 {
		s.subscriptionsMu.RUnlock()
		if !subscriptionAllowsNotification(session, notification.Notification) {
			return nil
		}
		fallback = notificationChannel(session)
		s.subscriptionsMu.RLock()
		subs = s.subscriptionsFor(key, session)
	}
	defer s.subscriptionsMu.RUnlock()

	// A listen request may have activated while the callbacks ran. Only
	// enqueue an untagged notification if the session is still untracked.
	if len(subs) == 0 {
		if target.generation != 0 && s.sessionGenerations[id] != target.generation {
			return nil
		}
		return s.enqueueNotification(id, fallback, notification)
	}
	var err error
	for _, sub := range subs {
		if sub.ch == nil || !subscriptionFilterAllowsNotification(sub.filter, notification.Notification) {
			continue
		}
		select {
		case <-sub.done:
			continue
		default:
			if sendErr := s.enqueueNotification(id, sub.ch, tagSubscription(notification, sub.id)); sendErr != nil {
				err = sendErr
			}
		}
	}
	return err
}

// registerListenSession makes a session serving a subscriptions/listen stream
// reachable by the notifications the server broadcasts. It is for transports
// that serve each modern request with an ephemeral session they never
// register, such as Streamable HTTP. It fires no session hooks, because the
// session is not a client session in its own right.
func (s *MCPServer) registerListenSession(session ClientSession) {
	s.listenSessions.Store(session, struct{}{})
}

// unregisterListenSession undoes registerListenSession.
func (s *MCPServer) unregisterListenSession(session ClientSession) {
	s.listenSessions.Delete(session)
}

// allowedSubscriptions intersects the notification types a client asked for
// with the capabilities this server actually advertises. The server MUST NOT
// establish a subscription it cannot serve.
func (s *MCPServer) allowedSubscriptions(want mcp.SubscriptionFilter) mcp.SubscriptionFilter {
	s.capabilitiesMu.RLock()
	defer s.capabilitiesMu.RUnlock()

	var allowed mcp.SubscriptionFilter
	if want.ToolsListChanged && s.capabilities.tools != nil && s.capabilities.tools.listChanged {
		allowed.ToolsListChanged = true
	}
	if want.PromptsListChanged && s.capabilities.prompts != nil && s.capabilities.prompts.listChanged {
		allowed.PromptsListChanged = true
	}
	if want.ResourcesListChanged && s.capabilities.resources != nil && s.capabilities.resources.listChanged {
		allowed.ResourcesListChanged = true
	}
	if len(want.ResourceSubscriptions) > 0 && s.capabilities.resources != nil && s.capabilities.resources.subscribe {
		allowed.ResourceSubscriptions = append([]string(nil), want.ResourceSubscriptions...)
	}
	return allowed
}

// subscriptionAllowsNotification reports whether a session that opted in
// through subscriptions/listen should receive the given notification.
//
// Sessions that never opened a subscription stream are unaffected: they are
// legacy sessions, where notifications are not opt-in.
func subscriptionAllowsNotification(session ClientSession, notification mcp.Notification) bool {
	filtered, ok := session.(SessionWithSubscriptionFilter)
	if !ok {
		return true
	}
	filter, active := filtered.SubscriptionFilter()
	if !active {
		return true
	}
	return subscriptionFilterAllowsNotification(filter, notification)
}

func subscriptionFilterAllowsNotification(filter mcp.SubscriptionFilter, notification mcp.Notification) bool {
	switch notification.Method {
	case mcp.MethodNotificationToolsListChanged:
		return filter.ToolsListChanged
	case mcp.MethodNotificationPromptsListChanged:
		return filter.PromptsListChanged
	case mcp.MethodNotificationResourcesListChanged:
		return filter.ResourcesListChanged
	case mcp.MethodNotificationResourceUpdated:
		uri, ok := notification.Params.AdditionalFields["uri"].(string)
		return ok && slices.Contains(filter.ResourceSubscriptions, uri)
	default:
		// Opt-in is absolute: a server MUST NOT deliver a notification type
		// the client did not request. Anything outside the filter's
		// vocabulary - a custom broadcast, or an extension's notifications -
		// therefore stays off the subscription stream. An extension that
		// defines its own notifications negotiates them through its own
		// capability and needs its own delivery path.
		return false
	}
}

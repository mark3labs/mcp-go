package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/mark3labs/mcp-go/mcp"
)

const (
	defaultEmitBufferMaxAge    = 10 * time.Minute
	defaultEmitBufferMaxEvents = 10_000
	defaultPollSubscriptionTTL = 5 * time.Minute
	defaultNextPoll            = 30 * time.Second
	defaultPollMaxEvents       = 100
	maxPollMaxEvents           = 1000
	// emitPollWindow bounds the buffered entries a poll copies at a time.
	emitPollWindow = 128
)

// defaultEventSchema is the inputSchema and payloadSchema of an event type
// that declares none: any object.
var defaultEventSchema = json.RawMessage(`{"type":"object"}`)

// ErrEventNotEmitOnly is returned by [MCPServer.EmitEvent] for an event type
// that reads its events with a check function.
var ErrEventNotEmitOnly = errors.New("event type is not emit-only")

// EventsOptions configures the SEP-3415 events extension. Zero values take the
// defaults.
type EventsOptions struct {
	// ListChanged advertises and sends notifications/events/list_changed when
	// event types are added or removed.
	ListChanged bool

	// GetPrincipal returns the authenticated subject of a request, such as an
	// OAuth sub. Poll subscriptions are leased per principal, event name and
	// arguments; without a principal every caller shares one lease per event
	// name and arguments.
	GetPrincipal func(ctx context.Context) (string, bool)

	// EmitBufferMaxAge is how long an emit-only event type keeps an emitted
	// event for poll clients. It defaults to 10 minutes.
	EmitBufferMaxAge time.Duration

	// EmitBufferMaxEvents caps the events an emit-only event type keeps. It
	// defaults to 10000.
	EmitBufferMaxEvents int

	// PollSubscriptionTTL is how long a poll subscription lives without a
	// poll before OnUnsubscribe runs. It defaults to 5 minutes.
	PollSubscriptionTTL time.Duration

	// DefaultNextPoll is the nextPollMs sent when a check function suggests
	// none. It defaults to 30 seconds. Every suggestion is capped at half of
	// PollSubscriptionTTL, so a client that follows it keeps its lease.
	DefaultNextPoll time.Duration
}

func (o EventsOptions) withDefaults() EventsOptions {
	if o.EmitBufferMaxAge <= 0 {
		o.EmitBufferMaxAge = defaultEmitBufferMaxAge
	}
	if o.EmitBufferMaxEvents <= 0 {
		o.EmitBufferMaxEvents = defaultEmitBufferMaxEvents
	}
	if o.PollSubscriptionTTL <= 0 {
		o.PollSubscriptionTTL = defaultPollSubscriptionTTL
	}
	if o.DefaultNextPoll <= 0 {
		o.DefaultNextPoll = defaultNextPoll
	}
	return o
}

// WithEvents turns on the SEP-3415 events extension: the server advertises
// [mcp.ExtensionEvents] and serves events/list and events/poll to clients
// speaking protocol version 2026-07-28 or later. Register event types with
// [MCPServer.AddEvent].
func WithEvents(options EventsOptions) ServerOption {
	return func(s *MCPServer) {
		s.capabilitiesMu.Lock()
		defer s.capabilitiesMu.Unlock()
		s.capabilities.events = &eventsCapabilities{listChanged: options.ListChanged}
		s.events.options = options.withDefaults()
	}
}

// eventsCapabilities defines the supported events-related features.
type eventsCapabilities struct {
	listChanged bool
}

// EventContext describes the subscription an event callback runs for.
type EventContext struct {
	// Name is the event type name.
	Name string
	// SubscriptionID is an opaque identifier the server assigns to the
	// subscription.
	SubscriptionID string
	// Principal is the subscriber from [EventsOptions.GetPrincipal], or
	// empty without one.
	Principal string
	// Mode is how the subscription's events are delivered.
	Mode mcp.DeliveryMode
}

// EventCheckRequest is what a check function reads events for.
type EventCheckRequest struct {
	EventContext
	// Arguments are the subscription arguments, valid against the event
	// type's input schema.
	Arguments map[string]any
	// Cursor is where to read from. Nil means now: return the current
	// position, as any events returned with it are dropped.
	Cursor *string
	// MaxEvents is the most events to return. Set HasMore on the result
	// when more are waiting.
	MaxEvents int
	// MaxAge is how far back the client wants events, or zero for no limit.
	// Events older than that are dropped from the result.
	MaxAge time.Duration
}

// EventInput is one event as an author produces it. The server fills the
// event name, and the timestamp when it is empty.
type EventInput struct {
	// EventID is the upstream event's stable identifier, for deduplication.
	// A check function must set it; EmitEvent generates one when empty.
	EventID string
	// Timestamp is when the event happened, in RFC 3339. Empty means when
	// the server read or emitted it.
	Timestamp string
	// Data is the payload, valid against the event type's payload schema.
	Data map[string]any
	// Meta carries protocol and extension metadata.
	Meta *mcp.Meta
}

// EventResult is what a check function returns.
type EventResult struct {
	// Events are the events since the request's cursor.
	Events []EventInput
	// Cursor is where the next check resumes. Nil means the upstream cannot
	// resume: the event type has no replay, and every check gets a nil
	// cursor and returns what happened since the previous check.
	Cursor *string
	// NextPoll is how long a poll client should wait before polling again,
	// or zero for [EventsOptions.DefaultNextPoll].
	NextPoll time.Duration
	// Truncated reports that the upstream lost history since the cursor it
	// was given. It is ignored with a nil Cursor.
	Truncated bool
	// HasMore reports that more events are waiting beyond MaxEvents.
	HasMore bool
}

// EventCheckFunc reads the events of a subscription since a cursor. Return
// an error from server.NewHandlerError(mcp.NewEventsError(...)) to answer
// with a SEP-3415 error code, such as FORBIDDEN.
type EventCheckFunc func(ctx context.Context, request EventCheckRequest) (*EventResult, error)

// EventMatchFunc reports whether an emitted event goes to a subscription.
// It may run concurrently for different polls. The event and arguments are
// read-only.
type EventMatchFunc func(ec EventContext, event EventInput, arguments map[string]any) bool

// EventTransformFunc shapes an emitted event for one subscription.
// It may run concurrently for different polls and may edit the top-level
// Data and Meta fields. To change nested values, copy them before editing.
// Arguments are read-only.
type EventTransformFunc func(ec EventContext, event EventInput, arguments map[string]any) EventInput

// EventSubscribeFunc runs when a subscription starts. Returning an error
// refuses the subscription.
type EventSubscribeFunc func(ctx context.Context, ec EventContext, arguments map[string]any) error

// EventUnsubscribeFunc runs when a subscription ends. A poll subscription
// ends when no poll renews it within [EventsOptions.PollSubscriptionTTL], or
// when its event type is deleted. It receives a background context.
type EventUnsubscribeFunc func(ctx context.Context, ec EventContext, arguments map[string]any)

// ServerEvent is an event type and the callbacks that serve it.
//
// An event type with a Check function reads its events from the upstream
// since a cursor. An event type without one is emit-only: [MCPServer.EmitEvent]
// feeds a bounded in-memory buffer, which poll clients read. Events emitted
// before a restart are lost, and clients then get truncated: true.
type ServerEvent struct {
	// Event describes the event type. Its Delivery is set by the server
	// from the delivery modes it serves.
	Event mcp.EventDescriptor
	// Check reads the events since a cursor. Nil makes the type emit-only.
	Check EventCheckFunc
	// Match decides whether an emitted event goes to a subscription. Nil
	// sends every event to every subscription. Emit-only types only.
	Match EventMatchFunc
	// Transform shapes an emitted event per subscription. Nil sends events
	// as emitted. Emit-only types only.
	Transform EventTransformFunc
	// OnSubscribe runs when a subscription starts. It should be idempotent:
	// it runs again for a subscription that outlived a restart.
	OnSubscribe EventSubscribeFunc
	// OnUnsubscribe runs when a subscription ends.
	OnUnsubscribe EventUnsubscribeFunc
}

// eventsState holds the registered event types and live poll leases.
type eventsState struct {
	options EventsOptions

	mu      sync.RWMutex
	entries map[string]*eventEntry
	leases  map[eventLeaseKey]*eventLease
}

type eventEntry struct {
	event       ServerEvent
	inputSchema *jsonschema.Schema
	bindings    []mcp.ParamHeaderBinding
	buffer      *emitBuffer
}

// AddEvent registers an event type, replacing one with the same name. It
// panics on an event type with no name, a schema that is not valid JSON,
// invalid x-mcp-header annotations, or Match or Transform on a check type.
func (s *MCPServer) AddEvent(event ServerEvent) {
	s.AddEvents(event)
}

// AddEvents registers several event types at once. See [MCPServer.AddEvent].
func (s *MCPServer) AddEvents(events ...ServerEvent) {
	s.implicitlyRegisterEventsCapabilities()
	options := s.eventsOptions()

	staged := make(map[string]*eventEntry, len(events))
	for _, event := range events {
		entry, err := newEventEntry(event, options)
		if err != nil {
			panic(err.Error())
		}
		staged[event.Event.Name] = entry
	}

	s.events.mu.Lock()
	if s.events.entries == nil {
		s.events.entries = make(map[string]*eventEntry, len(staged))
	}
	for name, entry := range staged {
		if previous, ok := s.events.entries[name]; ok && previous.buffer != nil && entry.buffer != nil {
			entry.buffer = previous.buffer
		}
		s.events.entries[name] = entry
	}
	s.events.mu.Unlock()

	s.notifyEventsListChanged()
}

// DeleteEvents removes event types. Their poll subscriptions end and run
// OnUnsubscribe, and later polls get NOT_FOUND.
func (s *MCPServer) DeleteEvents(names ...string) {
	s.events.mu.Lock()
	removed := false
	var ended []*eventLease
	for _, name := range names {
		if _, ok := s.events.entries[name]; ok {
			delete(s.events.entries, name)
			removed = true
			for key, lease := range s.events.leases {
				if key.name == name {
					delete(s.events.leases, key)
					if lease.timer != nil {
						lease.timer.Stop()
						ended = append(ended, lease)
					}
				}
			}
		}
	}
	s.events.mu.Unlock()
	if !removed {
		return
	}
	for _, lease := range ended {
		lease.end()
	}
	s.notifyEventsListChanged()
}

// EmitEvent publishes an event of an emit-only event type to its
// subscriptions. It fails for an unknown event type and with
// [ErrEventNotEmitOnly] for one that has a check function.
// The buffer retains references to Data and Meta, which must be
// treated as read-only after emission.
func (s *MCPServer) EmitEvent(_ context.Context, name string, event EventInput) error {
	s.events.mu.RLock()
	entry, ok := s.events.entries[name]
	s.events.mu.RUnlock()
	if !ok {
		return fmt.Errorf("event type %q is not registered", name)
	}
	if entry.buffer == nil {
		return fmt.Errorf("event type %q: %w", name, ErrEventNotEmitOnly)
	}
	now := time.Now()
	if event.EventID == "" {
		event.EventID = "evt_" + randomHex(16)
	}
	if event.Timestamp == "" {
		event.Timestamp = now.UTC().Format(time.RFC3339Nano)
	}
	entry.buffer.append(now, event)
	return nil
}

func newEventEntry(event ServerEvent, options EventsOptions) (*eventEntry, error) {
	name := event.Event.Name
	if name == "" {
		return nil, errors.New("event type name is empty")
	}
	if event.Check != nil && (event.Match != nil || event.Transform != nil) {
		return nil, fmt.Errorf("event type %q: Match and Transform apply to emit-only types only", name)
	}

	descriptor := event.Event
	descriptor.Delivery = []mcp.DeliveryMode{mcp.DeliveryModePoll}
	if len(descriptor.InputSchema) == 0 {
		descriptor.InputSchema = defaultEventSchema
	}
	if len(descriptor.PayloadSchema) == 0 {
		descriptor.PayloadSchema = defaultEventSchema
	}
	if !json.Valid(descriptor.InputSchema) {
		return nil, fmt.Errorf("event type %q: inputSchema is not valid JSON", name)
	}
	if !json.Valid(descriptor.PayloadSchema) {
		return nil, fmt.Errorf("event type %q: payloadSchema is not valid JSON", name)
	}
	if err := mcp.ValidateSchemaParamHeaderAnnotations(descriptor.InputSchema); err != nil {
		return nil, fmt.Errorf("event type %q: %w", name, err)
	}
	event.Event = descriptor

	entry := &eventEntry{
		event:    event,
		bindings: mcp.ExtractSchemaParamHeaderBindings(descriptor.InputSchema),
	}
	compiled, err := compileSchema("event", name, descriptor.InputSchema)
	if err != nil {
		return nil, err
	}
	entry.inputSchema = compiled
	if event.Check == nil {
		entry.buffer = newEmitBuffer(options.EmitBufferMaxAge, options.EmitBufferMaxEvents)
	}
	return entry, nil
}

func (s *MCPServer) implicitlyRegisterEventsCapabilities() {
	s.implicitlyRegisterCapabilities(
		func() bool { return s.capabilities.events != nil },
		func() {
			s.capabilities.events = &eventsCapabilities{}
			s.events.options = s.events.options.withDefaults()
		},
	)
}

func (s *MCPServer) eventsOptions() EventsOptions {
	s.capabilitiesMu.RLock()
	defer s.capabilitiesMu.RUnlock()
	return s.events.options
}

func (s *MCPServer) eventsEnabled() bool {
	s.capabilitiesMu.RLock()
	defer s.capabilitiesMu.RUnlock()
	return s.capabilities.events != nil
}

func (s *MCPServer) eventsListChangedEnabled() bool {
	s.capabilitiesMu.RLock()
	defer s.capabilitiesMu.RUnlock()
	return s.capabilities.events != nil && s.capabilities.events.listChanged
}

// notifyEventsListChanged sends notifications/events/list_changed to the
// sessions whose subscriptions/listen stream opted in. Sessions without one
// never get it: the notification exists only on that stream.
func (s *MCPServer) notifyEventsListChanged() {
	if !s.eventsListChangedEnabled() {
		return
	}
	notification := mcp.JSONRPCNotification{
		JSONRPC:      mcp.JSONRPC_VERSION,
		Notification: mcp.Notification{Method: mcp.MethodNotificationEventsListChanged},
	}
	send := func(session ClientSession) {
		filtered, ok := session.(SessionWithSubscriptionFilter)
		if !ok {
			return
		}
		if _, active := filtered.SubscriptionFilter(); !active {
			return
		}
		s.broadcastToSession(session, notification)
	}
	s.sessions.Range(func(_, v any) bool {
		if session, ok := v.(ClientSession); ok && session.Initialized() {
			send(session)
		}
		return true
	})
	s.listenSessions.Range(func(k, _ any) bool {
		send(k.(ClientSession))
		return true
	})
}

func (s *MCPServer) eventEntry(name string) (*eventEntry, bool) {
	s.events.mu.RLock()
	defer s.events.mu.RUnlock()
	entry, ok := s.events.entries[name]
	return entry, ok
}

// eventHeaderBindings returns the x-mcp-header bindings of a registered
// event type.
func (s *MCPServer) eventHeaderBindings(name string) []mcp.ParamHeaderBinding {
	entry, ok := s.eventEntry(name)
	if !ok {
		return nil
	}
	return entry.bindings
}

func (s *MCPServer) handleListEvents(
	ctx context.Context,
	id any,
	request mcp.ListEventsRequest,
) (*mcp.ListEventsResult, *requestError) {
	s.events.mu.RLock()
	descriptors := make([]mcp.EventDescriptor, 0, len(s.events.entries))
	for _, entry := range s.events.entries {
		descriptors = append(descriptors, entry.event.Event)
	}
	s.events.mu.RUnlock()
	slices.SortFunc(descriptors, func(a, b mcp.EventDescriptor) int {
		return strings.Compare(a.Name, b.Name)
	})

	page, nextCursor, err := listByPagination(ctx, s, request.Params.Cursor, descriptors)
	if err != nil {
		return nil, &requestError{id: id, code: mcp.INVALID_PARAMS, err: err}
	}
	return &mcp.ListEventsResult{
		PaginatedResult: mcp.PaginatedResult{NextCursor: nextCursor},
		Events:          page,
	}, nil
}

func (s *MCPServer) handlePollEvents(
	ctx context.Context,
	id any,
	request mcp.PollEventsRequest,
) (*mcp.PollEventsResult, *requestError) {
	params := request.Params
	entry, ok := s.eventEntry(params.Name)
	if !ok {
		return nil, handlerError(ctx, id, eventNotFound(params.Name))
	}

	maxEvents := defaultPollMaxEvents
	if params.MaxEvents != nil {
		if *params.MaxEvents < 1 {
			return nil, eventsRequestError(id, mcp.INVALID_PARAMS, "maxEvents must be at least 1", nil)
		}
		maxEvents = min(*params.MaxEvents, maxPollMaxEvents)
	}
	var maxAge time.Duration
	if params.MaxAgeMs != nil {
		if *params.MaxAgeMs < 0 {
			return nil, eventsRequestError(id, mcp.INVALID_PARAMS, "maxAgeMs must not be negative", nil)
		}
		if params.Cursor != nil {
			maxAge = time.Duration(min(*params.MaxAgeMs, math.MaxInt64/int64(time.Millisecond))) * time.Millisecond
		}
	}

	arguments := params.Arguments
	if arguments == nil {
		arguments = map[string]any{}
	}
	if err := validateEventArguments(entry, arguments); err != nil {
		return nil, eventsRequestError(id, mcp.INVALID_PARAMS, err.Error(), nil)
	}

	options := s.eventsOptions()
	principal, hasPrincipal := "", false
	if options.GetPrincipal != nil {
		principal, hasPrincipal = options.GetPrincipal(ctx)
	}

	lease, isNew, err := s.acquireEventLease(ctx, entry, principal, hasPrincipal, arguments, options.PollSubscriptionTTL)
	if err != nil {
		return nil, handlerError(ctx, id, err)
	}

	var result *mcp.PollEventsResult
	if entry.event.Check != nil {
		result, err = pollCheck(ctx, entry, lease, params.Cursor, isNew, maxEvents, maxAge, options)
		if err != nil {
			return nil, handlerError(ctx, id, err)
		}
	} else {
		result = entry.buffer.poll(time.Now(), entry.event, lease, params.Cursor, maxEvents, maxAge)
		result.NextPollMs = durationMillis(nextPollInterval(0, options))
	}
	return result, nil
}

func eventsRequestError(id any, code int, message string, data map[string]any) *requestError {
	err := &requestError{id: id, code: code, err: errors.New(message), message: &message}
	if data != nil {
		err.data = data
	}
	return err
}

func eventNotFound(name string) error {
	return NewHandlerError(mcp.NewEventsError(mcp.NOT_FOUND, fmt.Sprintf("unknown event type %q", name), map[string]any{"kind": "event"}))
}

func validateEventArguments(entry *eventEntry, arguments map[string]any) error {
	if entry.inputSchema == nil {
		return nil
	}
	value, err := normalizeArgumentsForValidation(arguments)
	if err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	if err := entry.inputSchema.Validate(value); err != nil {
		return formatValidationError(err)
	}
	return nil
}

func pollCheck(
	ctx context.Context,
	entry *eventEntry,
	lease *eventLease,
	cursor *string,
	isNew bool,
	maxEvents int,
	maxAge time.Duration,
	options EventsOptions,
) (*mcp.PollEventsResult, error) {
	checked, err := entry.event.Check(ctx, EventCheckRequest{
		EventContext: lease.ec,
		Arguments:    lease.arguments,
		Cursor:       cursor,
		MaxEvents:    maxEvents,
		MaxAge:       maxAge,
	})
	if err != nil {
		return nil, err
	}
	if checked == nil {
		checked = &EventResult{}
	}

	result := &mcp.PollEventsResult{
		Events:     []mcp.EventOccurrence{},
		Cursor:     checked.Cursor,
		HasMore:    checked.HasMore,
		NextPollMs: durationMillis(nextPollInterval(checked.NextPoll, options)),
	}
	if cursor != nil && checked.Cursor != nil {
		result.Truncated = checked.Truncated
	}

	// A nil cursor starts from now, so the events read with it are dropped.
	// An event type without replay always polls with a nil cursor: after the
	// lease's first poll, its events are the ones since the previous poll.
	if cursor == nil && (isNew || checked.Cursor != nil) {
		result.HasMore = false
		return result, nil
	}

	now := time.Now()
	for _, input := range checked.Events {
		if input.EventID == "" {
			slog.WarnContext(ctx, "mcp: dropping an event without an eventId", "event", entry.event.Event.Name)
			continue
		}
		occurrence := occurrenceFromInput(entry.event.Event.Name, input, now)
		if tooOld(occurrence.Timestamp, now, maxAge) {
			result.Truncated = true
			continue
		}
		result.Events = append(result.Events, occurrence)
	}
	return result, nil
}

func occurrenceFromInput(name string, input EventInput, now time.Time) mcp.EventOccurrence {
	timestamp := input.Timestamp
	if timestamp == "" {
		timestamp = now.UTC().Format(time.RFC3339Nano)
	}
	data := input.Data
	if data == nil {
		data = map[string]any{}
	}
	return mcp.EventOccurrence{
		EventID:   input.EventID,
		Name:      name,
		Timestamp: timestamp,
		Data:      data,
		Meta:      input.Meta,
	}
}

// tooOld reports whether an RFC 3339 timestamp is older than maxAge. A
// timestamp that cannot be read is kept.
func tooOld(timestamp string, now time.Time, maxAge time.Duration) bool {
	if maxAge <= 0 {
		return false
	}
	at, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil {
		return false
	}
	return at.Before(now.Add(-maxAge))
}

func nextPollInterval(suggested time.Duration, options EventsOptions) time.Duration {
	next := suggested
	if next <= 0 {
		next = options.DefaultNextPoll
	}
	return min(next, options.PollSubscriptionTTL/2)
}

// durationMillis rounds a duration up to whole milliseconds.
func durationMillis(d time.Duration) int64 {
	return int64(math.Ceil(float64(d) / float64(time.Millisecond)))
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// eventLeaseKey identifies a poll subscription: poll has no subscribe step,
// so a subscription is a principal polling an event name with arguments.
type eventLeaseKey struct {
	principal    string
	hasPrincipal bool
	name         string
	arguments    string
}

// eventLease is a poll subscription, renewed by every poll and ended when
// none comes within the subscription TTL.
type eventLease struct {
	key       eventLeaseKey
	ec        EventContext
	arguments map[string]any
	ready     chan struct{}
	err       error
	expiresAt time.Time
	timer     *time.Timer // Set only after OnSubscribe succeeds on an active lease.

	onUnsubscribe EventUnsubscribeFunc
}

// acquireEventLease returns the poll lease for a subscription and renews it.
// The first poll of a subscription runs OnSubscribe, which concurrent polls
// of the same subscription wait for. When it fails, no lease is kept.
func (s *MCPServer) acquireEventLease(
	ctx context.Context,
	entry *eventEntry,
	principal string,
	hasPrincipal bool,
	arguments map[string]any,
	ttl time.Duration,
) (*eventLease, bool, error) {
	canonical, err := json.Marshal(arguments)
	if err != nil {
		return nil, false, err
	}
	key := eventLeaseKey{
		principal:    principal,
		hasPrincipal: hasPrincipal,
		name:         entry.event.Event.Name,
		arguments:    string(canonical),
	}

	s.events.mu.Lock()
	if s.events.entries[key.name] != entry {
		s.events.mu.Unlock()
		return nil, false, eventNotFound(key.name)
	}
	if s.events.leases == nil {
		s.events.leases = make(map[eventLeaseKey]*eventLease)
	}
	if lease, ok := s.events.leases[key]; ok {
		lease.expiresAt = time.Now().Add(ttl)
		s.events.mu.Unlock()
		select {
		case <-lease.ready:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
		if lease.err != nil {
			return nil, false, lease.err
		}
		return lease, false, nil
	}
	lease := &eventLease{
		key: key,
		ec: EventContext{
			Name:           key.name,
			SubscriptionID: "sub_" + randomHex(8),
			Principal:      principal,
			Mode:           mcp.DeliveryModePoll,
		},
		arguments:     arguments,
		ready:         make(chan struct{}),
		expiresAt:     time.Now().Add(ttl),
		onUnsubscribe: entry.event.OnUnsubscribe,
	}
	s.events.leases[key] = lease
	s.events.mu.Unlock()

	if entry.event.OnSubscribe != nil {
		err = entry.event.OnSubscribe(ctx, lease.ec, arguments)
	}
	s.events.mu.Lock()
	deleted := s.events.leases[key] != lease
	switch {
	case deleted:
		lease.err = eventNotFound(key.name)
	case err != nil:
		lease.err = err
		delete(s.events.leases, key)
	default:
		lease.timer = time.AfterFunc(time.Until(lease.expiresAt), func() { s.expireEventLease(lease) })
	}
	close(lease.ready)
	s.events.mu.Unlock()
	if deleted && err == nil {
		lease.end()
	}
	if lease.err != nil {
		return nil, false, lease.err
	}
	return lease, true, nil
}

// expireEventLease ends a lease whose TTL passed without a poll, or re-arms
// its timer when a poll renewed it meanwhile.
func (s *MCPServer) expireEventLease(lease *eventLease) {
	s.events.mu.Lock()
	if s.events.leases[lease.key] != lease {
		s.events.mu.Unlock()
		return
	}
	if remaining := time.Until(lease.expiresAt); remaining > 0 {
		lease.timer.Reset(remaining)
		s.events.mu.Unlock()
		return
	}
	delete(s.events.leases, lease.key)
	s.events.mu.Unlock()
	lease.end()
}

func (l *eventLease) end() {
	if l.onUnsubscribe != nil {
		l.onUnsubscribe(context.Background(), l.ec, l.arguments)
	}
}

// emitBuffer keeps the recent events of an emit-only event type for poll
// clients. A cursor is the buffer's epoch and the position of the last event
// read, so a cursor from before a restart is recognised as a gap.
type emitBuffer struct {
	maxAge    time.Duration
	maxEvents int

	mu      sync.Mutex
	epoch   string
	head    uint64
	entries []bufferedEvent
}

type bufferedEvent struct {
	seq   uint64
	at    time.Time
	event EventInput
}

func newEmitBuffer(maxAge time.Duration, maxEvents int) *emitBuffer {
	return &emitBuffer{maxAge: maxAge, maxEvents: maxEvents, epoch: randomHex(8)}
}

func (b *emitBuffer) append(now time.Time, event EventInput) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.head++
	b.entries = append(b.entries, bufferedEvent{seq: b.head, at: now, event: event})
	b.prune(now)
}

// prune drops the events past the buffer's age or count. b.mu must be held.
func (b *emitBuffer) prune(now time.Time) {
	drop := 0
	if excess := len(b.entries) - b.maxEvents; excess > 0 {
		drop = excess
	}
	cutoff := now.Add(-b.maxAge)
	for drop < len(b.entries) && b.entries[drop].at.Before(cutoff) {
		drop++
	}
	if drop > 0 {
		b.entries = slices.Delete(b.entries, 0, drop)
	}
}

func (b *emitBuffer) cursor(seq uint64) *string {
	c := b.epoch + "-" + strconv.FormatUint(seq, 10)
	return &c
}

// position reads a cursor of this buffer. It reports false for a cursor of
// another epoch, a malformed one, or one ahead of the buffer.
func (b *emitBuffer) position(cursor string) (uint64, bool) {
	epoch, seq, ok := strings.Cut(cursor, "-")
	if !ok || epoch != b.epoch {
		return 0, false
	}
	position, err := strconv.ParseUint(seq, 10, 64)
	if err != nil || position > b.head {
		return 0, false
	}
	return position, true
}

func (b *emitBuffer) poll(
	now time.Time,
	event ServerEvent,
	lease *eventLease,
	cursor *string,
	maxEvents int,
	maxAge time.Duration,
) *mcp.PollEventsResult {
	result := &mcp.PollEventsResult{Events: []mcp.EventOccurrence{}}
	last, ok := b.start(cursor)
	result.Truncated = !ok
	if cursor == nil || !ok {
		result.Cursor = b.cursor(last)
		return result
	}

scan:
	for {
		entries, head, gap, more := b.window(now, last, emitPollWindow)
		result.Truncated = result.Truncated || gap
		if len(entries) == 0 {
			last = head
			break
		}
		for _, buffered := range entries {
			if len(result.Events) == maxEvents {
				result.HasMore = true
				break scan
			}
			last = buffered.seq
			if tooOld(buffered.event.Timestamp, now, maxAge) {
				result.Truncated = true
				continue
			}
			input := buffered.event
			if event.Match != nil && !event.Match(lease.ec, input, lease.arguments) {
				continue
			}
			if event.Transform != nil {
				input.Data = maps.Clone(input.Data)
				if input.Meta != nil {
					meta := *input.Meta
					meta.AdditionalFields = maps.Clone(meta.AdditionalFields)
					input.Meta = &meta
				}
				input = event.Transform(lease.ec, input, lease.arguments)
			}
			result.Events = append(result.Events, occurrenceFromInput(event.Event.Name, input, buffered.at))
		}
		if !more {
			break
		}
		if len(result.Events) == maxEvents {
			result.HasMore = true
			break
		}
	}
	result.Cursor = b.cursor(last)
	return result
}

// start reads the position a poll resumes from. A nil cursor starts at the
// head. It reports false for a cursor this buffer cannot resume, which then
// starts at the head.
func (b *emitBuffer) start(cursor *string) (uint64, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if cursor == nil {
		return b.head, true
	}
	position, ok := b.position(*cursor)
	if !ok {
		return b.head, false
	}
	return position, true
}

// window copies at most limit entries after seq, so callers run Match and
// Transform without holding b.mu. It returns the head, whether entries after
// seq were dropped, and whether entries remain past the window.
func (b *emitBuffer) window(now time.Time, after uint64, limit int) ([]bufferedEvent, uint64, bool, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.prune(now)

	if len(b.entries) == 0 {
		return nil, b.head, after < b.head, false
	}
	first := sort.Search(len(b.entries), func(i int) bool { return b.entries[i].seq > after })
	end := min(first+limit, len(b.entries))
	return slices.Clone(b.entries[first:end]), b.head, after < b.entries[0].seq-1, end < len(b.entries)
}

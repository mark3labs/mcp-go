package client

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

const (
	defaultPollFloor   = time.Second
	maxPollRetryDelay  = 30 * time.Second
	eventDedupeHistory = 1024
)

// ErrNoCompatibleDeliveryMode is returned by [Client.SubscribeToEvent] when
// none of the delivery modes the event type offers is one this client can
// use, or when the requested mode is not offered.
var ErrNoCompatibleDeliveryMode = errors.New("no compatible delivery mode")

// EventSubscriptionOptions describes a subscription to an event type.
type EventSubscriptionOptions struct {
	// Name is the event type name.
	Name string
	// Arguments are the subscription arguments, valid against the event
	// type's input schema.
	Arguments map[string]any
	// Delivery forces a delivery mode. Empty picks the best mode the event
	// type and this client share.
	Delivery mcp.DeliveryMode
	// Cursor resumes from a persisted position. Nil starts from now.
	Cursor *string
	// MaxAge bounds how far back a resumed subscription replays. Zero means
	// no bound. It is ignored without a Cursor.
	MaxAge time.Duration
	// PollFloor is the shortest wait between polls, whatever the server
	// suggests. It defaults to one second.
	PollFloor time.Duration
	// OnGap is called when events may have been skipped: the server reported
	// truncated, or the event type's schema changed and the subscription
	// started again from now. It gets the fresh cursor delivery continues
	// from. To stop from OnGap,
	// cancel the context passed to SubscribeToEvent. Close waits for OnGap
	// to return and must be called outside the callback.
	OnGap func(cursor *string)
}

// EventSubscription delivers the events of one subscription. Read them from
// Events until it is closed, then check Err.
type EventSubscription struct {
	mode   mcp.DeliveryMode
	events chan mcp.EventOccurrence
	cancel context.CancelFunc
	done   chan struct{}

	mu     sync.Mutex
	cursor *string
	err    error
}

// Events returns the channel events arrive on. It is closed when the
// subscription ends.
func (s *EventSubscription) Events() <-chan mcp.EventOccurrence {
	return s.events
}

// DeliveryMode returns the mode the subscription's events arrive by.
func (s *EventSubscription) DeliveryMode() mcp.DeliveryMode {
	return s.mode
}

// Cursor returns the latest position of the subscription, to persist and
// resume from with [EventSubscriptionOptions.Cursor]. It advances after
// delivery of a batch. When processing events sequentially, persist it only
// after processing the current event successfully. Nil means the event type
// has no replay, or no position is known yet.
func (s *EventSubscription) Cursor() *string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cursor
}

// Err returns why the subscription ended, once Events is closed: nil after
// Close, and the server's error, such as an [mcp.ForbiddenError], when the
// server ended it.
func (s *EventSubscription) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Close ends the subscription and waits for its delivery to stop. A poll
// subscription has nothing to release on the server: it lapses there once
// polls stop.
func (s *EventSubscription) Close() {
	s.cancel()
	<-s.done
}

func (s *EventSubscription) setCursor(cursor *string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cursor = cursor
}

func (s *EventSubscription) finish(err error) {
	s.cancel()
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
	close(s.events)
	close(s.done)
}

// SubscribeToEvent subscribes to an event type and delivers its events until
// the subscription is closed, ctx ends, or the server ends it. The client
// picks the delivery mode, runs the delivery loop, tracks the cursor and
// drops events it already delivered.
//
// The event type is looked up in the event types the client has listed,
// listing them first when needed.
func (c *Client) SubscribeToEvent(ctx context.Context, options EventSubscriptionOptions) (*EventSubscription, error) {
	if err := c.requireEvents(); err != nil {
		return nil, err
	}
	descriptor, err := c.eventDescriptor(ctx, options.Name)
	if err != nil {
		return nil, err
	}
	mode, err := chooseDeliveryMode(descriptor, options.Delivery)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(ctx)
	sub := &EventSubscription{
		mode:   mode,
		events: make(chan mcp.EventOccurrence),
		cancel: cancel,
		done:   make(chan struct{}),
		cursor: options.Cursor,
	}
	go c.runPollSubscription(ctx, sub, options)
	return sub, nil
}

func (c *Client) eventDescriptor(ctx context.Context, name string) (mcp.EventDescriptor, error) {
	if descriptor, ok := c.cachedEvent(name); ok {
		return descriptor, nil
	}
	listed, err := c.ListEvents(ctx, mcp.ListEventsRequest{})
	if err != nil {
		return mcp.EventDescriptor{}, err
	}
	if descriptor, ok := findEvent(listed.Events, name); ok {
		return descriptor, nil
	}
	return mcp.EventDescriptor{}, unknownEvent(name)
}

func unknownEvent(name string) error {
	return mcp.NotFoundError{Message: fmt.Sprintf("unknown event type %q", name), Kind: "event"}
}

// chooseDeliveryMode picks the delivery mode for a subscription. Only poll
// is implemented by this client.
func chooseDeliveryMode(descriptor mcp.EventDescriptor, requested mcp.DeliveryMode) (mcp.DeliveryMode, error) {
	if requested != "" && requested != mcp.DeliveryModePoll {
		return "", fmt.Errorf("%w: %q is not implemented by this client", ErrNoCompatibleDeliveryMode, requested)
	}
	if !descriptor.Supports(mcp.DeliveryModePoll) {
		return "", fmt.Errorf("%w: event type %q offers %v", ErrNoCompatibleDeliveryMode, descriptor.Name, descriptor.Delivery)
	}
	return mcp.DeliveryModePoll, nil
}

func (c *Client) runPollSubscription(ctx context.Context, sub *EventSubscription, options EventSubscriptionOptions) {
	floor := options.PollFloor
	if floor <= 0 {
		floor = defaultPollFloor
	}
	seen := newEventDedupe(eventDedupeHistory)
	cursor := options.Cursor
	var maxAge *int64
	if options.MaxAge > 0 && cursor != nil {
		ms := options.MaxAge.Milliseconds()
		maxAge = &ms
	}
	retryDelay := floor
	// Each recovery runs at most once between successful polls, so a
	// descriptor change that needs both, new headers and a restart from now,
	// still recovers, and a failure that listing does not resolve ends it.
	headersRelisted, schemaRelisted := false, false
	// gap reports that the next result starts later than the events already
	// delivered: the subscription started again from now.
	gap := false

	for {
		result, err := c.PollEvents(ctx, mcp.PollEventsRequest{Params: mcp.PollEventsParams{
			Name:      options.Name,
			Arguments: options.Arguments,
			Cursor:    cursor,
			MaxAgeMs:  maxAge,
		}})
		if err != nil {
			if ctx.Err() != nil {
				sub.finish(nil)
				return
			}
			headerMismatch, schemaChanged := mcp.IsHeaderMismatch(err), schemaChangedError(err)
			if (headerMismatch && !headersRelisted) || (schemaChanged && !schemaRelisted) {
				// The event type changed: list it again, then retry with the
				// headers its current schema needs or, for a changed schema,
				// subscribe again from now. A failed listing is retried like
				// a failed poll.
				listed, listErr := c.ListEvents(ctx, mcp.ListEventsRequest{})
				var found bool
				if listErr == nil {
					_, found = findEvent(listed.Events, options.Name)
				}
				switch {
				case listErr != nil:
					err = listErr
				case !found:
					err = unknownEvent(options.Name)
				case schemaChanged:
					schemaRelisted = true
					cursor, maxAge, gap = nil, nil, true
					continue
				default:
					headersRelisted = true
					continue
				}
			}
			if err != nil && terminalPollError(err) {
				sub.finish(err)
				return
			}
			if !sleepContext(ctx, retryDelay) {
				sub.finish(nil)
				return
			}
			retryDelay = min(retryDelay*2, maxPollRetryDelay)
			continue
		}
		retryDelay = floor
		headersRelisted, schemaRelisted = false, false

		if (result.Truncated || gap) && options.OnGap != nil {
			options.OnGap(result.Cursor)
			if ctx.Err() != nil {
				sub.finish(nil)
				return
			}
		}
		for _, event := range result.Events {
			if seen.seenBefore(event.EventID) {
				continue
			}
			select {
			case sub.events <- event:
			case <-ctx.Done():
				sub.finish(nil)
				return
			}
		}
		gap = false
		cursor = result.Cursor
		sub.setCursor(cursor)

		if result.HasMore {
			continue
		}
		// The replay bound holds until the resumed backlog is drained.
		maxAge = nil
		wait := max(time.Duration(result.NextPollMs)*time.Millisecond, floor)
		if !sleepContext(ctx, wait) {
			sub.finish(nil)
			return
		}
	}
}

// schemaChangedError reports whether a poll error says the event type's
// schema changed in place, so the subscription has to start again.
func schemaChangedError(err error) bool {
	var unsupported mcp.UnsupportedError
	return errors.As(err, &unsupported) && unsupported.Reason == "schema_changed"
}

// terminalPollError reports whether a poll error ends the subscription
// rather than being retried. RESOURCE_EXHAUSTED is a server limit that may
// clear, so it is retried with backoff. A header mismatch or a schema change
// is terminal once listing the event types again did not resolve it.
func terminalPollError(err error) bool {
	var (
		notFound    mcp.NotFoundError
		forbidden   mcp.ForbiddenError
		unsupported mcp.UnsupportedError
		callback    mcp.CallbackEndpointError
	)
	return errors.As(err, &notFound) ||
		errors.As(err, &forbidden) ||
		errors.As(err, &unsupported) ||
		errors.As(err, &callback) ||
		mcp.IsHeaderMismatch(err) ||
		errors.Is(err, mcp.ErrInvalidParams) ||
		errors.Is(err, mcp.ErrMethodNotFound) ||
		errors.Is(err, transport.ErrTransportClosed) ||
		errors.Is(err, ErrEventsUnsupported)
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// eventDedupe remembers the most recent event IDs of a subscription.
type eventDedupe struct {
	limit int
	ids   map[string]struct{}
	order []string
}

func newEventDedupe(limit int) *eventDedupe {
	return &eventDedupe{limit: limit, ids: make(map[string]struct{}, limit)}
}

func (d *eventDedupe) seenBefore(id string) bool {
	if _, ok := d.ids[id]; ok {
		return true
	}
	d.ids[id] = struct{}{}
	d.order = append(d.order, id)
	if len(d.order) > d.limit {
		delete(d.ids, d.order[0])
		d.order = d.order[1:]
	}
	return false
}

package mcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
)

// ExtensionEvents is the SEP-3415 extension identifier. A server that
// declares it under capabilities.extensions, with an [EventsCapability] as
// its settings, implements the events/* methods. A client may declare it
// with an empty object to say that it understands the extension.
//
// The extension is defined for protocol version 2026-07-28 and later.
// https://github.com/modelcontextprotocol/ext-events/blob/main/specification/beta/events/events.mdx
const ExtensionEvents = "io.modelcontextprotocol/events"

const (
	// MethodEventsList lists the event types a server offers.
	MethodEventsList MCPMethod = "events/list"

	// MethodEventsPoll reads the events of one subscription since a cursor.
	MethodEventsPoll MCPMethod = "events/poll"

	// MethodNotificationEventsListChanged notifies that the set of event
	// types, or the descriptor of one of them, changed. It is delivered only
	// on a subscriptions/listen stream that opted in with
	// [SubscriptionFilter.EventsListChanged].
	MethodNotificationEventsListChanged = "notifications/events/list_changed"
)

// Error codes defined by SEP-3415. They are general-purpose: each carries its
// specifics in the error's data.
const (
	// NOT_FOUND reports an unknown event name, or no subscription matching
	// the key on events/unsubscribe. data.kind is "event" or "subscription".
	NOT_FOUND = -32023

	// FORBIDDEN reports that the principal is not permitted for this event
	// and arguments, or that its access was revoked.
	FORBIDDEN = -32024

	// RESOURCE_EXHAUSTED reports a server limit or quota. data.limit names
	// it and data.max may give the ceiling.
	RESOURCE_EXHAUSTED = -32025

	// UNSUPPORTED reports a well-formed request for a capability or option
	// the server does not offer. data.feature names it.
	UNSUPPORTED = -32026

	// CALLBACK_ENDPOINT_ERROR reports a webhook callback endpoint that failed
	// verification or could not be reached. data.reason names the failure.
	CALLBACK_ENDPOINT_ERROR = -32027
)

// EventsCapability is the server's settings object for [ExtensionEvents] in
// capabilities.extensions.
type EventsCapability struct {
	// ListChanged reports whether the server sends
	// notifications/events/list_changed.
	ListChanged bool `json:"listChanged,omitempty"`
}

// DeliveryMode is a way an event type can be delivered.
type DeliveryMode string

const (
	// DeliveryModePoll delivers events in answer to events/poll.
	DeliveryModePoll DeliveryMode = "poll"
	// DeliveryModePush delivers events on a long-lived events/stream request.
	DeliveryModePush DeliveryMode = "push"
	// DeliveryModeWebhook delivers events as POSTs to a callback URL
	// registered with events/subscribe.
	DeliveryModeWebhook DeliveryMode = "webhook"
)

// EventDescriptor is an event type a server offers, as listed by events/list.
type EventDescriptor struct {
	// Name is the event type name.
	Name string `json:"name"`
	// Title is a human-readable name for display. Clients display Name when
	// it is empty.
	Title string `json:"title,omitempty"`
	// Description says what the event is and when it fires.
	Description string `json:"description"`
	// Delivery lists the delivery modes the event type supports: a non-empty
	// subset of poll, push and webhook.
	Delivery []DeliveryMode `json:"delivery"`
	// InputSchema is the JSON Schema of the subscription arguments. Its root
	// is an object schema. A property may carry an x-mcp-header annotation,
	// as on tools.
	InputSchema json.RawMessage `json:"inputSchema"`
	// PayloadSchema is the JSON Schema of data in delivered events.
	PayloadSchema json.RawMessage `json:"payloadSchema"`
	// Meta carries protocol and extension metadata.
	Meta *Meta `json:"_meta,omitempty"`
}

// GetName returns the event type name.
func (d EventDescriptor) GetName() string {
	return d.Name
}

// Supports reports whether the event type offers the given delivery mode.
func (d EventDescriptor) Supports(mode DeliveryMode) bool {
	return slices.Contains(d.Delivery, mode)
}

// EventOccurrence is one occurrence of an event: an entry of a poll result's
// events, the params of a push notification, or a webhook body.
type EventOccurrence struct {
	// EventID is the stable identifier of the upstream event, for
	// deduplication within a subscription.
	EventID string `json:"eventId"`
	// Name is the event type name.
	Name string `json:"name"`
	// Timestamp is when the event occurred, in ISO 8601.
	Timestamp string `json:"timestamp"`
	// Data is the payload, valid against the event type's PayloadSchema.
	Data map[string]any `json:"data"`
	// Cursor is the subscription position after this event, on push and
	// webhook deliveries. Poll carries its cursor on the result instead. Nil
	// means the event type does not support replay.
	Cursor *string `json:"cursor,omitempty"`
	// Meta carries protocol and extension metadata. It is not governed by
	// the payload schema.
	Meta *Meta `json:"_meta,omitempty"`
}

// ListEventsRequest lists the event types a server offers (events/list).
type ListEventsRequest struct {
	PaginatedRequest
	Header http.Header `json:"-"`
}

// ListEventsResult is the result of events/list.
type ListEventsResult struct {
	PaginatedResult
	Events []EventDescriptor `json:"events"`
}

// PollEventsRequest reads the events of one subscription (events/poll).
type PollEventsRequest struct {
	Request
	Header http.Header      `json:"-"`
	Params PollEventsParams `json:"params"`
}

// PollEventsParams are the parameters of events/poll. Each request carries
// one subscription: there is no separate subscribe step.
type PollEventsParams struct {
	// Name is the event type name.
	Name string `json:"name"`
	// Arguments are the subscription arguments, valid against the event
	// type's InputSchema.
	Arguments map[string]any `json:"arguments,omitempty"`
	// Cursor is where to start. Nil starts from now: the server returns no
	// events and a cursor for later polls.
	Cursor *string `json:"cursor"`
	// MaxAgeMs asks the server not to replay events older than this many
	// milliseconds. It is ignored when Cursor is nil.
	MaxAgeMs *int64 `json:"maxAgeMs,omitempty"`
	// MaxEvents caps the events returned. Nil leaves it to the server.
	MaxEvents *int `json:"maxEvents,omitempty"`
	// Meta carries the per-request protocol metadata.
	Meta *Meta `json:"_meta,omitempty"`
}

// PollEventsResult is the result of events/poll.
type PollEventsResult struct {
	Result
	// Events are the events since the request's cursor.
	Events []EventOccurrence `json:"events"`
	// Cursor is the position after the returned events, for the next poll.
	// Nil means the event type does not support replay, so the client always
	// polls with a nil cursor.
	Cursor *string `json:"cursor"`
	// Truncated reports that delivery started later than the requested
	// cursor: events were skipped.
	Truncated bool `json:"truncated"`
	// HasMore reports that more events are waiting: poll again at once.
	HasMore bool `json:"hasMore"`
	// NextPollMs is the suggested wait before the next poll, in milliseconds,
	// when HasMore is false.
	NextPollMs int64 `json:"nextPollMs"`
}

// UnmarshalJSON requires events to be an array, as a missing or null member
// would otherwise read as a quiet poll.
func (r *PollEventsResult) UnmarshalJSON(data []byte) error {
	type plain PollEventsResult
	var raw struct {
		plain
		Events *[]EventOccurrence `json:"events"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.Events == nil {
		return fmt.Errorf("events/poll result: events is missing or null")
	}
	*r = PollEventsResult(raw.plain)
	r.Events = *raw.Events
	return nil
}

// EventsError is an error defined by SEP-3415. Servers return it from event
// callbacks, wrapped with server.NewHandlerError, to answer a request with
// its code; clients get it back from [JSONRPCErrorDetails.AsError].
type EventsError struct {
	// Code is one of [NOT_FOUND], [FORBIDDEN], [RESOURCE_EXHAUSTED],
	// [UNSUPPORTED], [CALLBACK_ENDPOINT_ERROR] or [INVALID_PARAMS].
	Code int
	// Message is a short description of the error.
	Message string
	// Data carries the code's details, such as kind, feature or reason.
	Data map[string]any
}

// NewEventsError returns an [EventsError] with the given code, message and
// data.
func NewEventsError(code int, message string, data map[string]any) *EventsError {
	return &EventsError{Code: code, Message: message, Data: data}
}

// Error returns the error message.
func (e *EventsError) Error() string {
	return e.Message
}

// JSONRPCError returns the error as a JSON-RPC error response.
func (e *EventsError) JSONRPCError() JSONRPCError {
	details := JSONRPCErrorDetails{Code: e.Code, Message: e.Message}
	if e.Data != nil {
		details.Data = e.Data
	}
	return JSONRPCError{JSONRPC: JSONRPC_VERSION, Error: details}
}

func eventsErrorFromDetails(e *JSONRPCErrorDetails) *EventsError {
	out := &EventsError{Code: e.Code, Message: e.Message}
	if data, ok := e.Data.(map[string]any); ok {
		out.Data = data
	} else if e.Data != nil {
		if encoded, err := json.Marshal(e.Data); err == nil {
			var decoded map[string]any
			if json.Unmarshal(encoded, &decoded) == nil {
				out.Data = decoded
			}
		}
	}
	return out
}

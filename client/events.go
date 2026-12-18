package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// ErrEventsUnsupported is returned by the events methods when the server did
// not advertise the SEP-3415 events extension ([mcp.ExtensionEvents]). A
// client must not send events/* requests to such a server.
var ErrEventsUnsupported = errors.New("server does not support the events extension")

// EventsCapability returns the server's settings for the SEP-3415 events
// extension, and whether the server advertised it.
func (c *Client) EventsCapability() (mcp.EventsCapability, bool) {
	raw, ok := c.GetServerCapabilities().Extensions[mcp.ExtensionEvents]
	if !ok {
		return mcp.EventsCapability{}, false
	}
	var capability mcp.EventsCapability
	if encoded, err := json.Marshal(raw); err == nil {
		_ = json.Unmarshal(encoded, &capability)
	}
	return capability, true
}

func (c *Client) requireEvents() error {
	if _, ok := c.EventsCapability(); !ok {
		return ErrEventsUnsupported
	}
	return nil
}

// ListEventsByPage lists one page of the event types the server offers
// (events/list).
//
// On Streamable HTTP, an event type whose x-mcp-header annotations are
// invalid is excluded, as the specification requires, and a warning is
// logged.
func (c *Client) ListEventsByPage(
	ctx context.Context,
	request mcp.ListEventsRequest,
) (*mcp.ListEventsResult, error) {
	if err := c.requireEvents(); err != nil {
		return nil, err
	}
	result, err := listByPage[mcp.ListEventsResult](ctx, c, request.PaginatedRequest, request.Header, string(mcp.MethodEventsList))
	if err != nil {
		return nil, err
	}
	result.Events = c.withoutInvalidHeaderEvents(ctx, result.Events)
	c.rememberEvents(result.Events)
	return result, nil
}

// ListEvents lists every event type by following paginated events/list
// responses. A repeated cursor returns [ErrRepeatedListCursor]. Listing from
// the first page replaces the event types the client remembers, so a type
// the server removed no longer lends its headers to events/poll.
func (c *Client) ListEvents(
	ctx context.Context,
	request mcp.ListEventsRequest,
) (*mcp.ListEventsResult, error) {
	fromStart := request.Params.Cursor == ""
	seen := map[mcp.Cursor]struct{}{request.Params.Cursor: {}}
	result, err := c.ListEventsByPage(ctx, request)
	if err != nil {
		return nil, err
	}
	for result.NextCursor != "" {
		if err := noteListCursor(seen, result.NextCursor); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		request.Params.Cursor = result.NextCursor
		page, err := c.ListEventsByPage(ctx, request)
		if err != nil {
			return nil, err
		}
		result.Events = append(result.Events, page.Events...)
		result.NextCursor = page.NextCursor
	}
	if fromStart {
		c.replaceEvents(result.Events)
	}
	return result, nil
}

// PollEvents reads the events of one subscription since a cursor
// (events/poll). A nil cursor starts from now: the result has no events and
// the cursor to poll with next.
//
// On Streamable HTTP with protocol version 2026-07-28 or later, use
// [Client.ListEvents] first to cache the descriptor for any event type with
// x-mcp-header annotations. PollEvents uses it to send the required headers.
//
// Errors defined by SEP-3415, such as NOT_FOUND or FORBIDDEN, are returned
// as *mcp.EventsError.
func (c *Client) PollEvents(
	ctx context.Context,
	request mcp.PollEventsRequest,
) (*mcp.PollEventsResult, error) {
	if err := c.requireEvents(); err != nil {
		return nil, err
	}
	response, err := c.sendRequest(ctx, string(mcp.MethodEventsPoll), request.Params, outboundHeader(request.Header, request.Method))
	if err != nil {
		return nil, err
	}
	var result mcp.PollEventsResult
	if err := json.Unmarshal(*response, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}
	return &result, nil
}

// withoutInvalidHeaderEvents drops the event types whose x-mcp-header
// annotations break the constraints of SEP-2243, on Streamable HTTP
// connections, and forgets them so no header is mirrored from them.
func (c *Client) withoutInvalidHeaderEvents(ctx context.Context, events []mcp.EventDescriptor) []mcp.EventDescriptor {
	if !c.isModern() {
		return events
	}
	if _, ok := c.transport.(transport.HTTPConnection); !ok {
		return events
	}
	valid := make([]mcp.EventDescriptor, 0, len(events))
	for _, event := range events {
		if err := mcp.ValidateSchemaParamHeaderAnnotations(event.InputSchema); err != nil {
			slog.WarnContext(ctx, "mcp: excluding an event type with invalid x-mcp-header annotations", "event", event.Name, "err", err)
			c.forgetEvent(event.Name)
			continue
		}
		valid = append(valid, event)
	}
	return valid
}

func (c *Client) rememberEvents(events []mcp.EventDescriptor) {
	if len(events) == 0 {
		return
	}
	c.eventsMu.Lock()
	defer c.eventsMu.Unlock()
	if c.knownEvents == nil {
		c.knownEvents = make(map[string]mcp.EventDescriptor, len(events))
	}
	for _, event := range events {
		c.knownEvents[event.Name] = event
	}
}

func (c *Client) replaceEvents(events []mcp.EventDescriptor) {
	known := make(map[string]mcp.EventDescriptor, len(events))
	for _, event := range events {
		known[event.Name] = event
	}
	c.eventsMu.Lock()
	defer c.eventsMu.Unlock()
	c.knownEvents = known
}

// forgetEvents drops every remembered event type, so the next events/poll
// that needs headers lists them again.
func (c *Client) forgetEvents() {
	c.eventsMu.Lock()
	defer c.eventsMu.Unlock()
	c.knownEvents = nil
}

func (c *Client) forgetEvent(name string) {
	c.eventsMu.Lock()
	defer c.eventsMu.Unlock()
	delete(c.knownEvents, name)
}

// eventHeaderBindings returns the x-mcp-header bindings of the cached event
// type named by an events/poll request, or nil when the client has not
// listed it.
func (c *Client) eventHeaderBindings(params json.RawMessage) []mcp.ParamHeaderBinding {
	var poll struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(params, &poll); err != nil || poll.Name == "" {
		return nil
	}
	c.eventsMu.RLock()
	event, ok := c.knownEvents[poll.Name]
	c.eventsMu.RUnlock()
	if !ok {
		return nil
	}
	return mcp.ExtractSchemaParamHeaderBindings(event.InputSchema)
}

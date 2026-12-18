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
	gen := c.eventsGeneration()
	result, err := listByPage[mcp.ListEventsResult](ctx, c, request.PaginatedRequest, request.Header, string(mcp.MethodEventsList))
	if err != nil {
		return nil, err
	}
	result.Events = c.withoutInvalidHeaderEvents(ctx, result.Events)
	c.rememberEvents(gen, result.Events)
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
	gen := c.eventsGeneration()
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
		c.replaceEvents(gen, result.Events)
	}
	return result, nil
}

// PollEvents reads the events of one subscription since a cursor
// (events/poll). A nil cursor starts from now: the result has no events and
// the cursor to poll with next.
//
// On Streamable HTTP with protocol version 2026-07-28 or later, PollEvents
// sends the headers the event type's x-mcp-header annotations require, from
// the descriptor [Client.ListEvents] cached. It lists the event types first
// when the descriptor is not cached, such as after
// notifications/events/list_changed.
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
	if c.eventsNeedHeaders() && !c.knowsEvent(request.Params.Name) {
		if _, err := c.ListEvents(ctx, mcp.ListEventsRequest{}); err != nil {
			return nil, err
		}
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
	if !c.eventsNeedHeaders() {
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

// eventsNeedHeaders reports whether events/poll requests carry x-mcp-header
// headers: on Streamable HTTP with a modern protocol version.
func (c *Client) eventsNeedHeaders() bool {
	if !c.isModern() {
		return false
	}
	_, ok := c.transport.(transport.HTTPConnection)
	return ok
}

func (c *Client) knowsEvent(name string) bool {
	c.eventsMu.RLock()
	defer c.eventsMu.RUnlock()
	_, ok := c.knownEvents[name]
	return ok
}

func (c *Client) eventsGeneration() uint64 {
	c.eventsMu.RLock()
	defer c.eventsMu.RUnlock()
	return c.eventsGen
}

// rememberEvents caches listed descriptors, unless the cache was invalidated
// since gen was read.
func (c *Client) rememberEvents(gen uint64, events []mcp.EventDescriptor) {
	if len(events) == 0 {
		return
	}
	c.eventsMu.Lock()
	defer c.eventsMu.Unlock()
	if c.eventsGen != gen {
		return
	}
	if c.knownEvents == nil {
		c.knownEvents = make(map[string]mcp.EventDescriptor, len(events))
	}
	for _, event := range events {
		c.knownEvents[event.Name] = event
	}
}

// replaceEvents replaces the cache with a full listing, unless the cache was
// invalidated since gen was read.
func (c *Client) replaceEvents(gen uint64, events []mcp.EventDescriptor) {
	known := make(map[string]mcp.EventDescriptor, len(events))
	for _, event := range events {
		known[event.Name] = event
	}
	c.eventsMu.Lock()
	defer c.eventsMu.Unlock()
	if c.eventsGen != gen {
		return
	}
	c.knownEvents = known
}

// forgetEvents drops every remembered event type, so the next events/poll
// that needs headers lists them again.
func (c *Client) forgetEvents() {
	c.eventsMu.Lock()
	defer c.eventsMu.Unlock()
	c.knownEvents = nil
	c.eventsGen++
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

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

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
	var invalid []string
	result.Events, invalid = c.withoutInvalidHeaderEvents(ctx, result.Events)
	c.rememberEvents(gen, result.Events, invalid)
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
// the descriptor [Client.ListEvents] cached. When the descriptor is not
// cached, such as after notifications/events/list_changed, it lists the event
// types first with the poll's outbound headers and uses the descriptor listed.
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
	header := outboundHeader(request.Header, request.Method)
	if c.eventsNeedHeaders() {
		descriptor, ok := c.cachedEvent(request.Params.Name)
		if !ok {
			listed, err := c.ListEvents(ctx, mcp.ListEventsRequest{Header: header})
			if err != nil {
				return nil, err
			}
			descriptor, ok = findEvent(listed.Events, request.Params.Name)
		}
		if ok {
			encoded, err := json.Marshal(request.Params)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal events/poll params: %w", err)
			}
			header = header.Clone()
			if header == nil {
				header = http.Header{}
			}
			bindings := mcp.ExtractSchemaParamHeaderBindings(descriptor.InputSchema)
			for name, value := range mcp.GenerateParamHeadersWithBindings(bindings, encoded) {
				header.Set(name, value)
			}
		}
	}
	response, err := c.sendRequest(ctx, string(mcp.MethodEventsPoll), request.Params, header)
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
// connections, and returns their names for the cache to forget.
func (c *Client) withoutInvalidHeaderEvents(ctx context.Context, events []mcp.EventDescriptor) ([]mcp.EventDescriptor, []string) {
	if !c.eventsNeedHeaders() {
		return events, nil
	}
	valid := make([]mcp.EventDescriptor, 0, len(events))
	var invalid []string
	for _, event := range events {
		if err := mcp.ValidateSchemaParamHeaderAnnotations(event.InputSchema); err != nil {
			slog.WarnContext(ctx, "mcp: excluding an event type with invalid x-mcp-header annotations", "event", event.Name, "err", err)
			invalid = append(invalid, event.Name)
			continue
		}
		valid = append(valid, event)
	}
	return valid, invalid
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
	_, ok := c.cachedEvent(name)
	return ok
}

func (c *Client) cachedEvent(name string) (mcp.EventDescriptor, bool) {
	c.eventsMu.RLock()
	defer c.eventsMu.RUnlock()
	event, ok := c.knownEvents[name]
	return event, ok
}

func findEvent(events []mcp.EventDescriptor, name string) (mcp.EventDescriptor, bool) {
	for _, event := range events {
		if event.Name == name {
			return event, true
		}
	}
	return mcp.EventDescriptor{}, false
}

func (c *Client) eventsGeneration() uint64 {
	c.eventsMu.RLock()
	defer c.eventsMu.RUnlock()
	return c.eventsGen
}

// rememberEvents caches listed descriptors and forgets the invalid ones,
// unless the cache was invalidated since gen was read.
func (c *Client) rememberEvents(gen uint64, events []mcp.EventDescriptor, invalid []string) {
	c.eventsMu.Lock()
	defer c.eventsMu.Unlock()
	if c.eventsGen != gen {
		return
	}
	for _, name := range invalid {
		delete(c.knownEvents, name)
	}
	if len(events) == 0 {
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

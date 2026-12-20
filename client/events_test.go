package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newEventsClient connects a client over Streamable HTTP to srv with
// protocol version 2026-07-28.
func newEventsClient(t *testing.T, srv *server.MCPServer, opts ...server.StreamableHTTPOption) *Client {
	t.Helper()
	httpServer := httptest.NewServer(server.NewStreamableHTTPServer(srv, opts...))
	t.Cleanup(httpServer.Close)
	tr, err := transport.NewStreamableHTTP(httpServer.URL)
	require.NoError(t, err)
	c := NewClient(tr)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.Start(t.Context()))
	_, err = c.Initialize(t.Context(), mcp.InitializeRequest{Params: mcp.InitializeParams{
		ClientInfo: mcp.Implementation{Name: "events-client", Version: "1.0.0"},
	}})
	require.NoError(t, err)
	require.Equal(t, mcp.ProtocolVersion20260728, c.ProtocolVersion())
	return c
}

func regionEvent() mcp.EventDescriptor {
	return mcp.EventDescriptor{
		Name:        "incident.created",
		Description: "A new incident",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Region"},"severity":{"type":"string"}}}`),
	}
}

func TestClient_EventsNeedTheServerToAdvertiseThem(t *testing.T) {
	c := newEventsClient(t, server.NewMCPServer("plain", "1.0.0", server.WithToolCapabilities(true)))

	_, ok := c.EventsCapability()
	assert.False(t, ok)
	_, err := c.ListEvents(t.Context(), mcp.ListEventsRequest{})
	require.ErrorIs(t, err, ErrEventsUnsupported)
	_, err = c.PollEvents(t.Context(), mcp.PollEventsRequest{Params: mcp.PollEventsParams{Name: "x"}})
	require.ErrorIs(t, err, ErrEventsUnsupported)
}

func TestClient_ListAndPollEvents(t *testing.T) {
	srv := server.NewMCPServer("events", "1.0.0", server.WithEvents(server.EventsOptions{ListChanged: true}))
	srv.AddEvent(server.ServerEvent{Event: regionEvent()})
	c := newEventsClient(t, srv)

	capability, ok := c.EventsCapability()
	require.True(t, ok)
	assert.True(t, capability.ListChanged)

	listed, err := c.ListEvents(t.Context(), mcp.ListEventsRequest{})
	require.NoError(t, err)
	require.Len(t, listed.Events, 1)
	assert.Equal(t, []mcp.DeliveryMode{mcp.DeliveryModePoll}, listed.Events[0].Delivery)

	// The server checks Mcp-Param-Region against arguments.region, so these
	// polls succeed only because the client mirrors the annotated argument.
	params := mcp.PollEventsParams{Name: "incident.created", Arguments: map[string]any{"region": "eu-west", "severity": "P1"}}
	start, err := c.PollEvents(t.Context(), mcp.PollEventsRequest{Params: params})
	require.NoError(t, err)
	assert.Empty(t, start.Events)
	require.NotNil(t, start.Cursor)

	require.NoError(t, srv.EmitEvent(t.Context(), "incident.created", server.EventInput{EventID: "inc_1", Data: map[string]any{"id": "INC-1"}}))

	params.Cursor = start.Cursor
	result, err := c.PollEvents(t.Context(), mcp.PollEventsRequest{Params: params})
	require.NoError(t, err)
	require.Len(t, result.Events, 1)
	assert.Equal(t, "inc_1", result.Events[0].EventID)
	assert.Equal(t, "incident.created", result.Events[0].Name)
	assert.Equal(t, map[string]any{"id": "INC-1"}, result.Events[0].Data)
}

func TestClient_PollWithoutListingListsFirst(t *testing.T) {
	srv := server.NewMCPServer("events", "1.0.0", server.WithEvents(server.EventsOptions{ListChanged: true}))
	srv.AddEvent(server.ServerEvent{Event: regionEvent()})
	c := newEventsClient(t, srv)
	poll := func() error {
		_, err := c.PollEvents(t.Context(), mcp.PollEventsRequest{Params: mcp.PollEventsParams{
			Name: "incident.created", Arguments: map[string]any{"region": "eu-west"},
		}})
		return err
	}

	require.NoError(t, poll(), "an uncached descriptor is listed before the poll")
	c.forgetEvents()
	require.NoError(t, poll(), "so is one a list change invalidated")
}

func TestClient_ListingStartedBeforeAnInvalidationIsNotCached(t *testing.T) {
	c := &Client{}
	gen := c.eventsGeneration()
	c.forgetEvents()
	c.rememberEvents(gen, []mcp.EventDescriptor{regionEvent()}, nil)
	c.replaceEvents(gen, []mcp.EventDescriptor{regionEvent()})
	_, cached := c.cachedEvent("incident.created")
	assert.False(t, cached)
}

func TestClient_PollEventsReturnsTypedErrors(t *testing.T) {
	srv := server.NewMCPServer("events", "1.0.0", server.WithEvents(server.EventsOptions{}))
	srv.AddEvent(server.ServerEvent{
		Event: mcp.EventDescriptor{Name: "private", Description: "Private"},
		OnSubscribe: func(context.Context, server.EventContext, map[string]any) error {
			return server.NewHandlerError(mcp.ForbiddenError{Message: "Forbidden", Reason: "no access"})
		},
	})
	c := newEventsClient(t, srv)

	_, err := c.PollEvents(t.Context(), mcp.PollEventsRequest{Params: mcp.PollEventsParams{Name: "missing"}})
	var notFound mcp.NotFoundError
	require.ErrorAs(t, err, &notFound)
	assert.Equal(t, "event", notFound.Kind)

	_, err = c.PollEvents(t.Context(), mcp.PollEventsRequest{Params: mcp.PollEventsParams{Name: "private"}})
	var forbidden mcp.ForbiddenError
	require.ErrorAs(t, err, &forbidden)
	assert.Equal(t, "no access", forbidden.Reason)
}

func TestClient_ListEventsExcludesInvalidHeaderAnnotations(t *testing.T) {
	tr := &scriptedPageTransport{
		method: string(mcp.MethodEventsList),
		pages: []json.RawMessage{json.RawMessage(`{"events":[
			{"name":"ok","description":"ok","delivery":["poll"],"inputSchema":{"type":"object"},"payloadSchema":{"type":"object"}},
			{"name":"bad","description":"bad","delivery":["poll"],"inputSchema":{"type":"object","properties":{"n":{"type":"object","x-mcp-header":"N"}}},"payloadSchema":{"type":"object"}}
		]}`)},
	}
	c := NewClient(httpPageTransport{tr}, WithSession())
	c.protocolVersion = mcp.ProtocolVersion20260728
	c.serverCapabilities.Extensions = map[string]any{mcp.ExtensionEvents: map[string]any{}}

	listed, err := c.ListEvents(t.Context(), mcp.ListEventsRequest{})
	require.NoError(t, err)
	require.Len(t, listed.Events, 1)
	assert.Equal(t, "ok", listed.Events[0].Name)
}

func TestClient_SubscribeToEventDeliversPolledEvents(t *testing.T) {
	srv := server.NewMCPServer("events", "1.0.0", server.WithEvents(server.EventsOptions{DefaultNextPoll: 10 * time.Millisecond}))
	srv.AddEvent(server.ServerEvent{Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"}})
	c := newEventsClient(t, srv)

	sub, err := c.SubscribeToEvent(t.Context(), EventSubscriptionOptions{Name: "tick", PollFloor: 10 * time.Millisecond})
	require.NoError(t, err)
	assert.Equal(t, mcp.DeliveryModePoll, sub.DeliveryMode())
	require.Eventually(t, func() bool { return sub.Cursor() != nil }, 2*time.Second, 5*time.Millisecond,
		"the first poll starts the subscription from now")

	for i := range 3 {
		require.NoError(t, srv.EmitEvent(t.Context(), "tick", server.EventInput{EventID: "evt_" + strconv.Itoa(i)}))
	}
	for i := range 3 {
		select {
		case event := <-sub.Events():
			assert.Equal(t, "evt_"+strconv.Itoa(i), event.EventID)
		case <-time.After(2 * time.Second):
			t.Fatalf("event %d did not arrive", i)
		}
	}

	sub.Close()
	_, open := <-sub.Events()
	assert.False(t, open)
	assert.NoError(t, sub.Err())
}

func TestClient_SubscribeToEventEndsWhenTheServerRefuses(t *testing.T) {
	var mu sync.Mutex
	allowed := true
	srv := server.NewMCPServer("events", "1.0.0", server.WithEvents(server.EventsOptions{DefaultNextPoll: 10 * time.Millisecond}))
	srv.AddEvent(server.ServerEvent{
		Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"},
		Check: func(context.Context, server.EventCheckRequest) (*server.EventResult, error) {
			mu.Lock()
			defer mu.Unlock()
			if !allowed {
				return nil, server.NewHandlerError(mcp.ForbiddenError{Message: "Forbidden"})
			}
			return &server.EventResult{Cursor: new(string)}, nil
		},
	})
	c := newEventsClient(t, srv)

	sub, err := c.SubscribeToEvent(t.Context(), EventSubscriptionOptions{Name: "tick", PollFloor: 10 * time.Millisecond})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return sub.Cursor() != nil }, 2*time.Second, 5*time.Millisecond)

	mu.Lock()
	allowed = false
	mu.Unlock()

	select {
	case _, open := <-sub.Events():
		require.False(t, open)
	case <-time.After(2 * time.Second):
		t.Fatal("the subscription did not end")
	}
	var forbidden mcp.ForbiddenError
	require.ErrorAs(t, sub.Err(), &forbidden)
}

func TestClient_SubscribeToEventChoosesADeliveryMode(t *testing.T) {
	srv := server.NewMCPServer("events", "1.0.0", server.WithEvents(server.EventsOptions{}))
	srv.AddEvent(server.ServerEvent{Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"}})
	c := newEventsClient(t, srv)

	_, err := c.SubscribeToEvent(t.Context(), EventSubscriptionOptions{Name: "tick", Delivery: mcp.DeliveryModeWebhook})
	require.ErrorIs(t, err, ErrNoCompatibleDeliveryMode)

	_, err = c.SubscribeToEvent(t.Context(), EventSubscriptionOptions{Name: "missing"})
	var notFound mcp.NotFoundError
	require.ErrorAs(t, err, &notFound)

	_, err = chooseDeliveryMode(mcp.EventDescriptor{Name: "x", Delivery: []mcp.DeliveryMode{mcp.DeliveryModeWebhook}}, "")
	require.ErrorIs(t, err, ErrNoCompatibleDeliveryMode)
}

func TestClient_SubscribeToEventStopsOnPermanentPollErrors(t *testing.T) {
	tests := []struct {
		name        string
		stop        func(t *testing.T, srv *server.MCPServer, c *Client)
		assertError func(t *testing.T, err error)
	}{
		{
			name: "forbidden",
			stop: func(_ *testing.T, srv *server.MCPServer, _ *Client) {
				srv.TerminateEventSubscriptions(regionEvent().Name, "", server.NewHandlerError(mcp.ForbiddenError{Message: "access revoked"}))
			},
			assertError: func(t *testing.T, err error) {
				var forbidden mcp.ForbiddenError
				require.ErrorAs(t, err, &forbidden)
			},
		},
		{
			name: "closed transport",
			stop: func(t *testing.T, _ *server.MCPServer, c *Client) {
				require.NoError(t, c.Close())
			},
			assertError: func(t *testing.T, err error) {
				require.ErrorIs(t, err, transport.ErrTransportClosed)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := server.NewMCPServer("events", "1.0.0", server.WithEvents(server.EventsOptions{DefaultNextPoll: 10 * time.Millisecond}))
			descriptor := regionEvent()
			srv.AddEvent(server.ServerEvent{Event: descriptor})
			c := newEventsClient(t, srv)
			sub, err := c.SubscribeToEvent(t.Context(), EventSubscriptionOptions{
				Name: descriptor.Name, Arguments: map[string]any{"region": "eu"}, PollFloor: 10 * time.Millisecond,
			})
			require.NoError(t, err)
			defer sub.Close()
			require.Eventually(t, func() bool { return sub.Cursor() != nil }, 2*time.Second, 5*time.Millisecond)
			tt.stop(t, srv, c)

			select {
			case _, open := <-sub.Events():
				require.False(t, open)
			case <-time.After(2 * time.Second):
				t.Fatal("the subscription did not end")
			}
			tt.assertError(t, sub.Err())
		})
	}
}

func TestClient_SubscribeToEventCanCancelFromOnGap(t *testing.T) {
	srv := server.NewMCPServer("events", "1.0.0")
	srv.AddEvent(server.ServerEvent{Event: mcp.EventDescriptor{Name: "tick"}})
	c := newEventsClient(t, srv)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cursor := "old-buffer-0"
	sub, err := c.SubscribeToEvent(ctx, EventSubscriptionOptions{
		Name: "tick", Cursor: &cursor, OnGap: func(*string) { cancel() },
	})
	require.NoError(t, err)
	defer sub.Close()

	select {
	case _, open := <-sub.Events():
		require.False(t, open)
	case <-time.After(2 * time.Second):
		t.Fatal("the subscription did not end")
	}
	require.NoError(t, sub.Err())
}

func TestEventDedupeForgetsTheOldestIDs(t *testing.T) {
	d := newEventDedupe(2)
	assert.False(t, d.seenBefore("a"))
	assert.True(t, d.seenBefore("a"))
	assert.False(t, d.seenBefore("b"))
	assert.False(t, d.seenBefore("c"))
	assert.False(t, d.seenBefore("a"), "a fell out of the window")
}

func TestTerminalPollError(t *testing.T) {
	assert.True(t, terminalPollError(mcp.ForbiddenError{Message: "Forbidden"}))
	assert.True(t, terminalPollError(mcp.ErrInvalidParams))
	assert.True(t, terminalPollError(mcp.HeaderMismatchError{Header: "Mcp-Param-Zone"}))
	assert.False(t, terminalPollError(mcp.ResourceExhaustedError{Message: "too many subscriptions", Limit: "subscriptions"}))
	assert.True(t, terminalPollError(mcp.NotFoundError{Kind: "event"}))
	assert.True(t, terminalPollError(mcp.UnsupportedError{Feature: "deliveryMode"}))
	assert.False(t, terminalPollError(errors.New("connection reset")))
}

func TestClient_EventsNeedAModernConnection(t *testing.T) {
	srv := server.NewMCPServer("events", "1.0.0", server.WithEvents(server.EventsOptions{}))
	srv.AddEvent(server.ServerEvent{Event: regionEvent()})
	httpServer := httptest.NewServer(server.NewStreamableHTTPServer(srv))
	t.Cleanup(httpServer.Close)
	tr, err := transport.NewStreamableHTTP(httpServer.URL)
	require.NoError(t, err)
	c := NewClient(tr)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.Start(t.Context()))
	_, err = c.Initialize(t.Context(), mcp.InitializeRequest{Params: mcp.InitializeParams{
		ProtocolVersion: mcp.LATEST_LEGACY_PROTOCOL_VERSION,
		ClientInfo:      mcp.Implementation{Name: "legacy", Version: "1.0.0"},
	}})
	require.NoError(t, err)
	require.False(t, c.isModern())

	_, ok := c.EventsCapability()
	assert.False(t, ok, "the server does not advertise events on a legacy connection")
	_, err = c.SubscribeToEvent(t.Context(), EventSubscriptionOptions{Name: regionEvent().Name})
	require.ErrorIs(t, err, ErrEventsUnsupported)
}

func TestClient_SubscribeToEventResubscribesAfterASchemaChange(t *testing.T) {
	var mu sync.Mutex
	stale := false
	srv := server.NewMCPServer("events", "1.0.0", server.WithEvents(server.EventsOptions{DefaultNextPoll: 10 * time.Millisecond}))
	srv.AddEvent(server.ServerEvent{
		Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"},
		Check: func(_ context.Context, request server.EventCheckRequest) (*server.EventResult, error) {
			mu.Lock()
			defer mu.Unlock()
			if stale && request.Cursor != nil && *request.Cursor == "old" {
				return nil, server.NewHandlerError(mcp.UnsupportedError{Feature: "inputSchema", Reason: "schema_changed"})
			}
			if request.Cursor == nil {
				cursor := "old"
				if stale {
					cursor = "new"
				}
				return &server.EventResult{Cursor: &cursor}, nil
			}
			return &server.EventResult{Cursor: request.Cursor}, nil
		},
	})
	c := newEventsClient(t, srv)

	gaps := make(chan string, 4)
	sub, err := c.SubscribeToEvent(t.Context(), EventSubscriptionOptions{
		Name:      "tick",
		PollFloor: 10 * time.Millisecond,
		OnGap:     func(cursor *string) { gaps <- *cursor },
	})
	require.NoError(t, err)
	defer sub.Close()
	require.Eventually(t, func() bool { return sub.Cursor() != nil && *sub.Cursor() == "old" }, 2*time.Second, 5*time.Millisecond)

	mu.Lock()
	stale = true
	mu.Unlock()
	select {
	case cursor := <-gaps:
		assert.Equal(t, "new", cursor, "the subscription starts again from now and reports the gap")
	case <-time.After(2 * time.Second):
		t.Fatal("the subscription did not resubscribe")
	}
	assert.NoError(t, sub.Err())
}

func TestClient_SubscribeToEventRecoversFromAHeaderMismatch(t *testing.T) {
	srv := server.NewMCPServer("events", "1.0.0", server.WithEvents(server.EventsOptions{DefaultNextPoll: 10 * time.Millisecond}))
	srv.AddEvent(server.ServerEvent{Event: regionEvent()})
	c := newEventsClient(t, srv)
	sub, err := c.SubscribeToEvent(t.Context(), EventSubscriptionOptions{
		Name: "incident.created", Arguments: map[string]any{"region": "eu"}, PollFloor: 10 * time.Millisecond,
	})
	require.NoError(t, err)
	defer sub.Close()
	require.Eventually(t, func() bool { return sub.Cursor() != nil }, 2*time.Second, 5*time.Millisecond)

	descriptor := regionEvent()
	descriptor.InputSchema = json.RawMessage(`{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Zone"}}}`)
	srv.AddEvent(server.ServerEvent{Event: descriptor})
	require.NoError(t, srv.EmitEvent(t.Context(), "incident.created", server.EventInput{EventID: "after"}))

	select {
	case event, open := <-sub.Events():
		require.True(t, open, "the subscription ended: %v", sub.Err())
		assert.Equal(t, "after", event.EventID)
	case <-time.After(2 * time.Second):
		t.Fatal("no event after the header change")
	}
}

func TestClient_SubscribeToEventRetriesResourceExhausted(t *testing.T) {
	var mu sync.Mutex
	exhausted := 2
	srv := server.NewMCPServer("events", "1.0.0", server.WithEvents(server.EventsOptions{DefaultNextPoll: 10 * time.Millisecond}))
	srv.AddEvent(server.ServerEvent{
		Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"},
		Check: func(context.Context, server.EventCheckRequest) (*server.EventResult, error) {
			mu.Lock()
			defer mu.Unlock()
			if exhausted > 0 {
				exhausted--
				return nil, server.NewHandlerError(mcp.ResourceExhaustedError{Message: "quota", Limit: "quota"})
			}
			return &server.EventResult{Cursor: new(string)}, nil
		},
	})
	c := newEventsClient(t, srv)

	sub, err := c.SubscribeToEvent(t.Context(), EventSubscriptionOptions{Name: "tick", PollFloor: 10 * time.Millisecond})
	require.NoError(t, err)
	defer sub.Close()
	require.Eventually(t, func() bool { return sub.Cursor() != nil }, 2*time.Second, 5*time.Millisecond)
	assert.NoError(t, sub.Err())
}

func TestClient_EventListChangesResetTheHeaderCache(t *testing.T) {
	srv := server.NewMCPServer("events", "1.0.0", server.WithEvents(server.EventsOptions{ListChanged: true}))
	srv.AddEvents(server.ServerEvent{Event: regionEvent()}, server.ServerEvent{Event: mcp.EventDescriptor{Name: "tick"}})
	c := newEventsClient(t, srv)
	known := func() []string {
		c.eventsMu.RLock()
		defer c.eventsMu.RUnlock()
		names := make([]string, 0, len(c.knownEvents))
		for name := range c.knownEvents {
			names = append(names, name)
		}
		return names
	}

	_, err := c.ListEvents(t.Context(), mcp.ListEventsRequest{})
	require.NoError(t, err)
	assert.Len(t, known(), 2)

	srv.DeleteEvents("tick")
	_, err = c.ListEvents(t.Context(), mcp.ListEventsRequest{})
	require.NoError(t, err)
	assert.Equal(t, []string{"incident.created"}, known(), "a full listing forgets removed types")

	stop, err := c.ListenAsync(t.Context(), mcp.SubscriptionFilter{EventsListChanged: true}, nil)
	require.NoError(t, err)
	defer stop()
	require.Eventually(t, func() bool {
		srv.AddEvent(server.ServerEvent{Event: mcp.EventDescriptor{Name: "tick"}})
		return len(known()) == 0
	}, 2*time.Second, 20*time.Millisecond, "list_changed forgets every type")
}

func TestClient_StatelessHTTPClientsSharingALeaseEachGetEvents(t *testing.T) {
	srv := server.NewMCPServer("events", "1.0.0", server.WithEvents(server.EventsOptions{DefaultNextPoll: 10 * time.Millisecond}))
	srv.AddEvent(server.ServerEvent{Event: mcp.EventDescriptor{Name: "tick"}})
	var subs []*EventSubscription
	for range 2 {
		c := newEventsClient(t, srv, server.WithStateLess(true))
		sub, err := c.SubscribeToEvent(t.Context(), EventSubscriptionOptions{Name: "tick", PollFloor: 10 * time.Millisecond})
		require.NoError(t, err)
		defer sub.Close()
		require.Eventually(t, func() bool { return sub.Cursor() != nil }, 2*time.Second, 5*time.Millisecond)
		subs = append(subs, sub)
	}

	require.NoError(t, srv.EmitEvent(t.Context(), "tick", server.EventInput{EventID: "shared"}))
	for i, sub := range subs {
		select {
		case event := <-sub.Events():
			assert.Equal(t, "shared", event.EventID, "client %d", i)
		case <-time.After(2 * time.Second):
			t.Fatalf("client %d did not get the event", i)
		}
	}
}

// httpPageTransport is a scriptedPageTransport that reports itself as an
// HTTP connection, where header annotations apply.
type httpPageTransport struct {
	*scriptedPageTransport
}

func (httpPageTransport) SetProtocolVersion(string) {}

func TestClient_SubscribeToEventKeepsMaxAgeThroughTheBacklog(t *testing.T) {
	var mu sync.Mutex
	var maxAges []time.Duration
	srv := server.NewMCPServer("events", "1.0.0", server.WithEvents(server.EventsOptions{DefaultNextPoll: 10 * time.Millisecond}))
	srv.AddEvent(server.ServerEvent{
		Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"},
		Check: func(_ context.Context, request server.EventCheckRequest) (*server.EventResult, error) {
			mu.Lock()
			defer mu.Unlock()
			maxAges = append(maxAges, request.MaxAge)
			return &server.EventResult{Cursor: ptr(strconv.Itoa(len(maxAges))), HasMore: len(maxAges) < 3}, nil
		},
	})
	c := newEventsClient(t, srv)
	sub, err := c.SubscribeToEvent(t.Context(), EventSubscriptionOptions{
		Name: "tick", Cursor: ptr("0"), MaxAge: time.Minute, PollFloor: 10 * time.Millisecond,
	})
	require.NoError(t, err)
	defer sub.Close()
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(maxAges) >= 4
	}, 2*time.Second, 5*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []time.Duration{time.Minute, time.Minute, time.Minute, 0}, maxAges[:4])
}

func ptr[T any](v T) *T { return &v }

func TestClient_SubscribeToEventRecoversHeadersAndSchemaTogether(t *testing.T) {
	var mu sync.Mutex
	changed := false
	srv := server.NewMCPServer("events", "1.0.0", server.WithEvents(server.EventsOptions{DefaultNextPoll: 10 * time.Millisecond}))
	check := func(_ context.Context, request server.EventCheckRequest) (*server.EventResult, error) {
		mu.Lock()
		defer mu.Unlock()
		if changed && request.Cursor != nil && *request.Cursor == "old" {
			return nil, server.NewHandlerError(mcp.UnsupportedError{Feature: "inputSchema", Reason: "schema_changed"})
		}
		if request.Cursor == nil {
			cursor := "old"
			if changed {
				cursor = "new"
			}
			return &server.EventResult{Cursor: &cursor}, nil
		}
		return &server.EventResult{Cursor: request.Cursor}, nil
	}
	descriptor := regionEvent()
	srv.AddEvent(server.ServerEvent{Event: descriptor, Check: check})
	c := newEventsClient(t, srv)

	gaps := make(chan string, 4)
	sub, err := c.SubscribeToEvent(t.Context(), EventSubscriptionOptions{
		Name:      descriptor.Name,
		Arguments: map[string]any{"region": "eu"},
		PollFloor: 10 * time.Millisecond,
		OnGap:     func(cursor *string) { gaps <- *cursor },
	})
	require.NoError(t, err)
	defer sub.Close()
	require.Eventually(t, func() bool { return sub.Cursor() != nil && *sub.Cursor() == "old" }, 2*time.Second, 5*time.Millisecond)

	// Check sees the schema change only together with the new descriptor, so
	// the next poll, sent with the cached Region header, first gets a header
	// mismatch and only then schema_changed.
	mu.Lock()
	changed = true
	descriptor.InputSchema = json.RawMessage(`{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Zone"}}}`)
	srv.AddEvent(server.ServerEvent{Event: descriptor, Check: check})
	mu.Unlock()

	select {
	case cursor := <-gaps:
		assert.Equal(t, "new", cursor, "after new headers, the schema change restarts from now")
	case <-time.After(2 * time.Second):
		t.Fatalf("the subscription did not recover: %v", sub.Err())
	}
}

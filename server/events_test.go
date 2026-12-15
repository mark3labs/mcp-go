package server

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// eventsCall sends a modern request to srv and returns its raw result, or its
// error when the server answered with one.
func eventsCall(t *testing.T, srv *MCPServer, method mcp.MCPMethod, params map[string]any) (json.RawMessage, *mcp.JSONRPCErrorDetails) {
	t.Helper()
	if params == nil {
		params = map[string]any{}
	}
	params["_meta"] = modernMeta()
	message, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	require.NoError(t, err)
	encoded, err := json.Marshal(srv.HandleMessage(t.Context(), message))
	require.NoError(t, err)
	var envelope struct {
		Result json.RawMessage          `json:"result"`
		Error  *mcp.JSONRPCErrorDetails `json:"error"`
	}
	require.NoError(t, json.Unmarshal(encoded, &envelope))
	return envelope.Result, envelope.Error
}

func poll(t *testing.T, srv *MCPServer, params map[string]any) mcp.PollEventsResult {
	t.Helper()
	raw, rpcErr := eventsCall(t, srv, mcp.MethodEventsPoll, params)
	require.Nil(t, rpcErr, "poll failed: %+v", rpcErr)
	var result mcp.PollEventsResult
	require.NoError(t, json.Unmarshal(raw, &result))
	return result
}

func pollError(t *testing.T, srv *MCPServer, params map[string]any) *mcp.JSONRPCErrorDetails {
	t.Helper()
	_, rpcErr := eventsCall(t, srv, mcp.MethodEventsPoll, params)
	require.NotNil(t, rpcErr, "poll succeeded")
	return rpcErr
}

func ptr[T any](v T) *T { return &v }

// counterCheck serves a check event type whose cursor is a number: each
// check returns one event per position between the cursor and head.
type counterCheck struct {
	mu   sync.Mutex
	head int
}

func (c *counterCheck) advance(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.head += n
}

func (c *counterCheck) check(_ context.Context, request EventCheckRequest) (*EventResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	start := c.head
	if request.Cursor != nil {
		start, _ = strconv.Atoi(*request.Cursor)
	}
	result := &EventResult{}
	for i := start + 1; i <= c.head && len(result.Events) < request.MaxEvents; i++ {
		result.Events = append(result.Events, EventInput{
			EventID: "evt_" + strconv.Itoa(i),
			Data:    map[string]any{"n": i},
		})
		start = i
	}
	result.HasMore = start < c.head
	result.Cursor = ptr(strconv.Itoa(start))
	return result, nil
}

func TestEvents_CapabilityIsAdvertisedAsAnExtension(t *testing.T) {
	ui := map[string]any{"io.modelcontextprotocol/ui": map[string]any{}}
	srv := NewMCPServer("events", "1.0.0", WithExtensions(ui), WithEvents(EventsOptions{ListChanged: true}))

	capabilities := srv.serverCapabilitiesSnapshot()
	assert.Equal(t, mcp.EventsCapability{ListChanged: true}, capabilities.Extensions[mcp.ExtensionEvents])
	assert.Contains(t, capabilities.Extensions, "io.modelcontextprotocol/ui")
	assert.NotContains(t, ui, mcp.ExtensionEvents, "the caller's extensions map must not be changed")
}

func TestEvents_AddEventEnablesTheExtension(t *testing.T) {
	srv := NewMCPServer("events", "1.0.0")
	assert.NotContains(t, srv.serverCapabilitiesSnapshot().Extensions, mcp.ExtensionEvents)

	srv.AddEvent(ServerEvent{Event: mcp.EventDescriptor{Name: "ping", Description: "Ping"}})
	assert.Equal(t, mcp.EventsCapability{}, srv.serverCapabilitiesSnapshot().Extensions[mcp.ExtensionEvents])
}

func TestEvents_MethodsNeedTheExtensionAndAModernRequest(t *testing.T) {
	_, rpcErr := eventsCall(t, NewMCPServer("plain", "1.0.0"), mcp.MethodEventsList, nil)
	require.NotNil(t, rpcErr)
	assert.Equal(t, mcp.METHOD_NOT_FOUND, rpcErr.Code)

	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}))
	legacy, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": mcp.MethodEventsList})
	require.NoError(t, err)
	response, ok := srv.HandleMessage(t.Context(), legacy).(mcp.JSONRPCError)
	require.True(t, ok)
	assert.Equal(t, mcp.METHOD_NOT_FOUND, response.Error.Code)
}

func TestEvents_ListIsPagedAndDescribesPollDelivery(t *testing.T) {
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}), WithPaginationLimit(1))
	srv.AddEvents(
		ServerEvent{Event: mcp.EventDescriptor{Name: "b.second", Description: "Second"}},
		ServerEvent{Event: mcp.EventDescriptor{
			Name:          "a.first",
			Title:         "First",
			Description:   "First",
			Delivery:      []mcp.DeliveryMode{mcp.DeliveryModeWebhook},
			InputSchema:   json.RawMessage(`{"type":"object","properties":{"region":{"type":"string"}}}`),
			PayloadSchema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}}}`),
		}},
	)

	raw, rpcErr := eventsCall(t, srv, mcp.MethodEventsList, nil)
	require.Nil(t, rpcErr)
	var first mcp.ListEventsResult
	require.NoError(t, json.Unmarshal(raw, &first))
	require.Len(t, first.Events, 1)
	assert.Equal(t, "a.first", first.Events[0].Name)
	assert.Equal(t, []mcp.DeliveryMode{mcp.DeliveryModePoll}, first.Events[0].Delivery,
		"delivery lists the modes the server serves, not the ones the author wrote")
	assert.JSONEq(t, `{"type":"object","properties":{"region":{"type":"string"}}}`, string(first.Events[0].InputSchema))
	require.NotEmpty(t, first.NextCursor)

	raw, rpcErr = eventsCall(t, srv, mcp.MethodEventsList, map[string]any{"cursor": first.NextCursor})
	require.Nil(t, rpcErr)
	var second mcp.ListEventsResult
	require.NoError(t, json.Unmarshal(raw, &second))
	require.Len(t, second.Events, 1)
	assert.Equal(t, "b.second", second.Events[0].Name)
	assert.JSONEq(t, `{"type":"object"}`, string(second.Events[0].InputSchema))
	assert.JSONEq(t, `{"type":"object"}`, string(second.Events[0].PayloadSchema))
	assert.Empty(t, second.NextCursor)
}

func TestEvents_AddEventRejectsInvalidDefinitions(t *testing.T) {
	srv := NewMCPServer("events", "1.0.0")
	for name, event := range map[string]ServerEvent{
		"no name":      {},
		"bad schema":   {Event: mcp.EventDescriptor{Name: "x", InputSchema: json.RawMessage(`{`)}},
		"match+check":  {Event: mcp.EventDescriptor{Name: "x"}, Check: (&counterCheck{}).check, Match: func(EventContext, EventInput, map[string]any) bool { return true }},
		"empty header": {Event: mcp.EventDescriptor{Name: "x", InputSchema: json.RawMessage(`{"type":"object","properties":{"r":{"type":"string","x-mcp-header":""}}}`)}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Panics(t, func() { srv.AddEvent(event) })
		})
	}
}

func TestEvents_PollCheckStartsFromNowThenReturnsEvents(t *testing.T) {
	counter := &counterCheck{head: 5}
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{DefaultNextPoll: 2 * time.Second}))
	srv.AddEvent(ServerEvent{Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"}, Check: counter.check})

	first := poll(t, srv, map[string]any{"name": "tick"})
	assert.Empty(t, first.Events, "a nil cursor starts from now")
	require.NotNil(t, first.Cursor)
	assert.Equal(t, "5", *first.Cursor)
	assert.False(t, first.HasMore)
	assert.Equal(t, int64(2000), first.NextPollMs)

	counter.advance(3)
	second := poll(t, srv, map[string]any{"name": "tick", "cursor": *first.Cursor, "maxEvents": 2})
	require.Len(t, second.Events, 2)
	assert.Equal(t, "evt_6", second.Events[0].EventID)
	assert.Equal(t, "tick", second.Events[0].Name)
	assert.NotEmpty(t, second.Events[0].Timestamp)
	assert.Nil(t, second.Events[0].Cursor, "poll carries its cursor on the result")
	assert.True(t, second.HasMore)

	third := poll(t, srv, map[string]any{"name": "tick", "cursor": *second.Cursor})
	require.Len(t, third.Events, 1)
	assert.Equal(t, "evt_8", third.Events[0].EventID)
	assert.False(t, third.HasMore)
}

func TestEvents_PollCheckFiltersAndCapsWhatItReturns(t *testing.T) {
	old := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{PollSubscriptionTTL: 10 * time.Second}))
	srv.AddEvent(ServerEvent{
		Event: mcp.EventDescriptor{Name: "mail", Description: "Mail"},
		Check: func(_ context.Context, request EventCheckRequest) (*EventResult, error) {
			return &EventResult{
				Events: []EventInput{
					{EventID: "", Data: map[string]any{"dropped": true}},
					{EventID: "old", Timestamp: old},
					{EventID: "new"},
				},
				Cursor:   ptr("next"),
				NextPoll: time.Minute,
			}, nil
		},
	})

	result := poll(t, srv, map[string]any{"name": "mail", "cursor": "start", "maxAgeMs": 60_000})
	require.Len(t, result.Events, 1, "events without an eventId, or older than maxAgeMs, are dropped")
	assert.Equal(t, "new", result.Events[0].EventID)
	assert.Equal(t, map[string]any{}, result.Events[0].Data)
	assert.True(t, result.Truncated, "skipping events by age is a gap")
	assert.Equal(t, int64(5000), result.NextPollMs, "nextPollMs stays within half the lease TTL")
}

func TestEvents_PollCheckWithoutReplayReturnsEventsSinceTheLastPoll(t *testing.T) {
	var calls int
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}))
	srv.AddEvent(ServerEvent{
		Event: mcp.EventDescriptor{Name: "push.only", Description: "No replay"},
		Check: func(_ context.Context, request EventCheckRequest) (*EventResult, error) {
			calls++
			assert.Nil(t, request.Cursor)
			return &EventResult{Events: []EventInput{{EventID: "evt_" + strconv.Itoa(calls)}}}, nil
		},
	})

	first := poll(t, srv, map[string]any{"name": "push.only"})
	assert.Empty(t, first.Events, "the first poll of a subscription starts from now")
	assert.Nil(t, first.Cursor)

	second := poll(t, srv, map[string]any{"name": "push.only"})
	require.Len(t, second.Events, 1)
	assert.Equal(t, "evt_2", second.Events[0].EventID)
	assert.Nil(t, second.Cursor)
	assert.False(t, second.Truncated)
}

func TestEvents_PollErrors(t *testing.T) {
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}))
	srv.AddEvent(ServerEvent{
		Event: mcp.EventDescriptor{
			Name:        "incident",
			Description: "Incident",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"severity":{"enum":["P1","P2"]}},"additionalProperties":false}`),
		},
		Check: func(_ context.Context, request EventCheckRequest) (*EventResult, error) {
			switch request.Arguments["severity"] {
			case "P1":
				return nil, NewHandlerError(mcp.NewEventsError(mcp.FORBIDDEN, "Forbidden", map[string]any{"reason": "no access"}))
			default:
				return nil, errors.New("upstream failed")
			}
		},
	})

	rpcErr := pollError(t, srv, map[string]any{"name": "missing"})
	assert.Equal(t, mcp.NOT_FOUND, rpcErr.Code)
	assert.Equal(t, map[string]any{"kind": "event"}, rpcErr.Data)

	rpcErr = pollError(t, srv, map[string]any{"name": "incident", "arguments": map[string]any{"severity": "P9"}})
	assert.Equal(t, mcp.INVALID_PARAMS, rpcErr.Code)

	rpcErr = pollError(t, srv, map[string]any{"name": "incident", "maxEvents": 0})
	assert.Equal(t, mcp.INVALID_PARAMS, rpcErr.Code)

	rpcErr = pollError(t, srv, map[string]any{"name": "incident", "maxAgeMs": -1})
	assert.Equal(t, mcp.INVALID_PARAMS, rpcErr.Code)

	rpcErr = pollError(t, srv, map[string]any{"name": "incident", "arguments": map[string]any{"severity": "P1"}})
	assert.Equal(t, mcp.FORBIDDEN, rpcErr.Code)
	assert.Equal(t, map[string]any{"reason": "no access"}, rpcErr.Data)

	rpcErr = pollError(t, srv, map[string]any{"name": "incident", "arguments": map[string]any{"severity": "P2"}})
	assert.Equal(t, mcp.INTERNAL_ERROR, rpcErr.Code)
}

func TestEvents_EmitOnlyTypesArePolledFromTheBuffer(t *testing.T) {
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}))
	srv.AddEvent(ServerEvent{
		Event: mcp.EventDescriptor{Name: "incident", Description: "Incident"},
		Match: func(_ EventContext, event EventInput, arguments map[string]any) bool {
			severity, ok := arguments["severity"]
			return !ok || event.Data["severity"] == severity
		},
		Transform: func(_ EventContext, event EventInput, arguments map[string]any) EventInput {
			if arguments["redact"] == true {
				event.Data = map[string]any{"severity": event.Data["severity"]}
			}
			return event
		},
	})

	start := poll(t, srv, map[string]any{"name": "incident", "arguments": map[string]any{"redact": true}})
	assert.Empty(t, start.Events)
	require.NotNil(t, start.Cursor)

	for i, severity := range []string{"P1", "P2", "P1", "P1"} {
		require.NoError(t, srv.EmitEvent(t.Context(), "incident", EventInput{
			EventID: "inc_" + strconv.Itoa(i),
			Data:    map[string]any{"severity": severity, "reporter": "someone"},
		}))
	}

	page := poll(t, srv, map[string]any{"name": "incident", "arguments": map[string]any{"redact": true}, "cursor": *start.Cursor, "maxEvents": 2})
	require.Len(t, page.Events, 2)
	assert.Equal(t, "inc_0", page.Events[0].EventID)
	assert.Equal(t, map[string]any{"severity": "P1"}, page.Events[0].Data)
	assert.True(t, page.HasMore)

	rest := poll(t, srv, map[string]any{"name": "incident", "arguments": map[string]any{"redact": true}, "cursor": *page.Cursor})
	require.Len(t, rest.Events, 2)
	assert.Equal(t, "inc_3", rest.Events[1].EventID)
	assert.False(t, rest.HasMore)

	p1 := poll(t, srv, map[string]any{"name": "incident", "arguments": map[string]any{"severity": "P1"}, "cursor": *start.Cursor})
	require.Len(t, p1.Events, 3)
	assert.Equal(t, "someone", p1.Events[0].Data["reporter"])
	assert.Equal(t, *rest.Cursor, *p1.Cursor, "a cursor advances past events the subscription does not match")

	foreign := poll(t, srv, map[string]any{"name": "incident", "cursor": "another-process-7"})
	assert.True(t, foreign.Truncated, "a cursor from before a restart is a gap")
	assert.Empty(t, foreign.Events)
	assert.Equal(t, *rest.Cursor, *foreign.Cursor)
}

func TestEvents_EmitBufferOverflowIsAGap(t *testing.T) {
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{EmitBufferMaxEvents: 2}))
	srv.AddEvent(ServerEvent{Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"}})

	start := poll(t, srv, map[string]any{"name": "tick"})
	for i := range 3 {
		require.NoError(t, srv.EmitEvent(t.Context(), "tick", EventInput{EventID: strconv.Itoa(i)}))
	}

	result := poll(t, srv, map[string]any{"name": "tick", "cursor": *start.Cursor})
	assert.True(t, result.Truncated)
	require.Len(t, result.Events, 2)
	assert.Equal(t, "1", result.Events[0].EventID)
}

func TestEvents_EmitEventErrors(t *testing.T) {
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}))
	srv.AddEvent(ServerEvent{Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"}, Check: (&counterCheck{}).check})

	assert.ErrorIs(t, srv.EmitEvent(t.Context(), "tick", EventInput{}), ErrEventNotEmitOnly)
	assert.Error(t, srv.EmitEvent(t.Context(), "missing", EventInput{}))
}

func TestEvents_PollLeasesDriveSubscribeHooks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var subscribed, unsubscribed []string
		srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{
			PollSubscriptionTTL: time.Minute,
			GetPrincipal:        func(context.Context) (string, bool) { return "alice", true },
		}))
		srv.AddEvent(ServerEvent{
			Event: mcp.EventDescriptor{Name: "slack.message", Description: "Message"},
			OnSubscribe: func(_ context.Context, ec EventContext, arguments map[string]any) error {
				mu.Lock()
				defer mu.Unlock()
				assert.Equal(t, "alice", ec.Principal)
				assert.Equal(t, mcp.DeliveryModePoll, ec.Mode)
				subscribed = append(subscribed, arguments["channel"].(string))
				return nil
			},
			OnUnsubscribe: func(_ context.Context, _ EventContext, arguments map[string]any) {
				mu.Lock()
				defer mu.Unlock()
				unsubscribed = append(unsubscribed, arguments["channel"].(string))
			},
		})
		hooks := func() ([]string, []string) {
			mu.Lock()
			defer mu.Unlock()
			return slicesClone(subscribed), slicesClone(unsubscribed)
		}

		poll(t, srv, map[string]any{"name": "slack.message", "arguments": map[string]any{"channel": "general"}})
		poll(t, srv, map[string]any{"name": "slack.message", "arguments": map[string]any{"channel": "random"}})
		time.Sleep(40 * time.Second)
		poll(t, srv, map[string]any{"name": "slack.message", "arguments": map[string]any{"channel": "general"}})
		sub, unsub := hooks()
		assert.Equal(t, []string{"general", "random"}, sub, "a renewed lease does not subscribe again")
		assert.Empty(t, unsub)

		time.Sleep(30 * time.Second)
		synctest.Wait()
		_, unsub = hooks()
		assert.Equal(t, []string{"random"}, unsub, "a lease that no poll renews expires")

		srv.DeleteEvents("slack.message")
		_, unsub = hooks()
		assert.Equal(t, []string{"random", "general"}, unsub, "deleting the event type ends its leases")
	})
}

func TestEvents_RefusedSubscriptionKeepsNoLease(t *testing.T) {
	var attempts int
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}))
	srv.AddEvent(ServerEvent{
		Event: mcp.EventDescriptor{Name: "private", Description: "Private"},
		OnSubscribe: func(context.Context, EventContext, map[string]any) error {
			attempts++
			return NewHandlerError(mcp.NewEventsError(mcp.FORBIDDEN, "Forbidden", nil))
		},
	})

	for range 2 {
		rpcErr := pollError(t, srv, map[string]any{"name": "private"})
		assert.Equal(t, mcp.FORBIDDEN, rpcErr.Code)
	}
	assert.Equal(t, 2, attempts, "a refused subscription is asked again on the next poll")
}

func TestEvents_ListChangedGoesToStreamsThatOptedIn(t *testing.T) {
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{ListChanged: true}))
	session := newListenSession()
	stop := listen(t, srv, session, mcp.SubscriptionFilter{EventsListChanged: true})
	defer stop()
	filter, active := session.SubscriptionFilter()
	require.True(t, active)
	assert.True(t, filter.EventsListChanged)

	srv.AddEvent(ServerEvent{Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"}})
	select {
	case notification := <-session.notify:
		assert.Equal(t, mcp.MethodNotificationEventsListChanged, notification.Method)
	case <-time.After(2 * time.Second):
		t.Fatal("no notifications/events/list_changed on the opted-in stream")
	}

	srv.DeleteEvents("tick")
	select {
	case notification := <-session.notify:
		assert.Equal(t, mcp.MethodNotificationEventsListChanged, notification.Method)
	case <-time.After(2 * time.Second):
		t.Fatal("no notifications/events/list_changed after DeleteEvents")
	}
}

func TestEvents_ListChangedSkipsSessionsThatDidNotOptIn(t *testing.T) {
	for name, filter := range map[string]*mcp.SubscriptionFilter{
		"legacy session without a stream": nil,
		"stream for tool changes only":    {ToolsListChanged: true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{ListChanged: true}), WithToolCapabilities(true))
			session := newListenSession()
			if filter == nil {
				require.NoError(t, srv.RegisterSession(t.Context(), session))
			} else {
				stop := listen(t, srv, session, *filter)
				defer stop()
			}

			srv.AddEvent(ServerEvent{Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"}})
			select {
			case notification := <-session.notify:
				t.Fatalf("unexpected %s", notification.Method)
			case <-time.After(50 * time.Millisecond):
			}
		})
	}
}

func TestEvents_ListChangedIsNotEstablishedWithoutTheCapability(t *testing.T) {
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}), WithToolCapabilities(true))
	session := newListenSession()
	stop := listen(t, srv, session, mcp.SubscriptionFilter{EventsListChanged: true, ToolsListChanged: true})
	defer stop()

	filter, _ := session.SubscriptionFilter()
	assert.False(t, filter.EventsListChanged)
}

func slicesClone(s []string) []string {
	return append([]string(nil), s...)
}

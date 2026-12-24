package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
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
	tests := []struct {
		name  string
		event ServerEvent
	}{
		{name: "no name"},
		{name: "bad schema", event: ServerEvent{Event: mcp.EventDescriptor{Name: "x", InputSchema: json.RawMessage(`{`)}}},
		{name: "match+check", event: ServerEvent{Event: mcp.EventDescriptor{Name: "x"}, Check: (&counterCheck{}).check, Match: func(EventContext, EventInput, map[string]any) bool { return true }}},
		{name: "input schema not an object", event: ServerEvent{Event: mcp.EventDescriptor{Name: "x", InputSchema: json.RawMessage(`{"type":"string"}`)}}},
		{name: "empty header", event: ServerEvent{Event: mcp.EventDescriptor{Name: "x", InputSchema: json.RawMessage(`{"type":"object","properties":{"r":{"type":"string","x-mcp-header":""}}}`)}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Panics(t, func() { srv.AddEvent(tt.event) })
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

func TestEvents_PollCheckWithoutACursorFails(t *testing.T) {
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}))
	srv.AddEvent(ServerEvent{
		Event: mcp.EventDescriptor{Name: "push.only", Description: "No replay"},
		Check: func(context.Context, EventCheckRequest) (*EventResult, error) {
			return &EventResult{Events: []EventInput{{EventID: "evt_1"}}}, nil
		},
	})

	rpcErr := pollError(t, srv, map[string]any{"name": "push.only"})
	assert.Equal(t, mcp.INTERNAL_ERROR, rpcErr.Code, "an upstream without replay is served as emit-only")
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
				return nil, NewHandlerError(mcp.ForbiddenError{Message: "Forbidden", Reason: "no access"})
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

func TestEvents_BufferPollsPageAcrossCopyWindows(t *testing.T) {
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}))
	srv.AddEvent(ServerEvent{
		Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"},
		Match: func(_ EventContext, event EventInput, arguments map[string]any) bool {
			return arguments["even"] != true || event.Data["n"].(int)%2 == 0
		},
	})
	start := poll(t, srv, map[string]any{"name": "tick"})
	require.NotNil(t, start.Cursor)

	total := 3*emitPollWindow + 7
	for i := range total {
		require.NoError(t, srv.EmitEvent(t.Context(), "tick", EventInput{EventID: "t" + strconv.Itoa(i), Data: map[string]any{"n": i}}))
	}

	all := poll(t, srv, map[string]any{"name": "tick", "cursor": *start.Cursor, "maxEvents": maxPollMaxEvents})
	require.Len(t, all.Events, total)
	assert.False(t, all.HasMore)
	assert.False(t, all.Truncated)

	even := poll(t, srv, map[string]any{"name": "tick", "arguments": map[string]any{"even": true}, "cursor": *start.Cursor, "maxEvents": emitPollWindow})
	require.Len(t, even.Events, emitPollWindow)
	assert.Equal(t, "t"+strconv.Itoa(2*(emitPollWindow-1)), even.Events[emitPollWindow-1].EventID)
	assert.True(t, even.HasMore)

	rest := poll(t, srv, map[string]any{"name": "tick", "arguments": map[string]any{"even": true}, "cursor": *even.Cursor, "maxEvents": maxPollMaxEvents})
	require.Len(t, rest.Events, (total+1)/2-emitPollWindow)
	assert.False(t, rest.HasMore)
	assert.Equal(t, *all.Cursor, *rest.Cursor)

	one := poll(t, srv, map[string]any{"name": "tick", "cursor": *start.Cursor, "maxEvents": 1})
	require.Len(t, one.Events, 1)
	assert.True(t, one.HasMore)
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
				delete(event.Data, "reporter")
				event.Meta.SetMetaField("redacted", true)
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
			Meta:    mcp.NewMetaFromMap(map[string]any{"redacted": false}),
		}))
	}

	page := poll(t, srv, map[string]any{"name": "incident", "arguments": map[string]any{"redact": true}, "cursor": *start.Cursor, "maxEvents": 2})
	require.Len(t, page.Events, 2)
	assert.Equal(t, "inc_0", page.Events[0].EventID)
	assert.Equal(t, map[string]any{"severity": "P1"}, page.Events[0].Data)
	assert.Equal(t, true, page.Events[0].Meta.GetMetaField("redacted"))
	assert.True(t, page.HasMore)

	rest := poll(t, srv, map[string]any{"name": "incident", "arguments": map[string]any{"redact": true}, "cursor": *page.Cursor})
	require.Len(t, rest.Events, 2)
	assert.Equal(t, "inc_3", rest.Events[1].EventID)
	assert.False(t, rest.HasMore)

	p1 := poll(t, srv, map[string]any{"name": "incident", "arguments": map[string]any{"severity": "P1"}, "cursor": *start.Cursor})
	require.Len(t, p1.Events, 3)
	assert.Equal(t, "someone", p1.Events[0].Data["reporter"])
	assert.Equal(t, false, p1.Events[0].Meta.GetMetaField("redacted"))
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

func TestEvents_EmitBufferReplayAgeUsesOccurrenceTimestamp(t *testing.T) {
	srv := NewMCPServer("events", "1.0.0")
	srv.AddEvent(ServerEvent{Event: mcp.EventDescriptor{Name: "tick"}})
	start := poll(t, srv, map[string]any{"name": "tick"})
	require.NoError(t, srv.EmitEvent(t.Context(), "tick", EventInput{
		EventID: "old", Timestamp: time.Now().Add(-2 * time.Hour).Format(time.RFC3339Nano),
	}))
	require.NoError(t, srv.EmitEvent(t.Context(), "tick", EventInput{EventID: "recent"}))

	bounded := poll(t, srv, map[string]any{"name": "tick", "cursor": start.Cursor, "maxAgeMs": time.Hour.Milliseconds()})
	require.Len(t, bounded.Events, 1)
	assert.Equal(t, "recent", bounded.Events[0].EventID)
	assert.True(t, bounded.Truncated)

	saturated := poll(t, srv, map[string]any{"name": "tick", "cursor": start.Cursor, "maxAgeMs": int64(18446744073710)})
	require.Len(t, saturated.Events, 2)
	assert.False(t, saturated.Truncated)
	assert.Equal(t, bounded.Cursor, saturated.Cursor)
}

func TestEvents_EmitBufferFullyExpiredIsAGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{EmitBufferMaxAge: time.Second}))
		srv.AddEvent(ServerEvent{Event: mcp.EventDescriptor{Name: "tick"}})
		start := poll(t, srv, map[string]any{"name": "tick"})
		require.NoError(t, srv.EmitEvent(t.Context(), "tick", EventInput{}))
		time.Sleep(2 * time.Second)

		gap := poll(t, srv, map[string]any{"name": "tick", "cursor": start.Cursor})
		assert.Empty(t, gap.Events)
		assert.True(t, gap.Truncated)
		assert.NotEqual(t, start.Cursor, gap.Cursor)
		next := poll(t, srv, map[string]any{"name": "tick", "cursor": gap.Cursor})
		assert.False(t, next.Truncated)
		assert.Equal(t, gap.Cursor, next.Cursor)
	})
}

func TestEvents_EmitBufferCallbacksCanEmitForTheNextPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewMCPServer("events", "1.0.0")
		srv.AddEvent(ServerEvent{
			Event: mcp.EventDescriptor{Name: "tick"},
			Match: func(_ EventContext, event EventInput, _ map[string]any) bool {
				if event.EventID == "first" {
					require.NoError(t, srv.EmitEvent(t.Context(), "tick", EventInput{EventID: "from_match"}))
				}
				return true
			},
			Transform: func(_ EventContext, event EventInput, _ map[string]any) EventInput {
				if event.EventID == "first" {
					require.NoError(t, srv.EmitEvent(t.Context(), "tick", EventInput{EventID: "from_transform"}))
				}
				return event
			},
		})
		start := poll(t, srv, map[string]any{"name": "tick"})
		require.NoError(t, srv.EmitEvent(t.Context(), "tick", EventInput{EventID: "first"}))
		first := poll(t, srv, map[string]any{"name": "tick", "cursor": start.Cursor})
		require.Len(t, first.Events, 1)
		assert.Equal(t, "first", first.Events[0].EventID)
		assert.False(t, first.HasMore)

		next := poll(t, srv, map[string]any{"name": "tick", "cursor": first.Cursor})
		require.Len(t, next.Events, 2)
		assert.Equal(t, "from_match", next.Events[0].EventID)
		assert.Equal(t, "from_transform", next.Events[1].EventID)
	})
}

func TestEvents_PollLeasesDriveSubscribeHooks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var subscribed, unsubscribed []string
		srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{
			PollSubscriptionTTL: time.Minute,
			PrincipalFunc:       func(context.Context) (string, bool) { return "alice", true },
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
			return NewHandlerError(mcp.ForbiddenError{Message: "Forbidden"})
		},
	})

	for range 2 {
		rpcErr := pollError(t, srv, map[string]any{"name": "private"})
		assert.Equal(t, mcp.FORBIDDEN, rpcErr.Code)
	}
	assert.Equal(t, 2, attempts, "a refused subscription is asked again on the next poll")
}

func TestEvents_DeleteFromOnSubscribeEndsTheLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewMCPServer("events", "1.0.0")
		var subscribed, unsubscribed string
		srv.AddEvent(ServerEvent{
			Event: mcp.EventDescriptor{Name: "tick"},
			OnSubscribe: func(_ context.Context, event EventContext, _ map[string]any) error {
				subscribed = event.SubscriptionID
				srv.DeleteEvents("tick")
				assert.Empty(t, unsubscribed)
				return nil
			},
			OnUnsubscribe: func(_ context.Context, event EventContext, _ map[string]any) {
				assert.Empty(t, unsubscribed)
				unsubscribed = event.SubscriptionID
			},
		})
		assert.Equal(t, mcp.NOT_FOUND, pollError(t, srv, map[string]any{"name": "tick"}).Code)
		require.NotEmpty(t, subscribed)
		assert.Equal(t, subscribed, unsubscribed)
		assert.Equal(t, mcp.NOT_FOUND, pollError(t, srv, map[string]any{"name": "tick"}).Code)
	})
}

func TestEvents_PollNeverSubscribesThroughADeletedEntry(t *testing.T) {
	var srv *MCPServer
	var replace sync.Once
	srv = NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{
		PrincipalFunc: func(context.Context) (string, bool) {
			replace.Do(func() {
				srv.DeleteEvents("tick")
				srv.AddEvent(ServerEvent{Event: mcp.EventDescriptor{Name: "tick"}})
			})
			return "alice", true
		},
	}))
	srv.AddEvent(ServerEvent{
		Event: mcp.EventDescriptor{Name: "tick"},
		OnSubscribe: func(context.Context, EventContext, map[string]any) error {
			t.Error("poll subscribed to a deleted event")
			return nil
		},
	})
	assert.NotNil(t, poll(t, srv, map[string]any{"name": "tick"}).Cursor, "a poll racing a replacement is served by the new definition")
	assert.NotNil(t, poll(t, srv, map[string]any{"name": "tick"}).Cursor)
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
	tests := []struct {
		name   string
		filter *mcp.SubscriptionFilter
	}{
		{name: "legacy session without a stream"},
		{name: "stream for tool changes only", filter: &mcp.SubscriptionFilter{ToolsListChanged: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{ListChanged: true}), WithToolCapabilities(true))
			session := newListenSession()
			if tt.filter == nil {
				require.NoError(t, srv.RegisterSession(t.Context(), session))
			} else {
				stop := listen(t, srv, session, *tt.filter)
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

type callerKey struct{}

func callerContext(ctx context.Context, caller string) context.Context {
	return context.WithValue(ctx, callerKey{}, caller)
}

func callerFrom(ctx context.Context) string {
	caller, _ := ctx.Value(callerKey{}).(string)
	return caller
}

type pollOutcome struct {
	result json.RawMessage
	err    *mcp.JSONRPCErrorDetails
}

// requireCursor asserts that an asynchronous poll succeeded with a cursor.
func requireCursor(t *testing.T, outcome pollOutcome) {
	t.Helper()
	require.Nil(t, outcome.err, "poll failed: %+v", outcome.err)
	var result mcp.PollEventsResult
	require.NoError(t, json.Unmarshal(outcome.result, &result))
	require.NotNil(t, result.Cursor)
}

// pollAs polls as caller and returns the result or the error.
func pollAs(t *testing.T, srv *MCPServer, caller string, params map[string]any) (mcp.PollEventsResult, *mcp.JSONRPCErrorDetails) {
	t.Helper()
	params["_meta"] = modernMeta()
	message, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": mcp.MethodEventsPoll, "params": params})
	require.NoError(t, err)
	encoded, err := json.Marshal(srv.HandleMessage(callerContext(t.Context(), caller), message))
	require.NoError(t, err)
	var envelope struct {
		Result mcp.PollEventsResult     `json:"result"`
		Error  *mcp.JSONRPCErrorDetails `json:"error"`
	}
	require.NoError(t, json.Unmarshal(encoded, &envelope))
	return envelope.Result, envelope.Error
}

func TestEvents_PrincipalsGetTheirOwnSubscriptions(t *testing.T) {
	var mu sync.Mutex
	ids := map[string][]string{}
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{
		PrincipalFunc: func(ctx context.Context) (string, bool) { return callerFrom(ctx), true },
	}))
	srv.AddEvent(ServerEvent{
		Event: mcp.EventDescriptor{Name: "slack.message", Description: "Message"},
		OnSubscribe: func(_ context.Context, ec EventContext, _ map[string]any) error {
			mu.Lock()
			defer mu.Unlock()
			ids[ec.Principal] = append(ids[ec.Principal], ec.SubscriptionID)
			if ec.Principal != "alice" {
				return NewHandlerError(mcp.ForbiddenError{Message: "Forbidden"})
			}
			return nil
		},
	})
	params := func(cursor *string) map[string]any {
		p := map[string]any{"name": "slack.message", "arguments": map[string]any{"channel": "general"}}
		if cursor != nil {
			p["cursor"] = *cursor
		}
		return p
	}

	start, rpcErr := pollAs(t, srv, "alice", params(nil))
	require.Nil(t, rpcErr)
	_, rpcErr = pollAs(t, srv, "bob", params(start.Cursor))
	require.NotNil(t, rpcErr, "Alice's subscription does not let Bob read")
	assert.Equal(t, mcp.FORBIDDEN, rpcErr.Code)
	_, rpcErr = pollAs(t, srv, "alice", params(start.Cursor))
	require.Nil(t, rpcErr)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, ids["alice"], 1, "a renewed subscription is not subscribed again")
	require.Len(t, ids["bob"], 1)
	assert.NotEqual(t, ids["alice"][0], ids["bob"][0])

	aliceAgain := (eventLeaseKey{principal: "alice", hasPrincipal: true, name: "slack.message", arguments: `{"channel":"general"}`}).eventContext()
	assert.Equal(t, ids["alice"][0], aliceAgain.SubscriptionID, "the subscription ID is derived from the key")
}

func TestEvents_TerminateEndsASubscription(t *testing.T) {
	var mu sync.Mutex
	var subscribed, unsubscribed []string
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{
		PrincipalFunc: func(ctx context.Context) (string, bool) { return callerFrom(ctx), true },
	}))
	srv.AddEvent(ServerEvent{
		Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"},
		OnSubscribe: func(_ context.Context, ec EventContext, _ map[string]any) error {
			mu.Lock()
			defer mu.Unlock()
			subscribed = append(subscribed, ec.SubscriptionID)
			return nil
		},
		OnUnsubscribe: func(_ context.Context, ec EventContext, _ map[string]any) {
			mu.Lock()
			defer mu.Unlock()
			unsubscribed = append(unsubscribed, ec.Principal)
		},
	})
	for _, caller := range []string{"alice", "bob"} {
		_, rpcErr := pollAs(t, srv, caller, map[string]any{"name": "tick"})
		require.Nil(t, rpcErr)
	}
	mu.Lock()
	alice := subscribed[0]
	mu.Unlock()

	srv.TerminateEventSubscriptions("tick", alice, NewHandlerError(mcp.ForbiddenError{Message: "access revoked"}))
	mu.Lock()
	assert.Equal(t, []string{"alice"}, unsubscribed)
	mu.Unlock()

	_, rpcErr := pollAs(t, srv, "alice", map[string]any{"name": "tick"})
	require.NotNil(t, rpcErr, "the next poll gets the termination")
	assert.Equal(t, mcp.FORBIDDEN, rpcErr.Code)
	_, rpcErr = pollAs(t, srv, "bob", map[string]any{"name": "tick"})
	assert.Nil(t, rpcErr, "other subscriptions continue")
	_, rpcErr = pollAs(t, srv, "alice", map[string]any{"name": "tick"})
	assert.Nil(t, rpcErr, "a later poll subscribes again")

	mu.Lock()
	defer mu.Unlock()
	assert.Len(t, subscribed, 3)
}

func TestEvents_PrincipalsGetAShareOfTheSubscriptions(t *testing.T) {
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{
		MaxSubscriptions: 8,
		PrincipalFunc:    func(ctx context.Context) (string, bool) { return callerFrom(ctx), callerFrom(ctx) != "" },
	}))
	srv.AddEvent(ServerEvent{Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"}})
	for _, n := range []int{1, 2} {
		_, rpcErr := pollAs(t, srv, "alice", map[string]any{"name": "tick", "arguments": map[string]any{"n": n}})
		require.Nil(t, rpcErr)
	}

	_, rpcErr := pollAs(t, srv, "alice", map[string]any{"name": "tick", "arguments": map[string]any{"n": 3}})
	require.NotNil(t, rpcErr)
	assert.Equal(t, mcp.RESOURCE_EXHAUSTED, rpcErr.Code)
	assert.Equal(t, map[string]any{"limit": "principalSubscriptions", "max": float64(2)}, rpcErr.Data)

	_, rpcErr = pollAs(t, srv, "bob", map[string]any{"name": "tick", "arguments": map[string]any{"n": 3}})
	assert.Nil(t, rpcErr, "another principal has its own share")
	for _, n := range []int{1, 2} {
		_, rpcErr = pollAs(t, srv, "", map[string]any{"name": "tick", "arguments": map[string]any{"n": n}})
		require.Nil(t, rpcErr)
	}
	_, rpcErr = pollAs(t, srv, "", map[string]any{"name": "tick", "arguments": map[string]any{"n": 3}})
	require.NotNil(t, rpcErr, "callers without a principal share one allowance")
	assert.Equal(t, mcp.RESOURCE_EXHAUSTED, rpcErr.Code)
}

func TestEvents_ConcurrentFirstPollsSubscribeOnce(t *testing.T) {
	var subscribes sync.WaitGroup
	release := make(chan struct{})
	var mu sync.Mutex
	var calls int
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}))
	srv.AddEvent(ServerEvent{
		Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"},
		OnSubscribe: func(context.Context, EventContext, map[string]any) error {
			mu.Lock()
			calls++
			mu.Unlock()
			subscribes.Done()
			<-release
			return nil
		},
	})
	message, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": mcp.MethodEventsPoll, "params": map[string]any{"name": "tick", "_meta": modernMeta()}})
	require.NoError(t, err)

	const pollers = 8
	subscribes.Add(1)
	responses := make(chan mcp.JSONRPCMessage, pollers)
	for range pollers {
		go func() { responses <- srv.HandleMessage(t.Context(), message) }()
	}
	subscribes.Wait()
	close(release)
	for range pollers {
		_, ok := (<-responses).(mcp.JSONRPCResponse)
		assert.True(t, ok, "every first poll succeeds")
	}
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 1, calls)
}

func TestEvents_PollSubscriptionsAreCapped(t *testing.T) {
	var subscribes int
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{MaxSubscriptions: 2}))
	srv.AddEvent(ServerEvent{
		Event:       mcp.EventDescriptor{Name: "tick", Description: "Tick"},
		OnSubscribe: func(context.Context, EventContext, map[string]any) error { subscribes++; return nil },
	})
	for _, n := range []int{1, 2} {
		poll(t, srv, map[string]any{"name": "tick", "arguments": map[string]any{"n": n}})
	}

	rpcErr := pollError(t, srv, map[string]any{"name": "tick", "arguments": map[string]any{"n": 3}})
	assert.Equal(t, mcp.RESOURCE_EXHAUSTED, rpcErr.Code)
	assert.Equal(t, map[string]any{"limit": "subscriptions", "max": float64(2)}, rpcErr.Data)
	assert.Equal(t, 2, subscribes, "a refused subscription is not provisioned")

	poll(t, srv, map[string]any{"name": "tick", "arguments": map[string]any{"n": 1}})
}

func TestEvents_BufferPollStopsAtTheHeadItStartedAt(t *testing.T) {
	srv := NewMCPServer("events", "1.0.0")
	var emitted int
	srv.AddEvent(ServerEvent{
		Event: mcp.EventDescriptor{Name: "tick"},
		Match: func(EventContext, EventInput, map[string]any) bool {
			emitted++
			require.NoError(t, srv.EmitEvent(t.Context(), "tick", EventInput{EventID: "e" + strconv.Itoa(emitted)}))
			return true
		},
	})
	start := poll(t, srv, map[string]any{"name": "tick"})
	require.NoError(t, srv.EmitEvent(t.Context(), "tick", EventInput{EventID: "e0"}))

	first := poll(t, srv, map[string]any{"name": "tick", "cursor": *start.Cursor, "maxEvents": maxPollMaxEvents})
	require.Len(t, first.Events, 1, "events emitted while a poll scans wait for the next one")
	assert.False(t, first.HasMore)

	second := poll(t, srv, map[string]any{"name": "tick", "cursor": *first.Cursor, "maxEvents": maxPollMaxEvents})
	require.Len(t, second.Events, 1)
	assert.Equal(t, "e1", second.Events[0].EventID)
}

func TestEvents_LeaseTTLStartsAfterOnSubscribe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var unsubscribed bool
		srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{PollSubscriptionTTL: time.Minute}))
		srv.AddEvent(ServerEvent{
			Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"},
			OnSubscribe: func(context.Context, EventContext, map[string]any) error {
				time.Sleep(50 * time.Second)
				return nil
			},
			OnUnsubscribe: func(context.Context, EventContext, map[string]any) {
				mu.Lock()
				defer mu.Unlock()
				unsubscribed = true
			},
		})
		poll(t, srv, map[string]any{"name": "tick"})
		time.Sleep(30 * time.Second)
		synctest.Wait()
		mu.Lock()
		assert.False(t, unsubscribed, "the lease lasts a full TTL after OnSubscribe returns")
		mu.Unlock()

		time.Sleep(31 * time.Second)
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		assert.True(t, unsubscribed)
	})
}

func TestEvents_NewLeaseSubscribesAfterTheOldOneUnsubscribed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var hooks []string
		release := make(chan struct{})
		srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{PollSubscriptionTTL: time.Minute}))
		srv.AddEvent(ServerEvent{
			Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"},
			OnSubscribe: func(_ context.Context, ec EventContext, _ map[string]any) error {
				mu.Lock()
				defer mu.Unlock()
				hooks = append(hooks, "subscribe "+ec.SubscriptionID)
				return nil
			},
			OnUnsubscribe: func(_ context.Context, ec EventContext, _ map[string]any) {
				<-release
				mu.Lock()
				defer mu.Unlock()
				hooks = append(hooks, "unsubscribe "+ec.SubscriptionID)
			},
		})
		poll(t, srv, map[string]any{"name": "tick"})
		time.Sleep(61 * time.Second)
		synctest.Wait()

		polled := make(chan pollOutcome, 1)
		go func() {
			raw, rpcErr := eventsCall(t, srv, mcp.MethodEventsPoll, map[string]any{"name": "tick"})
			polled <- pollOutcome{raw, rpcErr}
		}()
		synctest.Wait()
		mu.Lock()
		assert.Len(t, hooks, 1, "the new lease waits for the old OnUnsubscribe")
		mu.Unlock()

		close(release)
		requireCursor(t, <-polled)
		mu.Lock()
		defer mu.Unlock()
		require.Len(t, hooks, 3)
		id := hooks[0][len("subscribe "):]
		assert.Equal(t, []string{"subscribe " + id, "unsubscribe " + id, "subscribe " + id}, hooks)
	})
}

func TestEvents_TerminateWithoutAnErrorSendsForbidden(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var unsubscribes int
		srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{PollSubscriptionTTL: time.Minute}))
		srv.AddEvent(ServerEvent{
			Event:         mcp.EventDescriptor{Name: "tick", Description: "Tick"},
			OnUnsubscribe: func(context.Context, EventContext, map[string]any) { unsubscribes++ },
		})
		poll(t, srv, map[string]any{"name": "tick"})
		srv.TerminateEventSubscriptions("tick", "", nil)
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		assert.Equal(t, 1, unsubscribes, "expiry does not end a terminated lease again")

		poll(t, srv, map[string]any{"name": "tick"})
		srv.TerminateEventSubscriptions("tick", "", nil)
		rpcErr := pollError(t, srv, map[string]any{"name": "tick"})
		assert.Equal(t, mcp.FORBIDDEN, rpcErr.Code)
	})
}

func TestEvents_CompatibleReplacementKeepsSubscriptions(t *testing.T) {
	var subscribes, oldUnsubscribes, newUnsubscribes int
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}))
	srv.AddEvent(ServerEvent{
		Event:         mcp.EventDescriptor{Name: "tick", Description: "Tick"},
		OnSubscribe:   func(context.Context, EventContext, map[string]any) error { subscribes++; return nil },
		OnUnsubscribe: func(context.Context, EventContext, map[string]any) { oldUnsubscribes++ },
	})
	start := poll(t, srv, map[string]any{"name": "tick"})
	require.NoError(t, srv.EmitEvent(t.Context(), "tick", EventInput{EventID: "e1"}))

	srv.AddEvent(ServerEvent{
		Event:         mcp.EventDescriptor{Name: "tick", Description: "A tick, described again", InputSchema: json.RawMessage(`{ "type": "object" }`)},
		OnSubscribe:   func(context.Context, EventContext, map[string]any) error { subscribes++; return nil },
		OnUnsubscribe: func(context.Context, EventContext, map[string]any) { newUnsubscribes++ },
	})
	assert.Equal(t, 0, oldUnsubscribes, "a description change does not end subscriptions")
	next := poll(t, srv, map[string]any{"name": "tick", "cursor": *start.Cursor})
	require.Len(t, next.Events, 1, "the buffer carries over")
	assert.Equal(t, 1, subscribes, "the subscription is not started again")

	srv.DeleteEvents("tick")
	assert.Equal(t, 0, oldUnsubscribes)
	assert.Equal(t, 1, newUnsubscribes, "the definition in place when it ends runs OnUnsubscribe")
}

func TestEvents_ReplacingADefinitionSubscribesAgain(t *testing.T) {
	var unsubscribes int
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}))
	srv.AddEvent(ServerEvent{
		Event:         mcp.EventDescriptor{Name: "tick", Description: "Tick"},
		OnUnsubscribe: func(context.Context, EventContext, map[string]any) { unsubscribes++ },
	})
	start := poll(t, srv, map[string]any{"name": "tick"})

	srv.AddEvent(ServerEvent{
		Event: mcp.EventDescriptor{Name: "tick", Description: "Tick", InputSchema: json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer"}}}`)},
		OnSubscribe: func(context.Context, EventContext, map[string]any) error {
			return NewHandlerError(mcp.ForbiddenError{Message: "Forbidden"})
		},
	})
	assert.Equal(t, 1, unsubscribes, "the old definition's subscriptions end")
	rpcErr := pollError(t, srv, map[string]any{"name": "tick", "cursor": *start.Cursor})
	assert.Equal(t, mcp.FORBIDDEN, rpcErr.Code, "the new definition's OnSubscribe decides")
}

func TestEvents_DeleteDuringOnSubscribeFencesTheNextLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var hooks []string
		release := make(chan struct{})
		first := true
		event := ServerEvent{
			Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"},
			OnSubscribe: func(context.Context, EventContext, map[string]any) error {
				mu.Lock()
				hooks = append(hooks, "subscribe")
				wait := first
				first = false
				mu.Unlock()
				if wait {
					<-release
				}
				return nil
			},
			OnUnsubscribe: func(context.Context, EventContext, map[string]any) {
				mu.Lock()
				defer mu.Unlock()
				hooks = append(hooks, "unsubscribe")
			},
		}
		srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}))
		srv.AddEvent(event)
		results := make(chan pollOutcome, 2)
		pollAsync := func() {
			go func() {
				raw, rpcErr := eventsCall(t, srv, mcp.MethodEventsPoll, map[string]any{"name": "tick"})
				results <- pollOutcome{raw, rpcErr}
			}()
		}
		pollAsync()
		synctest.Wait()
		srv.DeleteEvents("tick")
		srv.AddEvent(event)
		pollAsync()
		synctest.Wait()
		mu.Lock()
		assert.Equal(t, []string{"subscribe"}, hooks, "the next lease waits for the old one to settle")
		mu.Unlock()

		close(release)
		requireCursor(t, <-results)
		requireCursor(t, <-results)
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, []string{"subscribe", "unsubscribe", "subscribe"}, hooks, "a poll whose lease was deleted is served by the new definition")
	})
}

func TestEvents_CallersWithoutAPrincipalShareOneAllowance(t *testing.T) {
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{
		MaxSubscriptions: 4,
		PrincipalFunc:    func(ctx context.Context) (string, bool) { return callerFrom(ctx), false },
	}))
	srv.AddEvent(ServerEvent{Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"}})
	_, rpcErr := pollAs(t, srv, "unverified-a", map[string]any{"name": "tick"})
	require.Nil(t, rpcErr)
	_, rpcErr = pollAs(t, srv, "unverified-b", map[string]any{"name": "tick", "arguments": map[string]any{"n": 2}})
	require.NotNil(t, rpcErr, "an unverified subject does not get its own allowance")
	assert.Equal(t, mcp.RESOURCE_EXHAUSTED, rpcErr.Code)
}

func TestEvents_StaleDefinitionCannotSubscribe(t *testing.T) {
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}))
	srv.AddEvent(ServerEvent{
		Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"},
		OnSubscribe: func(context.Context, EventContext, map[string]any) error {
			t.Error("a replaced definition subscribed")
			return nil
		},
	})
	stale, ok := srv.eventEntry("tick")
	require.True(t, ok)
	srv.AddEvent(ServerEvent{Event: mcp.EventDescriptor{Name: "tick", Description: "Tick", InputSchema: json.RawMessage(`{"type":"object","required":["n"]}`)}})

	key, err := newEventLeaseKey("", false, "tick", map[string]any{})
	require.NoError(t, err)
	_, err = srv.pollEventEntry(t.Context(), stale, key, map[string]any{}, nil, 10, 0, srv.eventsOptions())
	require.ErrorIs(t, err, errEventReplaced)
	assert.NotNil(t, poll(t, srv, map[string]any{"name": "tick", "arguments": map[string]any{"n": 1}}).Cursor, "the request retries with the replacement")
}

func TestEvents_CheckMayEndItsOwnSubscription(t *testing.T) {
	tests := []struct {
		name string
		end  func(srv *MCPServer)
		code int
	}{
		{name: "check deletes", end: func(srv *MCPServer) { srv.DeleteEvents("tick") }, code: mcp.NOT_FOUND},
		{name: "check terminates", end: func(srv *MCPServer) {
			srv.TerminateEventSubscriptions("tick", "", nil)
		}, code: mcp.FORBIDDEN},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var srv *MCPServer
				var unsubscribes, checks int
				srv = NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}))
				srv.AddEvent(ServerEvent{
					Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"},
					Check: func(context.Context, EventCheckRequest) (*EventResult, error) {
						checks++
						if checks == 2 {
							tt.end(srv)
							assert.Equal(t, 0, unsubscribes, "cleanup waits for the running check")
						}
						return &EventResult{Cursor: ptr("0")}, nil
					},
					OnUnsubscribe: func(context.Context, EventContext, map[string]any) { unsubscribes++ },
				})
				first := poll(t, srv, map[string]any{"name": "tick"})
				rpcErr := pollError(t, srv, map[string]any{"name": "tick", "cursor": *first.Cursor})
				assert.Equal(t, tt.code, rpcErr.Code, "the ended lease's batch is not served")
				assert.Equal(t, 1, unsubscribes)
			})
		})
	}
}

func TestEvents_CheckForbiddenEndsTheSubscription(t *testing.T) {
	var subscribes, unsubscribes int
	forbidden := false
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}))
	srv.AddEvent(ServerEvent{
		Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"},
		Check: func(context.Context, EventCheckRequest) (*EventResult, error) {
			if forbidden {
				forbidden = false
				return nil, NewHandlerError(mcp.ForbiddenError{Message: "access revoked"})
			}
			return &EventResult{Cursor: ptr("0")}, nil
		},
		OnSubscribe:   func(context.Context, EventContext, map[string]any) error { subscribes++; return nil },
		OnUnsubscribe: func(context.Context, EventContext, map[string]any) { unsubscribes++ },
	})
	poll(t, srv, map[string]any{"name": "tick"})
	forbidden = true
	assert.Equal(t, mcp.FORBIDDEN, pollError(t, srv, map[string]any{"name": "tick"}).Code)
	assert.Equal(t, 1, unsubscribes)
	poll(t, srv, map[string]any{"name": "tick"})
	assert.Equal(t, 2, subscribes, "the next poll subscribes again")
}

func TestEvents_LegacyInitializeDoesNotAdvertiseEvents(t *testing.T) {
	srv := NewMCPServer("events", "1.0.0",
		WithExtensions(map[string]any{"io.modelcontextprotocol/ui": map[string]any{}}),
		WithEvents(EventsOptions{ListChanged: true}))
	message, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": mcp.MethodInitialize, "params": map[string]any{
		"protocolVersion": mcp.LATEST_LEGACY_PROTOCOL_VERSION,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "legacy", "version": "1.0.0"},
	}})
	require.NoError(t, err)
	response, ok := srv.HandleMessage(t.Context(), message).(mcp.JSONRPCResponse)
	require.True(t, ok)
	result, ok := response.Result.(mcp.InitializeResult)
	require.True(t, ok)
	assert.NotContains(t, result.Capabilities.Extensions, mcp.ExtensionEvents, "events/* answers -32601 on this version")
	assert.Contains(t, result.Capabilities.Extensions, "io.modelcontextprotocol/ui")
	assert.Contains(t, srv.serverCapabilitiesSnapshot().Extensions, mcp.ExtensionEvents, "server/discover still advertises it")
}

func TestEvents_PanickingCheckReleasesItsLease(t *testing.T) {
	var unsubscribes int
	panics := false
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}))
	srv.AddEvent(ServerEvent{
		Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"},
		Check: func(context.Context, EventCheckRequest) (*EventResult, error) {
			if panics {
				panic("check failed")
			}
			return &EventResult{Cursor: ptr("0")}, nil
		},
		OnUnsubscribe: func(context.Context, EventContext, map[string]any) { unsubscribes++ },
	})
	start := poll(t, srv, map[string]any{"name": "tick"})
	panics = true
	assert.Panics(t, func() {
		eventsCall(t, srv, mcp.MethodEventsPoll, map[string]any{"name": "tick", "cursor": *start.Cursor})
	})

	srv.DeleteEvents("tick")
	assert.Equal(t, 1, unsubscribes, "the lease ends although its check panicked")
}

func TestEvents_ReplacementComparesSchemaValues(t *testing.T) {
	var unsubscribes int
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}))
	srv.AddEvent(ServerEvent{
		Event:         mcp.EventDescriptor{Name: "tick", Description: "Tick", InputSchema: json.RawMessage(`{"type":"object","properties":{}}`)},
		OnUnsubscribe: func(context.Context, EventContext, map[string]any) { unsubscribes++ },
	})
	poll(t, srv, map[string]any{"name": "tick"})
	srv.AddEvent(ServerEvent{
		Event:         mcp.EventDescriptor{Name: "tick", Description: "Tick", InputSchema: json.RawMessage(`{"properties":{},"type":"object"}`)},
		OnUnsubscribe: func(context.Context, EventContext, map[string]any) { unsubscribes++ },
	})
	assert.Equal(t, 0, unsubscribes, "member order does not change a schema")
}

func TestEvents_PollHeadersAreCheckedAgainstTheServingDefinition(t *testing.T) {
	entry, err := newEventEntry(ServerEvent{Event: mcp.EventDescriptor{
		Name:        "incident",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Region"}}}`),
	}}, EventsOptions{}.withDefaults())
	require.NoError(t, err)
	params := mcp.PollEventsParams{Name: "incident", Arguments: map[string]any{"region": "eu"}}
	headers := http.Header{}
	headers.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
	ctx := context.WithValue(t.Context(), requestHeader, headers)

	assert.True(t, mcp.IsHeaderMismatch(validateEventParamHeaders(ctx, entry, params)))
	headers.Set("Mcp-Param-Region", "eu")
	assert.NoError(t, validateEventParamHeaders(ctx, entry, params))
	assert.NoError(t, validateEventParamHeaders(t.Context(), entry, params), "a request without HTTP headers is not checked")
}

func TestEvents_EmitBatchOfAnEndedLeaseIsNotServed(t *testing.T) {
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}))
	srv.AddEvent(ServerEvent{
		Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"},
		Match: func(ec EventContext, _ EventInput, _ map[string]any) bool {
			srv.TerminateEventSubscriptions("tick", ec.SubscriptionID, nil)
			return true
		},
	})
	start := poll(t, srv, map[string]any{"name": "tick"})
	require.NoError(t, srv.EmitEvent(t.Context(), "tick", EventInput{EventID: "e1"}))
	rpcErr := pollError(t, srv, map[string]any{"name": "tick", "cursor": *start.Cursor})
	assert.Equal(t, mcp.FORBIDDEN, rpcErr.Code, "the terminated lease's batch is not served")
}

func TestEvents_PanickingSubscribeHooksReleaseTheSubscription(t *testing.T) {
	var subscribePanics, unsubscribePanics bool
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}))
	srv.AddEvent(ServerEvent{
		Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"},
		OnSubscribe: func(context.Context, EventContext, map[string]any) error {
			if subscribePanics {
				subscribePanics = false
				panic("setup failed")
			}
			return nil
		},
		OnUnsubscribe: func(context.Context, EventContext, map[string]any) {
			if unsubscribePanics {
				unsubscribePanics = false
				panic("teardown failed")
			}
		},
	})
	subscribePanics = true
	assert.Panics(t, func() { eventsCall(t, srv, mcp.MethodEventsPoll, map[string]any{"name": "tick"}) })
	poll(t, srv, map[string]any{"name": "tick"})

	unsubscribePanics = true
	assert.Panics(t, func() { srv.TerminateEventSubscriptions("tick", "", nil) })
	pollError(t, srv, map[string]any{"name": "tick"})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	message, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "method": mcp.MethodEventsPoll, "params": map[string]any{"name": "tick", "_meta": modernMeta()}})
	require.NoError(t, err)
	_, failed := srv.HandleMessage(ctx, message).(mcp.JSONRPCError)
	assert.False(t, failed, "a new subscription starts once the panicked teardown released its key")
}

func TestEvents_ReplacementComparesSchemaNumbersExactly(t *testing.T) {
	assert.False(t, sameJSON(json.RawMessage(`{"maximum":9007199254740992}`), json.RawMessage(`{"maximum":9007199254740993}`)))
	assert.True(t, sameJSON(json.RawMessage(`{"minimum":1e400}`), json.RawMessage(`{ "minimum": 1e400 }`)))
}

func TestEvents_EveryLeaseEndsWhenAnOnUnsubscribePanics(t *testing.T) {
	var unsubscribes int
	srv := NewMCPServer("events", "1.0.0", WithEvents(EventsOptions{}))
	srv.AddEvent(ServerEvent{
		Event: mcp.EventDescriptor{Name: "tick", Description: "Tick"},
		OnUnsubscribe: func(context.Context, EventContext, map[string]any) {
			unsubscribes++
			panic("teardown failed")
		},
	})
	for n := range 3 {
		poll(t, srv, map[string]any{"name": "tick", "arguments": map[string]any{"n": n}})
	}
	assert.Panics(t, func() { srv.DeleteEvents("tick") })
	assert.Equal(t, 3, unsubscribes, "the cleanup goes on past a panic")
	assert.Empty(t, srv.events.ending, "no fence is left behind")
}

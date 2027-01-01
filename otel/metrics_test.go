package otel_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"golang.org/x/time/rate"

	"github.com/mark3labs/mcp-go/mcp"
	otelmcp "github.com/mark3labs/mcp-go/otel"
	"github.com/mark3labs/mcp-go/server"
)

const attrOutcome = "outcome"

type testSession struct {
	id string
	ch chan mcp.JSONRPCNotification
}

func (s *testSession) Initialize()       {}
func (s *testSession) Initialized() bool { return true }
func (s *testSession) SessionID() string { return s.id }
func (s *testSession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	return s.ch
}

func newTestSession(id string) *testSession {
	return &testSession{id: id, ch: make(chan mcp.JSONRPCNotification, 4)}
}

func newManualMeter(t *testing.T) (*sdkmetric.ManualReader, metric.Meter) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(t.Context()) })
	return reader, mp.Meter("test")
}

func collectMetrics(t *testing.T, reader *sdkmetric.ManualReader) metricdata.ResourceMetrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	return rm
}

func findInt64Sum(t *testing.T, rm metricdata.ResourceMetrics, name string) (metricdata.Sum[int64], bool) {
	t.Helper()
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok, "%s is not an int64 sum", name)
			return sum, true
		}
	}
	return metricdata.Sum[int64]{}, false
}

func findFloat64Histogram(t *testing.T, rm metricdata.ResourceMetrics, name string) (metricdata.Histogram[float64], bool) {
	t.Helper()
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			hist, ok := m.Data.(metricdata.Histogram[float64])
			require.True(t, ok, "%s is not a float64 histogram", name)
			return hist, true
		}
	}
	return metricdata.Histogram[float64]{}, false
}

func attrString(set attribute.Set, key string) (string, bool) {
	value, ok := set.Value(attribute.Key(key))
	if !ok {
		return "", false
	}
	return value.AsString(), true
}

func callTool(t *testing.T, s *server.MCPServer, name string) {
	t.Helper()
	body := []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"` + name + `","arguments":{}}}`)
	require.NotNil(t, s.HandleMessage(t.Context(), body))
}

func TestServerMetrics_PromptPanicRecordsErrorAndDuration(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := server.NewMCPServer("metrics-srv", "1.0", server.WithRecovery(), server.WithResourceRecovery(), otelmcp.WithServerMetrics(meter))
	s.AddPrompt(mcp.NewPrompt("boom"), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		panic("boom")
	})

	input := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"prompts/get","params":{"name":"boom"}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"prompts/get","params":{"name":"boom"}}` + "\n")
	var output bytes.Buffer
	require.NoError(t, server.NewStdioServer(s).Listen(t.Context(), input, &output))

	rm := collectMetrics(t, reader)
	calls, ok := findInt64Sum(t, rm, "mcp.request.calls")
	require.True(t, ok, "missing mcp.request.calls")
	require.Len(t, calls.DataPoints, 1)
	assert.EqualValues(t, 2, calls.DataPoints[0].Value)
	method, _ := attrString(calls.DataPoints[0].Attributes, attrMethodName)
	assert.Equal(t, string(mcp.MethodPromptsGet), method)
	outcome, _ := attrString(calls.DataPoints[0].Attributes, attrOutcome)
	assert.Equal(t, "error", outcome)

	duration, ok := findFloat64Histogram(t, rm, "mcp.request.duration")
	require.True(t, ok, "missing mcp.request.duration")
	require.Len(t, duration.DataPoints, 1)
	assert.Equal(t, calls.DataPoints[0].Attributes, duration.DataPoints[0].Attributes)
	assert.EqualValues(t, 2, duration.DataPoints[0].Count)
}

func TestServerMetrics_ToolCallRecordsCounters(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := server.NewMCPServer("metrics-srv", "1.0", otelmcp.WithServerMetrics(meter))
	s.AddTool(mcp.Tool{Name: "echo"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	dispatchInitialized(t, s)

	callTool(t, s, "echo")
	rm := collectMetrics(t, reader)

	toolCalls, ok := findInt64Sum(t, rm, "mcp.tool.calls")
	require.True(t, ok, "missing mcp.tool.calls")
	require.Len(t, toolCalls.DataPoints, 1)
	assert.EqualValues(t, 1, toolCalls.DataPoints[0].Value)

	name, ok := attrString(toolCalls.DataPoints[0].Attributes, attrGenAIToolName)
	require.True(t, ok, "missing %s", attrGenAIToolName)
	assert.Equal(t, "echo", name)

	outcome, ok := attrString(toolCalls.DataPoints[0].Attributes, attrOutcome)
	require.True(t, ok, "missing %s", attrOutcome)
	assert.Equal(t, "ok", outcome)

	toolDuration, ok := findFloat64Histogram(t, rm, "mcp.tool.duration")
	require.True(t, ok, "missing mcp.tool.duration")
	require.Len(t, toolDuration.DataPoints, 1)
	assert.EqualValues(t, 1, toolDuration.DataPoints[0].Count)

	requestCalls, ok := findInt64Sum(t, rm, "mcp.request.calls")
	require.True(t, ok, "missing mcp.request.calls")

	var sawToolsCall bool
	for _, dp := range requestCalls.DataPoints {
		method, _ := attrString(dp.Attributes, attrMethodName)
		if method != string(mcp.MethodToolsCall) {
			continue
		}
		sawToolsCall = true
		assert.EqualValues(t, 1, dp.Value)
		outcome, _ := attrString(dp.Attributes, attrOutcome)
		assert.Equal(t, "ok", outcome)
	}
	assert.True(t, sawToolsCall, "missing a tools/call data point")
}

func TestServerMetrics_ToolErrorRecordsErrorOutcome(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := server.NewMCPServer("metrics-srv", "1.0", otelmcp.WithServerMetrics(meter))
	s.AddTool(mcp.Tool{Name: "boom"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, errors.New("boom")
	})
	dispatchInitialized(t, s)

	callTool(t, s, "boom")
	rm := collectMetrics(t, reader)

	toolCalls, ok := findInt64Sum(t, rm, "mcp.tool.calls")
	require.True(t, ok, "missing mcp.tool.calls")
	require.Len(t, toolCalls.DataPoints, 1)

	outcome, ok := attrString(toolCalls.DataPoints[0].Attributes, attrOutcome)
	require.True(t, ok, "missing %s", attrOutcome)
	assert.Equal(t, "error", outcome)
}

func TestServerMetrics_ToolErrorResultRecordsErrorOutcome(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := server.NewMCPServer("metrics-srv", "1.0", otelmcp.WithServerMetrics(meter))
	s.AddTool(mcp.Tool{Name: "invalid"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultError("invalid arguments"), nil
	})
	dispatchInitialized(t, s)

	callTool(t, s, "invalid")
	rm := collectMetrics(t, reader)

	toolCalls, ok := findInt64Sum(t, rm, "mcp.tool.calls")
	require.True(t, ok, "missing mcp.tool.calls")
	require.Len(t, toolCalls.DataPoints, 1)

	name, ok := attrString(toolCalls.DataPoints[0].Attributes, attrGenAIToolName)
	require.True(t, ok, "missing %s", attrGenAIToolName)
	assert.Equal(t, "invalid", name, "a resolved tool keeps its name when the result carries IsError")

	outcome, ok := attrString(toolCalls.DataPoints[0].Attributes, attrOutcome)
	require.True(t, ok, "missing %s", attrOutcome)
	assert.Equal(t, "error", outcome)

	toolDuration, ok := findFloat64Histogram(t, rm, "mcp.tool.duration")
	require.True(t, ok, "missing mcp.tool.duration")
	require.Len(t, toolDuration.DataPoints, 1)
	durationOutcome, ok := attrString(toolDuration.DataPoints[0].Attributes, attrOutcome)
	require.True(t, ok, "missing %s", attrOutcome)
	assert.Equal(t, "error", durationOutcome)
}

func TestServerMetrics_RecoveredPanicRecordsToolError(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := server.NewMCPServer("metrics-srv", "1.0",
		server.WithRecovery(),
		otelmcp.WithServerMetrics(meter),
	)
	s.AddTool(mcp.Tool{Name: "panics"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		panic("boom")
	})
	dispatchInitialized(t, s)

	callTool(t, s, "panics")
	rm := collectMetrics(t, reader)

	toolCalls, ok := findInt64Sum(t, rm, "mcp.tool.calls")
	require.True(t, ok, "missing mcp.tool.calls")
	require.Len(t, toolCalls.DataPoints, 1)

	name, ok := attrString(toolCalls.DataPoints[0].Attributes, attrGenAIToolName)
	require.True(t, ok, "missing %s", attrGenAIToolName)
	assert.Equal(t, "panics", name, "a recovered panic keeps the resolved tool name")

	outcome, ok := attrString(toolCalls.DataPoints[0].Attributes, attrOutcome)
	require.True(t, ok, "missing %s", attrOutcome)
	assert.Equal(t, "error", outcome)
}

func TestServerMetrics_RequestDurationRecordedPerMethod(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := server.NewMCPServer("metrics-srv", "1.0", otelmcp.WithServerMetrics(meter))
	s.AddTool(mcp.Tool{Name: "echo"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	dispatchInitialized(t, s)
	callTool(t, s, "echo")

	rm := collectMetrics(t, reader)

	hist, ok := findFloat64Histogram(t, rm, "mcp.request.duration")
	require.True(t, ok, "missing mcp.request.duration")

	methods := make(map[string]uint64, len(hist.DataPoints))
	for _, dp := range hist.DataPoints {
		method, ok := attrString(dp.Attributes, attrMethodName)
		require.True(t, ok, "missing %s", attrMethodName)
		methods[method] += dp.Count
	}
	assert.EqualValues(t, 1, methods[string(mcp.MethodInitialize)])
	assert.EqualValues(t, 1, methods[string(mcp.MethodToolsCall)])
}

func TestServerMetrics_RejectedRequestRecordsErrorOutcome(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := server.NewMCPServer("metrics-srv", "1.0", otelmcp.WithServerMetrics(meter))
	dispatchInitialized(t, s)

	// resources/read is rejected because no resource capability was configured.
	body := []byte(`{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"file:///nope"}}`)
	require.NotNil(t, s.HandleMessage(t.Context(), body))

	rm := collectMetrics(t, reader)

	requestCalls, ok := findInt64Sum(t, rm, "mcp.request.calls")
	require.True(t, ok, "missing mcp.request.calls")

	var sawError bool
	for _, dp := range requestCalls.DataPoints {
		method, _ := attrString(dp.Attributes, attrMethodName)
		outcome, _ := attrString(dp.Attributes, attrOutcome)
		if method == string(mcp.MethodResourcesRead) && outcome == "error" {
			sawError = true
		}
	}
	assert.True(t, sawError, "missing an error outcome for resources/read")
}

func TestServerMetrics_UndeliveredNotificationIsNotARequest(t *testing.T) {
	reader, meter := newManualMeter(t)
	reported := make(chan error, 1)
	hooks := &server.Hooks{}
	s := server.NewMCPServer("metrics-srv", "1.0",
		server.WithHooks(hooks),
		otelmcp.WithServerMetrics(meter),
	)
	// Hooks run in the order they were added, so the metrics hook is done once
	// this one runs.
	hooks.AddOnError(func(_ context.Context, _ any, _ mcp.MCPMethod, _ any, err error) {
		reported <- err
	})
	dispatchInitialized(t, s)

	// Nothing reads this channel, as when a client is slow to read its stream.
	session := &testSession{id: "slow", ch: make(chan mcp.JSONRPCNotification)}
	require.NoError(t, s.RegisterSession(t.Context(), session))
	s.SendNotificationToAllClients("notifications/message", nil)
	select {
	case err := <-reported:
		require.ErrorIs(t, err, server.ErrNotificationChannelBlocked)
	case <-time.After(5 * time.Second):
		t.Fatal("the undelivered notification was not reported to OnError")
	}

	requestCalls, ok := findInt64Sum(t, collectMetrics(t, reader), "mcp.request.calls")
	require.True(t, ok, "missing mcp.request.calls")
	calls := make(map[string]int64)
	for _, dp := range requestCalls.DataPoints {
		method, _ := attrString(dp.Attributes, attrMethodName)
		outcome, _ := attrString(dp.Attributes, attrOutcome)
		calls[method+" "+outcome] += dp.Value
	}
	assert.Equal(t, map[string]int64{"initialize ok": 1}, calls)
}

func TestServerMetrics_NativeTaskToolCallIsRecorded(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := server.NewMCPServer("metrics-srv", "1.0", otelmcp.WithServerMetrics(meter))
	s.AddTaskTool(mcp.Tool{
		Name:      "slow",
		Execution: &mcp.ToolExecution{TaskSupport: mcp.TaskSupportRequired},
	}, func(context.Context, mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
		return &mcp.CreateTaskResult{}, nil
	})
	dispatchInitialized(t, s)

	body := []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"slow","arguments":{},"task":{}}}`)
	require.NotNil(t, s.HandleMessage(t.Context(), body))

	rm := collectMetrics(t, reader)
	toolCalls, ok := findInt64Sum(t, rm, "mcp.tool.calls")
	require.True(t, ok, "missing mcp.tool.calls")
	require.Len(t, toolCalls.DataPoints, 1)

	name, ok := attrString(toolCalls.DataPoints[0].Attributes, attrGenAIToolName)
	require.True(t, ok, "missing %s", attrGenAIToolName)
	assert.Equal(t, "slow", name)
}

func TestServerMetrics_FailedTaskToolCallIsBounded(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := server.NewMCPServer("metrics-srv", "1.0", otelmcp.WithServerMetrics(meter))
	s.AddTaskTool(mcp.Tool{
		Name:      "slow",
		Execution: &mcp.ToolExecution{TaskSupport: mcp.TaskSupportRequired},
	}, func(context.Context, mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
		return &mcp.CreateTaskResult{}, nil
	})
	dispatchInitialized(t, s)

	// TaskSupportRequired rejects a call without task params before the handler
	// runs. A task-tool-only name has no exported accessor, so the failed call
	// collapses into the bounded value instead of keeping "slow".
	callTool(t, s, "slow")
	rm := collectMetrics(t, reader)

	toolCalls, ok := findInt64Sum(t, rm, "mcp.tool.calls")
	require.True(t, ok, "missing mcp.tool.calls")
	require.Len(t, toolCalls.DataPoints, 1)

	name, ok := attrString(toolCalls.DataPoints[0].Attributes, attrGenAIToolName)
	require.True(t, ok, "missing %s", attrGenAIToolName)
	assert.Equal(t, "unknown", name, "a task-tool-only failure must stay bounded")

	outcome, ok := attrString(toolCalls.DataPoints[0].Attributes, attrOutcome)
	require.True(t, ok, "missing %s", attrOutcome)
	assert.Equal(t, "error", outcome)
}

func TestServerMetrics_RequestIDReuseAcrossSessions(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := server.NewMCPServer("metrics-srv", "1.0", otelmcp.WithServerMetrics(meter))

	// A bounded rendezvous: each handler blocks until both have entered, so the
	// two requests are guaranteed to be in flight at the same time. Without it
	// a timer key that ignored the session would also produce two observations,
	// and the test would pass without exercising the collision.
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	// Release blocked handlers if the rendezvous never completes, so a failure
	// cannot hang the test.
	t.Cleanup(unblock)
	// A timeout means the requests never overlapped, which invalidates the
	// assertion below: a regression that keyed timers by request ID alone would
	// still record two durations if the calls ran one after the other.
	var rendezvousFailed atomic.Bool

	s.AddTool(mcp.Tool{Name: "echo"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		entered <- struct{}{}
		if len(entered) == 2 {
			unblock()
		}
		select {
		case <-release:
		case <-time.After(5 * time.Second):
			rendezvousFailed.Store(true)
		}
		return mcp.NewToolResultText("ok"), nil
	})
	dispatchInitialized(t, s)

	body := []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":{}}}`)
	ctxA := s.WithContext(t.Context(), newTestSession("session-a"))
	ctxB := s.WithContext(t.Context(), newTestSession("session-b"))

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		s.HandleMessage(ctxA, body)
	}()
	go func() {
		defer wg.Done()
		s.HandleMessage(ctxB, body)
	}()
	wg.Wait()
	require.False(t, rendezvousFailed.Load(),
		"rendezvous timed out: the requests never overlapped, so this test cannot prove per-session isolation")

	rm := collectMetrics(t, reader)
	hist, ok := findFloat64Histogram(t, rm, "mcp.request.duration")
	require.True(t, ok, "missing mcp.request.duration")

	var toolDurations uint64
	for _, dp := range hist.DataPoints {
		method, _ := attrString(dp.Attributes, attrMethodName)
		if method == string(mcp.MethodToolsCall) {
			toolDurations += dp.Count
		}
	}
	assert.EqualValues(t, 2, toolDurations, "both sessions should record a duration for their own request")
}

// TestServerMetrics_SessionlessRequestIDReuse covers concurrent requests that
// share a JSON-RPC id and have no session. The server reserves an id only for
// callers that have a session, so both requests are dispatched. Keying timers
// by session and id made the second start overwrite the first, and the pair
// recorded two calls but a single duration.
func TestServerMetrics_SessionlessRequestIDReuse(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := server.NewMCPServer("metrics-srv", "1.0", otelmcp.WithServerMetrics(meter))

	// Same bounded rendezvous as above: both calls must be in flight at once
	// for the test to exercise the collision.
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	var rendezvousFailed atomic.Bool

	s.AddTool(mcp.Tool{Name: "echo"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		entered <- struct{}{}
		if len(entered) == 2 {
			unblock()
		}
		select {
		case <-release:
		case <-time.After(5 * time.Second):
			rendezvousFailed.Store(true)
		}
		return mcp.NewToolResultText("ok"), nil
	})
	dispatchInitialized(t, s)

	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{}}}`)

	var wg sync.WaitGroup
	wg.Add(2)
	// No session: both requests are dispatched under the same id.
	go func() {
		defer wg.Done()
		s.HandleMessage(t.Context(), body)
	}()
	go func() {
		defer wg.Done()
		s.HandleMessage(t.Context(), body)
	}()
	wg.Wait()
	require.False(t, rendezvousFailed.Load(),
		"rendezvous timed out: the requests never overlapped, so this test cannot prove per-invocation timing")

	rm := collectMetrics(t, reader)

	toolCalls, ok := findInt64Sum(t, rm, "mcp.tool.calls")
	require.True(t, ok, "missing mcp.tool.calls")
	var calls int64
	for _, dp := range toolCalls.DataPoints {
		calls += dp.Value
	}
	assert.EqualValues(t, 2, calls, "both requests should be counted")

	toolDuration, ok := findFloat64Histogram(t, rm, "mcp.tool.duration")
	require.True(t, ok, "missing mcp.tool.duration")
	var toolDurations uint64
	for _, dp := range toolDuration.DataPoints {
		toolDurations += dp.Count
	}
	assert.EqualValues(t, 2, toolDurations, "each invocation must record its own duration")

	requestDuration, ok := findFloat64Histogram(t, rm, "mcp.request.duration")
	require.True(t, ok, "missing mcp.request.duration")
	var requestDurations uint64
	for _, dp := range requestDuration.DataPoints {
		method, _ := attrString(dp.Attributes, attrMethodName)
		if method == string(mcp.MethodToolsCall) {
			requestDurations += dp.Count
		}
	}
	assert.EqualValues(t, 2, requestDurations, "each invocation must record its own request duration")
}

func TestServerMetrics_UnknownToolNameIsBounded(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := server.NewMCPServer("metrics-srv", "1.0", otelmcp.WithServerMetrics(meter))
	s.AddTool(mcp.Tool{Name: "echo"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	dispatchInitialized(t, s)

	callTool(t, s, "unknown-1")
	callTool(t, s, "unknown-2")

	rm := collectMetrics(t, reader)
	toolCalls, ok := findInt64Sum(t, rm, "mcp.tool.calls")
	require.True(t, ok, "missing mcp.tool.calls")
	require.Len(t, toolCalls.DataPoints, 1, "unregistered tool names must collapse into one series")

	name, ok := attrString(toolCalls.DataPoints[0].Attributes, attrGenAIToolName)
	require.True(t, ok, "missing %s", attrGenAIToolName)
	assert.Equal(t, "unknown", name)

	outcome, ok := attrString(toolCalls.DataPoints[0].Attributes, attrOutcome)
	require.True(t, ok, "missing %s", attrOutcome)
	assert.Equal(t, "error", outcome)
}

func TestWithServerMetrics_NilMeterIsNoop(t *testing.T) {
	s := server.NewMCPServer("metrics-srv", "1.0", otelmcp.WithServerMetrics(nil))
	s.AddTool(mcp.Tool{Name: "echo"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	dispatchInitialized(t, s)
	callTool(t, s, "echo")

	assert.Nil(t, s.GetHooks())
}

func TestServerMetrics_PreservesExistingHooks(t *testing.T) {
	reader, meter := newManualMeter(t)
	var beforeCallTool atomic.Bool
	hooks := &server.Hooks{}
	hooks.AddBeforeCallTool(func(context.Context, any, *mcp.CallToolRequest) {
		beforeCallTool.Store(true)
	})
	s := server.NewMCPServer("metrics-srv", "1.0",
		server.WithHooks(hooks),
		otelmcp.WithServerMetrics(meter),
	)
	s.AddTool(mcp.Tool{Name: "echo"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	dispatchInitialized(t, s)

	callTool(t, s, "echo")
	assert.True(t, beforeCallTool.Load(), "WithServerMetrics must append to, not replace, existing hooks")

	rm := collectMetrics(t, reader)
	toolCalls, ok := findInt64Sum(t, rm, "mcp.tool.calls")
	require.True(t, ok, "missing mcp.tool.calls")
	require.Len(t, toolCalls.DataPoints, 1)
}

func TestServerMetrics_SessionIDIsOptIn(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := server.NewMCPServer("metrics-srv", "1.0", otelmcp.WithServerMetrics(meter))
	s.AddTool(mcp.Tool{Name: "echo"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	dispatchInitialized(t, s)

	body := []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":{}}}`)
	ctx := s.WithContext(t.Context(), newTestSession("session-a"))
	require.NotNil(t, s.HandleMessage(ctx, body))

	rm := collectMetrics(t, reader)
	requestCalls, ok := findInt64Sum(t, rm, "mcp.request.calls")
	require.True(t, ok, "missing mcp.request.calls")

	for _, dp := range requestCalls.DataPoints {
		_, present := attrString(dp.Attributes, "mcp.session.id")
		assert.False(t, present, "session ID must not be recorded without WithSessionIDAttribute")
	}
}

func TestServerMetrics_SessionIDRecordedWhenOptedIn(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := server.NewMCPServer("metrics-srv", "1.0",
		otelmcp.WithServerMetrics(meter, otelmcp.WithSessionIDAttribute()))
	s.AddTool(mcp.Tool{Name: "echo"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	dispatchInitialized(t, s)

	body := []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":{}}}`)
	ctx := s.WithContext(t.Context(), newTestSession("session-a"))
	require.NotNil(t, s.HandleMessage(ctx, body))

	rm := collectMetrics(t, reader)
	requestCalls, ok := findInt64Sum(t, rm, "mcp.request.calls")
	require.True(t, ok, "missing mcp.request.calls")

	var sawSessionID bool
	for _, dp := range requestCalls.DataPoints {
		method, _ := attrString(dp.Attributes, attrMethodName)
		if method != string(mcp.MethodToolsCall) {
			continue
		}
		sessionID, present := attrString(dp.Attributes, "mcp.session.id")
		if present {
			sawSessionID = true
			assert.Equal(t, "session-a", sessionID)
		}
	}
	assert.True(t, sawSessionID, "session ID should be recorded when opted in")
}

func TestServerMetrics_MalformedToolCallArgsRecordUnknownName(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := server.NewMCPServer("metrics-srv", "1.0", otelmcp.WithServerMetrics(meter))
	s.AddTool(mcp.Tool{Name: "echo"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	dispatchInitialized(t, s)

	// params.task must decode as an object, so a string fails the whole params
	// decode. The request never reaches dispatch, which leaves the client-chosen
	// name unvalidated. Note that params.arguments is typed as any, so a
	// malformed arguments value alone does not fail the decode.
	for _, name := range []string{"client-chosen-1", "client-chosen-2"} {
		body := []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"` + name + `","arguments":{},"task":"nope"}}`)
		require.NotNil(t, s.HandleMessage(t.Context(), body))
	}

	rm := collectMetrics(t, reader)
	toolCalls, ok := findInt64Sum(t, rm, "mcp.tool.calls")
	require.True(t, ok, "missing mcp.tool.calls")
	require.Len(t, toolCalls.DataPoints, 1, "malformed calls must collapse into one series")

	name, ok := attrString(toolCalls.DataPoints[0].Attributes, attrGenAIToolName)
	require.True(t, ok, "missing %s", attrGenAIToolName)
	assert.Equal(t, "unknown", name)

	outcome, ok := attrString(toolCalls.DataPoints[0].Attributes, attrOutcome)
	require.True(t, ok, "missing %s", attrOutcome)
	assert.Equal(t, "error", outcome)

	_, hasDuration := findFloat64Histogram(t, rm, "mcp.tool.duration")
	assert.False(t, hasDuration, "a call rejected before dispatch must not record a tool duration")
}

func TestServerMetrics_HandlerToolNotFoundKeepsToolName(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := server.NewMCPServer("metrics-srv", "1.0", otelmcp.WithServerMetrics(meter))
	s.AddTool(mcp.Tool{Name: "echo"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// A registered handler may return the same sentinel the server uses for
		// a rejected lookup; the registered name must be preserved.
		return nil, server.ErrToolNotFound
	})
	dispatchInitialized(t, s)

	callTool(t, s, "echo")
	rm := collectMetrics(t, reader)

	toolCalls, ok := findInt64Sum(t, rm, "mcp.tool.calls")
	require.True(t, ok, "missing mcp.tool.calls")
	require.Len(t, toolCalls.DataPoints, 1)

	name, ok := attrString(toolCalls.DataPoints[0].Attributes, attrGenAIToolName)
	require.True(t, ok, "missing %s", attrGenAIToolName)
	assert.Equal(t, "echo", name, "a handler error must keep the registered tool name")

	outcome, ok := attrString(toolCalls.DataPoints[0].Attributes, attrOutcome)
	require.True(t, ok, "missing %s", attrOutcome)
	assert.Equal(t, "error", outcome)
}

func TestServerMetrics_UnknownProtocolVersionIsBounded(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := server.NewMCPServer("metrics-srv", "1.0", otelmcp.WithServerMetrics(meter))
	s.AddTool(mcp.Tool{Name: "echo"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})

	// A sessionless request declaring arbitrary versions must not create one
	// series per version.
	for _, version := range []string{"arbitrary-1", "arbitrary-2"} {
		body := []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":{},"_meta":{"io.modelcontextprotocol/protocolVersion":"` + version + `"}}}`)
		require.NotNil(t, s.HandleMessage(t.Context(), body))
	}

	rm := collectMetrics(t, reader)
	requestCalls, ok := findInt64Sum(t, rm, "mcp.request.calls")
	require.True(t, ok, "missing mcp.request.calls")

	versions := make(map[string]bool)
	for _, dp := range requestCalls.DataPoints {
		if version, present := attrString(dp.Attributes, "mcp.protocol.version"); present {
			versions[version] = true
		}
	}
	assert.Equal(t, map[string]bool{"unknown": true}, versions,
		"unsupported protocol versions must collapse into one bounded value")
}

// invalidParamsNotFoundProvider reports INVALID_PARAMS and unwraps to
// server.ErrToolNotFound, mimicking a handler that returns a typed JSON-RPC
// error through server.NewHandlerError.
type invalidParamsNotFoundProvider struct{}

func (invalidParamsNotFoundProvider) Error() string { return "tool not found" }

func (invalidParamsNotFoundProvider) Unwrap() error { return server.ErrToolNotFound }

func (invalidParamsNotFoundProvider) JSONRPCError() mcp.JSONRPCError {
	return mcp.JSONRPCError{
		JSONRPC: mcp.JSONRPC_VERSION,
		Error:   mcp.NewJSONRPCErrorDetails(mcp.INVALID_PARAMS, "tool not found", nil),
	}
}

func TestServerMetrics_HandlerProvidedInvalidParamsKeepsToolName(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := server.NewMCPServer("metrics-srv", "1.0", otelmcp.WithServerMetrics(meter))
	s.AddTool(mcp.Tool{Name: "echo"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// The dispatcher preserves both this code and the wrapped sentinel, so
		// the code alone cannot tell it apart from a rejected lookup.
		return nil, server.NewHandlerError(invalidParamsNotFoundProvider{})
	})
	dispatchInitialized(t, s)

	callTool(t, s, "echo")
	rm := collectMetrics(t, reader)

	toolCalls, ok := findInt64Sum(t, rm, "mcp.tool.calls")
	require.True(t, ok, "missing mcp.tool.calls")
	require.Len(t, toolCalls.DataPoints, 1)

	name, ok := attrString(toolCalls.DataPoints[0].Attributes, attrGenAIToolName)
	require.True(t, ok, "missing %s", attrGenAIToolName)
	assert.Equal(t, "echo", name,
		"a handler-provided INVALID_PARAMS error must keep the registered tool name")

	outcome, ok := attrString(toolCalls.DataPoints[0].Attributes, attrOutcome)
	require.True(t, ok, "missing %s", attrOutcome)
	assert.Equal(t, "error", outcome)
}

// rateLimitedServer returns a server whose limiter admits the first tools/call
// and denies every later one: the bucket holds one token and refills far too
// slowly to matter during a test, so a denial is deterministic.
func rateLimitedServer(t *testing.T, meter metric.Meter) *server.MCPServer {
	t.Helper()

	s := server.NewMCPServer("metrics-srv", "1.0",
		server.WithRateLimit(server.RateLimitOpts{
			PerSessionRPS:   rate.Limit(0.001),
			PerSessionBurst: 1,
		}),
		otelmcp.WithServerMetrics(meter),
	)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// TestServerMetrics_RateLimitedUnknownToolNamesAreBounded covers a denial that
// happens before the server resolves the tool name. OnBeforeCallTool runs
// before handleToolCall admits the call through the limiter, so the requested
// name reaches the error path unverified and must not become a metric label.
func TestServerMetrics_RateLimitedUnknownToolNamesAreBounded(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := rateLimitedServer(t, meter)
	s.AddTool(mcp.Tool{Name: "echo"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	dispatchInitialized(t, s)

	names := []string{"unknown-1", "unknown-2", "unknown-3", "unknown-4"}
	for _, name := range names {
		callTool(t, s, name)
	}

	rm := collectMetrics(t, reader)
	toolCalls, ok := findInt64Sum(t, rm, "mcp.tool.calls")
	require.True(t, ok, "missing mcp.tool.calls")
	require.Len(t, toolCalls.DataPoints, 1,
		"distinct client-supplied names must not create separate metric series")

	name, ok := attrString(toolCalls.DataPoints[0].Attributes, attrGenAIToolName)
	require.True(t, ok, "missing %s", attrGenAIToolName)
	assert.Equal(t, "unknown", name)
	assert.EqualValues(t, len(names), toolCalls.DataPoints[0].Value)

	toolDuration, ok := findFloat64Histogram(t, rm, "mcp.tool.duration")
	require.True(t, ok, "missing mcp.tool.duration")
	require.Len(t, toolDuration.DataPoints, 1,
		"durations must collapse into the same bounded series")
}

// TestServerMetrics_RateLimitedRegisteredToolKeepsName pins the other side of
// the bound: a name the server has registered is not client-controlled, so a
// denial keeps it instead of hiding which tool was throttled.
func TestServerMetrics_RateLimitedRegisteredToolKeepsName(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := rateLimitedServer(t, meter)
	s.AddTool(mcp.Tool{Name: "echo"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	dispatchInitialized(t, s)

	for range 3 {
		callTool(t, s, "echo")
	}

	rm := collectMetrics(t, reader)
	toolCalls, ok := findInt64Sum(t, rm, "mcp.tool.calls")
	require.True(t, ok, "missing mcp.tool.calls")

	var admitted, denied int64
	for _, dp := range toolCalls.DataPoints {
		name, present := attrString(dp.Attributes, attrGenAIToolName)
		require.True(t, present, "missing %s", attrGenAIToolName)
		assert.Equal(t, "echo", name, "a registered name is bounded and must survive a denial")

		outcome, _ := attrString(dp.Attributes, attrOutcome)
		switch outcome {
		case "ok":
			admitted += dp.Value
		case "error":
			denied += dp.Value
		default:
			t.Fatalf("unexpected outcome %q", outcome)
		}
	}
	assert.EqualValues(t, 1, admitted, "the first call spends the only token")
	assert.EqualValues(t, 2, denied, "the limiter denies the calls after it")
}

// toolsSession is a ClientSession that also carries session-specific tools.
type toolsSession struct {
	*testSession

	mu    sync.RWMutex
	tools map[string]server.ServerTool
}

func newToolsSession(id string) *toolsSession {
	return &toolsSession{testSession: newTestSession(id)}
}

func (s *toolsSession) GetSessionTools() map[string]server.ServerTool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.tools
}

func (s *toolsSession) SetSessionTools(tools map[string]server.ServerTool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tools = tools
}

// TestServerMetrics_SessionToolHandlerErrorKeepsName covers the second
// registry handleToolCall consults: a tool that exists only on the calling
// session is verified through it, so its handler error keeps the name.
func TestServerMetrics_SessionToolHandlerErrorKeepsName(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := server.NewMCPServer("metrics-srv", "1.0", otelmcp.WithServerMetrics(meter))
	dispatchInitialized(t, s)

	session := newToolsSession("session-a")
	require.NoError(t, s.RegisterSession(t.Context(), session))
	require.NoError(t, s.AddSessionTool("session-a", mcp.Tool{Name: "session-tool"},
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return nil, errors.New("boom")
		}))

	ctx := s.WithContext(t.Context(), session)
	body := []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"session-tool","arguments":{}}}`)
	require.NotNil(t, s.HandleMessage(ctx, body))

	rm := collectMetrics(t, reader)
	toolCalls, ok := findInt64Sum(t, rm, "mcp.tool.calls")
	require.True(t, ok, "missing mcp.tool.calls")
	require.Len(t, toolCalls.DataPoints, 1)

	name, ok := attrString(toolCalls.DataPoints[0].Attributes, attrGenAIToolName)
	require.True(t, ok, "missing %s", attrGenAIToolName)
	assert.Equal(t, "session-tool", name, "a session tool's handler error must keep its name")

	outcome, ok := attrString(toolCalls.DataPoints[0].Attributes, attrOutcome)
	require.True(t, ok, "missing %s", attrOutcome)
	assert.Equal(t, "error", outcome)
}

// TestServerMetrics_UnregisteredNameWithSessionToolsIsBounded keeps the bound
// when the calling session has tools of its own: a name in neither registry is
// still client-supplied and must collapse.
func TestServerMetrics_UnregisteredNameWithSessionToolsIsBounded(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := rateLimitedServer(t, meter)
	dispatchInitialized(t, s)

	session := newToolsSession("session-a")
	require.NoError(t, s.RegisterSession(t.Context(), session))
	require.NoError(t, s.AddSessionTool("session-a", mcp.Tool{Name: "session-tool"},
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok"), nil
		}))

	ctx := s.WithContext(t.Context(), session)
	for _, name := range []string{"unknown-1", "unknown-2", "unknown-3"} {
		body := []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"` + name + `","arguments":{}}}`)
		require.NotNil(t, s.HandleMessage(ctx, body))
	}

	rm := collectMetrics(t, reader)
	toolCalls, ok := findInt64Sum(t, rm, "mcp.tool.calls")
	require.True(t, ok, "missing mcp.tool.calls")
	require.Len(t, toolCalls.DataPoints, 1,
		"names in neither registry must collapse into one series")

	name, ok := attrString(toolCalls.DataPoints[0].Attributes, attrGenAIToolName)
	require.True(t, ok, "missing %s", attrGenAIToolName)
	assert.Equal(t, "unknown", name)
	assert.EqualValues(t, 3, toolCalls.DataPoints[0].Value)
}

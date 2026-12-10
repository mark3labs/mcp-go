package otel_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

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

func TestServerMetrics_RequestIDReuseAcrossSessions(t *testing.T) {
	reader, meter := newManualMeter(t)
	s := server.NewMCPServer("metrics-srv", "1.0", otelmcp.WithServerMetrics(meter))
	s.AddTool(mcp.Tool{Name: "echo"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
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

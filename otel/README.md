# mcp-go OpenTelemetry adapter

OpenTelemetry tracing and metrics for [`mcp-go`](https://github.com/mark3labs/mcp-go),
shipped as a separate Go module so the core has zero OpenTelemetry
dependencies.

```go
import otelmcp "github.com/mark3labs/mcp-go/otel"

srv := server.NewMCPServer("svc", "1.0", otelmcp.WithServerTracing(tp.Tracer("mcp")))
cli := client.NewClient(t, otelmcp.WithClientTracing(tp.Tracer("mcp")))
```

`WithServerTracing` / `WithClientTracing` install both an adapter tracer and
the W3C `TraceContext` propagator. Use `WithServerTracingPropagator` /
`WithClientTracingPropagator` to supply a custom `propagation.TextMapPropagator`
(e.g. a composite of `TraceContext{}` and `Baggage{}`).

Spans:

| Span name      | Kind     | Where             |
| -------------- | -------- | ----------------- |
| `mcp.<method>` | Server   | dispatcher        |
| `mcp.<method>` | Client   | outgoing requests |
| `tool.<name>`  | Internal | tool handler      |

Attributes (string-valued):

| Attribute              | Where                                  |
| ---------------------- | -------------------------------------- |
| `mcp.method.name`       | `mcp.<method>` request spans            |
| `gen_ai.tool.name`      | `tools/call` requests and tool handlers |
| `mcp.session.id`        | server request spans                   |
| `mcp.protocol.version`  | server request spans                   |

These follow the OpenTelemetry MCP semantic conventions. The earlier
`mcp.method` and the server's `mcp.tool.name` are still set alongside them
and are deprecated.

Tool name attributes contain the requested name verbatim, including on
rejected calls to unknown or filtered tools. Error status descriptions can
also contain these names.

## Metrics

`WithServerMetrics` records request- and tool-level metrics. A nil meter makes
the option a no-op.

```go
import sdkmetric "go.opentelemetry.io/otel/sdk/metric"

mp := sdkmetric.NewMeterProvider(
    sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exporter)),
)
srv := server.NewMCPServer("svc", "1.0",
    otelmcp.WithServerTracing(tp.Tracer("mcp")),
    otelmcp.WithServerMetrics(mp.Meter("mcp")),
)
```

| Instrument             | Type      | Unit     |
| ---------------------- | --------- | -------- |
| `mcp.request.calls`    | counter   | `{call}` |
| `mcp.request.duration` | histogram | `s`      |
| `mcp.tool.calls`       | counter   | `{call}` |
| `mcp.tool.duration`    | histogram | `s`      |

Attributes: `mcp.method.name`, `gen_ai.tool.name` (tool instruments only),
`mcp.session.id`, `mcp.protocol.version` (resolved from the request `_meta`
first, then the session), and `outcome` (`ok` or `error`). A tool handler that
returns an error or a result with `IsError` set is recorded with
`outcome=error`. Calls to an unregistered or filtered-out tool are recorded with
`gen_ai.tool.name=unknown`, so a client cannot create unbounded series from
arbitrary names.

Request metrics come from the server hooks, so they cover every dispatched
method, including requests rejected before a handler runs. Tool metrics come
from the `OnBeforeCallTool` / `OnAfterCallTool` hooks plus the error path, so
they cover every `tools/call` request, including native task tools that call
their handler directly. A task-augmented call is recorded as `ok` when the task
is created; the task's later outcome is observable through
`notifications/tasks/status`. Register `WithServerMetrics` after any `WithHooks`
option: a later `WithHooks` replaces the hook set and stops the instruments from
recording.

See [example/](example/) for a runnable round-trip with stderr span output.

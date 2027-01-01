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

`server.WithSemConvSpanNames()` and `client.WithSemConvSpanNames()` name the
request spans as the OpenTelemetry MCP semantic conventions do:

```go
srv := server.NewMCPServer("svc", "1.0",
    otelmcp.WithServerTracing(tp.Tracer("mcp")),
    server.WithSemConvSpanNames(),
)
cli := client.NewClient(t,
    otelmcp.WithClientTracing(tp.Tracer("mcp")),
    client.WithSemConvSpanNames(),
)
```

| Default          | With the option            |
| ---------------- | -------------------------- |
| `mcp.tools/call`  | `tools/call get_weather`    |
| `mcp.prompts/get` | `prompts/get code_review`   |
| `mcp.tools/list`  | `tools/list`                |

The server adds the tool or prompt name once it has found it. A request for an
unknown or filtered one keeps just the method, `tools/call` or `prompts/get`, so
rejected names don't end up in server span names. Server samplers see the name
without the target. Client spans use the requested name as is, and the method
of an unsupported request is still used as the server span name.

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
`mcp.protocol.version` (resolved from the request `_meta` first, then the
session), and `outcome` (`ok` or `error`). A tool handler that returns an error
or a result with `IsError` set is recorded with `outcome=error`.

`mcp.session.id` is **not** recorded by default: the HTTP transport mints a
fresh UUID per session, so recording it on every instrument would keep one set
of series per session for the lifetime of the meter provider. Opt in with
`WithSessionIDAttribute()` when session turnover is bounded, and keep
per-client attribution in traces or logs otherwise.

```go
srv := server.NewMCPServer("svc", "1.0",
    otelmcp.WithServerMetrics(mp.Meter("mcp"), otelmcp.WithSessionIDAttribute()),
)
```

Two attribute values are bounded so a client cannot create unbounded series
from values it controls:

- `gen_ai.tool.name` is `unknown` when the call never reached dispatch (for
  example when `params` failed to decode), when the lookup rejected the name,
  which covers both unregistered and filtered-out tools, and when a failed call
  carries a name this server would not dispatch. That last case covers
  rejections that happen before the lookup, such as a `server.WithRateLimit`
  denial: the hooks run before the limiter admits the call, so an unverified
  client-supplied name would otherwise reach the instrument. A failed call keeps
  the tool's own name only when the name resolves to a globally registered tool
  or a tool on the calling session, and an error a registered handler returned
  keeps it even when that handler returns `server.ErrToolNotFound`. A tool
  registered only as a task tool has no exported accessor, so a failed call for
  one is recorded as `unknown`; a successful call keeps its name.
- `mcp.protocol.version` is `unknown` for a version this SDK does not know. A
  sessionless request can declare any string in `_meta`, and the dispatcher
  retains a malformed version as legacy rather than rejecting it.

Request metrics come from the server hooks, so they cover every dispatched
method, including requests rejected before a handler runs. Tool metrics come
from the `OnBeforeCallTool` / `OnAfterCallTool` hooks plus the error path, so
they cover every `tools/call` request, including native task tools that call
their handler directly. Durations are recorded only when the matching start
hook ran: a request rejected before dispatch records its counter without a
histogram observation, and the same holds for a `tools/call` rejected before
`OnBeforeCallTool`. A task-augmented call is recorded as `ok` when the task
is created; the task's later outcome is observable through
`notifications/tasks/status`. Register `WithServerMetrics` after any `WithHooks`
option: a later `WithHooks` replaces the hook set and stops the instruments from
recording.

See [example/](example/) for a runnable round-trip with stderr span output.

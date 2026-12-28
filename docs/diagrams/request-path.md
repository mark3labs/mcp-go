# The stdio hello-tool request path

Forward path for the README hello tool over stdio after initialization. Worker queues, middleware, cancellation and the JSON-RPC response path are omitted. Other transports and task-augmented tools are outside this diagram.

Verified against `a462f35b64423aff3e0a952f6c21d46cc4f6bd80` on `main` (2026-12-02).

- [README.md:35–69](https://github.com/mark3labs/mcp-go/blob/a462f35b64423aff3e0a952f6c21d46cc4f6bd80/README.md#L35-L69): The hello example registers helloHandler and starts ServeStdio.
- [server/stdio.go:616–655](https://github.com/mark3labs/mcp-go/blob/a462f35b64423aff3e0a952f6c21d46cc4f6bd80/server/stdio.go#L616-L655): Listen starts the tool-call worker pool and processes input.
- [server/stdio.go:792–805](https://github.com/mark3labs/mcp-go/blob/a462f35b64423aff3e0a952f6c21d46cc4f6bd80/server/stdio.go#L792-L805): StdioServer forwards messages to MCPServer.handleMessage.
- [server/request_handler.go:590–600](https://github.com/mark3labs/mcp-go/blob/a462f35b64423aff3e0a952f6c21d46cc4f6bd80/server/request_handler.go#L590-L600): tools/call dispatches to handleToolCall.
- [server/server.go:2252–2385](https://github.com/mark3labs/mcp-go/blob/a462f35b64423aff3e0a952f6c21d46cc4f6bd80/server/server.go#L2252-L2385): handleToolCall selects the registered tool and applies handler middleware.

## Maintenance

Readers use the checked-in SVG; no renderer is required. When the cited structure changes, edit `request-path.yaml`, render and review the SVG at the README display width. Rendering is an optional maintainer step, not part of the application build.

Renderer: iso-topology commit `395a5bb0ea94a4eb42b3bac12eaaff2e03960b5c`. With that version of `isotopo` on `PATH`, run from the repository root:

```sh
cd docs/diagrams
isotopo render --readable --projection top request-path.yaml out
cp out/topology.svg request-path.svg
```

No network assets or runtime dependency changes.

Prepared with AI assistance by the iso-topology maintainer. This is a contribution proposal, not evidence of adoption or endorsement.

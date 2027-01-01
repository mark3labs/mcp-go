package client

import (
	"context"
	"maps"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

type traceKey struct{}

// ctxMetaPropagator writes the context's trace value into _meta, as the
// OpenTelemetry propagator does with traceparent.
type ctxMetaPropagator struct{}

func (ctxMetaPropagator) InjectMeta(ctx context.Context, meta *mcp.Meta) *mcp.Meta {
	trace, ok := ctx.Value(traceKey{}).(string)
	if !ok {
		return meta
	}
	if meta == nil {
		meta = &mcp.Meta{}
	}
	if meta.AdditionalFields == nil {
		meta.AdditionalFields = map[string]any{}
	}
	meta.AdditionalFields["traceparent"] = trace
	return meta
}

func (ctxMetaPropagator) ExtractMeta(ctx context.Context, _ *mcp.Meta) context.Context {
	return ctx
}

func TestMetaPropagatorLeavesCallerMetaUnchanged(t *testing.T) {
	var (
		mu   sync.Mutex
		seen []map[string]any
	)
	record := func(meta *mcp.Meta) {
		mu.Lock()
		defer mu.Unlock()
		var fields map[string]any
		if meta != nil {
			fields = maps.Clone(meta.AdditionalFields)
		}
		seen = append(seen, fields)
	}
	s := server.NewMCPServer("s", "1")
	s.AddTool(mcp.NewTool("t"), func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		record(r.Params.Meta)
		return mcp.NewToolResultText("ok"), nil
	})
	s.AddPrompt(mcp.NewPrompt("p"), func(_ context.Context, r mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		record(r.Params.Meta)
		return &mcp.GetPromptResult{}, nil
	})
	s.AddResource(mcp.NewResource("test://r", "r"), func(_ context.Context, r mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		record(r.Params.Meta)
		return []mcp.ResourceContents{}, nil
	})

	c, err := NewInProcessClient(s)
	require.NoError(t, err)
	defer c.Close()
	WithMetaPropagator(ctxMetaPropagator{})(c)
	ctx := t.Context()
	require.NoError(t, c.Start(ctx))
	init := mcp.InitializeRequest{}
	init.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	_, err = c.Initialize(ctx, init)
	require.NoError(t, err)

	calls := map[string]func(context.Context, *mcp.Meta) error{
		"tool": func(ctx context.Context, meta *mcp.Meta) error {
			req := mcp.CallToolRequest{}
			req.Params.Name = "t"
			req.Params.Meta = meta
			_, err := c.CallTool(ctx, req)
			return err
		},
		"prompt": func(ctx context.Context, meta *mcp.Meta) error {
			req := mcp.GetPromptRequest{}
			req.Params.Name = "p"
			req.Params.Meta = meta
			_, err := c.GetPrompt(ctx, req)
			return err
		},
		"resource": func(ctx context.Context, meta *mcp.Meta) error {
			req := mcp.ReadResourceRequest{}
			req.Params.URI = "test://r"
			req.Params.Meta = meta
			_, err := c.ReadResource(ctx, req)
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			seen = nil
			meta := &mcp.Meta{ProgressToken: "tok", AdditionalFields: map[string]any{"tenant": "x"}}
			traced := context.WithValue(ctx, traceKey{}, "first")

			require.NoError(t, call(traced, meta))
			assert.Equal(t, &mcp.Meta{ProgressToken: "tok", AdditionalFields: map[string]any{"tenant": "x"}}, meta)

			require.NoError(t, call(ctx, meta))
			require.Len(t, seen, 2)
			assert.Equal(t, "first", seen[0]["traceparent"])
			assert.Equal(t, "x", seen[0]["tenant"])
			assert.NotContains(t, seen[1], "traceparent", "an untraced call sent an earlier trace")

			// Concurrent calls may share one Meta.
			var wg sync.WaitGroup
			for range 10 {
				wg.Go(func() { assert.NoError(t, call(traced, meta)) })
			}
			wg.Wait()

			empty := &mcp.Meta{}
			require.NoError(t, call(traced, empty))
			assert.Equal(t, &mcp.Meta{}, empty)
			require.NoError(t, call(traced, nil))
		})
	}
}

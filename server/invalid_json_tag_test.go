package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestToolValidation_InvalidJSONTagNames(t *testing.T) {
	//nolint:staticcheck // Exercise binding and validation of tag names that differ across JSON implementations.
	type request struct {
		Value  string `json:"bad\\name"`
		Count  int    `json:"quote\"count,string"`
		Symbol string `json:"snow☃man"`
	}
	want := request{Value: "hello", Count: 7, Symbol: "snow"}
	payload, err := json.Marshal(want)
	require.NoError(t, err)
	var arguments map[string]any
	require.NoError(t, json.Unmarshal(payload, &arguments))
	t.Logf("encoding/json produced %s", payload)

	tests := []struct {
		name    string
		options []ServerOption
	}{
		{name: "input", options: []ServerOption{WithInputSchemaValidation()}},
		{name: "output", options: []ServerOption{WithOutputSchemaValidation()}},
		{name: "input and output", options: []ServerOption{WithInputSchemaValidation(), WithOutputSchemaValidation()}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			srv := NewMCPServer("test", "1.0", test.options...)
			called := false
			tool := mcp.NewTool("echo", mcp.WithInputSchema[request](), mcp.WithOutputSchema[request]())
			srv.AddTool(tool, mcp.NewStructuredToolHandler(func(_ context.Context, _ mcp.CallToolRequest, args request) (request, error) {
				called = true
				require.Equal(t, want, args)
				return args, nil
			}))
			result := requireToolSuccess(t, callTool(t, srv, "echo", arguments))
			require.True(t, called)
			encoded, err := json.Marshal(result.StructuredContent)
			require.NoError(t, err)
			require.JSONEq(t, string(payload), string(encoded))
		})
	}
}

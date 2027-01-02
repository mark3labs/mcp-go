package server

import (
	"context"
	"fmt"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
)

func TestResourceHandlerReportsMissingResource(t *testing.T) {
	const uri = "test://notes/7"
	notFound := fmt.Errorf("no note 7: %w", ErrResourceNotFound)

	tests := []struct {
		name       string
		err        error
		legacyCode int
		modernCode int
		message    string
		data       any
	}{
		{
			name:       "not found",
			err:        notFound,
			legacyCode: mcp.RESOURCE_NOT_FOUND,
			modernCode: mcp.INVALID_PARAMS,
			message:    "no note 7: resource not found",
			data:       map[string]any{"uri": uri},
		},
		{
			// The handler chose how to report it.
			name:       "marked error",
			err:        fmt.Errorf("%w: %w", notFound, NewHandlerError(testHandlerJSONRPCError{})),
			legacyCode: mcp.INVALID_PARAMS,
			modernCode: mcp.INVALID_PARAMS,
			message:    "invalid customer ID",
			data:       map[string]any{"field": "customer_id"},
		},
		{
			// What another server reports is not about this server's resource.
			name:       "error of an upstream server",
			err:        fmt.Errorf("upstream: %w", mcp.ErrResourceNotFound),
			legacyCode: mcp.INTERNAL_ERROR,
			modernCode: mcp.INTERNAL_ERROR,
			message:    "upstream: resource not found",
		},
	}
	for _, tt := range tests {
		handler := func(context.Context, mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			return nil, tt.err
		}
		direct := NewMCPServer("test-server", "1.0.0")
		direct.AddResource(mcp.NewResource(uri, "note 7"), handler)
		template := NewMCPServer("test-server", "1.0.0")
		template.AddResourceTemplate(mcp.NewResourceTemplate("test://notes/{id}", "notes"), handler)

		for kind, srv := range map[string]*MCPServer{"resource": direct, "template": template} {
			t.Run(tt.name+"/"+kind, func(t *testing.T) {
				legacy := handleForError(t, srv, `{"jsonrpc":"2.0","id":7,"method":"resources/read","params":{"uri":"`+uri+`"}}`)
				assert.Equal(t, mcp.NewJSONRPCErrorDetails(tt.legacyCode, tt.message, tt.data), legacy.Error)

				modern := handleForError(t, srv, `{"jsonrpc":"2.0","id":7,"method":"resources/read","params":{
					"uri":"`+uri+`",
					"_meta":{
						"io.modelcontextprotocol/protocolVersion":"2026-07-28",
						"io.modelcontextprotocol/clientCapabilities":{}
					}
				}}`)
				assert.Equal(t, mcp.NewJSONRPCErrorDetails(tt.modernCode, tt.message, tt.data), modern.Error)
			})
		}
	}
}

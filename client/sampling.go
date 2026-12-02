package client

import (
	"context"
	"encoding/json"

	"github.com/mark3labs/mcp-go/mcp"
)

// SamplingHandler defines the interface for handling sampling requests from servers.
// Clients can implement this interface to provide LLM sampling capabilities to servers.
type SamplingHandler interface {
	// CreateMessage handles a sampling request from the server and returns the generated message.
	// The implementation should:
	// 1. Validate the request parameters
	// 2. Optionally prompt the user for approval (human-in-the-loop)
	// 3. Select an appropriate model based on preferences
	// 4. Generate the response using the selected model
	// 5. Return the result with model information and stop reason
	CreateMessage(ctx context.Context, request mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error)
}

// Keep the wire representation alongside the decoded data that sampling handlers use.
func preserveSamplingResultJSON(content any, raw json.RawMessage) (any, error) {
	switch blocks := content.(type) {
	case mcp.ToolResultContent:
		if blocks.StructuredContent != nil {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				return nil, err
			}
			blocks.RawStructuredContent = fields["structuredContent"]
		}
		return blocks, nil
	case []mcp.Content:
		var fields []map[string]json.RawMessage
		for i, block := range blocks {
			result, ok := block.(mcp.ToolResultContent)
			if !ok || result.StructuredContent == nil {
				continue
			}
			if fields == nil {
				if err := json.Unmarshal(raw, &fields); err != nil {
					return nil, err
				}
			}
			result.RawStructuredContent = fields[i]["structuredContent"]
			blocks[i] = result
		}
	}
	return content, nil
}

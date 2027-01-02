package transport

import (
	"encoding/json"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
)

// NewJSONRPCErrorResponse creates a new JSONRPCResponse with an error.
func NewJSONRPCErrorResponse(id mcp.RequestId, code int, message string, data any) *JSONRPCResponse {
	details := mcp.NewJSONRPCErrorDetails(code, message, data)
	return &JSONRPCResponse{
		JSONRPC: mcp.JSONRPC_VERSION,
		ID:      id,
		Error:   &details,
	}
}

// NewJSONRPCResultResponse creates a new JSONRPCResponse with a result.
func NewJSONRPCResultResponse(id mcp.RequestId, result json.RawMessage) *JSONRPCResponse {
	return &JSONRPCResponse{
		JSONRPC: mcp.JSONRPC_VERSION,
		ID:      id,
		Result:  result,
	}
}

// undecodableResponse returns an error response that ends the request data
// answers, for a message whose error member failed to decode with cause. The
// message of the error includes that member as the server sent it. It returns
// nil when data has no error member or no usable id.
func undecodableResponse(data []byte, cause error) *JSONRPCResponse {
	var message struct {
		ID    mcp.RequestId   `json:"id"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(data, &message); err != nil || message.ID.IsNil() || message.Error == nil {
		return nil
	}
	return NewJSONRPCErrorResponse(
		message.ID,
		mcp.INTERNAL_ERROR,
		fmt.Sprintf("failed to decode response error %s: %v", message.Error, cause),
		nil,
	)
}

package server

import (
	"context"
	"errors"

	"github.com/mark3labs/mcp-go/mcp"
)

// resourceNotFoundCode returns the JSON-RPC error code to report when a
// resource cannot be found.
//
// Protocol version 2026-07-28 aligns this condition with JSON-RPC by using
// InvalidParams; earlier revisions used the MCP-specific -32002. The code is
// chosen per request so that clients of either era see what their revision
// specifies.
func resourceNotFoundCode(ctx context.Context) int {
	if mcp.IsModernProtocol(RequestProtocolVersion(ctx)) {
		return mcp.INVALID_PARAMS
	}
	return mcp.RESOURCE_NOT_FOUND
}

// resourceNotFoundData returns the data member of a resource-not-found error,
// which names the requested URI.
//
// Protocol version 2026-07-28 shares the code of this error with every other
// invalid parameter, so clients need the URI to recognize it.
func resourceNotFoundData(uri string) any {
	return map[string]any{"uri": uri}
}

// resourceHandlerError reports an error returned by a resource handler.
//
// A handler can find that there is no resource at the requested URI, above all
// the handler of a template. It says so with ErrResourceNotFound, and the
// client gets the same error as for a URI without a handler.
func resourceHandlerError(ctx context.Context, id any, uri string, err error) *requestError {
	var exposed *exposedHandlerError
	if errors.As(err, &exposed) || !errors.Is(err, ErrResourceNotFound) {
		return handlerError(ctx, id, err)
	}
	return &requestError{
		id:   id,
		code: resourceNotFoundCode(ctx),
		err:  err,
		data: resourceNotFoundData(uri),
	}
}

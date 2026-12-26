package server

import (
	"context"
	"net/http"
)

type contextKey int

const (
	// This const is used as key for context value lookup
	requestHeader contextKey = iota
)

// WithoutRequestHeaders returns a context that carries no HTTP request headers, for a request that
// reaches a server without an HTTP request of its own.
func WithoutRequestHeaders(ctx context.Context) context.Context {
	if ctx.Value(requestHeader) == nil {
		return ctx
	}
	return context.WithValue(ctx, requestHeader, http.Header(nil))
}

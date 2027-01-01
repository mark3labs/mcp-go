package server

import (
	"context"

	"github.com/mark3labs/mcp-go/mcp"
)

type inflightRequestKey struct {
	sessionID string
	// scope is set for a session that has no ID but serves a single HTTP
	// request: its request IDs belong to it alone.
	scope     string
	requestID string
}

// requestScopedSession is a session without an ID that lives for one HTTP
// request: a POST to a stateless Streamable HTTP server, or any 2026-07-28
// request. A notifications/cancelled arrives on another POST, so it cannot
// name one of this session's requests, and it must not reach another
// client's request that happens to use the same ID.
type requestScopedSession interface {
	inflightScope() string
}

func inflightKey(ctx context.Context, requestID any) inflightRequestKey {
	key := inflightRequestKey{
		sessionID: getSessionID(ctx),
		requestID: mcp.NewRequestId(requestID).String(),
	}
	if session, ok := ClientSessionFromContext(ctx).(requestScopedSession); ok {
		key.scope = session.inflightScope()
	}
	return key
}

// unscoped reports whether the key belongs to a caller without a session ID
// or a request scope.
func (k inflightRequestKey) unscoped() bool {
	return k.sessionID == "" && k.scope == ""
}

// startRequest reserves the ID for the session. A nil finish means the ID is
// already in use. The caller that starts a request must call finish when it exits.
func (s *MCPServer) startRequest(ctx context.Context, key inflightRequestKey) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	if !key.unscoped() {
		if _, loaded := s.inflightCancels.LoadOrStore(key, cancel); loaded {
			cancel()
			return nil, nil
		}
	} else {
		// Preserve the existing behavior for callers without a session ID.
		s.inflightCancels.Store(key, cancel)
	}
	return ctx, func() {
		s.inflightCancels.Delete(key)
		cancel()
	}
}

func (s *MCPServer) cancelRequest(ctx context.Context, id any) {
	key := inflightKey(ctx, id)
	var value any
	if key.unscoped() {
		// Preserve the existing behavior for callers without a session ID.
		value, _ = s.inflightCancels.LoadAndDelete(key)
	} else {
		// Keep the ID reserved until the handler finishes.
		value, _ = s.inflightCancels.Load(key)
	}
	if cancel, ok := value.(context.CancelFunc); ok {
		cancel()
	}
}

func duplicateRequestIDError() mcp.JSONRPCMessage {
	// A response with the duplicate ID could be matched to the original call.
	return createErrorResponse(nil, mcp.INVALID_REQUEST, "Request ID is already in use")
}

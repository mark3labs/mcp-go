package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/tracing"
)

// Client implements the MCP client.
type Client struct {
	transport transport.Interface

	initialized   atomic.Bool
	notifications []func(mcp.JSONRPCNotification)
	notifyMu      sync.RWMutex

	// incomingRequests tracks the server-initiated requests being handled,
	// keyed by their request ID, so a notifications/cancelled from the
	// server can end the handler's context early.
	incomingMu       sync.Mutex
	incomingRequests map[string]context.CancelFunc
	// earlyCancels remembers a notifications/cancelled that arrived before
	// its request was registered: the transports start request handlers in
	// goroutines, so the notification can beat the registration. Also under
	// incomingMu; earlyCancelOrder lists its keys oldest first, so a full
	// buffer evicts the oldest entry instead of dropping the newest.
	earlyCancels       map[string]bool
	earlyCancelOrder   []string
	requestIDGenerator RequestIDGenerator
	clientCapabilities mcp.ClientCapabilities
	serverCapabilities mcp.ServerCapabilities
	protocolVersion    string
	samplingHandler    SamplingHandler
	rootsHandler       RootsHandler
	elicitationHandler ElicitationHandler
	invalidToolHandler InvalidToolHandler
	tracer             tracing.Tracer
	semConvSpanNames   bool
	propagator         tracing.Propagator
	metaPropagator     tracing.MetaPropagator

	// clientInfo identifies this client. Protocol version 2026-07-28 asks
	// clients to repeat it in the _meta of every request.
	clientInfo mcp.Implementation

	// preferredVersion pins the protocol version to negotiate. Empty means
	// "prefer the newest this SDK implements".
	preferredVersion string

	// legacyOnly disables the server/discover probe, keeping the client on the
	// initialize handshake.
	legacyOnly bool

	// logLevel is the per-request log level sent in _meta, replacing the
	// logging/setLevel RPC removed in 2026-07-28. It is guarded by logLevelMu
	// because SetLevel may be called while other goroutines send requests.
	logLevel   mcp.LoggingLevel
	logLevelMu sync.RWMutex

	// knownTools caches tool definitions so that tools/call requests can
	// mirror x-mcp-header annotated parameters into HTTP headers (SEP-2243).
	knownTools map[string]mcp.Tool
	toolsMu    sync.RWMutex

	// maxInputRoundTrips bounds the multi round-trip retry loop.
	maxInputRoundTrips int

	// manualInputRoundTrips leaves input-required results to the caller.
	manualInputRoundTrips bool

	// discoverTimeout bounds the server/discover probe sent during Initialize.
	discoverTimeout time.Duration

	// subscriptions tracks the subscriptions/listen filter and stream.
	subscriptions subscriptionState
}

// ClientOption configures a Client during construction.
type ClientOption func(*Client)

// WithClientCapabilities sets the client capabilities for the client.
func WithClientCapabilities(capabilities mcp.ClientCapabilities) ClientOption {
	return func(c *Client) {
		c.clientCapabilities = capabilities
	}
}

// WithSamplingHandler sets the sampling handler for the client.
// When set, the client will declare sampling capability during initialization.
func WithSamplingHandler(handler SamplingHandler) ClientOption {
	return func(c *Client) {
		c.samplingHandler = handler
	}
}

// WithRootsHandler sets the roots handler for the client.
// WithRootsHandler returns a ClientOption that sets the client's RootsHandler.
// When provided, the client will declare the roots capability (ListChanged) during initialization.
func WithRootsHandler(handler RootsHandler) ClientOption {
	return func(c *Client) {
		c.rootsHandler = handler
	}
}

// WithElicitationHandler sets the elicitation handler for the client.
// When set, the client will declare elicitation capability during initialization.
func WithElicitationHandler(handler ElicitationHandler) ClientOption {
	return func(c *Client) {
		c.elicitationHandler = handler
	}
}

// WithSession assumes a MCP Session has already been initialized
func WithSession() ClientOption {
	return func(c *Client) {
		c.initialized.Store(true)
	}
}

// WithProtocolVersion pins the protocol version the client negotiates.
//
// By default the client prefers the newest version this SDK implements and
// negotiates down when the server asks it to. Pinning a version earlier than
// 2026-07-28 keeps the client on the initialize handshake.
func WithProtocolVersion(version string) ClientOption {
	return func(c *Client) {
		c.preferredVersion = version
		if version != "" && !mcp.IsModernProtocol(version) {
			c.legacyOnly = true
		}
	}
}

// WithLegacyProtocolOnly keeps the client on the initialize handshake,
// skipping the server/discover probe.
//
// Deprecated: the initialize handshake was removed in protocol version
// 2026-07-28. This option exists for deployments that depend on protocol-level
// session state and will be removed once the deprecation window closes.
func WithLegacyProtocolOnly() ClientOption {
	return func(c *Client) {
		c.legacyOnly = true
	}
}

// WithMaxInputRoundTrips bounds how many times the client will fulfil a
// server's input requests and retry the original call before giving up.
//
// The default is 10. It has no effect when [WithManualInputRoundTrips] is set.
// See the multi round-trip request pattern (SEP-2322).
func WithMaxInputRoundTrips(limit int) ClientOption {
	return func(c *Client) {
		c.maxInputRoundTrips = limit
	}
}

// WithManualInputRoundTrips makes CallTool, GetPrompt, and ReadResource send
// one request and return a multi round-trip result that needs input (SEP-2322)
// unchanged, without calling a handler. The caller retries with InputResponses
// and RequestState in the request params. Declare what the caller's user can
// answer with [WithClientCapabilities], since capabilities come from handlers.
// Server-initiated requests on earlier protocol versions still need handlers.
func WithManualInputRoundTrips() ClientOption {
	return func(c *Client) {
		c.manualInputRoundTrips = true
	}
}

// WithDiscoverTimeout bounds how long Initialize waits for a server/discover
// reply before concluding that the server predates protocol version 2026-07-28
// and falling back to the initialize handshake.
//
// The default is five seconds. A negative value disables the bound.
func WithDiscoverTimeout(timeout time.Duration) ClientOption {
	return func(c *Client) {
		c.discoverTimeout = timeout
	}
}

// RequestIDGenerator produces the JSON-RPC ID for an outgoing request.
//
// It must be safe for concurrent calls and return IDs that are unique among
// outstanding requests to the same server. A multi round-trip retry must also
// use an ID different from the request it retries, even if another client or
// process resumes it. Scope the generator across processes or restarts if
// requests can be resumed across those boundaries.
type RequestIDGenerator func() string

// WithRequestIDGenerator sets the generator used for outgoing JSON-RPC
// request IDs. By default, clients share a monotonically increasing integer
// sequence, which keeps IDs distinct across client instances in one process.
// To resume a request across processes or restarts, supply a custom generator
// that meets the RequestIDGenerator contract across that scope.
// A nil generator is ignored.
func WithRequestIDGenerator(generator RequestIDGenerator) ClientOption {
	return func(c *Client) {
		if generator != nil {
			c.requestIDGenerator = generator
		}
	}
}

// defaultRequestIDCounter keeps default request IDs distinct across client
// instances, so a retry made by a new client does not reuse the ID of the
// request it retries.
var defaultRequestIDCounter atomic.Int64

// nextRequestID returns the ID for an outgoing request.
func (c *Client) nextRequestID() any {
	if c.requestIDGenerator != nil {
		return c.requestIDGenerator()
	}
	return defaultRequestIDCounter.Add(1)
}

// NewClient creates a new MCP client with the given transport.
// Usage:
//
//	stdio := transport.NewStdio("./mcp_server", nil, "xxx")
//	client, err := NewClient(stdio)
//	if err != nil {
//	    log.Fatalf("Failed to create client: %v", err)
//	}
func NewClient(transport transport.Interface, options ...ClientOption) *Client {
	client := &Client{
		transport:  transport,
		tracer:     tracing.NoopTracer(),
		propagator: tracing.NoopPropagator(),
	}

	for _, opt := range options {
		opt(client)
	}

	return client
}

// Start initiates the connection to the server.
// Must be called before using the client.
func (c *Client) Start(ctx context.Context) error {
	if c.transport == nil {
		return fmt.Errorf("transport is nil")
	}

	// Start is idempotent - transports handle being called multiple times
	err := c.transport.Start(ctx)
	if err != nil {
		return err
	}

	c.transport.SetNotificationHandler(func(notification mcp.JSONRPCNotification) {
		c.cancelIncomingRequest(notification)
		c.notifyMu.RLock()
		handlers := slices.Clone(c.notifications)
		c.notifyMu.RUnlock()
		for _, handler := range handlers {
			handler(notification)
		}
	})

	// Set up request handler for bidirectional communication (e.g., sampling)
	if bidirectional, ok := c.transport.(transport.BidirectionalInterface); ok {
		bidirectional.SetRequestHandler(c.handleIncomingRequest)
	}

	return nil
}

// Close shuts down the client and closes the transport.
func (c *Client) Close() error {
	return c.transport.Close()
}

// OnNotification registers a handler function to be called when notifications are received.
// Multiple handlers can be registered and will be called in the order they were added.
// Handlers registered during dispatch receive subsequent notifications.
func (c *Client) OnNotification(
	handler func(notification mcp.JSONRPCNotification),
) {
	c.notifyMu.Lock()
	defer c.notifyMu.Unlock()
	c.notifications = append(c.notifications, handler)
}

// OnConnectionLost registers a handler function to be called when the connection is lost.
// This is useful for handling HTTP2 idle timeout disconnections that should not be treated as errors.
func (c *Client) OnConnectionLost(handler func(error)) {
	type connectionLostSetter interface {
		SetConnectionLostHandler(func(error))
	}
	if setter, ok := c.transport.(connectionLostSetter); ok {
		setter.SetConnectionLostHandler(handler)
	}
}

// sendRequest sends a JSON-RPC request to the server and waits for a response.
// Returns the raw JSON response message or an error if the request fails.
func (c *Client) sendRequest(
	ctx context.Context,
	method string,
	params any,
	header http.Header,
) (*json.RawMessage, error) {
	if !c.initialized.Load() && method != "initialize" && method != string(mcp.MethodServerDiscover) {
		return nil, fmt.Errorf("client not initialized")
	}

	var target string
	switch p := params.(type) {
	case mcp.CallToolParams:
		target = p.Name
	case mcp.GetPromptParams:
		target = p.Name
	}

	// Protocol version 2026-07-28 carries the protocol version, client
	// identity, and client capabilities in the _meta of every request, and
	// mirrors the method and name into HTTP headers (SEP-2575, SEP-2243).
	// Both are no-ops on legacy connections.
	params = c.applyRequestMeta(ctx, params)
	header = c.applyStandardHeaders(header, method, params)

	id := c.nextRequestID()

	ctx, header, span := c.startSendSpan(ctx, method, header, target)

	request := transport.JSONRPCRequest{
		JSONRPC: mcp.JSONRPC_VERSION,
		ID:      mcp.NewRequestId(id),
		Method:  method,
		Params:  params,
		Header:  header,
	}

	// A request whose context has already ended isn't sent, so there is
	// nothing to cancel.
	if err := ctx.Err(); err != nil {
		err = transport.NewError(err)
		endSendSpan(span, err)
		return nil, err
	}

	response, err := c.transport.SendRequest(ctx, request)
	if err != nil {
		if ctx.Err() != nil {
			c.cancelRequest(ctx, request)
		}
		err = transport.NewError(err)
		endSendSpan(span, err)
		return nil, err
	}

	if response.Error != nil {
		err := response.Error.AsError()
		endSendSpan(span, err)
		return nil, err
	}

	endSendSpan(span, nil)
	return &response.Result, nil
}

// cancelRequest tells the server to stop working on a request whose context
// ended before the response arrived, with a notifications/cancelled that
// references it. Over stdio that is the only way to cancel a request, and
// protocol version 2026-07-28 requires it there.
//
// Over HTTP nothing is sent: on protocol version 2026-07-28 the transport
// ending the request's stream is the cancellation, and earlier versions keep
// the behaviour they had. The handshake is left alone, since initialize must
// not be cancelled and nothing else is sent before it completes, and so are
// task-augmented requests, which are cancelled with tasks/cancel instead.
func (c *Client) cancelRequest(ctx context.Context, request transport.JSONRPCRequest) {
	if !c.initialized.Load() ||
		request.Method == string(mcp.MethodInitialize) ||
		request.Method == string(mcp.MethodServerDiscover) ||
		isTaskAugmented(request.Params) {
		return
	}
	if _, ok := c.transport.(transport.HTTPConnection); ok {
		return
	}
	notification := mcp.JSONRPCNotification{
		JSONRPC: mcp.JSONRPC_VERSION,
		Notification: mcp.Notification{
			Method: string(mcp.MethodNotificationCancelled),
			Params: mcp.NotificationParams{
				AdditionalFields: map[string]any{"requestId": request.ID, "reason": ctx.Err().Error()},
			},
		},
	}
	// The request's context has ended, so send with one of our own, and off
	// the caller's path: the caller already has its error, and a peer that
	// doesn't read must not hold it up. The notification is best effort.
	ctx = context.WithoutCancel(ctx)
	go func() {
		ctx, cancel := context.WithTimeout(ctx, cancelNotificationTimeout)
		defer cancel()
		_ = c.transport.SendNotification(ctx, notification)
	}()
}

// isTaskAugmented reports whether params ask for the request to run as a
// task.
func isTaskAugmented(params any) bool {
	encoded, err := json.Marshal(params)
	if err != nil {
		return false
	}
	var fields struct {
		Task json.RawMessage `json:"task"`
	}
	if err := json.Unmarshal(encoded, &fields); err != nil {
		return false
	}
	return len(fields.Task) > 0 && string(fields.Task) != "null"
}

// cancelNotificationTimeout bounds how long cancelRequest waits to send a
// notifications/cancelled.
const cancelNotificationTimeout = 5 * time.Second

func outboundHeader(header http.Header, requestMethod string) http.Header {
	// A typed request with Method set was decoded from an inbound JSON-RPC
	// message. Its Header contains received HTTP metadata, not opt-in outbound
	// headers for a new client call.
	if requestMethod != "" {
		return nil
	}
	return header
}

// Initialize establishes the connection with the server.
//
// It must be called after Start, and before any request methods.
//
// Protocol version 2026-07-28 removed the initialize handshake (SEP-2575), so
// this method first probes the server with server/discover. When the probe
// succeeds the connection is stateless and every subsequent request carries
// its own protocol metadata; the returned InitializeResult is rendered from
// the discovery response so that callers observe the same value in both eras.
// Explicit request headers apply to each discovery attempt and to the legacy
// initialize request.
//
// When the probe fails without identifying a modern server, the server is
// taken to be legacy, and the classic initialize handshake is performed instead.
// A successful discovery or an UnsupportedProtocolVersionError with a supported
// list identifies a modern server; negotiation failures are returned to the
// caller rather than falling back to the legacy handshake.
func (c *Client) Initialize(
	ctx context.Context,
	request mcp.InitializeRequest,
) (*mcp.InitializeResult, error) {
	c.clientInfo = request.Params.ClientInfo
	c.clientCapabilities = mergeClientCapabilities(c.clientCapabilities, request.Params.Capabilities)

	preferred := request.Params.ProtocolVersion
	if preferred == "" {
		preferred = c.preferredVersion
	}

	// Try the stateless protocol core first, unless the caller pinned an
	// earlier revision or configured the transport in a way that rules it out.
	if !c.legacyOnly && !c.transportRequiresLegacyProtocol() &&
		(preferred == "" || mcp.IsModernProtocol(preferred)) {
		discovered, modern, err := c.negotiateModern(ctx, preferred, outboundHeader(request.Header, request.Method))
		if err == nil {
			c.serverCapabilities = discovered.Capabilities
			c.applyNegotiatedVersion(c.protocolVersion)
			c.initialized.Store(true)
			return initializeResultFromDiscover(c.protocolVersion, discovered), nil
		}
		if modern {
			return nil, err
		}
	}

	return c.initializeLegacy(ctx, request, preferred)
}

// initializeLegacy performs the initialize/initialized handshake used by
// protocol versions up to and including 2025-11-25.
func (c *Client) initializeLegacy(
	ctx context.Context,
	request mcp.InitializeRequest,
	preferred string,
) (*mcp.InitializeResult, error) {
	capabilities := c.effectiveCapabilities()

	// Ensure we send a params object with all required fields
	params := struct {
		ProtocolVersion string                 `json:"protocolVersion"`
		ClientInfo      mcp.Implementation     `json:"clientInfo"`
		Capabilities    mcp.ClientCapabilities `json:"capabilities"`
	}{
		ProtocolVersion: preferred,
		ClientInfo:      request.Params.ClientInfo,
		Capabilities:    capabilities,
	}

	// The handshake cannot negotiate 2026-07-28 or later, so ask for the
	// newest revision that still uses it.
	if params.ProtocolVersion == "" || mcp.IsModernProtocol(params.ProtocolVersion) {
		params.ProtocolVersion = mcp.LATEST_LEGACY_PROTOCOL_VERSION
	}

	response, err := c.sendRequest(ctx, "initialize", params, outboundHeader(request.Header, request.Method))
	if err != nil {
		return nil, err
	}

	var result mcp.InitializeResult
	if err := json.Unmarshal(*response, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	// Validate protocol version
	if !mcp.IsValidProtocolVersion(result.ProtocolVersion) {
		return nil, mcp.UnsupportedProtocolVersionError{Version: result.ProtocolVersion}
	}

	// Store serverCapabilities and protocol version
	c.serverCapabilities = result.Capabilities
	c.applyNegotiatedVersion(result.ProtocolVersion)

	// Send initialized notification
	notification := mcp.JSONRPCNotification{
		JSONRPC: mcp.JSONRPC_VERSION,
		Notification: mcp.Notification{
			Method: string(mcp.MethodNotificationInitialized),
		},
	}

	err = c.transport.SendNotification(ctx, notification)
	if err != nil {
		return nil, fmt.Errorf(
			"failed to send initialized notification: %w",
			err,
		)
	}

	c.initialized.Store(true)
	return &result, nil
}

// applyNegotiatedVersion records the protocol version in effect and propagates
// it to HTTP transports, which mirror it in the Mcp-Protocol-Version header.
func (c *Client) applyNegotiatedVersion(version string) {
	c.protocolVersion = version
	if httpConn, ok := c.transport.(transport.HTTPConnection); ok {
		httpConn.SetProtocolVersion(version)
	}
}

// mergeClientCapabilities overlays the capabilities declared on a request onto
// those configured at construction.
func mergeClientCapabilities(base, overlay mcp.ClientCapabilities) mcp.ClientCapabilities {
	if overlay.Extensions != nil {
		base.Extensions = overlay.Extensions
	}
	if overlay.Experimental != nil {
		base.Experimental = overlay.Experimental
	}
	if overlay.Roots != nil {
		base.Roots = overlay.Roots
	}
	if overlay.Sampling != nil {
		base.Sampling = overlay.Sampling
	}
	if overlay.Elicitation != nil {
		base.Elicitation = overlay.Elicitation
	}
	if overlay.Tasks != nil {
		base.Tasks = overlay.Tasks
	}
	return base
}

// Ping sends a ping request to verify the server is responsive.
//
// Deprecated: the ping RPC was removed in protocol version 2026-07-28
// (SEP-2575); liveness is a transport concern there. On a modern connection
// this method succeeds without sending anything.
func (c *Client) Ping(ctx context.Context) error {
	if c.isModern() {
		return nil
	}
	_, err := c.sendRequest(ctx, string(mcp.MethodPing), nil, nil)
	return err
}

// ListResourcesByPage manually list resources by page.
func (c *Client) ListResourcesByPage(
	ctx context.Context,
	request mcp.ListResourcesRequest,
) (*mcp.ListResourcesResult, error) {
	result, err := listByPage[mcp.ListResourcesResult](ctx, c, request.PaginatedRequest, request.Header, string(mcp.MethodResourcesList))
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ErrRepeatedListCursor is returned when a paginated list repeats a cursor
// that was already requested. Following it would request the same page again.
var ErrRepeatedListCursor = errors.New("list cursor did not advance")

// noteListCursor records next before it is requested. A cursor already in
// seen means the server did not advance.
func noteListCursor(seen map[mcp.Cursor]struct{}, next mcp.Cursor) error {
	if _, dup := seen[next]; dup {
		return fmt.Errorf("%w: %q", ErrRepeatedListCursor, next)
	}
	seen[next] = struct{}{}
	return nil
}

// startCursors returns the seen-cursor set for a list that begins at first.
// An empty first cursor is not sent, so it does not count as requested.
func startCursors(first mcp.Cursor) map[mcp.Cursor]struct{} {
	seen := map[mcp.Cursor]struct{}{}
	if first != "" {
		seen[first] = struct{}{}
	}
	return seen
}

// listTTLWindow records when a page with a positive TTL was received. Storing
// the receipt time and TTL instead of adding them into a time.Time deadline
// keeps large millisecond TTLs from overflowing time.Duration.
type listTTLWindow struct {
	receivedAt time.Time
	ttlMs      int64
}

// listCacheHintMerger combines the caching hints from multiple list pages.
// An explicit zero TTL takes precedence over an omitted TTL, which takes
// precedence over the shortest positive lifetime. Positive lifetimes are
// evaluated at result time so time spent fetching later pages is accounted
// for when the aggregate result is returned.
type listCacheHintMerger struct {
	scope      mcp.CacheScope
	sawZero    bool
	sawOmitted bool
	positive   []listTTLWindow
}

func newListCacheHintMerger(page *mcp.PaginatedResult, receivedAt time.Time) *listCacheHintMerger {
	scope := page.CacheScope
	if scope == "" {
		scope = mcp.CacheScopePrivate
	}
	merger := &listCacheHintMerger{scope: scope}
	merger.add(page, receivedAt)
	return merger
}

func (m *listCacheHintMerger) add(page *mcp.PaginatedResult, receivedAt time.Time) {
	if page.CacheScope != m.scope {
		m.scope = mcp.CacheScopePrivate
	}
	if page.TTLMs == nil {
		m.sawOmitted = true
		return
	}
	if *page.TTLMs <= 0 {
		m.sawZero = true
		return
	}
	m.positive = append(m.positive, listTTLWindow{receivedAt: receivedAt, ttlMs: *page.TTLMs})
}

func (m *listCacheHintMerger) apply(result *mcp.PaginatedResult, now time.Time) {
	result.CacheScope = m.scope
	switch {
	case m.sawZero:
		ttl := int64(0)
		result.TTLMs = &ttl
	case m.sawOmitted || len(m.positive) == 0:
		result.TTLMs = nil
	default:
		var minRemaining int64
		for i, window := range m.positive {
			elapsed := max(now.Sub(window.receivedAt), 0)
			elapsedMs := int64(elapsed / time.Millisecond)
			var remaining int64
			if elapsedMs >= window.ttlMs {
				remaining = 0
			} else {
				remaining = window.ttlMs - elapsedMs
			}
			if i == 0 || remaining < minRemaining {
				minRemaining = remaining
			}
		}
		result.TTLMs = &minRemaining
	}
}

// ListResources lists all resources by following paginated responses.
func (c *Client) ListResources(
	ctx context.Context,
	request mcp.ListResourcesRequest,
) (*mcp.ListResourcesResult, error) {
	seen := startCursors(request.Params.Cursor)
	result, next, err := listPage[mcp.ListResourcesResult](ctx, c, request.PaginatedRequest, nil, request.Header, string(mcp.MethodResourcesList))
	if err != nil {
		return nil, err
	}
	if next == nil {
		return result, nil
	}
	hints := newListCacheHintMerger(&result.PaginatedResult, time.Now())
	for next != nil {
		if err := noteListCursor(seen, *next); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
			newPageRes, newNext, err := listPage[mcp.ListResourcesResult](ctx, c, request.PaginatedRequest, next, request.Header, string(mcp.MethodResourcesList))
			if err != nil {
				return nil, err
			}
			hints.add(&newPageRes.PaginatedResult, time.Now())
			result.Resources = append(result.Resources, newPageRes.Resources...)
			result.NextCursor = newPageRes.NextCursor
			next = newNext
		}
	}
	hints.apply(&result.PaginatedResult, time.Now())
	return result, nil
}

// ListResourceTemplatesByPage manually lists resource templates by page.
func (c *Client) ListResourceTemplatesByPage(
	ctx context.Context,
	request mcp.ListResourceTemplatesRequest,
) (*mcp.ListResourceTemplatesResult, error) {
	result, err := listByPage[mcp.ListResourceTemplatesResult](ctx, c, request.PaginatedRequest, request.Header, string(mcp.MethodResourcesTemplatesList))
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ListResourceTemplates lists all resource templates by following paginated responses.
func (c *Client) ListResourceTemplates(
	ctx context.Context,
	request mcp.ListResourceTemplatesRequest,
) (*mcp.ListResourceTemplatesResult, error) {
	seen := startCursors(request.Params.Cursor)
	result, next, err := listPage[mcp.ListResourceTemplatesResult](ctx, c, request.PaginatedRequest, nil, request.Header, string(mcp.MethodResourcesTemplatesList))
	if err != nil {
		return nil, err
	}
	if next == nil {
		return result, nil
	}
	hints := newListCacheHintMerger(&result.PaginatedResult, time.Now())
	for next != nil {
		if err := noteListCursor(seen, *next); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
			newPageRes, newNext, err := listPage[mcp.ListResourceTemplatesResult](ctx, c, request.PaginatedRequest, next, request.Header, string(mcp.MethodResourcesTemplatesList))
			if err != nil {
				return nil, err
			}
			hints.add(&newPageRes.PaginatedResult, time.Now())
			result.ResourceTemplates = append(result.ResourceTemplates, newPageRes.ResourceTemplates...)
			result.NextCursor = newPageRes.NextCursor
			next = newNext
		}
	}
	hints.apply(&result.PaginatedResult, time.Now())
	return result, nil
}

// ReadResource reads the contents of a resource from the server.
func (c *Client) ReadResource(
	ctx context.Context,
	request mcp.ReadResourceRequest,
) (*mcp.ReadResourceResult, error) {
	request.Params.Meta = c.injectMeta(ctx, request.Params.Meta)
	header := outboundHeader(request.Header, request.Method)
	return multiRoundTrip(ctx, c, request.Params.MultiRoundTripParams,
		func(ctx context.Context, roundTrip mcp.MultiRoundTripParams) (*mcp.ReadResourceResult, error) {
			return c.readResourceOnce(ctx, request, roundTrip, header)
		},
		readResourceNeedsInput,
	)
}

// ListPromptsByPage manually lists prompts by page.
func (c *Client) ListPromptsByPage(
	ctx context.Context,
	request mcp.ListPromptsRequest,
) (*mcp.ListPromptsResult, error) {
	result, err := listByPage[mcp.ListPromptsResult](ctx, c, request.PaginatedRequest, request.Header, string(mcp.MethodPromptsList))
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ListPrompts lists all prompts by following paginated responses.
func (c *Client) ListPrompts(
	ctx context.Context,
	request mcp.ListPromptsRequest,
) (*mcp.ListPromptsResult, error) {
	seen := startCursors(request.Params.Cursor)
	result, next, err := listPage[mcp.ListPromptsResult](ctx, c, request.PaginatedRequest, nil, request.Header, string(mcp.MethodPromptsList))
	if err != nil {
		return nil, err
	}
	if next == nil {
		return result, nil
	}
	hints := newListCacheHintMerger(&result.PaginatedResult, time.Now())
	for next != nil {
		if err := noteListCursor(seen, *next); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
			newPageRes, newNext, err := listPage[mcp.ListPromptsResult](ctx, c, request.PaginatedRequest, next, request.Header, string(mcp.MethodPromptsList))
			if err != nil {
				return nil, err
			}
			hints.add(&newPageRes.PaginatedResult, time.Now())
			result.Prompts = append(result.Prompts, newPageRes.Prompts...)
			result.NextCursor = newPageRes.NextCursor
			next = newNext
		}
	}
	hints.apply(&result.PaginatedResult, time.Now())
	return result, nil
}

// GetPrompt gets a prompt and renders it with the provided arguments.
func (c *Client) GetPrompt(
	ctx context.Context,
	request mcp.GetPromptRequest,
) (*mcp.GetPromptResult, error) {
	request.Params.Meta = c.injectMeta(ctx, request.Params.Meta)
	header := outboundHeader(request.Header, request.Method)
	return multiRoundTrip(ctx, c, request.Params.MultiRoundTripParams,
		func(ctx context.Context, roundTrip mcp.MultiRoundTripParams) (*mcp.GetPromptResult, error) {
			return c.getPromptOnce(ctx, request, roundTrip, header)
		},
		getPromptNeedsInput,
	)
}

// ListToolsByPage manually lists tools by page.
func (c *Client) ListToolsByPage(
	ctx context.Context,
	request mcp.ListToolsRequest,
) (*mcp.ListToolsResult, error) {
	result, _, err := c.listToolsPage(ctx, request, nil)
	return result, err
}

// listToolsPage is ListToolsByPage with the cursor handling of [listPage].
func (c *Client) listToolsPage(
	ctx context.Context,
	request mcp.ListToolsRequest,
	cursor *mcp.Cursor,
) (*mcp.ListToolsResult, *mcp.Cursor, error) {
	result, next, err := listPage[mcp.ListToolsResult](ctx, c, request.PaginatedRequest, cursor, request.Header, string(mcp.MethodToolsList))
	if err != nil {
		return nil, nil, err
	}
	result.Tools = c.withoutInvalidHeaderTools(ctx, result.Tools)
	// Cache the definitions so that tools/call requests can mirror
	// x-mcp-header annotated parameters into HTTP headers (SEP-2243).
	c.rememberTools(result.Tools)
	return result, next, nil
}

// ListTools lists all tools by following paginated responses.
func (c *Client) ListTools(
	ctx context.Context,
	request mcp.ListToolsRequest,
) (*mcp.ListToolsResult, error) {
	seen := startCursors(request.Params.Cursor)
	result, next, err := c.listToolsPage(ctx, request, nil)
	if err != nil {
		return nil, err
	}
	if next == nil {
		return result, nil
	}
	hints := newListCacheHintMerger(&result.PaginatedResult, time.Now())
	for next != nil {
		if err := noteListCursor(seen, *next); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
			newPageRes, newNext, err := c.listToolsPage(ctx, request, next)
			if err != nil {
				return nil, err
			}
			hints.add(&newPageRes.PaginatedResult, time.Now())
			result.Tools = append(result.Tools, newPageRes.Tools...)
			result.NextCursor = newPageRes.NextCursor
			next = newNext
		}
	}
	hints.apply(&result.PaginatedResult, time.Now())
	return result, nil
}

// ListSkillsByPage lists one page of skills from a server that implements
// the SEP-2640 skills extension (skills/list).
//
// An individual skill entry that fails [mcp.Skill.Validate] is omitted.
// The page fails when skills is missing, null, or not an array, and when
// the response is a JSON-RPC error (for example method-not-found from a
// server that does not declare the extension).
func (c *Client) ListSkillsByPage(
	ctx context.Context,
	request mcp.ListSkillsRequest,
) (*mcp.ListSkillsResult, error) {
	result, err := listByPage[mcp.ListSkillsResult](ctx, c, request.PaginatedRequest, request.Header, string(mcp.MethodSkillsList))
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ListSkills lists every skill by following paginated skills/list responses.
// A repeated cursor returns [ErrRepeatedListCursor]. A cancelled context
// stops the walk before the next page is requested.
func (c *Client) ListSkills(
	ctx context.Context,
	request mcp.ListSkillsRequest,
) (*mcp.ListSkillsResult, error) {
	seen := startCursors(request.Params.Cursor)
	result, next, err := listPage[mcp.ListSkillsResult](ctx, c, request.PaginatedRequest, nil, request.Header, string(mcp.MethodSkillsList))
	if err != nil {
		return nil, err
	}
	if next == nil {
		return result, nil
	}
	hints := newListCacheHintMerger(&result.PaginatedResult, time.Now())
	for next != nil {
		if err := noteListCursor(seen, *next); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
			newPageRes, newNext, err := listPage[mcp.ListSkillsResult](ctx, c, request.PaginatedRequest, next, request.Header, string(mcp.MethodSkillsList))
			if err != nil {
				return nil, err
			}
			hints.add(&newPageRes.PaginatedResult, time.Now())
			result.Skills = append(result.Skills, newPageRes.Skills...)
			result.NextCursor = newPageRes.NextCursor
			next = newNext
		}
	}
	hints.apply(&result.PaginatedResult, time.Now())
	return result, nil
}

// GetSkill returns the skill entry for a SKILL.md resource URI (skills/get),
// including a skill that skills/list did not enumerate.
//
// The returned entry is validated with [mcp.Skill.Validate]. A server that
// does not serve the URI as a skill responds with a JSON-RPC error, which
// this method returns. The result URI must match the requested URI.
func (c *Client) GetSkill(
	ctx context.Context,
	request mcp.GetSkillRequest,
) (*mcp.GetSkillResult, error) {
	response, err := c.sendRequest(ctx, string(mcp.MethodSkillsGet), request.Params, outboundHeader(request.Header, request.Method))
	if err != nil {
		return nil, err
	}
	var result mcp.GetSkillResult
	if err := json.Unmarshal(*response, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}
	if request.Params.URI != "" && result.Skill.URI != request.Params.URI {
		return nil, fmt.Errorf("skills/get result uri %q does not match requested uri %q", result.Skill.URI, request.Params.URI)
	}
	return &result, nil
}

// ReadSkillResource reads one skill file through resources/read.
// uri is the SKILL.md URI or a supporting-file URI from a skill entry.
//
// The call returns resource bytes only. It does not verify digests, compare
// frontmatter, or activate the skill.
func (c *Client) ReadSkillResource(
	ctx context.Context,
	uri string,
) (*mcp.ReadResourceResult, error) {
	if uri == "" {
		return nil, fmt.Errorf("skill resource uri is empty")
	}
	return c.ReadResource(ctx, mcp.ReadResourceRequest{
		Params: mcp.ReadResourceParams{URI: uri},
	})
}

// CallTool invokes a tool on the server.
// When the server accepts a task-augmented call, CallTool returns immediately.
// Use result.Task.TaskId with GetTask to check progress or, on protocol
// version 2025-11-25, with TaskResult to retrieve the tool output.
func (c *Client) CallTool(
	ctx context.Context,
	request mcp.CallToolRequest,
) (*mcp.CallToolResult, error) {
	request.Params.Meta = c.injectMeta(ctx, request.Params.Meta)
	header := outboundHeader(request.Header, request.Method)
	return multiRoundTrip(ctx, c, request.Params.MultiRoundTripParams,
		func(ctx context.Context, roundTrip mcp.MultiRoundTripParams) (*mcp.CallToolResult, error) {
			return c.callToolOnce(ctx, request, roundTrip, header)
		},
		callToolNeedsInput,
	)
}

// SetLevel sets the minimum severity of log messages the server should send.
//
// Protocol version 2026-07-28 removed the logging/setLevel RPC: the level is
// declared per request, in _meta (SEP-2575). On a modern connection this
// method records the level locally, and every subsequent request carries it.
//
// Deprecated: the Logging feature is deprecated as of protocol version
// 2026-07-28 (SEP-2577). Log to stderr or use OpenTelemetry instead.
func (c *Client) SetLevel(
	ctx context.Context,
	request mcp.SetLevelRequest,
) error {
	if c.isModern() {
		c.logLevelMu.Lock()
		c.logLevel = request.Params.Level
		c.logLevelMu.Unlock()
		return nil
	}
	_, err := c.sendRequest(ctx, "logging/setLevel", request.Params, outboundHeader(request.Header, request.Method))
	return err
}

// Complete requests completion suggestions from the server.
func (c *Client) Complete(
	ctx context.Context,
	request mcp.CompleteRequest,
) (*mcp.CompleteResult, error) {
	response, err := c.sendRequest(ctx, "completion/complete", request.Params, outboundHeader(request.Header, request.Method))
	if err != nil {
		return nil, err
	}

	var result mcp.CompleteResult
	if err := json.Unmarshal(*response, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	return &result, nil
}

// RootListChanges sends a roots list-changed notification to the server.
func (c *Client) RootListChanges(
	ctx context.Context,
) error {
	// Send root list changes notification
	notification := mcp.JSONRPCNotification{
		JSONRPC: mcp.JSONRPC_VERSION,
		Notification: mcp.Notification{
			Method: mcp.MethodNotificationRootsListChanged,
		},
	}

	err := c.transport.SendNotification(ctx, notification)
	if err != nil {
		return fmt.Errorf(
			"failed to send root list change notification: %w",
			err,
		)
	}
	return nil
}

// handleIncomingRequest processes incoming requests from the server.
// This is the main entry point for server-to-client requests like sampling and elicitation.
func (c *Client) handleIncomingRequest(ctx context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	// The server may withdraw this request with notifications/cancelled.
	// Ending this context when it does lets a long-running handler, an
	// elicitation dialog for example, return early instead of outliving a
	// request whose response nobody waits for.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	key := request.ID.String()
	c.incomingMu.Lock()
	if c.incomingRequests == nil {
		c.incomingRequests = make(map[string]context.CancelFunc)
	}
	c.incomingRequests[key] = cancel
	// A cancellation that beat the registration is applied immediately, so
	// the server's withdrawal holds however the two messages interleaved.
	cancelledEarly := c.takeEarlyCancelLocked(key)
	c.incomingMu.Unlock()
	if cancelledEarly {
		cancel()
	}
	defer func() {
		c.incomingMu.Lock()
		delete(c.incomingRequests, key)
		c.incomingMu.Unlock()
	}()

	switch request.Method {
	case string(mcp.MethodSamplingCreateMessage):
		return c.handleSamplingRequestTransport(ctx, request)
	case string(mcp.MethodElicitationCreate):
		return c.handleElicitationRequestTransport(ctx, request)
	case string(mcp.MethodPing):
		return c.handlePingRequestTransport(ctx, request)
	case string(mcp.MethodListRoots):
		return c.handleListRootsRequestTransport(ctx, request)
	default:
		return methodNotSupported(request), nil
	}
}

// maxEarlyCancels bounds how many unmatched cancellations the client keeps.
const maxEarlyCancels = 1024

// rememberEarlyCancelLocked records a cancellation whose request is not
// registered. A cancellation for a request that already finished never gets
// consumed, so at the bound the oldest entry is evicted: the newest
// cancellations are the ones that can still beat a registration, and a server
// streaming cancellations for unknown IDs cannot grow the buffer without
// limit. Callers must hold incomingMu.
func (c *Client) rememberEarlyCancelLocked(key string) {
	if c.earlyCancels[key] {
		return
	}
	if c.earlyCancels == nil {
		c.earlyCancels = make(map[string]bool)
	}
	if len(c.earlyCancelOrder) >= maxEarlyCancels {
		delete(c.earlyCancels, c.earlyCancelOrder[0])
		c.earlyCancelOrder = c.earlyCancelOrder[1:]
	}
	c.earlyCancels[key] = true
	c.earlyCancelOrder = append(c.earlyCancelOrder, key)
}

// takeEarlyCancelLocked consumes the remembered cancellation for key,
// reporting whether there was one. Callers must hold incomingMu.
func (c *Client) takeEarlyCancelLocked(key string) bool {
	if !c.earlyCancels[key] {
		return false
	}
	delete(c.earlyCancels, key)
	if i := slices.Index(c.earlyCancelOrder, key); i >= 0 {
		c.earlyCancelOrder = slices.Delete(c.earlyCancelOrder, i, i+1)
	}
	return true
}

// cancelIncomingRequest ends the context of the in-flight server request
// that a notifications/cancelled withdraws, so the handler running it can
// return early.
func (c *Client) cancelIncomingRequest(notification mcp.JSONRPCNotification) {
	if notification.Method != string(mcp.MethodNotificationCancelled) {
		return
	}
	var params mcp.CancelledNotificationParams
	raw, err := json.Marshal(notification.Params)
	if err != nil {
		return
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		return
	}
	key := params.RequestId.String()
	c.incomingMu.Lock()
	cancel, ok := c.incomingRequests[key]
	if ok {
		delete(c.incomingRequests, key)
	} else {
		// The transports start request handlers in goroutines, so this
		// notification can arrive before the request is registered.
		// Remember it: the registration applies it immediately.
		c.rememberEarlyCancelLocked(key)
	}
	c.incomingMu.Unlock()
	if ok {
		cancel()
	}
}

// methodNotSupported answers a request for a method the client does not
// implement or has no handler for. It is a response rather than an error,
// which the transports report as an internal error.
func methodNotSupported(request transport.JSONRPCRequest) *transport.JSONRPCResponse {
	return transport.NewJSONRPCErrorResponse(
		request.ID,
		mcp.METHOD_NOT_FOUND,
		fmt.Sprintf("unsupported request method: %s", request.Method),
		nil,
	)
}

// invalidParams answers a request whose params the client cannot use. Like
// methodNotSupported, it is a response rather than an error.
func invalidParams(request transport.JSONRPCRequest, err error) *transport.JSONRPCResponse {
	return transport.NewJSONRPCErrorResponse(request.ID, mcp.INVALID_PARAMS, err.Error(), nil)
}

// handleSamplingRequestTransport handles sampling requests at the transport level.
func (c *Client) handleSamplingRequestTransport(ctx context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	if c.samplingHandler == nil {
		return methodNotSupported(request), nil
	}

	wireParams := request.RawSamplingParams
	if wireParams == nil {
		wireParams, _ = request.Params.(json.RawMessage)
	}
	var params mcp.CreateMessageParams
	if wireParams != nil {
		var err error
		params, err = mcp.ParseCreateMessageParams(wireParams)
		if err != nil {
			return invalidParams(request, err), nil
		}
	} else if request.Params != nil {
		// A custom transport's Go values have no original wire bytes. Keep
		// StructuredContent editable when a handler forwards the result.
		paramsBytes, err := json.Marshal(request.Params)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal params: %w", err)
		}
		params, err = mcp.ParseCreateMessageParams(paramsBytes)
		if err != nil {
			return invalidParams(request, err), nil
		}
		for i := range params.Messages {
			switch content := params.Messages[i].Content.(type) {
			case mcp.ToolResultContent:
				content.RawStructuredContent = nil
				params.Messages[i].Content = content
			case []mcp.Content:
				for j, block := range content {
					if result, ok := block.(mcp.ToolResultContent); ok {
						result.RawStructuredContent = nil
						content[j] = result
					}
				}
			}
		}
	}

	// Create the MCP request
	mcpRequest := mcp.CreateMessageRequest{
		Request: mcp.Request{
			Method: string(mcp.MethodSamplingCreateMessage),
		},
		CreateMessageParams: params,
	}

	// Call the sampling handler
	result, err := c.samplingHandler.CreateMessage(ctx, mcpRequest)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, fmt.Errorf("sampling handler returned no result")
	}

	// Marshal the result
	resultBytes, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal result: %w", err)
	}

	// Create the transport response
	response := transport.NewJSONRPCResultResponse(request.ID, json.RawMessage(resultBytes))

	return response, nil
}

// withRootsArray returns result with a non-nil Roots, so that a client with
// no roots answers with "roots": [] rather than null, which the schema
// doesn't allow.
func withRootsArray(result *mcp.ListRootsResult) *mcp.ListRootsResult {
	if result.Roots != nil {
		return result
	}
	withRoots := *result
	withRoots.Roots = []mcp.Root{}
	return &withRoots
}

// handleListRootsRequestTransport handles list roots requests at the transport level.
func (c *Client) handleListRootsRequestTransport(ctx context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	if c.rootsHandler == nil {
		return methodNotSupported(request), nil
	}

	// Create the MCP request
	mcpRequest := mcp.ListRootsRequest{
		Request: mcp.Request{
			Method: string(mcp.MethodListRoots),
		},
	}

	// Call the list roots handler
	result, err := c.rootsHandler.ListRoots(ctx, mcpRequest)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, fmt.Errorf("roots handler returned no result")
	}
	result = withRootsArray(result)

	// Marshal the result
	resultBytes, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal result: %w", err)
	}

	// Create the transport response
	response := transport.NewJSONRPCResultResponse(request.ID, json.RawMessage(resultBytes))

	return response, nil
}

// elicitationModeDeclared reports whether capability allows mode. An empty
// mode is form mode, and a capability with neither mode set means form only.
func elicitationModeDeclared(capability *mcp.ElicitationCapability, mode string) bool {
	if capability == nil {
		return false
	}
	switch mode {
	case "", mcp.ElicitationModeForm:
		return capability.Form != nil || capability.URL == nil
	case mcp.ElicitationModeURL:
		return capability.URL != nil
	}
	return false
}

// handleElicitationRequestTransport handles elicitation requests at the transport level.
func (c *Client) handleElicitationRequestTransport(ctx context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	if c.elicitationHandler == nil {
		return methodNotSupported(request), nil
	}

	// Parse the request parameters
	var params mcp.ElicitationParams
	if request.Params != nil {
		paramsBytes, err := json.Marshal(request.Params)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal params: %w", err)
		}
		if err := json.Unmarshal(paramsBytes, &params); err != nil {
			return invalidParams(request, fmt.Errorf("failed to unmarshal params: %w", err)), nil
		}
	}

	if err := params.Validate(); err != nil {
		return invalidParams(request, fmt.Errorf("invalid elicitation params: %w", err)), nil
	}
	if !elicitationModeDeclared(c.effectiveCapabilities().Elicitation, params.Mode) {
		return invalidParams(request, fmt.Errorf("elicitation mode %q was not declared by the client", params.Mode)), nil
	}

	// Create the MCP request
	mcpRequest := mcp.ElicitationRequest{
		Request: mcp.Request{
			Method: string(mcp.MethodElicitationCreate),
		},
		Params: params,
	}

	// Call the elicitation handler
	result, err := c.elicitationHandler.Elicit(ctx, mcpRequest)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, fmt.Errorf("elicitation handler returned no result")
	}

	// Marshal the result
	resultBytes, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal result: %w", err)
	}

	// Create the transport response
	response := transport.NewJSONRPCResultResponse(request.ID, resultBytes)

	return response, nil
}

func (c *Client) handlePingRequestTransport(ctx context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	b, _ := json.Marshal(&mcp.EmptyResult{})
	return transport.NewJSONRPCResultResponse(request.ID, b), nil
}

func listByPage[T any](
	ctx context.Context,
	client *Client,
	request mcp.PaginatedRequest,
	header http.Header,
	method string,
) (*T, error) {
	result, _, err := listPage[T](ctx, client, request, nil, header, method)
	return result, err
}

// emptyCursorParams sends an empty cursor, which [mcp.PaginatedParams] omits.
type emptyCursorParams struct {
	Cursor mcp.Cursor `json:"cursor"`
	Meta   *mcp.Meta  `json:"_meta,omitempty"`
}

// listPage requests one page. A non-nil cursor replaces the one in request.
// The returned cursor is nil when nextCursor is missing or null; an empty
// string is a valid cursor and is returned as such.
func listPage[T any](
	ctx context.Context,
	client *Client,
	request mcp.PaginatedRequest,
	cursor *mcp.Cursor,
	header http.Header,
	method string,
) (*T, *mcp.Cursor, error) {
	var params any = request.Params
	if cursor != nil {
		if *cursor == "" {
			params = emptyCursorParams{Meta: request.Params.Meta}
		} else {
			request.Params.Cursor = *cursor
			params = request.Params
		}
	}
	response, err := client.sendRequest(ctx, method, params, outboundHeader(header, request.Method))
	if err != nil {
		return nil, nil, err
	}
	var result T
	if err := json.Unmarshal(*response, &result); err != nil {
		return nil, nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}
	var page struct {
		NextCursor *mcp.Cursor `json:"nextCursor"`
	}
	if err := json.Unmarshal(*response, &page); err != nil {
		return nil, nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}
	return &result, page.NextCursor, nil
}

// Helper methods

// GetTransport gives access to the underlying transport layer.
// Cast it to the specific transport type and obtain the other helper methods.
func (c *Client) GetTransport() transport.Interface {
	return c.transport
}

// GetServerCapabilities returns the server capabilities.
func (c *Client) GetServerCapabilities() mcp.ServerCapabilities {
	return c.serverCapabilities
}

// GetClientCapabilities returns the client capabilities.
func (c *Client) GetClientCapabilities() mcp.ClientCapabilities {
	return c.clientCapabilities
}

// GetSessionId returns the session ID of the transport.
// If the transport does not support sessions, it returns an empty string.
func (c *Client) GetSessionId() string {
	if c.transport == nil {
		return ""
	}
	return c.transport.GetSessionId()
}

// IsInitialized returns true if the client has been initialized.
func (c *Client) IsInitialized() bool {
	return c.initialized.Load()
}

// CancelTask returns canceled task result
func (c *Client) CancelTask(
	ctx context.Context,
	request mcp.CancelTaskRequest,
) (*mcp.CancelTaskResult, error) {
	response, err := c.sendRequest(ctx, string(mcp.MethodTasksCancel), request.Params, outboundHeader(request.Header, request.Method))
	if err != nil {
		return nil, err
	}

	return mcp.ParseCancelTaskResult(response)
}

// ErrRepeatedTaskListCursor is returned when tasks/list repeats a cursor that
// was already requested. Following it would request the same page again.
var ErrRepeatedTaskListCursor = errors.New("tasks/list cursor did not advance")

// ListTasksByPage lists one page of tasks.
func (c *Client) ListTasksByPage(
	ctx context.Context,
	request mcp.ListTasksRequest,
) (*mcp.ListTasksResult, error) {
	response, err := c.sendRequest(ctx, string(mcp.MethodTasksList), request.Params, outboundHeader(request.Header, request.Method))
	if err != nil {
		return nil, err
	}

	return mcp.ParseListTasksResult(response)
}

// ListTasks lists all tasks by following paginated responses.
func (c *Client) ListTasks(
	ctx context.Context,
	request mcp.ListTasksRequest,
) (*mcp.ListTasksResult, error) {
	seen := startCursors(request.Params.Cursor)
	result, next, err := listPage[mcp.ListTasksResult](ctx, c, request.PaginatedRequest, nil, request.Header, string(mcp.MethodTasksList))
	if err != nil {
		return nil, err
	}
	if next == nil {
		return result, nil
	}
	hints := newListCacheHintMerger(&result.PaginatedResult, time.Now())
	for next != nil {
		if _, dup := seen[*next]; dup {
			return nil, fmt.Errorf("%w: %q", ErrRepeatedTaskListCursor, *next)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
			seen[*next] = struct{}{}
			page, newNext, err := listPage[mcp.ListTasksResult](ctx, c, request.PaginatedRequest, next, request.Header, string(mcp.MethodTasksList))
			if err != nil {
				return nil, err
			}
			hints.add(&page.PaginatedResult, time.Now())
			result.Tasks = append(result.Tasks, page.Tasks...)
			result.NextCursor = page.NextCursor
			next = newNext
		}
	}
	hints.apply(&result.PaginatedResult, time.Now())
	return result, nil
}

// TaskResult returns finished task result
func (c *Client) TaskResult(
	ctx context.Context,
	request mcp.TaskResultRequest,
) (*mcp.TaskResultResult, error) {
	response, err := c.sendRequest(ctx, string(mcp.MethodTasksResult), request.Params, outboundHeader(request.Header, request.Method))
	if err != nil {
		return nil, err
	}

	return mcp.ParseTaskResultResult(response)
}

// GetTask returns task with current status
func (c *Client) GetTask(
	ctx context.Context,
	request mcp.GetTaskRequest,
) (*mcp.GetTaskResult, error) {
	response, err := c.sendRequest(ctx, string(mcp.MethodTasksGet), request.Params, outboundHeader(request.Header, request.Method))
	if err != nil {
		return nil, err
	}

	return mcp.ParseGetTaskResult(response)
}

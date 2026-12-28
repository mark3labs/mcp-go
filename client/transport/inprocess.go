package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

type InProcessTransport struct {
	server             *server.MCPServer
	samplingHandler    server.SamplingHandler
	elicitationHandler server.ElicitationHandler
	rootsHandler       server.RootsHandler
	session            *server.InProcessSession
	// pendingSession is the session being registered while starting is true.
	// Sends that overlap registration use it so they are not dispatched
	// without a session.
	pendingSession *server.InProcessSession
	sessionID      string

	onNotification func(mcp.JSONRPCNotification)
	notifyMu       sync.RWMutex
	// handlerCalls counts the starts and ends of notification handler calls,
	// so it is odd while one runs.
	handlerCalls atomic.Uint64

	stopForwarding context.CancelFunc // set together with session
	started        bool
	starting       bool
	startDone      chan struct{}
	closed         bool
	startedMu      sync.Mutex

	// closing is cancelled by Close.
	closing       context.Context
	cancelClosing context.CancelFunc
}

type InProcessOption func(*InProcessTransport)

func WithSamplingHandler(handler server.SamplingHandler) InProcessOption {
	return func(t *InProcessTransport) {
		t.samplingHandler = handler
	}
}

func WithElicitationHandler(handler server.ElicitationHandler) InProcessOption {
	return func(t *InProcessTransport) {
		t.elicitationHandler = handler
	}
}

func WithRootsHandler(handler server.RootsHandler) InProcessOption {
	return func(t *InProcessTransport) {
		t.rootsHandler = handler
	}
}

func NewInProcessTransport(server *server.MCPServer) *InProcessTransport {
	return NewInProcessTransportWithOptions(server)
}

func NewInProcessTransportWithOptions(server *server.MCPServer, opts ...InProcessOption) *InProcessTransport {
	closing, cancelClosing := context.WithCancel(context.Background())
	t := &InProcessTransport{
		server:        server,
		sessionID:     server.GenerateInProcessSessionID(),
		closing:       closing,
		cancelClosing: cancelClosing,
	}

	for _, opt := range opts {
		opt(t)
	}

	return t
}

func (c *InProcessTransport) Start(ctx context.Context) error {
	for {
		c.startedMu.Lock()
		if c.closed {
			c.startedMu.Unlock()
			return ErrTransportClosed
		}
		if c.started {
			c.startedMu.Unlock()
			return nil
		}
		if c.starting {
			done := c.startDone
			c.startedMu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		c.starting = true
		c.startDone = make(chan struct{})
		session := server.NewInProcessSessionWithHandlers(c.sessionID, c.samplingHandler, c.elicitationHandler, c.rootsHandler)
		// Forward from the start, so a request that overlaps registration
		// also gets its notifications before its response.
		forwardCtx, stopForwarding := context.WithCancel(context.Background())
		session.ForwardNotifications(forwardCtx, c.deliverNotification)
		c.pendingSession = session
		c.startedMu.Unlock()

		// Registration invokes user hooks, which may close this transport.
		// Keep callbacks outside startedMu and recheck closure before publishing
		// the session. Concurrent Start callers wait for this attempt to finish.
		err := c.server.RegisterSession(ctx, session)
		c.startedMu.Lock()
		closed := c.closed
		if err == nil && !closed {
			c.session = session
			c.stopForwarding = stopForwarding
			c.started = true
		} else {
			stopForwarding()
		}
		c.starting = false
		c.pendingSession = nil
		close(c.startDone)
		c.startedMu.Unlock()

		if err != nil {
			return fmt.Errorf("failed to register session: %w", err)
		}
		if closed {
			c.server.UnregisterSession(context.Background(), c.sessionID)
			return ErrTransportClosed
		}
		return nil
	}
}

// deliverNotification passes the notification to the registered client
// handler. It runs only on the session's forwarding goroutine, so the handler
// is never called concurrently.
func (c *InProcessTransport) deliverNotification(notification mcp.JSONRPCNotification) {
	select {
	case <-c.closing.Done():
		return
	default:
	}
	c.notifyMu.RLock()
	handler := c.onNotification
	c.notifyMu.RUnlock()
	if handler != nil {
		c.handlerCalls.Add(1)
		handler(notification)
		c.handlerCalls.Add(1)
	}
}

// maxHandlerWait is how long one notification handler call can hold back a
// response that is ready.
const maxHandlerWait = time.Second

// awaitDelivery returns once delivered is closed, when ctx is done, or when
// the transport is closed. A handler call may itself be waiting for this very
// request, which looks the same as a slow one, so awaitDelivery also returns
// when a single call keeps running for maxHandlerWait, or when no call starts
// for as long, because something else read the notification from the session.
// It does not wait at all for a call that was already running when the request
// started, at which time handlerCalls was callsAtStart.
func (c *InProcessTransport) awaitDelivery(ctx context.Context, delivered <-chan struct{}, callsAtStart uint64) {
	calls := c.handlerCalls.Load()
	if calls%2 == 1 && calls == callsAtStart {
		return
	}
	ticker := time.NewTicker(maxHandlerWait)
	defer ticker.Stop()
	for {
		select {
		case <-delivered:
			return
		case <-ctx.Done():
			return
		case <-c.closing.Done():
			return
		case <-ticker.C:
			now := c.handlerCalls.Load()
			if now == calls {
				return
			}
			calls = now
		}
	}
}

// sessionForSend reports whether the transport is closed and returns the
// session that a send should run under. It reads the lifecycle state under
// startedMu, so it does not race with Start or Close. Before Start it
// returns a nil session, as before. While Start is registering the session,
// it returns that session, so a request that overlaps registration (for
// example initialize) still records its state on the session that Start then
// publishes. The lock is not held while the message is handled, so handlers
// may call back into the transport.
func (c *InProcessTransport) sessionForSend() (*server.InProcessSession, error) {
	c.startedMu.Lock()
	defer c.startedMu.Unlock()
	if c.closed {
		return nil, ErrTransportClosed
	}
	if c.session != nil {
		return c.session, nil
	}
	return c.pendingSession, nil
}

// SendRequest handles the request on the server and returns its response. The
// notifications that were queued with the request's context are delivered to
// the notification handler first, unless ctx ends or the transport is closed
// before that. The handler may wait for a request: the response does not wait
// for a handler call that was already running when the request started, and
// waits at most a second or two for one that started later. Notifications
// still pending then are delivered after the response.
//
// Close cancels the context of a request still being handled, and the request
// then returns ErrTransportClosed, whatever its handler answers. A handler that
// has returned does not guarantee a response: Close can still discard it until
// SendRequest marks the request complete. After that, Close only ends the wait
// for notifications, and the response is returned.
func (c *InProcessTransport) SendRequest(ctx context.Context, request JSONRPCRequest) (*JSONRPCResponse, error) {
	session, err := c.sessionForSend()
	if err != nil {
		return nil, err
	}

	requestBytes, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}
	requestBytes = append(requestBytes, '\n')

	// The caller's context may descend from an HTTP request served by another server.
	ctx = server.WithoutRequestHeaders(ctx)

	// Add session to context if available
	var handled func() <-chan struct{}
	if session != nil {
		ctx, handled = session.TrackNotifications(c.server.WithContext(ctx, session))
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	complete := context.AfterFunc(c.closing, cancel)
	defer complete() // also when a handler panics

	callsAtStart := c.handlerCalls.Load()
	respMessage := c.server.HandleMessage(ctx, requestBytes)
	// This call defines completion, not the return of HandleMessage. If it
	// succeeds, Close can no longer discard the response. If Close came first, even
	// after the handler returned, the request ends with ErrTransportClosed. The
	// response does not tell which: a cancelled handler can answer with a result
	// or an error. It comes before the wait for notifications, so that Close can
	// end that wait without losing the response.
	if !complete() {
		return nil, ErrTransportClosed
	}
	if handled != nil {
		c.awaitDelivery(ctx, handled(), callsAtStart)
	}
	respByte, err := json.Marshal(respMessage)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal response message: %w", err)
	}
	var rpcResp JSONRPCResponse
	err = json.Unmarshal(respByte, &rpcResp)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal response message: %w", err)
	}

	return &rpcResp, nil
}

func (c *InProcessTransport) SendNotification(ctx context.Context, notification mcp.JSONRPCNotification) error {
	session, err := c.sessionForSend()
	if err != nil {
		return err
	}

	notificationBytes, err := json.Marshal(notification)
	if err != nil {
		return fmt.Errorf("failed to marshal notification: %w", err)
	}
	notificationBytes = append(notificationBytes, '\n')
	ctx = server.WithoutRequestHeaders(ctx)
	if session != nil {
		ctx = c.server.WithContext(ctx, session)
	}
	c.server.HandleMessage(ctx, notificationBytes)

	return nil
}

// SetNotificationHandler sets the function that receives notifications from
// the server. It is called for one notification at a time, in the order they
// were queued, also when requests run concurrently. While it runs, later
// notifications wait in a queue of limited size; once that is full, sending
// another one fails with server.ErrNotificationChannelBlocked.
func (c *InProcessTransport) SetNotificationHandler(handler func(notification mcp.JSONRPCNotification)) {
	c.notifyMu.Lock()
	defer c.notifyMu.Unlock()
	c.onNotification = handler
}

func (c *InProcessTransport) Close() error {
	c.startedMu.Lock()
	c.closed = true
	session := c.session
	stopForwarding := c.stopForwarding
	sessionID := c.sessionID
	c.startedMu.Unlock()

	c.cancelClosing()

	if session != nil {
		stopForwarding()
		c.server.UnregisterSession(context.Background(), sessionID)
	}
	return nil
}

func (c *InProcessTransport) GetSessionId() string {
	return ""
}

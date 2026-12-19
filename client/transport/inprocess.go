package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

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
	started        bool
	starting       bool
	startDone      chan struct{}
	closed         bool
	startedMu      sync.Mutex

	done      chan struct{}
	closeOnce sync.Once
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
	return &InProcessTransport{
		server:    server,
		sessionID: server.GenerateInProcessSessionID(),
		done:      make(chan struct{}),
	}
}

func NewInProcessTransportWithOptions(server *server.MCPServer, opts ...InProcessOption) *InProcessTransport {
	t := &InProcessTransport{
		server:    server,
		sessionID: server.GenerateInProcessSessionID(),
		done:      make(chan struct{}),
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
			c.started = true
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
		go c.forwardNotifications()
		return nil
	}
}

// forwardNotifications drains the session's notification channel and
// forwards each notification to the registered client handler, mirroring
// the equivalent readResponses notification path in the stdio transport.
// Runs until Close() closes the done channel.
func (c *InProcessTransport) forwardNotifications() {
	notifications := c.session.ClientNotifications()
	for {
		select {
		case <-c.done:
			return
		case notification, ok := <-notifications:
			if !ok {
				return
			}
			c.deliverNotification(notification)
		}
	}
}

func (c *InProcessTransport) deliverNotification(notification mcp.JSONRPCNotification) {
	select {
	case <-c.done:
		return
	default:
	}
	c.notifyMu.RLock()
	handler := c.onNotification
	c.notifyMu.RUnlock()
	if handler != nil {
		handler(notification)
	}
}

// handleMessage passes msg to the server under session. Notifications the
// server sends while handling it reach the client handler before this
// returns, unless ctx ends first.
func (c *InProcessTransport) handleMessage(ctx context.Context, session *server.InProcessSession, msg []byte) mcp.JSONRPCMessage {
	if session == nil {
		return c.server.HandleMessage(ctx, msg)
	}
	ctx, end := session.RequestContext(c.server.WithContext(ctx, session), c.deliverNotification)
	defer end()
	return c.server.HandleMessage(ctx, msg)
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

	respMessage := c.handleMessage(ctx, session, requestBytes)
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
	c.handleMessage(ctx, session, notificationBytes)

	return nil
}

// SetNotificationHandler sets the handler for server notifications. A
// notification sent while the server handles a client message is passed to
// the handler on a goroutine that belongs to that message, so the handler can
// run on several goroutines at once and must guard any state it shares. The
// notifications of one message are delivered one at a time in the order they
// were sent. The handler may send for the same message, for example through a
// server it shares with the transport: that notification is delivered after
// the handler returns, so the handler must not wait for it. The message's
// send returns once the handler has returned for its notifications or its
// context is done, whichever comes first.
func (c *InProcessTransport) SetNotificationHandler(handler func(notification mcp.JSONRPCNotification)) {
	c.notifyMu.Lock()
	defer c.notifyMu.Unlock()
	c.onNotification = handler
}

func (c *InProcessTransport) Close() error {
	c.startedMu.Lock()
	c.closed = true
	session := c.session
	sessionID := c.sessionID
	c.startedMu.Unlock()

	c.closeOnce.Do(func() {
		close(c.done)
	})

	if session != nil {
		c.server.UnregisterSession(context.Background(), sessionID)
	}
	return nil
}

func (c *InProcessTransport) GetSessionId() string {
	return ""
}

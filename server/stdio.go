package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/mark3labs/mcp-go/mcp"
)

var (
	// ErrStdioServerListening is returned when Listen is called while a
	// previous Listen on the same StdioServer is still running.
	ErrStdioServerListening = errors.New("stdio server is already listening")
	// ErrStdioServerClosed is returned when a server-initiated request is
	// attempted after listener input processing ends, or when a pending
	// request loses its writer to listener shutdown or writer replacement.
	ErrStdioServerClosed = errors.New("stdio server closed")
	// ErrStdioServerOverloaded is returned when the queue-full response
	// backlog is full and Listen must stop accepting input.
	ErrStdioServerOverloaded = errors.New("stdio server overloaded")
)

// StdioContextFunc is a function that takes an existing context and returns
// a potentially modified context.
// This can be used to inject context values from environment variables,
// for example.
type StdioContextFunc func(ctx context.Context) context.Context

// StdioServer wraps a MCPServer and handles stdio communication.
// It provides a simple way to create command-line MCP servers that
// communicate via standard input/output streams using JSON-RPC messages.
type StdioServer struct {
	server      *MCPServer
	errLogger   *log.Logger
	contextFunc StdioContextFunc

	// Thread-safe tool call processing
	toolCallQueue  chan *toolCallWork
	rejectionSlots chan struct{}
	workerWg       sync.WaitGroup
	requestWg      sync.WaitGroup // Tracks in-flight request handlers
	workerPoolSize int
	queueSize      int
	writeMu        sync.Mutex // Protects concurrent writes
	listenMu       sync.Mutex
	listening      bool
	// incoming holds the client's notifications for incomingWorker. The read
	// loop only queues them: a handler may send the client a request, and the
	// read loop has to stay free to receive the response.
	incoming chan *incomingNotification
	// lastIncoming is closed once the notification queued last has been
	// handled. Only the read loop uses it.
	lastIncoming <-chan struct{}
	// notifyFlush lets a response wait until the notifications queued before
	// it have been written. It is set for the duration of each Listen.
	notifyFlush atomic.Pointer[notificationFlusher]
}

// notificationFlusher asks the notification writer of a Listen to write out
// what is queued and confirm.
type notificationFlusher struct {
	requests chan chan struct{}
	stopped  chan struct{}
}

// flush returns once every notification queued before the call is written,
// or once the notification writer has stopped.
func (f *notificationFlusher) flush() {
	if f == nil {
		return
	}
	done := make(chan struct{})
	select {
	case f.requests <- done:
	case <-f.stopped:
		return
	}
	select {
	case <-done:
	case <-f.stopped:
	}
}

// toolCallWork represents a queued tool call request
type toolCallWork struct {
	ctx     context.Context
	id      any // JSON-RPC id, so a recovered panic stays correlatable
	message json.RawMessage
	writer  io.Writer
	finish  func()
	after   <-chan struct{} // closed once earlier notifications are handled
}

// incomingNotificationQueueSize bounds the notifications waiting for a
// handler. The read loop waits for room while the queue is full.
const incomingNotificationQueueSize = 100

// incomingNotification represents a queued notification from the client
type incomingNotification struct {
	message json.RawMessage
	handled chan struct{}
}

// StdioOption defines a function type for configuring StdioServer
type StdioOption func(*StdioServer)

// WithErrorLogger sets the error logger for the server
func WithErrorLogger(logger *log.Logger) StdioOption {
	return func(s *StdioServer) {
		s.errLogger = logger
	}
}

// WithStdioContextFunc sets a function that will be called to customise the context
// to the server. Note that the stdio server uses the same context for all requests,
// so this function will only be called once per server instance.
func WithStdioContextFunc(fn StdioContextFunc) StdioOption {
	return func(s *StdioServer) {
		s.contextFunc = fn
	}
}

// WithWorkerPoolSize sets the number of workers for processing tool calls
func WithWorkerPoolSize(size int) StdioOption {
	return func(s *StdioServer) {
		const maxWorkerPoolSize = 100
		if size > 0 && size <= maxWorkerPoolSize {
			s.workerPoolSize = size
		} else if size > maxWorkerPoolSize {
			s.errLogger.Printf("Worker pool size %d exceeds maximum (%d), using maximum", size, maxWorkerPoolSize)
			s.workerPoolSize = maxWorkerPoolSize
		}
	}
}

// WithQueueSize sets the size of the tool call queue.
// Tool calls received while the queue is full are rejected with a JSON-RPC
// internal error. The size also limits outstanding queue-full responses.
// When that limit is exhausted, Listen stops processing input and returns
// ErrStdioServerOverloaded after pending work finishes.
func WithQueueSize(size int) StdioOption {
	return func(s *StdioServer) {
		const maxQueueSize = 10000
		if size > 0 && size <= maxQueueSize {
			s.queueSize = size
		} else if size > maxQueueSize {
			s.errLogger.Printf("Queue size %d exceeds maximum (%d), using maximum", size, maxQueueSize)
			s.queueSize = maxQueueSize
		}
	}
}

// Each Listen owns a notification queue. A late send to a previous listener
// must never be consumed by the next one, even though both use the ID "stdio".
type stdioListener struct {
	*stdioSession
	notifications chan mcp.JSONRPCNotification
}

func (s *stdioListener) NotificationChannel() chan<- mcp.JSONRPCNotification {
	return s.notifications
}

type stdioSession struct {
	clientInfoStore // provides Get/SetClientInfo and Get/SetClientCapabilities via method promotion

	initialized         atomic.Bool
	loggingLevel        atomic.Value
	writer              io.Writer                           // for sending requests to client
	requestID           atomic.Int64                        // for generating unique request IDs
	mu                  sync.RWMutex                        // protects writer, done, closed, and generation
	done                chan struct{}                       // closed when this writer stops serving requests
	closed              bool                                // input processing ended for the active generation
	generation          uint64                              // bumped by every SetWriter
	notifications       chan mcp.JSONRPCNotification        // the active Listen's queue, for cancelling abandoned requests; protected by mu
	pendingRequests     map[int64]chan *samplingResponse    // for tracking pending sampling requests
	pendingElicitations map[int64]chan *elicitationResponse // for tracking pending elicitation requests
	pendingRoots        map[int64]chan *rootsResponse       // for tracking pending list roots requests
	pendingMu           sync.RWMutex                        // protects pendingRequests and pendingElicitations
}

// samplingResponse represents a response to a sampling request
type samplingResponse struct {
	result *mcp.CreateMessageResult
	err    error
}

// elicitationResponse represents a response to an elicitation request
type elicitationResponse struct {
	result *mcp.ElicitationResult
	err    error
}

// rootsResponse represents a response to an list root request
type rootsResponse struct {
	result *mcp.ListRootsResult
	err    error
}

func (s *stdioSession) SessionID() string {
	return "stdio"
}

func (s *stdioSession) Initialize() {
	// set default logging level
	s.loggingLevel.Store(mcp.LoggingLevelError)
	s.initialized.Store(true)
}

func (s *stdioSession) Initialized() bool {
	return s.initialized.Load()
}

func (s *stdioSession) SetLogLevel(level mcp.LoggingLevel) {
	s.loggingLevel.Store(level)
}

func (s *stdioSession) GetLogLevel() mcp.LoggingLevel {
	level := s.loggingLevel.Load()
	if level == nil {
		return mcp.LoggingLevelError
	}
	return level.(mcp.LoggingLevel)
}

// RequestSampling sends a sampling request to the client and waits for the response.
func (s *stdioSession) RequestSampling(ctx context.Context, request mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error) {
	writer, done, err := s.outboundWriter()
	if err != nil {
		return nil, err
	}

	// Generate a unique request ID
	id := s.requestID.Add(1)

	// Create a response channel for this request
	responseChan := make(chan *samplingResponse, 1)
	s.pendingMu.Lock()
	s.pendingRequests[id] = responseChan
	s.pendingMu.Unlock()

	// Cleanup function to remove the pending request
	cleanup := func() {
		s.pendingMu.Lock()
		delete(s.pendingRequests, id)
		s.pendingMu.Unlock()
	}
	defer cleanup()

	// Create the JSON-RPC request
	jsonRPCRequest := struct {
		JSONRPC string                  `json:"jsonrpc"`
		ID      int64                   `json:"id"`
		Method  string                  `json:"method"`
		Params  mcp.CreateMessageParams `json:"params"`
	}{
		JSONRPC: mcp.JSONRPC_VERSION,
		ID:      id,
		Method:  string(mcp.MethodSamplingCreateMessage),
		Params:  request.CreateMessageParams,
	}

	// Marshal and send the request
	requestBytes, err := json.Marshal(jsonRPCRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal sampling request: %w", err)
	}
	requestBytes = append(requestBytes, '\n')

	if _, err := writer.Write(requestBytes); err != nil {
		return nil, fmt.Errorf("failed to write sampling request: %w", err)
	}

	// Wait for the response or context cancellation
	select {
	case <-done:
		return nil, ErrStdioServerClosed
	case <-ctx.Done():
		select {
		case <-done:
			return nil, ErrStdioServerClosed
		default:
		}
		if len(responseChan) == 0 {
			s.cancelRequest(ctx, id)
		}
		return nil, ctx.Err()
	case response := <-responseChan:
		if response.err != nil {
			return nil, response.err
		}
		return response.result, nil
	}
}

// ListRoots sends an list roots request to the client and waits for the response.
func (s *stdioSession) ListRoots(ctx context.Context, request mcp.ListRootsRequest) (*mcp.ListRootsResult, error) {
	writer, done, err := s.outboundWriter()
	if err != nil {
		return nil, err
	}

	// Generate a unique request ID
	id := s.requestID.Add(1)

	// Create a response channel for this request
	responseChan := make(chan *rootsResponse, 1)
	s.pendingMu.Lock()
	s.pendingRoots[id] = responseChan
	s.pendingMu.Unlock()

	// Cleanup function to remove the pending request
	cleanup := func() {
		s.pendingMu.Lock()
		delete(s.pendingRoots, id)
		s.pendingMu.Unlock()
	}
	defer cleanup()

	// Create the JSON-RPC request
	jsonRPCRequest := struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int64  `json:"id"`
		Method  string `json:"method"`
	}{
		JSONRPC: mcp.JSONRPC_VERSION,
		ID:      id,
		Method:  string(mcp.MethodListRoots),
	}

	// Marshal and send the request
	requestBytes, err := json.Marshal(jsonRPCRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal list roots request: %w", err)
	}
	requestBytes = append(requestBytes, '\n')

	if _, err := writer.Write(requestBytes); err != nil {
		return nil, fmt.Errorf("failed to write list roots request: %w", err)
	}

	// Wait for the response or context cancellation
	select {
	case <-done:
		return nil, ErrStdioServerClosed
	case <-ctx.Done():
		select {
		case <-done:
			return nil, ErrStdioServerClosed
		default:
		}
		if len(responseChan) == 0 {
			s.cancelRequest(ctx, id)
		}
		return nil, ctx.Err()
	case response := <-responseChan:
		if response.err != nil {
			return nil, response.err
		}
		return response.result, nil
	}
}

// RequestElicitation sends an elicitation request to the client and waits for the response.
func (s *stdioSession) RequestElicitation(ctx context.Context, request mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	writer, done, err := s.outboundWriter()
	if err != nil {
		return nil, err
	}

	// Generate a unique request ID
	id := s.requestID.Add(1)

	// Create a response channel for this request
	responseChan := make(chan *elicitationResponse, 1)
	s.pendingMu.Lock()
	s.pendingElicitations[id] = responseChan
	s.pendingMu.Unlock()

	// Cleanup function to remove the pending request
	cleanup := func() {
		s.pendingMu.Lock()
		delete(s.pendingElicitations, id)
		s.pendingMu.Unlock()
	}
	defer cleanup()

	// Create the JSON-RPC request
	jsonRPCRequest := struct {
		JSONRPC string                `json:"jsonrpc"`
		ID      int64                 `json:"id"`
		Method  string                `json:"method"`
		Params  mcp.ElicitationParams `json:"params"`
	}{
		JSONRPC: mcp.JSONRPC_VERSION,
		ID:      id,
		Method:  string(mcp.MethodElicitationCreate),
		Params:  request.Params,
	}

	// Marshal and send the request
	requestBytes, err := json.Marshal(jsonRPCRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal elicitation request: %w", err)
	}
	requestBytes = append(requestBytes, '\n')

	if _, err := writer.Write(requestBytes); err != nil {
		return nil, fmt.Errorf("failed to write elicitation request: %w", err)
	}

	// Wait for the response or context cancellation
	select {
	case <-done:
		return nil, ErrStdioServerClosed
	case <-ctx.Done():
		select {
		case <-done:
			return nil, ErrStdioServerClosed
		default:
		}
		if len(responseChan) == 0 {
			s.cancelRequest(ctx, id)
		}
		return nil, ctx.Err()
	case response := <-responseChan:
		if response.err != nil {
			return nil, response.err
		}
		return response.result, nil
	}
}

// cancelRequest tells the client, with a notifications/cancelled, that the
// request id was abandoned because ctx ended before a response arrived. Best
// effort: the notification is dropped rather than waited on when the queue
// is full.
func (s *stdioSession) cancelRequest(ctx context.Context, id int64) {
	s.mu.RLock()
	queue := s.notifications
	s.mu.RUnlock()
	select {
	case queue <- newCancelledNotification(id, ctx.Err()):
	default:
	}
}

// setNotifications sets the queue cancelRequest sends to. Listen calls it
// with its own queue before SetWriter, and markStopped clears it, so a late
// cancellation is never consumed by a later Listen.
func (s *stdioSession) setNotifications(queue chan mcp.JSONRPCNotification) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notifications = queue
}

// SetWriter sets the writer for sending requests to the client and returns
// the generation Listen must pass to markStopped. A later SetWriter advances
// the generation so an older Listen cannot mark the newer writer closed.
// Replacing a writer releases its pending requests with ErrStdioServerClosed.
func (s *stdioSession) SetWriter(writer io.Writer) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done != nil && !s.closed {
		close(s.done)
	}
	s.generation++
	s.writer = writer
	s.done = make(chan struct{})
	s.closed = false
	return s.generation
}

// outboundWriter returns the writer and closure signal for a server-initiated request.
// After listener input processing ends, it reports ErrStdioServerClosed.
func (s *stdioSession) outboundWriter() (io.Writer, <-chan struct{}, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, nil, ErrStdioServerClosed
	}
	if s.writer == nil {
		return nil, nil, fmt.Errorf("no writer available for sending requests")
	}
	return s.writer, s.done, nil
}

// markStopped closes server-initiated sends for gen. A newer SetWriter
// leaves its writer in place.
func (s *stdioSession) markStopped(gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.generation != gen {
		return
	}
	if s.done != nil && !s.closed {
		close(s.done)
	}
	s.closed = true
	s.writer = nil
	s.notifications = nil
}

var (
	_ ClientSession          = (*stdioListener)(nil)
	_ SessionWithLogging     = (*stdioListener)(nil)
	_ SessionWithClientInfo  = (*stdioListener)(nil)
	_ SessionWithSampling    = (*stdioListener)(nil)
	_ SessionWithElicitation = (*stdioListener)(nil)
	_ SessionWithRoots       = (*stdioListener)(nil)
)

var stdioSessionInstance = stdioSession{
	pendingRequests:     make(map[int64]chan *samplingResponse),
	pendingElicitations: make(map[int64]chan *elicitationResponse),
	pendingRoots:        make(map[int64]chan *rootsResponse),
}

// NewStdioServer creates a new stdio server wrapper around an MCPServer.
// It initializes the server with a default error logger that discards all output.
func NewStdioServer(server *MCPServer) *StdioServer {
	return &StdioServer{
		server: server,
		errLogger: log.New(
			os.Stderr,
			"",
			log.LstdFlags,
		), // Default to discarding logs
		workerPoolSize: 5,   // Default worker pool size
		queueSize:      100, // Default queue size
	}
}

// SetErrorLogger configures where error messages from the StdioServer are logged.
// The provided logger will receive all error messages generated during server operation.
func (s *StdioServer) SetErrorLogger(logger *log.Logger) {
	s.errLogger = logger
}

// SetContextFunc sets a function that will be called to customise the context
// to the server. Note that the stdio server uses the same context for all requests,
// so this function will only be called once per server instance.
func (s *StdioServer) SetContextFunc(fn StdioContextFunc) {
	s.contextFunc = fn
}

// handleNotifications continuously processes notifications from the session's notification channel
// and writes them to the provided output. On cancellation it finishes any write or
// flush already in progress so queued notifications in that flush precede the response.
// Any errors encountered while writing notifications are logged but do not stop the handler.
func (s *StdioServer) handleNotifications(ctx context.Context, stdout io.Writer, notifications <-chan mcp.JSONRPCNotification, flusher *notificationFlusher) {
	defer close(flusher.stopped)
	write := func(notification mcp.JSONRPCNotification) {
		if err := s.writeResponse(notification, stdout); err != nil {
			s.errLogger.Printf("Error writing notification: %v", err)
		}
	}
	for {
		if ctx.Err() != nil {
			return
		}
		select {
		case notification := <-notifications:
			write(notification)
		case done := <-flusher.requests:
			// A response is about to be written: write the notifications
			// its handler queued first, so none follows the response. Only
			// those already queued: this goroutine is the channel's only
			// reader, so the count can't shrink, and later notifications
			// can't hold the response back.
			for n := len(notifications); n > 0; n-- {
				write(<-notifications)
			}
			close(done)
		case <-ctx.Done():
			return
		}
	}
}

// processInputStream continuously reads and processes messages from the input stream.
// It handles EOF gracefully as a normal termination condition.
// The function returns when either:
// - The context is cancelled (returns context.Err())
// - EOF is encountered (returns nil)
// - An error occurs while reading or processing messages (returns the error)
func (s *StdioServer) processInputStream(ctx context.Context, reader *bufio.Reader, stdout io.Writer) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		line, err := s.readNextLine(ctx, reader)
		if err != nil {
			if err == io.EOF {
				// The final message may arrive without a trailing newline.
				if strings.TrimSpace(line) != "" {
					if err := s.processMessage(ctx, line, stdout); err != nil && err != io.EOF {
						s.errLogger.Printf("Error handling message: %v", err)
						return err
					}
				}
				return nil
			}
			s.errLogger.Printf("Error reading input: %v", err)
			return err
		}

		if err := s.processMessage(ctx, line, stdout); err != nil {
			if err == io.EOF {
				return nil
			}
			s.errLogger.Printf("Error handling message: %v", err)
			return err
		}
	}
}

// toolCallWorker processes tool calls from the queue until Listen closes it.
//
// It does not stop on context cancellation: Listen cancels the request
// context when input ends and only then closes the queue, so a worker that
// returned on ctx.Done() could leave accepted calls unanswered. Calls still
// queued at that point run with the cancelled context and get a response.
func (s *StdioServer) toolCallWorker() {
	defer s.workerWg.Done()

	for work := range s.toolCallQueue {
		if err := s.handleRequest(work.ctx, work.id, work.message, work.writer, work.finish, work.after); err != nil {
			s.errLogger.Printf("Error writing tool response: %v", err)
		}
	}
}

// incomingWorker handles the client's notifications one at a time, in the
// order they arrived, until Listen closes the queue. Those still queued when
// ctx is cancelled are dropped, like input that was not read yet.
func (s *StdioServer) incomingWorker(ctx context.Context, writer io.Writer) {
	for notification := range s.incoming {
		if ctx.Err() == nil {
			// Only an invalid notification gets a response.
			if response := s.handleMessage(ctx, nil, notification.message, nil); response != nil {
				if err := s.writeResponse(response, writer); err != nil {
					s.errLogger.Printf("Error writing notification error: %v", err)
				}
			}
		}
		close(notification.handled)
	}
}

// readNextLine reads a single line from the input reader in a context-aware manner.
// It uses channels to make the read operation cancellable via context.
// Returns the read line and any error encountered. If the context is cancelled,
// returns an empty string and the context's error. EOF is returned when the input
// stream is closed.
func (s *StdioServer) readNextLine(ctx context.Context, reader *bufio.Reader) (string, error) {
	type result struct {
		line string
		err  error
	}

	resultCh := make(chan result, 1)

	go func() {
		line, err := reader.ReadString('\n')
		resultCh <- result{line: line, err: err}
	}()

	select {
	case <-ctx.Done():
		return "", nil
	case res := <-resultCh:
		return res.line, res.err
	}
}

// Listen starts listening for JSON-RPC messages on the provided input and writes responses to the provided output.
// It runs until the context is cancelled or an error occurs.
// Returns an error if there are issues with reading input or writing output.
// A context that is already cancelled returns ctx.Err() before a session is
// registered. A second call while this one is still running returns
// ErrStdioServerListening. When input processing ends, server-initiated
// requests on the stdio session fail with ErrStdioServerClosed before Listen
// waits for handlers to finish. A later Listen installs a new writer.
// Caller-context cancellation, including cancellation inherited from Listen's
// context, can release a waiting request with ctx.Err() before listener closure
// is observed. Once closure is observed, ErrStdioServerClosed takes precedence
// over context cancellation. Tasks started over the listener are cancelled
// when Listen returns.
//
// Listen waits for the notification writer to stop. A flush already in progress
// can write its queued notifications after cancellation. If stdout blocks, the
// caller must unblock it before Listen can return.
func (s *StdioServer) Listen(
	ctx context.Context,
	stdin io.Reader,
	stdout io.Writer,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.listenMu.Lock()
	if s.listening {
		s.listenMu.Unlock()
		return ErrStdioServerListening
	}
	if err := ctx.Err(); err != nil {
		s.listenMu.Unlock()
		return err
	}
	s.listening = true
	s.listenMu.Unlock()

	var (
		writeGen uint64
		armed    bool
	)
	defer func() {
		if armed {
			stdioSessionInstance.markStopped(writeGen)
		}
		s.listenMu.Lock()
		s.listening = false
		s.listenMu.Unlock()
	}()

	// Initialize the tool call queue
	s.toolCallQueue = make(chan *toolCallWork, s.queueSize)
	s.rejectionSlots = make(chan struct{}, s.queueSize)

	session := &stdioListener{
		stdioSession:  &stdioSessionInstance,
		notifications: make(chan mcp.JSONRPCNotification, 100),
	}
	if err := s.server.RegisterSession(ctx, session); err != nil {
		return fmt.Errorf("register session: %w", err)
	}
	tasksCtx, cancelTasks := context.WithCancel(context.Background())
	defer cancelTasks()
	defer s.server.UnregisterSession(ctx, session.SessionID())
	ctx = s.server.WithContext(ctx, session)
	ctx = withTaskLifetime(ctx, tasksCtx)

	// Set the writer for sending requests to the client
	stdioSessionInstance.setNotifications(session.notifications)
	writeGen = stdioSessionInstance.SetWriter(&lockedWriter{mu: &s.writeMu, w: stdout})
	armed = true

	// Add in any custom context.
	if s.contextFunc != nil {
		ctx = s.contextFunc(ctx)
	}

	// Requests are served on their own goroutines. Cancelling this context when
	// input processing ends releases any handler still blocked on it, so none
	// outlives the session it was registered against.
	ctx, cancelRequests := context.WithCancel(ctx)
	defer cancelRequests()

	reader := bufio.NewReader(stdin)

	// Start worker pool for tool calls
	for i := 0; i < s.workerPoolSize; i++ {
		s.workerWg.Add(1)
		go s.toolCallWorker()
	}

	// Start handling the client's notifications
	s.incoming = make(chan *incomingNotification, incomingNotificationQueueSize)
	s.lastIncoming = nil
	var incomingWg sync.WaitGroup
	incomingWg.Go(func() { s.incomingWorker(ctx, stdout) })

	// Start notification handler
	flusher := &notificationFlusher{
		requests: make(chan chan struct{}),
		stopped:  make(chan struct{}),
	}
	s.notifyFlush.Store(flusher)
	go s.handleNotifications(ctx, stdout, session.notifications, flusher)

	// Process input stream
	err := s.processInputStream(ctx, reader, stdout)

	// Shutdown workers gracefully
	stdioSessionInstance.markStopped(writeGen)
	// Notifications read before the input ended are still handled, with a
	// context that is not cancelled yet.
	close(s.incoming)
	incomingWg.Wait()
	cancelRequests()
	close(s.toolCallQueue)
	s.workerWg.Wait()
	s.requestWg.Wait()
	// A notification write may still be using the caller's stdout.
	<-flusher.stopped

	return err
}

// processMessage handles a single JSON-RPC message and writes the response.
// It parses the message, processes it through the wrapped MCPServer, and writes any response.
// Returns an error if there are issues with message processing or response writing.
func (s *StdioServer) processMessage(
	ctx context.Context,
	line string,
	writer io.Writer,
) error {
	// If line is empty, likely due to ctx cancellation
	if len(line) == 0 {
		return nil
	}

	// Parse the message as raw JSON
	var rawMessage json.RawMessage
	if err := json.Unmarshal([]byte(line), &rawMessage); err != nil {
		response := createErrorResponse(nil, mcp.PARSE_ERROR, "Parse error")
		return s.writeResponse(response, writer)
	}

	// Check if this is a response to a sampling request
	if s.handleSamplingResponse(rawMessage) {
		return nil
	}

	// Check if this is a response to an elicitation request
	if s.handleElicitationResponse(rawMessage) {
		return nil
	}

	// Check if this is a response to an list roots request
	if s.handleListRootsResponse(rawMessage) {
		return nil
	}

	// Check if this is a tool call that might need sampling (and thus should be processed concurrently)
	var baseMessage struct {
		Method string        `json:"method"`
		ID     mcp.RequestId `json:"id"`
	}
	parsed := json.Unmarshal(rawMessage, &baseMessage) == nil
	if !parsed {
		var invalidIDMessage struct {
			Method string          `json:"method"`
			ID     json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(rawMessage, &invalidIDMessage); err == nil && invalidIDMessage.Method == string(mcp.MethodToolsCall) {
			var id mcp.RequestId
			if err := json.Unmarshal(invalidIDMessage.ID, &id); err != nil {
				return s.writeResponse(createErrorResponse(nil, mcp.INVALID_REQUEST, "Invalid request id"), writer)
			}
		}
	}
	// A message without a method is a response, whose id belongs to the
	// server's requests and may equal the id of a client request in flight.
	if parsed && !baseMessage.ID.IsNil() && baseMessage.Method != "" {
		// Register before handing the request off, so even queued calls
		// can receive cancellation notifications.
		id := baseMessage.ID.Value()
		reqCtx, finish := s.server.startRequest(ctx, inflightKey(ctx, id))
		if finish == nil {
			// Keep reading cancellation notifications and EOF if stdout blocks.
			s.requestWg.Go(func() {
				if err := s.writeResponse(duplicateRequestIDError(), writer); err != nil {
					s.errLogger.Printf("Error writing duplicate request response: %v", err)
				}
			})
			return nil
		}
		if baseMessage.Method == string(mcp.MethodToolsCall) {
			select {
			case s.toolCallQueue <- &toolCallWork{
				ctx:     reqCtx,
				id:      id,
				message: rawMessage,
				writer:  writer,
				finish:  finish,
				after:   s.lastIncoming,
			}:
				return nil
			case <-ctx.Done():
				finish()
				return ctx.Err()
			default:
				slots := s.rejectionSlots
				select {
				case slots <- struct{}{}:
				default:
					finish()
					return ErrStdioServerOverloaded
				}
				s.errLogger.Printf("Tool call queue full, rejecting request")
				s.requestWg.Go(func() {
					defer func() { <-slots }()
					defer finish()
					response := createErrorResponse(id, mcp.INTERNAL_ERROR, "Tool call queue is full")
					if err := s.writeResponse(response, writer); err != nil {
						s.errLogger.Printf("Error writing tool queue full response: %v", err)
					}
				})
				return nil
			}
		}

		// A blocking handler such as subscriptions/listen must not stall
		// the read loop.
		after := s.lastIncoming
		s.requestWg.Go(func() {
			if err := s.handleRequest(reqCtx, id, rawMessage, writer, finish, after); err != nil {
				s.errLogger.Printf("Error writing request response: %v", err)
			}
		})
		return nil
	}

	// Notifications carry no response and must not queue behind a request. A
	// cancellation is handled right here, so it does not queue behind another
	// notification either.
	if parsed && baseMessage.Method != "" && baseMessage.Method != string(mcp.MethodNotificationCancelled) {
		notification := &incomingNotification{message: rawMessage, handled: make(chan struct{})}
		select {
		case s.incoming <- notification:
			s.lastIncoming = notification.handled
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	response := s.handleMessage(ctx, baseMessage.ID.Value(), rawMessage, nil)

	// Only write response if there is one (not for notifications)
	if response != nil {
		if err := s.writeResponse(response, writer); err != nil {
			return fmt.Errorf("failed to write response: %w", err)
		}
	}

	return nil
}

// handleMessage dispatches a message, recovering a panicking handler so that
// it can't end the process. A request gets an INTERNAL_ERROR response
// carrying its id; a notification (nil id) gets no response at all.
func (s *StdioServer) handleMessage(ctx context.Context, id any, rawMessage json.RawMessage, finish func()) (response mcp.JSONRPCMessage) {
	if finish != nil {
		defer finish()
	}
	defer func() {
		if r := recover(); r != nil {
			s.errLogger.Printf("panic recovered in stdio message handler: %v", r)
			if id != nil {
				response = createErrorResponse(id, mcp.INTERNAL_ERROR, fmt.Sprintf("internal panic: %v", r))
			}
		}
	}()
	return s.server.handleMessage(ctx, rawMessage, finish != nil)
}

// handleRequest serves one JSON-RPC request and writes its response. id is the
// request's JSON-RPC id, so a recovered panic stays correlatable by the client.
// after, when not nil, is closed once the notifications that arrived before the
// request are handled; the request waits for it, so it sees their effects.
func (s *StdioServer) handleRequest(ctx context.Context, id any, rawMessage json.RawMessage, writer io.Writer, finish func(), after <-chan struct{}) error {
	if after != nil {
		select {
		case <-after:
		case <-ctx.Done():
		}
	}
	response := s.handleMessage(ctx, id, rawMessage, finish)
	if response == nil {
		return nil
	}
	s.notifyFlush.Load().flush()
	return s.writeResponse(response, writer)
}

// handleSamplingResponse checks if the message is a response to a sampling request
// and routes it to the appropriate pending request channel.
func (s *StdioServer) handleSamplingResponse(rawMessage json.RawMessage) bool {
	return stdioSessionInstance.handleSamplingResponse(rawMessage)
}

// handleSamplingResponse handles incoming sampling responses for this session
func (s *stdioSession) handleSamplingResponse(rawMessage json.RawMessage) bool {
	// Try to parse as a JSON-RPC response
	var response struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.Number     `json:"id"`
		Result  json.RawMessage `json:"result,omitempty"`
		Error   *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error,omitempty"`
	}

	if err := json.Unmarshal(rawMessage, &response); err != nil {
		return false
	}
	// Parse the ID as int64
	idInt64, err := response.ID.Int64()
	if err != nil || (response.Result == nil && response.Error == nil) {
		return false
	}

	// Look for a pending request with this ID
	s.pendingMu.RLock()
	responseChan, exists := s.pendingRequests[idInt64]
	s.pendingMu.RUnlock()

	if !exists {
		return false
	} // Parse and send the response
	samplingResp := &samplingResponse{}

	if response.Error != nil {
		samplingResp.err = fmt.Errorf("sampling request failed: %s", response.Error.Message)
	} else {
		var result mcp.CreateMessageResult
		if err := json.Unmarshal(response.Result, &result); err != nil {
			samplingResp.err = fmt.Errorf("failed to unmarshal sampling response: %w", err)
		} else {
			// Parse content from map[string]any to proper Content type (TextContent, ImageContent, AudioContent)
			content, err := mcp.ParseSamplingContent(result.Content)
			if err != nil {
				samplingResp.err = fmt.Errorf("failed to parse sampling response content: %w", err)
			} else {
				result.Content = content
				samplingResp.result = &result
			}
		}
	}

	// Send the response (non-blocking)
	select {
	case responseChan <- samplingResp:
	default:
		// Channel is full or closed, ignore
	}

	return true
}

// handleElicitationResponse checks if the message is a response to an elicitation request
// and routes it to the appropriate pending request channel.
func (s *StdioServer) handleElicitationResponse(rawMessage json.RawMessage) bool {
	return stdioSessionInstance.handleElicitationResponse(rawMessage)
}

// handleElicitationResponse handles incoming elicitation responses for this session
func (s *stdioSession) handleElicitationResponse(rawMessage json.RawMessage) bool {
	// Try to parse as a JSON-RPC response
	var response struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.Number     `json:"id"`
		Result  json.RawMessage `json:"result,omitempty"`
		Error   *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error,omitempty"`
	}

	if err := json.Unmarshal(rawMessage, &response); err != nil {
		return false
	}
	// Parse the ID as int64
	id, err := response.ID.Int64()
	if err != nil || (response.Result == nil && response.Error == nil) {
		return false
	}

	// Check if we have a pending elicitation request with this ID
	s.pendingMu.RLock()
	responseChan, exists := s.pendingElicitations[id]
	s.pendingMu.RUnlock()

	if !exists {
		return false
	}

	// Parse and send the response
	elicitationResp := &elicitationResponse{}

	if response.Error != nil {
		elicitationResp.err = fmt.Errorf("elicitation request failed: %s", response.Error.Message)
	} else {
		var result mcp.ElicitationResult
		if err := json.Unmarshal(response.Result, &result); err != nil {
			elicitationResp.err = fmt.Errorf("failed to unmarshal elicitation response: %w", err)
		} else {
			elicitationResp.result = &result
		}
	}

	// Send the response (non-blocking)
	select {
	case responseChan <- elicitationResp:
	default:
		// Channel is full or closed, ignore
	}

	return true
}

// handleListRootsResponse checks if the message is a response to an list roots request
// and routes it to the appropriate pending request channel.
func (s *StdioServer) handleListRootsResponse(rawMessage json.RawMessage) bool {
	return stdioSessionInstance.handleListRootsResponse(rawMessage)
}

// handleListRootsResponse handles incoming list root responses for this session
func (s *stdioSession) handleListRootsResponse(rawMessage json.RawMessage) bool {
	// Try to parse as a JSON-RPC response
	var response struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.Number     `json:"id"`
		Result  json.RawMessage `json:"result,omitempty"`
		Error   *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error,omitempty"`
	}

	if err := json.Unmarshal(rawMessage, &response); err != nil {
		return false
	}
	// Parse the ID as int64
	id, err := response.ID.Int64()
	if err != nil || (response.Result == nil && response.Error == nil) {
		return false
	}

	// Check if we have a pending list root request with this ID
	s.pendingMu.RLock()
	responseChan, exists := s.pendingRoots[id]
	s.pendingMu.RUnlock()

	if !exists {
		return false
	}

	// Parse and send the response
	rootsResp := &rootsResponse{}

	if response.Error != nil {
		rootsResp.err = fmt.Errorf("list root request failed: %s", response.Error.Message)
	} else {
		var result mcp.ListRootsResult
		if err := json.Unmarshal(response.Result, &result); err != nil {
			rootsResp.err = fmt.Errorf("failed to unmarshal list root response: %w", err)
		} else {
			rootsResp.result = &result
		}
	}

	// Send the response (non-blocking)
	select {
	case responseChan <- rootsResp:
	default:
		// Channel is full or closed, ignore
	}

	return true
}

// writeResponse marshals and writes a JSON-RPC response message followed by a newline.
// Returns an error if marshaling or writing fails.
func (s *StdioServer) writeResponse(
	response mcp.JSONRPCMessage,
	writer io.Writer,
) error {
	responseBytes, err := marshalResponse(response)
	if err != nil {
		return err
	}

	// Protect concurrent writes
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	// Write response followed by newline
	if _, err := fmt.Fprintf(writer, "%s\n", responseBytes); err != nil {
		return err
	}

	return nil
}

// lockedWriter writes to w while holding mu. The stdio session sends its
// requests to the client through it, so they take the same lock as the
// server's responses and notifications.
type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (lw *lockedWriter) Write(p []byte) (int, error) {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	return lw.w.Write(p)
}

// ServeStdio is a convenience function that creates and starts a StdioServer with os.Stdin and os.Stdout.
// It sets up signal handling for graceful shutdown on SIGTERM and SIGINT, and removes it before returning.
// Returns an error if the server encounters any issues during operation.
func ServeStdio(server *MCPServer, opts ...StdioOption) error {
	s := NewStdioServer(server)

	for _, opt := range opts {
		opt(s)
	}

	// stop restores the previous signal behavior, so once ServeStdio has
	// returned, SIGTERM and SIGINT reach the program as they did before.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	return s.Listen(ctx, os.Stdin, os.Stdout)
}

// Package server provides MCP (Model Context Protocol) server implementations.
package server

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/tracing"
)

// resourceEntry holds both a resource and its handler
type resourceEntry struct {
	resource mcp.Resource
	handler  ResourceHandlerFunc
}

// resourceTemplateEntry holds both a template and its handler, plus the
// order it was registered in. handleReadResource uses order to pick a
// deterministic winner when a URI matches more than one global template:
// Go map iteration order is randomized per-process, so ranging over
// resourceTemplates directly (as before) picked an arbitrary match that
// could differ between otherwise-identical calls.
type resourceTemplateEntry struct {
	template mcp.ResourceTemplate
	handler  ResourceTemplateHandlerFunc
	order    int
}

// taskEntry holds task state and associated data
type taskEntry struct {
	task       mcp.Task
	sessionID  string
	stdioOwner *stdioListener     // The session ID alone is reused across Listen calls.
	toolName   string             // Name of the tool that created this task
	createdAt  time.Time          // When the task was created (for metrics)
	modernTask bool               // Whether the task was created by a modern (SEP-2663) request
	result     any                // The actual result once completed
	resultErr  error              // Error if task failed
	cancelFunc context.CancelFunc // Function to cancel the task
	done       chan struct{}      // Channel to signal task completion
	completed  bool               // Whether the task has been completed (guards done channel closure)
	// inputResponses holds responses delivered via tasks/update (SEP-2663).
	inputResponses mcp.InputResponses
	// inputReady is signalled when all outstanding input requests are answered.
	inputReady chan struct{}
	// inputRequests holds the pending input requests the task is waiting on
	// when it is in the input_required state.
	inputRequests mcp.InputRequests
	// deliveredInputKeys records keys published during this task's lifetime.
	// Keys must not be reused in a later input round.
	deliveredInputKeys map[string]struct{}
	// createdHookDone, under tasksMu, says the created hook has returned;
	// until then the hook of a completion or cancellation waits in
	// pendingHooks, which createTask runs after the created hook. A task's
	// hooks so keep their order with no lock held across hook code: a hook
	// that cancels its own task does not wait for itself.
	createdHookDone bool
	pendingHooks    []func()
}

// ServerOption is a function that configures an MCPServer.
type ServerOption func(*MCPServer)

// ResourceHandlerFunc is a function that returns resource contents.
type ResourceHandlerFunc func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error)

// ResourceTemplateHandlerFunc is a function that returns a resource template.
type ResourceTemplateHandlerFunc func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error)

// PromptHandlerFunc handles prompt requests with given arguments.
type PromptHandlerFunc func(ctx context.Context, request mcp.GetPromptRequest) (*mcp.GetPromptResult, error)

// ToolHandlerFunc handles tool calls with given arguments.
type ToolHandlerFunc func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error)

// TaskToolHandlerFunc handles tool calls that execute asynchronously.
// It returns immediately with task creation info; the actual result is
// retrieved later via tasks/result.
type TaskToolHandlerFunc func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error)

// ToolHandlerMiddleware is a middleware function that wraps a ToolHandlerFunc.
type ToolHandlerMiddleware func(ToolHandlerFunc) ToolHandlerFunc

// ResourceHandlerMiddleware is a middleware function that wraps a ResourceHandlerFunc.
type ResourceHandlerMiddleware func(ResourceHandlerFunc) ResourceHandlerFunc

// ToolFilterFunc is a function that filters tools based on context, typically
// using session information. Filters are applied both when listing tools
// (tools/list) and when calling tools (tools/call), so a filtered-out tool
// cannot be discovered or invoked. During tools/call, filters receive only the
// requested tool to keep the call-time access check off the full-list hot path.
type ToolFilterFunc func(ctx context.Context, tools []mcp.Tool) []mcp.Tool

// PromptHandlerMiddleware is a middleware function that wraps a PromptHandlerFunc.
type PromptHandlerMiddleware func(PromptHandlerFunc) PromptHandlerFunc

// PromptFilterFunc is a function that filters prompts based on context,
// typically using session information. Filters are applied both when listing
// prompts (prompts/list) and when retrieving prompts (prompts/get), so a
// filtered-out prompt cannot be discovered or accessed. During prompts/get,
// filters receive only the requested prompt to keep the get-time access check
// off the full-list hot path.
type PromptFilterFunc func(ctx context.Context, prompts []mcp.Prompt) []mcp.Prompt

// ServerTool combines a Tool with its ToolHandlerFunc.
type ServerTool struct {
	Tool    mcp.Tool
	Handler ToolHandlerFunc
}

// ServerTaskTool combines a Tool with its TaskToolHandlerFunc.
type ServerTaskTool struct {
	Tool    mcp.Tool
	Handler TaskToolHandlerFunc
}

// ServerPrompt combines a Prompt with its handler function.
type ServerPrompt struct {
	Prompt  mcp.Prompt
	Handler PromptHandlerFunc
}

// ServerResource combines a Resource with its handler function.
type ServerResource struct {
	Resource mcp.Resource
	Handler  ResourceHandlerFunc
}

// ServerResourceTemplate combines a ResourceTemplate with its handler function.
type ServerResourceTemplate struct {
	Template mcp.ResourceTemplate
	Handler  ResourceTemplateHandlerFunc
}

// serverKey is the context key for storing the server instance
type serverKey struct{}

// ServerFromContext retrieves the MCPServer instance from a context
func ServerFromContext(ctx context.Context) *MCPServer {
	if srv, ok := ctx.Value(serverKey{}).(*MCPServer); ok {
		return srv
	}
	return nil
}

// UnparsableMessageError is attached to the RequestError when json.Unmarshal
// fails on the request.
type UnparsableMessageError struct {
	message json.RawMessage
	method  mcp.MCPMethod
	err     error
}

func (e *UnparsableMessageError) Error() string {
	return fmt.Sprintf("unparsable %s request: %s", e.method, e.err)
}

func (e *UnparsableMessageError) Unwrap() error {
	return e.err
}

func (e *UnparsableMessageError) GetMessage() json.RawMessage {
	return e.message
}

func (e *UnparsableMessageError) GetMethod() mcp.MCPMethod {
	return e.method
}

// paramsErrorCode returns the JSON-RPC error code for a request whose
// params failed to decode into the method's parameter type. A params value
// that is not an object or array at all (a string, a number, a boolean) is
// not a valid Request object, so it keeps INVALID_REQUEST. Any other decode
// failure — an object or array whose contents do not fit the parameter
// type — is INVALID_PARAMS: by the time the typed request is unmarshalled,
// jsonrpc, id and method have already been parsed, so only the params can
// be at fault.
func paramsErrorCode(message json.RawMessage) int {
	var envelope struct {
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(message, &envelope); err != nil {
		return mcp.INVALID_REQUEST
	}
	params := strings.TrimSpace(string(envelope.Params))
	if len(params) == 0 {
		return mcp.INVALID_REQUEST
	}
	if params[0] == '{' || params[0] == '[' {
		return mcp.INVALID_PARAMS
	}
	return mcp.INVALID_REQUEST
}

// RequestError is an error that can be converted to a JSON-RPC error.
// Implements Unwrap() to allow inspecting the error chain.
type requestError struct {
	id   any
	code int
	err  error
	// message, when set, is sent instead of err.Error().
	message *string
	// data, when set, is sent as the data member of the JSON-RPC error.
	data any
}

func (e *requestError) Error() string {
	return fmt.Sprintf("request error: %s", e.err)
}

func (e *requestError) ToJSONRPCError() mcp.JSONRPCError {
	message := e.err.Error()
	if e.message != nil {
		message = *e.message
	}
	return mcp.JSONRPCError{
		JSONRPC: mcp.JSONRPC_VERSION,
		ID:      mcp.NewRequestId(e.id),
		Error:   mcp.NewJSONRPCErrorDetails(e.code, message, e.data),
	}
}

func (e *requestError) Unwrap() error {
	return e.err
}

// missingExtensionData builds the error data naming the required extension.
func missingExtensionData(extension string) any {
	return map[string]any{
		"capability": extension,
		"requiredCapabilities": map[string]any{
			"extensions": map[string]any{
				extension: map[string]any{},
			},
		},
	}
}

// NotificationHandlerFunc handles incoming notifications.
type NotificationHandlerFunc func(ctx context.Context, notification mcp.JSONRPCNotification)

// MCPServer implements a Model Context Protocol server that can handle various types of requests
// including resources, prompts, and tools.
type MCPServer struct {
	// Separate mutexes for different resource types
	resourcesMu            sync.RWMutex
	resourceMiddlewareMu   sync.RWMutex
	promptsMu              sync.RWMutex
	toolsMu                sync.RWMutex
	toolMiddlewareMu       sync.RWMutex
	promptMiddlewareMu     sync.RWMutex
	notificationHandlersMu sync.RWMutex
	capabilitiesMu         sync.RWMutex
	toolFiltersMu          sync.RWMutex
	promptFiltersMu        sync.RWMutex
	tasksMu                sync.RWMutex
	sessionToolsMu         sync.Mutex // Protects complete session tool read-modify-write operations.

	// Test-only checkpoint configured before the server is used concurrently.
	beforeCapabilityRegistration func()

	name              string
	version           string
	implementation    mcp.Implementation
	instructions      string
	resources         map[string]resourceEntry
	resourceTemplates map[string]resourceTemplateEntry
	// nextResourceTemplateOrder assigns each resourceTemplateEntry its order
	// (see resourceTemplateEntry.order) as it is registered, under resourcesMu.
	nextResourceTemplateOrder  int
	prompts                    map[string]mcp.Prompt
	promptHandlers             map[string]PromptHandlerFunc
	tools                      map[string]ServerTool
	taskTools                  map[string]ServerTaskTool
	toolHandlerMiddlewares     []ToolHandlerMiddleware
	resourceHandlerMiddlewares []ResourceHandlerMiddleware
	promptHandlerMiddlewares   []PromptHandlerMiddleware
	toolFilters                []ToolFilterFunc
	promptFilters              []PromptFilterFunc
	notificationHandlers       map[string]NotificationHandlerFunc
	promptCompletionProvider   PromptCompletionProvider
	resourceCompletionProvider ResourceCompletionProvider
	capabilities               serverCapabilities
	cacheHints                 map[mcp.MCPMethod]cacheHints
	// toolHeaderBindings holds each registered tool's x-mcp-header bindings,
	// extracted once at registration so a tools/call never re-reads the input
	// schema. Keyed like tools and taskTools and kept in step with them under
	// toolsMu; session tools are not cached here.
	toolHeaderBindings map[string][]mcp.ParamHeaderBinding
	// toolNames is the sorted union of tools and taskTools, built lazily and
	// invalidated under toolsMu. Session tools and filter results are never cached.
	toolNames []toolName
	// allowServerInitiatedRequests keeps RequestSampling, RequestElicitation,
	// and RequestRoots usable against clients speaking protocol version
	// 2026-07-28 or later. See WithLegacyServerInitiatedRequests.
	allowServerInitiatedRequests bool
	paginationLimit              *int
	toolResultSizeLimit          int
	sessions                     sync.Map
	listenSessions               sync.Map // see registerListenSession
	hooks                        *Hooks
	taskHooks                    *TaskHooks
	tasks                        map[string]*taskEntry
	expiredTasks                 map[string]time.Time // Tracks recently expired task IDs with expiration timestamp
	maxConcurrentTasks           *int                 // Optional limit on concurrent running tasks
	defaultTaskTTLMs             *int64               // Fallback TTL applied when client supplies none
	activeTasks                  int                  // Current count of running (non-terminal) tasks
	inflightCancels              sync.Map             // inflightRequestKey -> context.CancelFunc
	inputValidator               *inputSchemaValidator
	outputValidator              *outputSchemaValidator
	strictInputSchemaDefault     bool
	tracer                       tracing.Tracer
	propagator                   tracing.Propagator
	metaPropagator               tracing.MetaPropagator
	requestLogger                *slog.Logger
	// rateLimit, when set by WithRateLimit, admits tools/call requests.
	rateLimit *rateLimitStore
}

// WithCacheHints sets the default SEP-2549 caching hints advertised on
// tools/list, prompts/list, resources/list, resources/templates/list,
// resources/read, and server/discover results.
//
// ttlMs is a freshness hint in milliseconds: clients may reuse a cached
// response for that long before re-fetching. Zero, the default, asks clients
// to revalidate every time. scope controls whether shared intermediaries may
// cache the response across authorization contexts.
//
// The hints are only emitted to clients using protocol version 2026-07-28 or
// later, which is where the fields were introduced.
func WithCacheHints(ttlMs int64, scope mcp.CacheScope) ServerOption {
	return func(s *MCPServer) {
		s.capabilitiesMu.Lock()
		defer s.capabilitiesMu.Unlock()
		if s.cacheHints == nil {
			s.cacheHints = make(map[mcp.MCPMethod]cacheHints)
		}
		s.cacheHints[""] = cacheHints{ttlMs: ttlMs, scope: scope}
	}
}

// WithMethodCacheHints sets the SEP-2549 caching hints advertised on the
// result of a single method, overriding any default set by [WithCacheHints].
func WithMethodCacheHints(method mcp.MCPMethod, ttlMs int64, scope mcp.CacheScope) ServerOption {
	return func(s *MCPServer) {
		s.capabilitiesMu.Lock()
		defer s.capabilitiesMu.Unlock()
		if s.cacheHints == nil {
			s.cacheHints = make(map[mcp.MCPMethod]cacheHints)
		}
		s.cacheHints[method] = cacheHints{ttlMs: ttlMs, scope: scope}
	}
}

// WithLegacyServerInitiatedRequests keeps [MCPServer.RequestSampling],
// [MCPServer.RequestElicitation], and [MCPServer.RequestRoots] usable against
// clients speaking protocol version 2026-07-28 or later.
//
// That revision replaced server-initiated requests with multi round-trip
// requests (SEP-2322), so by default those methods return
// [ErrServerInitiatedRequestUnsupported] rather than sending a request the
// client is not obliged to answer. Enabling this option restores the old
// behaviour, which still works over genuinely bidirectional transports such as
// stdio and in-process, but not over stateless Streamable HTTP.
//
// Deprecated: server-initiated requests were removed in protocol version
// 2026-07-28 (SEP-2322). Prefer [InputRequestBuilder], which produces handlers
// that work against clients of either protocol era. This option exists to ease
// migration and will be removed once the deprecation window closes.
func WithLegacyServerInitiatedRequests() ServerOption {
	return func(s *MCPServer) {
		s.allowServerInitiatedRequests = true
	}
}

// WithPaginationLimit sets the maximum page size for list results.
// Zero and negative limits leave the list unpaged.
func WithPaginationLimit(limit int) ServerOption {
	return func(s *MCPServer) {
		s.paginationLimit = &limit
	}
}

// WithToolResultSizeLimit replaces a tool result whose JSON encoding is
// larger than maxBytes with an error result. The oversized payload is not
// sent. The same check runs for a synchronous call and for both task
// execution paths, before the result is stored. Zero and negative limits
// disable the check.
func WithToolResultSizeLimit(maxBytes int) ServerOption {
	return func(s *MCPServer) {
		s.toolResultSizeLimit = maxBytes
	}
}

// serverCapabilities defines the supported features of the MCP server
type serverCapabilities struct {
	tools        *toolCapabilities
	resources    *resourceCapabilities
	prompts      *promptCapabilities
	logging      *bool
	sampling     *bool
	elicitation  *bool
	roots        *bool
	tasks        *taskCapabilities
	completions  *bool
	experimental map[string]any
	extensions   map[string]any
}

// resourceCapabilities defines the supported resource-related features
type resourceCapabilities struct {
	subscribe   bool
	listChanged bool
}

// promptCapabilities defines the supported prompt-related features
type promptCapabilities struct {
	listChanged bool
}

// toolCapabilities defines the supported tool-related features
type toolCapabilities struct {
	listChanged bool
}

// taskCapabilities defines the supported task-related features
type taskCapabilities struct {
	list          bool
	cancel        bool
	toolCallTasks bool
}

// WithResourceCapabilities configures resource-related server capabilities
func WithResourceCapabilities(subscribe, listChanged bool) ServerOption {
	return func(s *MCPServer) {
		// Always create a non-nil capability object
		s.capabilities.resources = &resourceCapabilities{
			subscribe:   subscribe,
			listChanged: listChanged,
		}
	}
}

// WithPromptCompletionProvider sets a custom prompt completion provider
func WithPromptCompletionProvider(provider PromptCompletionProvider) ServerOption {
	return func(s *MCPServer) {
		s.promptCompletionProvider = provider
	}
}

// WithResourceCompletionProvider sets a custom resource completion provider
func WithResourceCompletionProvider(provider ResourceCompletionProvider) ServerOption {
	return func(s *MCPServer) {
		s.resourceCompletionProvider = provider
	}
}

// WithToolHandlerMiddleware allows adding a middleware for the
// tool handler call chain.
func WithToolHandlerMiddleware(
	toolHandlerMiddleware ToolHandlerMiddleware,
) ServerOption {
	return func(s *MCPServer) {
		s.toolMiddlewareMu.Lock()
		s.toolHandlerMiddlewares = append(s.toolHandlerMiddlewares, toolHandlerMiddleware)
		s.toolMiddlewareMu.Unlock()
	}
}

// Use adds one or more tool handler middlewares to the server.
// Middleware is applied in the order added (outermost first), matching net/http convention.
func (s *MCPServer) Use(mw ...ToolHandlerMiddleware) {
	s.toolMiddlewareMu.Lock()
	s.toolHandlerMiddlewares = append(s.toolHandlerMiddlewares, mw...)
	s.toolMiddlewareMu.Unlock()
}

// WithResourceHandlerMiddleware allows adding a middleware for the
// resource handler call chain.
func WithResourceHandlerMiddleware(
	resourceHandlerMiddleware ResourceHandlerMiddleware,
) ServerOption {
	return func(s *MCPServer) {
		s.resourceMiddlewareMu.Lock()
		s.resourceHandlerMiddlewares = append(s.resourceHandlerMiddlewares, resourceHandlerMiddleware)
		s.resourceMiddlewareMu.Unlock()
	}
}

// WithResourceRecovery adds a middleware that recovers from panics in resource handlers.
func WithResourceRecovery() ServerOption {
	return WithResourceHandlerMiddleware(func(next ResourceHandlerFunc) ResourceHandlerFunc {
		return func(ctx context.Context, request mcp.ReadResourceRequest) (result []mcp.ResourceContents, err error) {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf(
						"panic recovered in %s resource handler: %v",
						request.Params.URI,
						r,
					)
				}
			}()
			return next(ctx, request)
		}
	})
}

// WithToolFilter adds a filter function that controls tool visibility and access.
// The filter is applied both when listing tools (tools/list) and when calling
// tools (tools/call). A tool that is filtered out cannot be discovered or
// invoked, ensuring that filters act as an access control boundary rather than
// just a visibility hint. Call-time checks pass only the requested tool to the
// filter, while list-time checks pass the full candidate list.
func WithToolFilter(
	toolFilter ToolFilterFunc,
) ServerOption {
	return func(s *MCPServer) {
		s.toolFiltersMu.Lock()
		s.toolFilters = append(s.toolFilters, toolFilter)
		s.toolFiltersMu.Unlock()
	}
}

// WithPromptHandlerMiddleware allows adding a middleware for the
// prompt handler call chain.
func WithPromptHandlerMiddleware(
	promptHandlerMiddleware PromptHandlerMiddleware,
) ServerOption {
	return func(s *MCPServer) {
		s.promptMiddlewareMu.Lock()
		s.promptHandlerMiddlewares = append(s.promptHandlerMiddlewares, promptHandlerMiddleware)
		s.promptMiddlewareMu.Unlock()
	}
}

// WithPromptFilter adds a filter function that controls prompt visibility and
// access. The filter is applied both when listing prompts (prompts/list) and
// when retrieving a prompt (prompts/get). A prompt that is filtered out cannot
// be discovered or accessed. Get-time checks pass only the requested prompt to
// the filter, while list-time checks pass the full candidate list.
func WithPromptFilter(
	promptFilter PromptFilterFunc,
) ServerOption {
	return func(s *MCPServer) {
		s.promptFiltersMu.Lock()
		s.promptFilters = append(s.promptFilters, promptFilter)
		s.promptFiltersMu.Unlock()
	}
}

// WithRecovery adds a middleware that recovers from panics in tool handlers.
func WithRecovery() ServerOption {
	return WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
		return func(ctx context.Context, request mcp.CallToolRequest) (result *mcp.CallToolResult, err error) {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf(
						"panic recovered in %s tool handler: %v",
						request.Params.Name,
						r,
					)
				}
			}()
			return next(ctx, request)
		}
	})
}

// WithInputSchemaValidation enables server-side validation of tool call
// arguments against each tool's declared inputSchema. When validation fails
// the server returns a tool execution error result (CallToolResult with
// IsError: true) per [SEP-1303] so that the language model receives the
// failure details in its context window and can self-correct (for example,
// when it sends an unknown parameter name).
//
// Validation is opt-in to preserve backwards compatibility with servers whose
// hand-written schemas may not perfectly describe the arguments their handlers
// actually accept. Enabling it is recommended for new servers and for any
// server whose schemas are accurate.
//
// Tools whose input schemas cannot be compiled (malformed JSON Schema) are
// silently skipped, so a single broken schema cannot block tool calls.
//
// [SEP-1303]: https://modelcontextprotocol.io/seps/1303-input-validation-errors-as-tool-execution-errors
func WithInputSchemaValidation() ServerOption {
	return func(s *MCPServer) {
		if s.inputValidator == nil {
			s.inputValidator = newInputSchemaValidator()
		}
	}
}

// WithStrictInputSchemaDefault sets additionalProperties:false on every
// registered tool's input schema when the tool author has not configured the
// field explicitly. Tools published by such a server reject unknown property
// names — at the client (which sees the strict schema in tools/list) and at
// the server when [WithInputSchemaValidation] is also enabled.
//
// Tools that supply [mcp.Tool.RawInputSchema] are not modified: those authors
// have opted out of the structured-schema helpers and own additionalProperties
// themselves. Tools that explicitly call
// [mcp.WithSchemaAdditionalProperties] are left untouched, so a single tool
// can opt back into permissive behaviour while the server default stays
// strict.
//
// The option is independent of [WithInputSchemaValidation]: setting strict
// schemas without server-side enforcement still steers schema-aware clients
// and language models away from unknown arguments.
func WithStrictInputSchemaDefault() ServerOption {
	return func(s *MCPServer) {
		s.strictInputSchemaDefault = true
	}
}

// WithOutputSchemaValidation enables server-side validation of tool call
// results against each tool's declared outputSchema. When a tool returns a
// CallToolResult whose StructuredContent does not conform to the schema, the
// server replaces the result with a tool execution error (CallToolResult with
// IsError: true) so the client never sees a result that violates the
// declared contract.
//
// The MCP tools specification states that when an outputSchema is provided,
// the tool result MUST include structuredContent conforming to that schema.
// Enabling this option enforces that contract at runtime.
//
// Validation is skipped for results whose StructuredContent is nil and for
// error results (IsError: true). Tools whose output schemas cannot be
// compiled (malformed JSON Schema) are silently skipped, matching the
// behaviour of WithInputSchemaValidation, so a single broken schema cannot
// block tool calls.
//
// This option is opt-in to preserve backwards compatibility with servers
// whose hand-written output schemas may not perfectly describe the values
// their handlers actually return. Enabling it is recommended for any server
// whose schemas are accurate.
func WithOutputSchemaValidation() ServerOption {
	return func(s *MCPServer) {
		if s.outputValidator == nil {
			s.outputValidator = newOutputSchemaValidator()
		}
	}
}

// WithHooks allows adding hooks that will be called before or after
// either [all] requests or before / after specific request methods, or else
// prior to returning an error to the client.
func WithHooks(hooks *Hooks) ServerOption {
	return func(s *MCPServer) {
		s.hooks = hooks
	}
}

// GetHooks returns the server's current Hooks instance, or nil if no hooks
// have been configured. The returned pointer can be used to add additional
// hooks via the Add* methods without replacing existing hook registrations.
func (s *MCPServer) GetHooks() *Hooks {
	return s.hooks
}

// WithTaskHooks allows adding hooks for task lifecycle events.
// Use these hooks to monitor task execution, track metrics, and observe
// task-augmented tool behavior.
func WithTaskHooks(taskHooks *TaskHooks) ServerOption {
	return func(s *MCPServer) {
		s.taskHooks = taskHooks
	}
}

// WithMaxConcurrentTasks sets a limit on the maximum number of concurrent running tasks.
// When this limit is reached, attempts to create new tasks will fail with an error.
// If not set (or set to 0), there is no limit on concurrent tasks.
func WithMaxConcurrentTasks(limit int) ServerOption {
	return func(s *MCPServer) {
		s.maxConcurrentTasks = &limit
	}
}

// WithPromptCapabilities configures prompt-related server capabilities
func WithPromptCapabilities(listChanged bool) ServerOption {
	return func(s *MCPServer) {
		// Always create a non-nil capability object
		s.capabilities.prompts = &promptCapabilities{
			listChanged: listChanged,
		}
	}
}

// WithToolCapabilities configures tool-related server capabilities
func WithToolCapabilities(listChanged bool) ServerOption {
	return func(s *MCPServer) {
		// Always create a non-nil capability object
		s.capabilities.tools = &toolCapabilities{
			listChanged: listChanged,
		}
	}
}

// WithLogging enables logging capabilities for the server
func WithLogging() ServerOption {
	return func(s *MCPServer) {
		s.capabilities.logging = mcp.ToBoolPtr(true)
	}
}

// WithElicitation enables elicitation capabilities for the server
func WithElicitation() ServerOption {
	return func(s *MCPServer) {
		s.capabilities.elicitation = mcp.ToBoolPtr(true)
	}
}

// WithRoots returns a ServerOption that enables the roots capability on the MCPServer
func WithRoots() ServerOption {
	return func(s *MCPServer) {
		s.capabilities.roots = mcp.ToBoolPtr(true)
	}
}

// WithTaskCapabilities configures task-related server capabilities
func WithTaskCapabilities(list, cancel, toolCallTasks bool) ServerOption {
	return func(s *MCPServer) {
		// Always create a non-nil capability object
		s.capabilities.tasks = &taskCapabilities{
			list:          list,
			cancel:        cancel,
			toolCallTasks: toolCallTasks,
		}
	}
}

// WithDefaultTaskTTL sets a fallback TTL applied to every task created without
// a client-supplied TTL. Ensures tasks are evicted even when modern SEP-2663
// clients do not pass a task param.
func WithDefaultTaskTTL(ttlMs int64) ServerOption {
	return func(s *MCPServer) {
		if ttlMs > 0 {
			s.defaultTaskTTLMs = &ttlMs
		}
	}
}

// WithInstructions sets the server instructions for the client returned in the initialize response
func WithInstructions(instructions string) ServerOption {
	return func(s *MCPServer) {
		s.instructions = instructions
	}
}

// WithCompletions enables the completion capability
func WithCompletions() ServerOption {
	return func(s *MCPServer) {
		s.capabilities.completions = mcp.ToBoolPtr(true)
	}
}

// WithExperimental sets experimental, non-standard capabilities on the server.
func WithExperimental(experimental map[string]any) ServerOption {
	return func(s *MCPServer) {
		s.capabilities.experimental = experimental
	}
}

// WithExtensions advertises support for optional MCP extensions beyond the
// core protocol, as a map of extension identifier to that extension's settings
// object. An empty object means the extension is supported with no additional
// settings.
//
// Extension identifiers follow the _meta key naming rules, so they carry a
// mandatory prefix - for example "io.modelcontextprotocol/tasks" for the Tasks
// extension, or "io.modelcontextprotocol/ui" for MCP Apps.
//
// Extensions were formalized in protocol version 2026-07-28. When one party
// supports an extension and the other does not, the supporting party must
// either fall back to core protocol behaviour or reject the request.
func WithExtensions(extensions map[string]any) ServerOption {
	return func(s *MCPServer) {
		s.capabilitiesMu.Lock()
		defer s.capabilitiesMu.Unlock()
		merged := maps.Clone(s.capabilities.extensions)
		if merged == nil && extensions != nil {
			merged = make(map[string]any, len(extensions))
		}
		maps.Copy(merged, extensions)
		s.capabilities.extensions = merged
	}
}

// WithTasksExtension advertises support for the MCP Tasks extension
// in the server's capabilities.
func WithTasksExtension() ServerOption {
	return func(s *MCPServer) {
		s.capabilitiesMu.Lock()
		defer s.capabilitiesMu.Unlock()
		s.capabilities.extensions = maps.Clone(s.capabilities.extensions)
		if s.capabilities.extensions == nil {
			s.capabilities.extensions = make(map[string]any)
		}
		s.capabilities.extensions[mcp.ExtensionTasks] = map[string]any{}
	}
}

// WithIcons sets the server icons for the implementation metadata returned
// during initialization. The icons slice and nested Sizes fields are defensively
// copied to prevent external mutation.
func WithIcons(icons ...mcp.Icon) ServerOption {
	return func(s *MCPServer) {
		copied := make([]mcp.Icon, len(icons))
		for i, icon := range icons {
			copied[i] = icon
			if icon.Sizes != nil {
				copied[i].Sizes = make([]string, len(icon.Sizes))
				copy(copied[i].Sizes, icon.Sizes)
			}
		}
		s.implementation.Icons = copied
	}
}

// WithTitle sets the human-readable display title for the server implementation.
func WithTitle(title string) ServerOption {
	return func(s *MCPServer) {
		s.implementation.Title = title
	}
}

// WithDescription sets the description for the server implementation.
func WithDescription(description string) ServerOption {
	return func(s *MCPServer) {
		s.implementation.Description = description
	}
}

// WithWebsiteURL sets the website URL for the server implementation.
func WithWebsiteURL(websiteURL string) ServerOption {
	return func(s *MCPServer) {
		s.implementation.WebsiteURL = websiteURL
	}
}

// NewMCPServer creates a new MCP server instance with the given name, version and options
func NewMCPServer(
	name, version string,
	opts ...ServerOption,
) *MCPServer {
	s := &MCPServer{
		resources:                  make(map[string]resourceEntry),
		resourceTemplates:          make(map[string]resourceTemplateEntry),
		prompts:                    make(map[string]mcp.Prompt),
		promptHandlers:             make(map[string]PromptHandlerFunc),
		tools:                      make(map[string]ServerTool),
		taskTools:                  make(map[string]ServerTaskTool),
		toolHeaderBindings:         make(map[string][]mcp.ParamHeaderBinding),
		toolHandlerMiddlewares:     make([]ToolHandlerMiddleware, 0),
		resourceHandlerMiddlewares: make([]ResourceHandlerMiddleware, 0),
		promptHandlerMiddlewares:   make([]PromptHandlerMiddleware, 0),
		name:                       name,
		version:                    version,
		notificationHandlers:       make(map[string]NotificationHandlerFunc),
		tasks:                      make(map[string]*taskEntry),
		expiredTasks:               make(map[string]time.Time),
		promptCompletionProvider:   &DefaultPromptCompletionProvider{},
		resourceCompletionProvider: &DefaultResourceCompletionProvider{},
		capabilities: serverCapabilities{
			tools:       nil,
			resources:   nil,
			prompts:     nil,
			logging:     nil,
			sampling:    nil,
			elicitation: nil,
			roots:       nil,
			tasks:       nil,
			completions: nil,
		},
		tracer:     tracing.NoopTracer(),
		propagator: tracing.NoopPropagator(),
	}

	for _, opt := range opts {
		opt(s)
	}

	return s
}

// Close releases background resources owned by the server. It currently stops
// the rate-limit reaper installed by [WithRateLimit], so a server that is no
// longer used does not keep a goroutine alive waiting for buckets to refill.
//
// Close is idempotent and does not wait for in-flight calls. It evicts no
// bucket: refill-aware eviction is left as it is, so closing cannot restore
// spent quota early. Calls that still arrive are still limited, but their
// keys are no longer reaped, so a server should not be used after Close.
func (s *MCPServer) Close() error {
	if s.rateLimit != nil {
		s.rateLimit.close()
	}
	return nil
}

// GenerateInProcessSessionID generates a unique session ID for inprocess clients
func (s *MCPServer) GenerateInProcessSessionID() string {
	return GenerateInProcessSessionID()
}

// AddResources registers multiple resources at once
func (s *MCPServer) AddResources(resources ...ServerResource) {
	s.implicitlyRegisterResourceCapabilities()

	s.resourcesMu.Lock()
	for _, entry := range resources {
		s.resources[entry.Resource.URI] = resourceEntry{
			resource: entry.Resource,
			handler:  entry.Handler,
		}
	}
	s.resourcesMu.Unlock()

	// When the list of available resources changes, servers that declared the listChanged capability SHOULD send a notification
	if s.capabilities.resources.listChanged {
		// Send notification to all initialized sessions
		s.SendNotificationToAllClients(mcp.MethodNotificationResourcesListChanged, nil)
	}
}

// SetResources replaces all existing resources with the provided list
func (s *MCPServer) SetResources(resources ...ServerResource) {
	s.implicitlyRegisterResourceCapabilities()
	s.resourcesMu.Lock()
	s.resources = make(map[string]resourceEntry, len(resources))
	for _, item := range resources {
		s.resources[item.Resource.URI] = resourceEntry{resource: item.Resource, handler: item.Handler}
	}
	s.resourcesMu.Unlock()
	if s.capabilities.resources.listChanged {
		s.SendNotificationToAllClients(mcp.MethodNotificationResourcesListChanged, nil)
	}
}

// AddResource registers a new resource and its handler
func (s *MCPServer) AddResource(
	resource mcp.Resource,
	handler ResourceHandlerFunc,
) {
	s.AddResources(ServerResource{Resource: resource, Handler: handler})
}

// DeleteResources removes resources from the server
func (s *MCPServer) DeleteResources(uris ...string) {
	s.resourcesMu.Lock()
	var exists bool
	for _, uri := range uris {
		if _, ok := s.resources[uri]; ok {
			delete(s.resources, uri)
			exists = true
		}
	}
	s.resourcesMu.Unlock()

	// Send notification to all initialized sessions if listChanged capability is enabled and we actually remove a resource
	if exists && s.capabilities.resources != nil && s.capabilities.resources.listChanged {
		s.SendNotificationToAllClients(mcp.MethodNotificationResourcesListChanged, nil)
	}
}

// ListResources returns a copy of the registered resources map.
func (s *MCPServer) ListResources() map[string]*ServerResource {
	s.resourcesMu.RLock()
	defer s.resourcesMu.RUnlock()
	if len(s.resources) == 0 {
		return nil
	}
	resourcesCopy := make(map[string]*ServerResource, len(s.resources))
	for uri, entry := range s.resources {
		resourcesCopy[uri] = &ServerResource{
			Resource: entry.resource,
			Handler:  entry.handler,
		}
	}
	return resourcesCopy
}

// RemoveResource removes a resource from the server
func (s *MCPServer) RemoveResource(uri string) {
	s.resourcesMu.Lock()
	_, exists := s.resources[uri]
	if exists {
		delete(s.resources, uri)
	}
	s.resourcesMu.Unlock()

	// Send notification to all initialized sessions if listChanged capability is enabled and we actually remove a resource
	if exists && s.capabilities.resources != nil && s.capabilities.resources.listChanged {
		s.SendNotificationToAllClients(mcp.MethodNotificationResourcesListChanged, nil)
	}
}

func hasURITemplate(t *mcp.URITemplate) bool {
	return t != nil && t.Template != nil
}

// AddResourceTemplates registers multiple resource templates at once
func (s *MCPServer) AddResourceTemplates(resourceTemplates ...ServerResourceTemplate) {
	s.implicitlyRegisterResourceCapabilities()

	s.resourcesMu.Lock()
	for _, entry := range resourceTemplates {
		if !hasURITemplate(entry.Template.URITemplate) {
			continue
		}
		s.resourceTemplates[entry.Template.URITemplate.Raw()] = resourceTemplateEntry{
			template: entry.Template,
			handler:  entry.Handler,
			order:    s.nextResourceTemplateOrder,
		}
		s.nextResourceTemplateOrder++
	}
	s.resourcesMu.Unlock()

	// When the list of available resources changes, servers that declared the listChanged capability SHOULD send a notification
	if s.capabilities.resources.listChanged {
		// Send notification to all initialized sessions
		s.SendNotificationToAllClients(mcp.MethodNotificationResourcesListChanged, nil)
	}
}

// SetResourceTemplates replaces all existing resource templates with the provided list
func (s *MCPServer) SetResourceTemplates(templates ...ServerResourceTemplate) {
	s.implicitlyRegisterResourceCapabilities()
	s.resourcesMu.Lock()
	s.resourceTemplates = make(map[string]resourceTemplateEntry, len(templates))
	s.nextResourceTemplateOrder = 0
	for _, item := range templates {
		if !hasURITemplate(item.Template.URITemplate) {
			continue
		}
		s.resourceTemplates[item.Template.URITemplate.Raw()] = resourceTemplateEntry{
			template: item.Template,
			handler:  item.Handler,
			order:    s.nextResourceTemplateOrder,
		}
		s.nextResourceTemplateOrder++
	}
	s.resourcesMu.Unlock()
	if s.capabilities.resources.listChanged {
		s.SendNotificationToAllClients(mcp.MethodNotificationResourcesListChanged, nil)
	}
}

// AddResourceTemplate registers a new resource template and its handler
func (s *MCPServer) AddResourceTemplate(
	template mcp.ResourceTemplate,
	handler ResourceTemplateHandlerFunc,
) {
	s.AddResourceTemplates(ServerResourceTemplate{Template: template, Handler: handler})
}

// AddPrompts registers multiple prompts at once
func (s *MCPServer) AddPrompts(prompts ...ServerPrompt) {
	s.implicitlyRegisterPromptCapabilities()

	s.promptsMu.Lock()
	for _, entry := range prompts {
		s.prompts[entry.Prompt.Name] = entry.Prompt
		s.promptHandlers[entry.Prompt.Name] = entry.Handler
	}
	s.promptsMu.Unlock()

	// When the list of available prompts changes, servers that declared the listChanged capability SHOULD send a notification.
	if s.capabilities.prompts.listChanged {
		// Send notification to all initialized sessions
		s.SendNotificationToAllClients(mcp.MethodNotificationPromptsListChanged, nil)
	}
}

// AddPrompt registers a new prompt handler with the given name
func (s *MCPServer) AddPrompt(prompt mcp.Prompt, handler PromptHandlerFunc) {
	s.AddPrompts(ServerPrompt{Prompt: prompt, Handler: handler})
}

// SetPrompts replaces all existing prompts with the provided list
func (s *MCPServer) SetPrompts(prompts ...ServerPrompt) {
	s.implicitlyRegisterPromptCapabilities()
	s.promptsMu.Lock()
	s.prompts = make(map[string]mcp.Prompt, len(prompts))
	s.promptHandlers = make(map[string]PromptHandlerFunc, len(prompts))
	for _, item := range prompts {
		s.prompts[item.Prompt.Name] = item.Prompt
		s.promptHandlers[item.Prompt.Name] = item.Handler
	}
	s.promptsMu.Unlock()
	if s.capabilities.prompts.listChanged {
		s.SendNotificationToAllClients(mcp.MethodNotificationPromptsListChanged, nil)
	}
}

// DeletePrompts removes prompts from the server
func (s *MCPServer) DeletePrompts(names ...string) {
	s.promptsMu.Lock()
	var exists bool
	for _, name := range names {
		if _, ok := s.prompts[name]; ok {
			delete(s.prompts, name)
			delete(s.promptHandlers, name)
			exists = true
		}
	}
	s.promptsMu.Unlock()

	// Send notification to all initialized sessions if listChanged capability is enabled, and we actually remove a prompt
	if exists && s.capabilities.prompts != nil && s.capabilities.prompts.listChanged {
		// Send notification to all initialized sessions
		s.SendNotificationToAllClients(mcp.MethodNotificationPromptsListChanged, nil)
	}
}

// ListPrompts returns a copy of the registered prompts map.
func (s *MCPServer) ListPrompts() map[string]*ServerPrompt {
	s.promptsMu.RLock()
	defer s.promptsMu.RUnlock()
	if len(s.prompts) == 0 {
		return nil
	}
	promptsCopy := make(map[string]*ServerPrompt, len(s.prompts))
	for name, prompt := range s.prompts {
		promptsCopy[name] = &ServerPrompt{
			Prompt:  prompt,
			Handler: s.promptHandlers[name],
		}
	}
	return promptsCopy
}

// applyStrictInputSchemaDefault fills in additionalProperties:false on a
// registered tool's structured input schema when WithStrictInputSchemaDefault
// is set and the author has not configured the field. Tools that ship a
// RawInputSchema are skipped — those bypass the structured-schema helpers
// and own additionalProperties themselves.
func (s *MCPServer) applyStrictInputSchemaDefault(tool *mcp.Tool) {
	if !s.strictInputSchemaDefault {
		return
	}
	if len(tool.RawInputSchema) > 0 {
		return
	}
	if tool.InputSchema.AdditionalProperties != nil {
		return
	}
	tool.InputSchema.AdditionalProperties = false
}

// validateToolHeaderAnnotations rejects a tool definition whose x-mcp-header
// annotations violate the SEP-2243 constraints, rather than emitting headers
// that gateways cannot route on. Servers MUST refuse such definitions.
func validateToolHeaderAnnotations(tool *mcp.Tool) error {
	if err := mcp.ValidateParamHeaderAnnotations(tool); err != nil {
		return fmt.Errorf("tool %q has invalid x-mcp-header annotations: %w", tool.Name, err)
	}
	return nil
}

// AddTool registers a new tool and its handler
func (s *MCPServer) AddTool(tool mcp.Tool, handler ToolHandlerFunc) {
	s.AddTools(ServerTool{Tool: tool, Handler: handler})
}

// AddTaskTool registers a new task tool and its handler
func (s *MCPServer) AddTaskTool(tool mcp.Tool, handler TaskToolHandlerFunc) {
	s.AddTaskTools(ServerTaskTool{Tool: tool, Handler: handler})
}

// Register tool capabilities due to a tool being added.  Default to
// listChanged: true, but don't change the value if we've already explicitly
// registered tools.listChanged false.
func (s *MCPServer) implicitlyRegisterToolCapabilities() {
	s.implicitlyRegisterCapabilities(
		func() bool { return s.capabilities.tools != nil },
		func() { s.capabilities.tools = &toolCapabilities{listChanged: true} },
	)
}

func (s *MCPServer) implicitlyRegisterResourceCapabilities() {
	s.implicitlyRegisterCapabilities(
		func() bool { return s.capabilities.resources != nil },
		func() { s.capabilities.resources = &resourceCapabilities{} },
	)
}

func (s *MCPServer) implicitlyRegisterPromptCapabilities() {
	s.implicitlyRegisterCapabilities(
		func() bool { return s.capabilities.prompts != nil },
		func() { s.capabilities.prompts = &promptCapabilities{} },
	)
}

func (s *MCPServer) implicitlyRegisterCapabilities(check func() bool, register func()) {
	if s.beforeCapabilityRegistration != nil {
		s.beforeCapabilityRegistration()
	}
	s.capabilitiesMu.RLock()
	if check() {
		s.capabilitiesMu.RUnlock()
		return
	}
	s.capabilitiesMu.RUnlock()

	s.capabilitiesMu.Lock()
	if !check() {
		register()
	}
	s.capabilitiesMu.Unlock()
}

// AddTools registers multiple tools at once
func (s *MCPServer) AddTools(tools ...ServerTool) {
	s.implicitlyRegisterToolCapabilities()

	s.toolsMu.Lock()
	// Stage the whole batch before touching the registry so a rejected entry
	// leaves earlier ones unregistered as well.
	staged := make(map[string]ServerTool, len(tools))
	for _, entry := range tools {
		name := entry.Tool.Name
		// Check for collision with task tools
		if _, exists := s.taskTools[name]; exists {
			s.toolsMu.Unlock()
			panic(fmt.Sprintf("tool name '%s' already registered as task tool", name))
		}
		s.applyStrictInputSchemaDefault(&entry.Tool)
		if err := validateToolHeaderAnnotations(&entry.Tool); err != nil {
			s.toolsMu.Unlock()
			panic(err.Error())
		}
		staged[name] = entry
	}
	maps.Copy(s.tools, staged)
	s.toolNames = nil
	for name, entry := range staged {
		s.toolHeaderBindings[name] = mcp.ExtractParamHeaderBindings(&entry.Tool)
	}
	s.toolsMu.Unlock()

	// When the list of available tools changes, servers that declared the listChanged capability SHOULD send a notification.
	if s.capabilities.tools.listChanged {
		// Send notification to all initialized sessions
		s.SendNotificationToAllClients(mcp.MethodNotificationToolsListChanged, nil)
	}
}

// AddTaskTools registers multiple task tools at once
func (s *MCPServer) AddTaskTools(taskTools ...ServerTaskTool) {
	s.implicitlyRegisterToolCapabilities()

	s.toolsMu.Lock()
	staged := make(map[string]ServerTaskTool, len(taskTools))
	for _, entry := range taskTools {
		name := entry.Tool.Name
		// Check for collision with regular tools
		if _, exists := s.tools[name]; exists {
			s.toolsMu.Unlock()
			panic(fmt.Sprintf("task tool name '%s' already registered as regular tool", name))
		}
		s.applyStrictInputSchemaDefault(&entry.Tool)
		if err := validateToolHeaderAnnotations(&entry.Tool); err != nil {
			s.toolsMu.Unlock()
			panic(err.Error())
		}
		staged[name] = entry
	}
	maps.Copy(s.taskTools, staged)
	s.toolNames = nil
	for name, entry := range staged {
		s.toolHeaderBindings[name] = mcp.ExtractParamHeaderBindings(&entry.Tool)
	}
	s.toolsMu.Unlock()

	// When the list of available tools changes, servers that declared the listChanged capability SHOULD send a notification.
	if s.capabilities.tools.listChanged {
		// Send notification to all initialized sessions
		s.SendNotificationToAllClients(mcp.MethodNotificationToolsListChanged, nil)
	}
}

// SetTools replaces all existing tools with the provided list
func (s *MCPServer) SetTools(tools ...ServerTool) {
	s.implicitlyRegisterToolCapabilities()

	s.toolsMu.Lock()
	newTools := make(map[string]ServerTool, len(tools))
	for _, entry := range tools {
		name := entry.Tool.Name
		// Check for collision with task tools
		if _, exists := s.taskTools[name]; exists {
			s.toolsMu.Unlock()
			panic(fmt.Sprintf("tool name '%s' already registered as task tool", name))
		}
		s.applyStrictInputSchemaDefault(&entry.Tool)
		if err := validateToolHeaderAnnotations(&entry.Tool); err != nil {
			s.toolsMu.Unlock()
			panic(err.Error())
		}
		newTools[name] = entry
	}
	for name := range s.tools {
		delete(s.toolHeaderBindings, name)
	}
	s.tools = newTools
	s.toolNames = nil
	for name, entry := range newTools {
		s.toolHeaderBindings[name] = mcp.ExtractParamHeaderBindings(&entry.Tool)
	}
	s.toolsMu.Unlock()
	s.inputValidator.invalidateAll()
	s.outputValidator.invalidateAll()

	// When the list of available tools changes, servers that declared the listChanged capability SHOULD send a notification.
	if s.capabilities.tools.listChanged {
		// Send notification to all initialized sessions
		s.SendNotificationToAllClients(mcp.MethodNotificationToolsListChanged, nil)
	}
}

// GetTool retrieves the specified tool
func (s *MCPServer) GetTool(toolName string) *ServerTool {
	s.toolsMu.RLock()
	defer s.toolsMu.RUnlock()
	if tool, ok := s.tools[toolName]; ok {
		return &tool
	}
	return nil
}

func (s *MCPServer) ListTools() map[string]*ServerTool {
	s.toolsMu.RLock()
	defer s.toolsMu.RUnlock()
	if len(s.tools) == 0 {
		return nil
	}
	// Create a copy to prevent external modification
	toolsCopy := make(map[string]*ServerTool, len(s.tools))
	for name, tool := range s.tools {
		toolsCopy[name] = &ServerTool{
			Tool:    tool.Tool,
			Handler: tool.Handler,
		}
	}
	return toolsCopy
}

// DeleteTools removes tools from the server
func (s *MCPServer) DeleteTools(names ...string) {
	s.toolsMu.Lock()
	var exists bool
	for _, name := range names {
		if _, ok := s.tools[name]; ok {
			delete(s.tools, name)
			s.toolNames = nil
			delete(s.toolHeaderBindings, name)
			exists = true
		}
	}
	s.toolsMu.Unlock()

	// Drop any cached compiled input/output schemas for the removed tools so
	// a tool re-added later under the same name does not reuse a stale
	// compilation.
	s.inputValidator.invalidate(names...)
	s.outputValidator.invalidate(names...)

	// When the list of available tools changes, servers that declared the listChanged capability SHOULD send a notification.
	if exists && s.capabilities.tools != nil && s.capabilities.tools.listChanged {
		// Send notification to all initialized sessions
		s.SendNotificationToAllClients(mcp.MethodNotificationToolsListChanged, nil)
	}
}

// AddNotificationHandler registers a new handler for incoming notifications
func (s *MCPServer) AddNotificationHandler(
	method string,
	handler NotificationHandlerFunc,
) {
	s.notificationHandlersMu.Lock()
	defer s.notificationHandlersMu.Unlock()
	s.notificationHandlers[method] = handler
}

// serverCapabilities builds the capability set advertised by this server.
// It is shared by the legacy initialize handshake and the modern
// server/discover RPC.
//
// When modern is true the legacy tasks.* capability block is suppressed: those
// capabilities are not part of the modern protocol vocabulary (SEP-2663), and
// modern clients discover task support via the io.modelcontextprotocol/tasks
// extension in Extensions instead.
func (s *MCPServer) serverCapabilitiesSnapshot(modern bool) mcp.ServerCapabilities {
	// Capabilities are registered at runtime - AddTool implicitly enables the
	// tools capability, for example - so reads must be synchronized against
	// those writers.
	s.capabilitiesMu.RLock()
	defer s.capabilitiesMu.RUnlock()

	capabilities := mcp.ServerCapabilities{}

	// Only add resource capabilities if they're configured
	if s.capabilities.resources != nil {
		capabilities.Resources = &struct {
			Subscribe   bool `json:"subscribe,omitempty"`
			ListChanged bool `json:"listChanged,omitempty"`
		}{
			Subscribe:   s.capabilities.resources.subscribe,
			ListChanged: s.capabilities.resources.listChanged,
		}
	}

	// Only add prompt capabilities if they're configured
	if s.capabilities.prompts != nil {
		capabilities.Prompts = &struct {
			ListChanged bool `json:"listChanged,omitempty"`
		}{
			ListChanged: s.capabilities.prompts.listChanged,
		}
	}

	// Only add tool capabilities if they're configured
	if s.capabilities.tools != nil {
		capabilities.Tools = &struct {
			ListChanged bool `json:"listChanged,omitempty"`
		}{
			ListChanged: s.capabilities.tools.listChanged,
		}
	}

	if s.capabilities.logging != nil && *s.capabilities.logging {
		capabilities.Logging = &struct{}{}
	}

	if s.capabilities.sampling != nil && *s.capabilities.sampling {
		capabilities.Sampling = &mcp.SamplingCapability{}
	}

	if s.capabilities.elicitation != nil && *s.capabilities.elicitation {
		capabilities.Elicitation = &mcp.ElicitationCapability{}
	}

	if s.capabilities.roots != nil && *s.capabilities.roots {
		capabilities.Roots = &struct{}{}
	}

	// Only add the legacy task capability block on the legacy path.
	if s.capabilities.tasks != nil && !modern {
		tasksCapability := &mcp.TasksCapability{}

		if s.capabilities.tasks.list {
			tasksCapability.List = &struct{}{}
		}

		if s.capabilities.tasks.cancel {
			tasksCapability.Cancel = &struct{}{}
		}

		if s.capabilities.tasks.toolCallTasks {
			tasksCapability.Requests = &mcp.TaskRequestsCapability{
				Tools: &struct {
					Call *struct{} `json:"call,omitempty"`
				}{
					Call: &struct{}{},
				},
			}
		}

		capabilities.Tasks = tasksCapability
	}

	if s.capabilities.completions != nil && *s.capabilities.completions {
		capabilities.Completions = &struct{}{}
	}

	if s.capabilities.experimental != nil {
		capabilities.Experimental = s.capabilities.experimental
	}

	if s.capabilities.extensions != nil {
		capabilities.Extensions = s.capabilities.extensions
	}

	return capabilities
}

// serverImplementation returns the identity this server reports to clients.
func (s *MCPServer) serverImplementation() mcp.Implementation {
	return mcp.Implementation{
		Name:        s.name,
		Version:     s.version,
		Title:       s.implementation.Title,
		Description: s.implementation.Description,
		WebsiteURL:  s.implementation.WebsiteURL,
		Icons:       s.implementation.Icons,
	}
}

func (s *MCPServer) handleInitialize(
	ctx context.Context,
	_ any,
	request mcp.InitializeRequest,
) (*mcp.InitializeResult, *requestError) {
	// The initialize handshake exists only on the legacy protocol, so the
	// legacy task capability block is always advertised here.
	capabilities := s.serverCapabilitiesSnapshot(false)

	result := mcp.InitializeResult{
		ProtocolVersion: s.protocolVersion(request.Params.ProtocolVersion),
		ServerInfo:      s.serverImplementation(),
		Capabilities:    capabilities,
		Instructions:    s.instructions,
	}

	if session := ClientSessionFromContext(ctx); session != nil {
		session.Initialize()

		// Store client info if the session supports it
		if sessionWithClientInfo, ok := session.(SessionWithClientInfo); ok {
			sessionWithClientInfo.SetClientInfo(request.Params.ClientInfo)
			sessionWithClientInfo.SetClientCapabilities(request.Params.Capabilities)
		}
		if versioned, ok := session.(sessionProtocolVersionSetter); ok {
			versioned.SetProtocolVersion(result.ProtocolVersion)
		}
	}

	return &result, nil
}

// protocolVersion returns the protocol version to report in an
// InitializeResult, given the version the client requested.
//
// The initialize handshake was removed in protocol version 2026-07-28, so the
// negotiated version is always capped at [mcp.LATEST_LEGACY_PROTOCOL_VERSION].
// Clients reach the modern, stateless protocol via server/discover instead.
func (s *MCPServer) protocolVersion(clientVersion string) string {
	return mcp.NegotiateLegacyVersion(clientVersion)
}

func (s *MCPServer) handlePing(
	_ context.Context,
	_ any,
	_ mcp.PingRequest,
) (*mcp.EmptyResult, *requestError) {
	return &mcp.EmptyResult{}, nil
}

// handleSubscribe processes a resources/subscribe request. Servers that opt in
// to the resources.subscribe capability via WithResourceCapabilities must
// accept this request; otherwise it is rejected as unsupported. The default
// implementation only validates input and acknowledges the request. Users that
// need to react to subscriptions (for example to track which sessions should
// receive notifications/resources/updated) should register Hooks.AddBeforeSubscribe
// or Hooks.AddAfterSubscribe, or implement an optional SessionWithResourceSubscriptions
// interface on their ClientSession.
func (s *MCPServer) handleSubscribe(
	ctx context.Context,
	id any,
	request mcp.SubscribeRequest,
) (*mcp.EmptyResult, *requestError) {
	if s.capabilities.resources == nil || !s.capabilities.resources.subscribe {
		return nil, &requestError{
			id:   id,
			code: mcp.METHOD_NOT_FOUND,
			err:  fmt.Errorf("resources subscribe %w", ErrUnsupported),
		}
	}
	if request.Params.URI == "" {
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_PARAMS,
			err:  errors.New("uri is required"),
		}
	}

	if session := ClientSessionFromContext(ctx); session != nil {
		switch subs := session.(type) {
		case SessionWithResourceSubscriptionsErr:
			if err := subs.SubscribeToResourceErr(request.Params.URI); err != nil {
				return nil, &requestError{
					id:   id,
					code: resourceNotFoundCode(ctx),
					err:  err,
				}
			}
		case SessionWithResourceSubscriptions:
			subs.SubscribeToResource(request.Params.URI)
		}
	}

	return &mcp.EmptyResult{}, nil
}

// handleUnsubscribe processes a resources/unsubscribe request. The default
// implementation validates input, removes any tracked subscription on the
// current session if it implements SessionWithResourceSubscriptions, and
// acknowledges the request. Unsubscribing a URI that was never subscribed to
// is treated as a no-op for spec compatibility.
func (s *MCPServer) handleUnsubscribe(
	ctx context.Context,
	id any,
	request mcp.UnsubscribeRequest,
) (*mcp.EmptyResult, *requestError) {
	if s.capabilities.resources == nil || !s.capabilities.resources.subscribe {
		return nil, &requestError{
			id:   id,
			code: mcp.METHOD_NOT_FOUND,
			err:  fmt.Errorf("resources unsubscribe %w", ErrUnsupported),
		}
	}
	if request.Params.URI == "" {
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_PARAMS,
			err:  errors.New("uri is required"),
		}
	}

	if session := ClientSessionFromContext(ctx); session != nil {
		if subs, ok := session.(SessionWithResourceSubscriptions); ok {
			subs.UnsubscribeFromResource(request.Params.URI)
		}
	}

	return &mcp.EmptyResult{}, nil
}

func (s *MCPServer) handleSetLevel(
	ctx context.Context,
	id any,
	request mcp.SetLevelRequest,
) (*mcp.EmptyResult, *requestError) {
	clientSession := ClientSessionFromContext(ctx)
	if clientSession == nil || !clientSession.Initialized() {
		return nil, &requestError{
			id:   id,
			code: mcp.INTERNAL_ERROR,
			err:  ErrSessionNotInitialized,
		}
	}

	sessionLogging, ok := clientSession.(SessionWithLogging)
	if !ok {
		return nil, &requestError{
			id:   id,
			code: mcp.INTERNAL_ERROR,
			err:  ErrSessionDoesNotSupportLogging,
		}
	}

	level := request.Params.Level
	// Validate logging level
	switch level {
	case mcp.LoggingLevelDebug, mcp.LoggingLevelInfo, mcp.LoggingLevelNotice,
		mcp.LoggingLevelWarning, mcp.LoggingLevelError, mcp.LoggingLevelCritical,
		mcp.LoggingLevelAlert, mcp.LoggingLevelEmergency:
		// Valid level
	default:
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_PARAMS,
			err:  fmt.Errorf("invalid logging level '%s'", level),
		}
	}

	sessionLogging.SetLogLevel(level)

	return &mcp.EmptyResult{}, nil
}

// listByPagination returns the page of allElements that follows cursor.
// allElements must be sorted by name, then by pageTieBreak.
func listByPagination[T mcp.Named](
	_ context.Context,
	s *MCPServer,
	cursor mcp.Cursor,
	allElements []T,
) ([]T, mcp.Cursor, error) {
	startPos := 0
	if cursor != "" {
		encodedName, encodedTieBreak, hasTieBreak := strings.Cut(string(cursor), ".")
		c, err := base64.StdEncoding.DecodeString(encodedName)
		if err != nil {
			return nil, "", err
		}
		name := string(c)
		if !hasTieBreak {
			// Legacy cursors identify only a name. Preserve their continuation
			// after the whole name group instead of restarting at its first URI.
			startPos = sort.Search(len(allElements), func(i int) bool {
				return allElements[i].GetName() > name
			})
		} else {
			t, err := base64.StdEncoding.DecodeString(encodedTieBreak)
			if err != nil {
				return nil, "", err
			}
			tieBreak := string(t)
			startPos = sort.Search(len(allElements), func(i int) bool {
				return comparePageKey(&allElements[i], name, tieBreak) > 0
			})
		}
	}
	endPos := len(allElements)
	if s.paginationLimit != nil && *s.paginationLimit > 0 {
		if len(allElements)-startPos > *s.paginationLimit {
			endPos = startPos + *s.paginationLimit
		}
	}
	elementsToReturn := allElements[startPos:endPos]
	// Every list result holds its items in a required array. allElements can
	// be nil: the resource and task lists start out that way, and a filter
	// that hides every item may return nil. A nil slice would go out as null.
	if elementsToReturn == nil {
		elementsToReturn = []T{}
	}
	var nextCursor mcp.Cursor
	if endPos < len(allElements) {
		nextCursor = encodePageCursor(&allElements[endPos-1])
	}
	return elementsToReturn, nextCursor, nil
}

// pageTieBreak orders list elements that share a name. Tool, prompt and task
// names are unique, but resource and resource template names need not be, so
// those are ordered by URI or URI template within a name. Without it, the
// cursor could not say where among equally named elements a page ended, and
// the rest of them would be skipped.
func pageTieBreak[T mcp.Named](element *T) string {
	switch e := any(element).(type) {
	case *mcp.Resource:
		return e.URI
	case *mcp.ResourceTemplate:
		if hasURITemplate(e.URITemplate) {
			return e.URITemplate.Raw()
		}
	}
	return ""
}

// comparePageKey compares element with the position given by a name and a
// tie-break. The tie-break is only looked at when the names are equal.
func comparePageKey[T mcp.Named](element *T, name, tieBreak string) int {
	if c := cmp.Compare((*element).GetName(), name); c != 0 {
		return c
	}
	return cmp.Compare(pageTieBreak(element), tieBreak)
}

// encodePageCursor returns the cursor for the page after element: the base64
// of its name, followed for resources and templates by a dot and the base64 of
// their URI, even when empty. The dot distinguishes composite cursors from
// legacy name-only cursors and is outside the base64 alphabet.
func encodePageCursor[T mcp.Named](element *T) mcp.Cursor {
	cursor := base64.StdEncoding.EncodeToString([]byte((*element).GetName()))
	switch any(element).(type) {
	case *mcp.Resource, *mcp.ResourceTemplate:
		cursor += "." + base64.StdEncoding.EncodeToString([]byte(pageTieBreak(element)))
	}
	return mcp.Cursor(cursor)
}

func (s *MCPServer) handleListResources(
	ctx context.Context,
	id any,
	request mcp.ListResourcesRequest,
) (*mcp.ListResourcesResult, *requestError) {
	s.resourcesMu.RLock()
	resourceMap := make(map[string]mcp.Resource, len(s.resources))
	for uri, entry := range s.resources {
		resourceMap[uri] = entry.resource
	}
	s.resourcesMu.RUnlock()

	// Check if there are session-specific resources
	session := ClientSessionFromContext(ctx)
	if session != nil {
		if sessionWithResources, ok := session.(SessionWithResources); ok {
			if sessionResources := sessionWithResources.GetSessionResources(); sessionResources != nil {
				// Merge session-specific resources with global resources
				for uri, serverResource := range sessionResources {
					resourceMap[uri] = serverResource.Resource
				}
			}
		}
	}

	// Sort the resources by name, then URI
	resourcesList := slices.SortedFunc(maps.Values(resourceMap), func(a, b mcp.Resource) int {
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return cmp.Compare(a.URI, b.URI)
	})

	// Apply pagination
	resourcesToReturn, nextCursor, err := listByPagination(
		ctx,
		s,
		request.Params.Cursor,
		resourcesList,
	)
	if err != nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_PARAMS,
			err:  err,
		}
	}

	result := mcp.ListResourcesResult{
		Resources: resourcesToReturn,
		PaginatedResult: mcp.PaginatedResult{
			NextCursor: nextCursor,
		},
	}
	return &result, nil
}

func (s *MCPServer) handleListResourceTemplates(
	ctx context.Context,
	id any,
	request mcp.ListResourceTemplatesRequest,
) (*mcp.ListResourceTemplatesResult, *requestError) {
	// Get global templates
	s.resourcesMu.RLock()
	templateMap := make(map[string]mcp.ResourceTemplate, len(s.resourceTemplates))
	for uri, entry := range s.resourceTemplates {
		if hasURITemplate(entry.template.URITemplate) {
			templateMap[uri] = entry.template
		}
	}
	s.resourcesMu.RUnlock()

	// Check if there are session-specific resource templates
	session := ClientSessionFromContext(ctx)
	if session != nil {
		if sessionWithTemplates, ok := session.(SessionWithResourceTemplates); ok {
			if sessionTemplates := sessionWithTemplates.GetSessionResourceTemplates(); sessionTemplates != nil {
				// Merge session-specific templates with global templates
				// Session templates override global ones
				for uriTemplate, serverTemplate := range sessionTemplates {
					if hasURITemplate(serverTemplate.Template.URITemplate) {
						templateMap[uriTemplate] = serverTemplate.Template
					}
				}
			}
		}
	}

	// Convert map to slice for sorting and pagination
	templates := make([]mcp.ResourceTemplate, 0, len(templateMap))
	for _, template := range templateMap {
		templates = append(templates, template)
	}

	sort.Slice(templates, func(i, j int) bool {
		if c := strings.Compare(templates[i].Name, templates[j].Name); c != 0 {
			return c < 0
		}
		return pageTieBreak(&templates[i]) < pageTieBreak(&templates[j])
	})
	templatesToReturn, nextCursor, err := listByPagination(
		ctx,
		s,
		request.Params.Cursor,
		templates,
	)
	if err != nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_PARAMS,
			err:  err,
		}
	}
	result := mcp.ListResourceTemplatesResult{
		ResourceTemplates: templatesToReturn,
		PaginatedResult: mcp.PaginatedResult{
			NextCursor: nextCursor,
		},
	}
	return &result, nil
}

func (s *MCPServer) handleReadResource(
	ctx context.Context,
	id any,
	request mcp.ReadResourceRequest,
) (*mcp.ReadResourceResult, *requestError) {
	s.resourcesMu.RLock()

	// First check session-specific resources
	var handler ResourceHandlerFunc
	var ok bool

	session := ClientSessionFromContext(ctx)
	if session != nil {
		if sessionWithResources, typeAssertOk := session.(SessionWithResources); typeAssertOk {
			if sessionResources := sessionWithResources.GetSessionResources(); sessionResources != nil {
				resource, sessionOk := sessionResources[request.Params.URI]
				if sessionOk {
					handler = resource.Handler
					ok = true
				}
			}
		}
	}

	// If not found in session tools, check global tools
	if !ok {
		globalResource, rok := s.resources[request.Params.URI]
		if rok {
			handler = globalResource.handler
			ok = true
		}
	}

	// First try direct resource handlers
	if ok {
		s.resourcesMu.RUnlock()

		finalHandler := handler
		s.resourceMiddlewareMu.RLock()
		mw := s.resourceHandlerMiddlewares
		// Apply middlewares in reverse order
		for _, m := range slices.Backward(mw) {
			finalHandler = m(finalHandler)
		}
		s.resourceMiddlewareMu.RUnlock()

		contents, err := finalHandler(ctx, request)
		if err != nil {
			return nil, handlerError(ctx, id, err)
		}
		return readResourceResult(contents), nil
	}

	// If no direct handler found, try matching against templates
	var matchedHandler ResourceTemplateHandlerFunc
	var matched bool

	// First check session templates if available. A session stores its
	// templates in a map, which keeps no registration order, so candidates
	// are tried in order of their URI template string. That keeps the winner
	// stable across requests instead of following Go's randomized map
	// iteration order.
	if session != nil {
		if sessionWithTemplates, ok := session.(SessionWithResourceTemplates); ok {
			sessionTemplates := sessionWithTemplates.GetSessionResourceTemplates()
			for _, key := range slices.Sorted(maps.Keys(sessionTemplates)) {
				serverTemplate := sessionTemplates[key]
				if !hasURITemplate(serverTemplate.Template.URITemplate) {
					continue
				}
				if matchesTemplate(request.Params.URI, serverTemplate.Template.URITemplate) {
					matchedVars := serverTemplate.Template.URITemplate.Match(request.Params.URI)
					if matchedVars == nil {
						continue
					}
					matchedHandler = serverTemplate.Handler
					matched = true
					// Convert matched variables to a map
					request.Params.Arguments = make(map[string]any, len(matchedVars))
					for name, value := range matchedVars {
						request.Params.Arguments[name] = value.V
					}
					break
				}
			}
		}
	}

	// If not found in session templates, check global templates. Multiple
	// registered templates can match the same URI (e.g. a specific template
	// and a catch-all); candidates are matched in registration order so the
	// winner is deterministic instead of following Go's randomized map
	// iteration order.
	if !matched {
		candidates := make([]resourceTemplateEntry, 0, len(s.resourceTemplates))
		for _, entry := range s.resourceTemplates {
			candidates = append(candidates, entry)
		}
		sort.Slice(candidates, func(i, j int) bool {
			return candidates[i].order < candidates[j].order
		})
		for _, entry := range candidates {
			template := entry.template
			if !hasURITemplate(template.URITemplate) {
				continue
			}
			if matchesTemplate(request.Params.URI, template.URITemplate) {
				matchedVars := template.URITemplate.Match(request.Params.URI)
				if matchedVars == nil {
					continue
				}
				matchedHandler = entry.handler
				matched = true
				// Convert matched variables to a map
				request.Params.Arguments = make(map[string]any, len(matchedVars))
				for name, value := range matchedVars {
					request.Params.Arguments[name] = value.V
				}
				break
			}
		}
	}
	s.resourcesMu.RUnlock()

	if matched {
		// If a match is found, then we have a final handler and can
		// apply middlewares.
		s.resourceMiddlewareMu.RLock()
		finalHandler := ResourceHandlerFunc(matchedHandler)
		mw := s.resourceHandlerMiddlewares
		// Apply middlewares in reverse order
		for _, m := range slices.Backward(mw) {
			finalHandler = m(finalHandler)
		}
		s.resourceMiddlewareMu.RUnlock()
		contents, err := finalHandler(ctx, request)
		if err != nil {
			return nil, handlerError(ctx, id, err)
		}
		return readResourceResult(contents), nil
	}

	return nil, &requestError{
		id:   id,
		code: resourceNotFoundCode(ctx),
		err: fmt.Errorf(
			"handler not found for resource URI '%s': %w",
			request.Params.URI,
			ErrResourceNotFound,
		),
	}
}

// readResourceResult wraps the contents a resource handler returned. contents
// is a required array, so a handler that found nothing still sends [] rather
// than null.
func readResourceResult(contents []mcp.ResourceContents) *mcp.ReadResourceResult {
	if contents == nil {
		contents = []mcp.ResourceContents{}
	}
	return &mcp.ReadResourceResult{Contents: contents}
}

// matchesTemplate checks if a URI matches a URI template pattern
func matchesTemplate(uri string, template *mcp.URITemplate) bool {
	return template.Regexp().MatchString(uri)
}

// filteredPrompts builds the full prompt candidate set and applies all
// registered prompt filters. This is the single source of truth for which
// prompts are visible in a given context, used by both handleListPrompts
// and handleGetPrompt to guarantee consistent behavior.
func (s *MCPServer) filteredPrompts(ctx context.Context) []mcp.Prompt {
	s.promptsMu.RLock()
	prompts := make([]mcp.Prompt, 0, len(s.prompts))
	for _, prompt := range s.prompts {
		prompts = append(prompts, prompt)
	}
	s.promptsMu.RUnlock()

	// sort prompts by name
	sort.Slice(prompts, func(i, j int) bool {
		return prompts[i].Name < prompts[j].Name
	})

	// Apply prompt filters if any are defined
	s.promptFiltersMu.RLock()
	if len(s.promptFilters) > 0 {
		for _, filter := range s.promptFilters {
			prompts = filter(ctx, prompts)
		}
	}
	s.promptFiltersMu.RUnlock()
	// Filters may reorder their inputs, but list pagination uses binary search
	// over prompts sorted by name.
	sort.Slice(prompts, func(i, j int) bool {
		return prompts[i].Name < prompts[j].Name
	})

	return prompts
}

func (s *MCPServer) passesPromptFilters(ctx context.Context, prompt mcp.Prompt) bool {
	s.promptFiltersMu.RLock()
	defer s.promptFiltersMu.RUnlock()
	if len(s.promptFilters) == 0 {
		return true
	}

	prompts := []mcp.Prompt{prompt}
	for _, filter := range s.promptFilters {
		prompts = filter(ctx, prompts)
		if len(prompts) == 0 {
			return false
		}
	}

	for _, candidate := range prompts {
		if candidate.Name == prompt.Name {
			return true
		}
	}
	return false
}

func (s *MCPServer) handleListPrompts(
	ctx context.Context,
	id any,
	request mcp.ListPromptsRequest,
) (*mcp.ListPromptsResult, *requestError) {
	prompts := s.filteredPrompts(ctx)

	promptsToReturn, nextCursor, err := listByPagination(
		ctx,
		s,
		request.Params.Cursor,
		prompts,
	)
	if err != nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_PARAMS,
			err:  err,
		}
	}
	result := mcp.ListPromptsResult{
		Prompts: promptsToReturn,
		PaginatedResult: mcp.PaginatedResult{
			NextCursor: nextCursor,
		},
	}
	return &result, nil
}

func (s *MCPServer) handleGetPrompt(
	ctx context.Context,
	id any,
	request mcp.GetPromptRequest,
) (*mcp.GetPromptResult, *requestError) {
	s.promptsMu.RLock()
	handler, ok := s.promptHandlers[request.Params.Name]
	prompt := s.prompts[request.Params.Name]
	s.promptsMu.RUnlock()

	if !ok {
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_PARAMS,
			err:  fmt.Errorf("prompt '%s' not found: %w", request.Params.Name, ErrPromptNotFound),
		}
	}

	// Enforce prompt filters at get time to prevent access to filtered-out
	// prompts. Only the requested prompt is passed through the filter chain so
	// this access check does not rebuild and filter the full prompt list.
	if !s.passesPromptFilters(ctx, prompt) {
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_PARAMS,
			err:  fmt.Errorf("prompt '%s' not found: %w", request.Params.Name, ErrPromptNotFound),
		}
	}

	finalHandler := handler

	s.promptMiddlewareMu.RLock()
	mw := s.promptHandlerMiddlewares

	// Apply middlewares in reverse order
	for _, m := range slices.Backward(mw) {
		finalHandler = m(finalHandler)
	}
	s.promptMiddlewareMu.RUnlock()

	result, err := finalHandler(ctx, request)
	if err != nil {
		return nil, handlerError(ctx, id, err)
	}

	// Bridge a handler asking for more input to clients that predate the
	// multi round-trip pattern (SEP-2322).
	result, err = resolveMultiRoundTrip(ctx, s, result, getPromptResultNeedsInput,
		func(ctx context.Context, roundTrip mcp.MultiRoundTripParams) (*mcp.GetPromptResult, error) {
			retried := request
			retried.Params.MultiRoundTripParams = roundTrip
			return finalHandler(ctx, retried)
		})
	if err != nil {
		return nil, handlerError(ctx, id, err)
	}

	// messages is a required array, so a prompt with no messages still sends
	// [] rather than null. A result asking for input has no messages yet. The
	// handler's result is copied rather than modified, as it may be shared.
	if result != nil && result.Messages == nil && !result.NeedsInput() {
		withMessages := *result
		withMessages.Messages = []mcp.PromptMessage{}
		result = &withMessages
	}

	// A handler that returns neither a result nor an error, on the first call
	// or on a retry, must still produce a response. The dispatcher would
	// otherwise dereference the nil result and panic.
	if result == nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INTERNAL_ERROR,
			err:  noResultError("prompt", request.Params.Name),
		}
	}

	return result, nil
}

// toolName lets listByPagination select names before copying tool definitions.
type toolName string

func (n toolName) GetName() string { return string(n) }

// globalTools reads the index and definitions under the same lock so a registry
// change cannot leave a page pointing at a missing tool.
func (s *MCPServer) globalTools(ctx context.Context, cursor mcp.Cursor, paginate bool) ([]mcp.Tool, mcp.Cursor, error) {
	s.toolsMu.RLock()
	if s.toolNames != nil {
		defer s.toolsMu.RUnlock()
	} else {
		s.toolsMu.RUnlock()
		s.toolsMu.Lock()
		defer s.toolsMu.Unlock()
		if s.toolNames == nil {
			names := make([]toolName, 0, len(s.tools)+len(s.taskTools))
			for name := range s.tools {
				names = append(names, toolName(name))
			}
			for name := range s.taskTools {
				names = append(names, toolName(name))
			}
			slices.Sort(names)
			s.toolNames = names
		}
	}

	names := s.toolNames
	var next mcp.Cursor
	if paginate {
		var err error
		names, next, err = listByPagination(ctx, s, cursor, names)
		if err != nil {
			return nil, "", err
		}
	}
	tools := make([]mcp.Tool, len(names))
	for i, name := range names {
		if entry, ok := s.tools[string(name)]; ok {
			tools[i] = entry.Tool
		} else {
			tools[i] = s.taskTools[string(name)].Tool
		}
	}
	return tools, next, nil
}

func (s *MCPServer) listToolsPage(ctx context.Context, cursor mcp.Cursor) ([]mcp.Tool, mcp.Cursor, error) {
	var overrides map[string]ServerTool
	if session, ok := ClientSessionFromContext(ctx).(SessionWithTools); ok {
		overrides = session.GetSessionTools()
	}
	s.toolFiltersMu.RLock()
	filters := slices.Clone(s.toolFilters)
	s.toolFiltersMu.RUnlock()

	// Session overrides and filters can change page boundaries. In that case
	// filters must still see the full, sorted set before pagination.
	direct := len(overrides) == 0 && len(filters) == 0
	tools, next, err := s.globalTools(ctx, cursor, direct)
	if direct || err != nil {
		return tools, next, err
	}

	byName := func(a, b mcp.Tool) int { return cmp.Compare(a.Name, b.Name) }
	if len(overrides) > 0 {
		merged := make(map[string]mcp.Tool, len(tools)+len(overrides))
		for _, tool := range tools {
			merged[tool.Name] = tool
		}
		for name, entry := range overrides {
			merged[name] = entry.Tool
		}
		tools = slices.AppendSeq(tools[:0], maps.Values(merged))
		slices.SortFunc(tools, byName)
	}
	if len(filters) > 0 {
		for _, filter := range filters {
			tools = filter(ctx, tools)
		}
		// Filters may reorder their input. Cursor lookup uses binary search.
		slices.SortFunc(tools, byName)
	}
	return listByPagination(ctx, s, cursor, tools)
}

func (s *MCPServer) passesToolFilters(ctx context.Context, tool mcp.Tool) bool {
	s.toolFiltersMu.RLock()
	defer s.toolFiltersMu.RUnlock()
	if len(s.toolFilters) == 0 {
		return true
	}

	tools := []mcp.Tool{tool}
	for _, filter := range s.toolFilters {
		tools = filter(ctx, tools)
		if len(tools) == 0 {
			return false
		}
	}

	for _, candidate := range tools {
		if candidate.Name == tool.Name {
			return true
		}
	}
	return false
}

func (s *MCPServer) handleListTools(
	ctx context.Context,
	id any,
	request mcp.ListToolsRequest,
) (*mcp.ListToolsResult, *requestError) {
	toolsToReturn, nextCursor, err := s.listToolsPage(ctx, request.Params.Cursor)
	if err != nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_PARAMS,
			err:  err,
		}
	}

	result := mcp.ListToolsResult{
		Tools: toolsToReturn,
		PaginatedResult: mcp.PaginatedResult{
			NextCursor: nextCursor,
		},
	}
	return &result, nil
}

func (s *MCPServer) handleToolCall(
	ctx context.Context,
	id any,
	request mcp.CallToolRequest,
) (any, *requestError) {
	tracing.SpanFromContext(ctx).SetAttributes(
		tracing.String(attrGenAIToolName, request.Params.Name),
		tracing.String(attrToolName, request.Params.Name),
	)

	// Admit before lookup and before task-augmented execution so a denial is
	// a JSON-RPC error on tools/call and does not create a task. Tool handler
	// middleware runs too late for that on the task path.
	release, err := s.admitToolCall(ctx, request)
	if err != nil {
		return nil, handlerError(ctx, id, err)
	}
	if release != nil {
		defer release()
	}

	// First check session-specific tools
	var tool ServerTool
	var ok bool
	var taskToolOnly bool

	session := ClientSessionFromContext(ctx)
	if session != nil {
		if sessionWithTools, typeAssertOk := session.(SessionWithTools); typeAssertOk {
			if sessionTools := sessionWithTools.GetSessionTools(); sessionTools != nil {
				var sessionOk bool
				tool, sessionOk = sessionTools[request.Params.Name]
				if sessionOk {
					ok = true
				}
			}
		}
	}

	// If not found in session tools, check global tools
	if !ok {
		s.toolsMu.RLock()
		tool, ok = s.tools[request.Params.Name]
		// If not in regular tools, check task tools
		if !ok {
			if taskTool, taskOk := s.taskTools[request.Params.Name]; taskOk {
				// Convert ServerTaskTool to ServerTool for validation
				// The tool metadata is the same, we just need it for checking task support
				tool = ServerTool{
					Tool:    taskTool.Tool,
					Handler: nil, // Handler will be used from taskTool in handleTaskAugmentedToolCall
				}
				ok = true
				taskToolOnly = true
			}
		}
		s.toolsMu.RUnlock()
	}

	if !ok {
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_PARAMS,
			err:  fmt.Errorf("tool '%s' not found: %w", request.Params.Name, ErrToolNotFound),
		}
	}

	// Enforce tool filters at call time to prevent access to filtered-out
	// tools. Only the requested tool is passed through the filter chain so this
	// access check does not rebuild and filter the full tool list.
	if !s.passesToolFilters(ctx, tool.Tool) {
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_PARAMS,
			err:  fmt.Errorf("tool '%s' not found: %w", request.Params.Name, ErrToolNotFound),
		}
	}

	// Validate task support requirements
	clientDeclaredExtension := false
	if info := RequestProtocolInfoFromContext(ctx); info != nil && info.Modern && info.ClientCapabilities != nil {
		clientDeclaredExtension = info.ClientCapabilities.HasExtension(mcp.ExtensionTasks)
	}
	serverDeclaredExtension := false
	if IsModernRequest(ctx) {
		s.capabilitiesMu.RLock()
		_, serverDeclaredExtension = s.capabilities.extensions[mcp.ExtensionTasks]
		s.capabilitiesMu.RUnlock()

		requiresTask := taskToolOnly ||
			(tool.Tool.Execution != nil && tool.Tool.Execution.TaskSupport == mcp.TaskSupportRequired)
		if requiresTask && !serverDeclaredExtension {
			return nil, &requestError{
				id:   id,
				code: mcp.METHOD_NOT_FOUND,
				err:  fmt.Errorf("tool '%s' requires server support for %s", request.Params.Name, mcp.ExtensionTasks),
			}
		}
	}

	if tool.Tool.Execution != nil && tool.Tool.Execution.TaskSupport == mcp.TaskSupportRequired {
		// Modern protocol: client must declare the extension.
		if info := RequestProtocolInfoFromContext(ctx); info != nil && info.Modern {
			if !clientDeclaredExtension {
				return nil, &requestError{
					id:   id,
					code: mcp.MISSING_REQUIRED_CLIENT_CAPABILITY,
					err:  fmt.Errorf("tool '%s' requires the %s extension", request.Params.Name, mcp.ExtensionTasks),
					data: missingExtensionData(mcp.ExtensionTasks),
				}
			}
		} else if request.Params.Task == nil {
			// Legacy: client must set the task param.
			return nil, &requestError{
				id:   id,
				code: mcp.METHOD_NOT_FOUND,
				err:  fmt.Errorf("tool '%s' requires task augmentation", request.Params.Name),
			}
		}
	}

	// Check if this should be executed as a task (hybrid mode support)
	// Tools with TaskSupportOptional or TaskSupportRequired can be executed as tasks
	var shouldExecuteAsTask bool
	if info := RequestProtocolInfoFromContext(ctx); info != nil && info.Modern {
		shouldExecuteAsTask = clientDeclaredExtension && serverDeclaredExtension &&
			tool.Tool.Execution != nil &&
			(tool.Tool.Execution.TaskSupport == mcp.TaskSupportOptional ||
				tool.Tool.Execution.TaskSupport == mcp.TaskSupportRequired)
	} else {
		shouldExecuteAsTask = request.Params.Task != nil &&
			tool.Tool.Execution != nil &&
			(tool.Tool.Execution.TaskSupport == mcp.TaskSupportOptional ||
				tool.Tool.Execution.TaskSupport == mcp.TaskSupportRequired)
	}

	// Task-only tools (AddTaskTool) must always go through the task path.
	// On modern protocol with the extension negotiated, or legacy with task param set.
	// Otherwise fall through to the error below.
	if taskToolOnly {
		if info := RequestProtocolInfoFromContext(ctx); info != nil && info.Modern {
			shouldExecuteAsTask = clientDeclaredExtension && serverDeclaredExtension
		} else if request.Params.Task != nil {
			shouldExecuteAsTask = true
		}
	}

	// Reject unroutable task-only calls before argument validation.
	if taskToolOnly && !shouldExecuteAsTask {
		// A task-only tool cannot run synchronously. For a modern client that
		// has not declared the tasks extension, the request cannot be served
		// without returning a CreateTaskResult, so SEP-2663 requires
		// MISSING_REQUIRED_CLIENT_CAPABILITY naming the extension.
		if info := RequestProtocolInfoFromContext(ctx); info != nil && info.Modern && !clientDeclaredExtension {
			return nil, &requestError{
				id:   id,
				code: mcp.MISSING_REQUIRED_CLIENT_CAPABILITY,
				err:  fmt.Errorf("tool '%s' requires the %s extension", request.Params.Name, mcp.ExtensionTasks),
				data: missingExtensionData(mcp.ExtensionTasks),
			}
		}
		return nil, &requestError{
			id:   id,
			code: mcp.METHOD_NOT_FOUND,
			err:  fmt.Errorf("tool '%s' does not support synchronous execution", request.Params.Name),
		}
	}

	// Validate arguments before dispatch so both sync and task paths are covered.
	if s.inputValidator != nil {
		if _, err := s.inputValidator.validate(tool.Tool, request.GetRawArguments()); err != nil {
			return validationToolResult(err), nil
		}
	}

	if shouldExecuteAsTask {
		// Route to task-augmented execution handler
		return s.handleTaskAugmentedToolCall(ctx, id, request)
	}

	finalHandler := tool.Handler

	s.toolMiddlewareMu.RLock()
	mw := slices.Clone(s.toolHandlerMiddlewares)
	s.toolMiddlewareMu.RUnlock()

	// Apply middlewares in reverse order
	for _, m := range slices.Backward(mw) {
		finalHandler = m(finalHandler)
	}

	result, err := finalHandler(ctx, request)
	if err != nil {
		return nil, handlerError(ctx, id, err)
	}

	// A handler may ask the client for more input before it can finish
	// (SEP-2322). Clients using protocol version 2026-07-28 or later receive
	// the request and retry; for older clients the requests are fulfilled here
	// with the server-initiated calls they understand, and the handler is
	// re-invoked with the answers.
	result, err = resolveMultiRoundTrip(ctx, s, result, callToolResultNeedsInput,
		func(ctx context.Context, roundTrip mcp.MultiRoundTripParams) (*mcp.CallToolResult, error) {
			retried := request
			retried.Params.MultiRoundTripParams = roundTrip
			return finalHandler(ctx, retried)
		})
	if err != nil {
		return nil, handlerError(ctx, id, err)
	}

	// Without this check a handler that returns neither a result nor an
	// error, on the first call or on a retry, would be answered with a null
	// result, which no client accepts.
	if result == nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INTERNAL_ERROR,
			err:  noResultError("tool", request.Params.Name),
		}
	}

	// Validate the tool's StructuredContent against its declared output
	// schema when output schema validation has been enabled via
	// WithOutputSchemaValidation. A validation failure is surfaced as a
	// tool execution error so the client cannot silently receive a result
	// that violates the declared contract.
	if s.outputValidator != nil {
		if _, vErr := s.outputValidator.validate(tool.Tool, result); vErr != nil {
			return validationToolResult(vErr), nil
		}
	}

	return s.limitToolResult(result), nil
}

// limitToolResult returns result when it fits in the configured limit.
// An oversized payload is replaced with an error result so those bytes are
// not sent or stored. CreateTaskResult hides Content behind json:"-", so
// callers that store one must measure a CallToolResult view of the same fields.
func (s *MCPServer) limitToolResult(result *mcp.CallToolResult) *mcp.CallToolResult {
	if result == nil || s.toolResultSizeLimit <= 0 {
		return result
	}
	encoded, err := json.Marshal(result)
	if err != nil || len(encoded) <= s.toolResultSizeLimit {
		return result
	}
	return mcp.NewToolResultError(fmt.Sprintf("tool result exceeds %d bytes", s.toolResultSizeLimit))
}

// handleTaskAugmentedToolCall handles tool calls that are executed as tasks.
// It creates a task entry, starts async execution, and returns CreateTaskResult immediately.
func (s *MCPServer) handleTaskAugmentedToolCall(
	ctx context.Context,
	id any,
	request mcp.CallToolRequest,
) (*mcp.CreateTaskResult, *requestError) {
	// Look up the tool - check both taskTools and regular tools
	s.toolsMu.RLock()
	taskTool, isTaskTool := s.taskTools[request.Params.Name]
	regularTool, isRegularTool := s.tools[request.Params.Name]
	s.toolsMu.RUnlock()

	// A session's own tool takes precedence over the server's, as it does in
	// handleToolCall, which routed this call here after finding it there.
	if session := ClientSessionFromContext(ctx); session != nil {
		if sessionWithTools, ok := session.(SessionWithTools); ok {
			if sessionTool, ok := sessionWithTools.GetSessionTools()[request.Params.Name]; ok {
				regularTool, isRegularTool = sessionTool, true
				isTaskTool = false
			}
		}
	}

	// Determine which tool to use and validate task support
	var toolToUse ServerTaskTool
	var hasTaskHandler bool

	if isTaskTool {
		// Tool is registered as a task tool
		toolToUse = taskTool
		hasTaskHandler = true
	} else if isRegularTool {
		// Tool is a regular tool with task support
		// Validate that it actually supports task augmentation
		if regularTool.Tool.Execution == nil ||
			(regularTool.Tool.Execution.TaskSupport != mcp.TaskSupportOptional &&
				regularTool.Tool.Execution.TaskSupport != mcp.TaskSupportRequired) {
			return nil, &requestError{
				id:   id,
				code: mcp.METHOD_NOT_FOUND,
				err:  fmt.Errorf("tool '%s' does not support task augmentation", request.Params.Name),
			}
		}

		hasTaskHandler = false
	} else {
		// Tool not found in either map
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_PARAMS,
			err:  fmt.Errorf("tool '%s' not found", request.Params.Name),
		}
	}

	// Generate task ID (UUID v4)
	taskID := uuid.New().String()

	// Extract TTL from task params.
	var ttl *int64
	if !IsModernRequest(ctx) && request.Params.Task != nil {
		ttl = request.Params.Task.TTL
	}
	// Fall back to the server default when no client TTL applies.
	if ttl == nil {
		ttl = s.defaultTaskTTLMs
	}

	// Create task entry (pollInterval is nil - server doesn't set a default)
	entry, err := s.createTask(ctx, taskID, request.Params.Name, ttl, nil)
	if err != nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INTERNAL_ERROR,
			err:  err,
		}
	}

	// Snapshot the task as "working" before launching execution, so the
	// CreateTaskResult reflects the just-created state even if the async
	// handler completes before we read it back (a fast/synchronous handler
	// can finish before this goroutine is scheduled).
	s.tasksMu.RLock()
	taskCopy := entry.task
	s.tasksMu.RUnlock()

	// Execute the tool asynchronously. The goroutine derives its context from
	// the request context with the per-request cancel stripped
	// (context.WithoutCancel), so it outlives the originating request; it is
	// cancelled only by tasks/cancel or TTL expiry, not by request return.
	if hasTaskHandler {
		go s.executeTaskTool(ctx, entry, toolToUse, request)
	} else {
		// Execute regular tool wrapped as a task
		go s.executeRegularToolAsTask(ctx, entry, regularTool, request)
	}

	// Return CreateTaskResult immediately.
	result := &mcp.CreateTaskResult{Task: taskCopy}
	if IsModernRequest(ctx) {
		result.SetResultType(mcp.ResultTypeTask)
	} else {
		result.Legacy = true
	}
	return result, nil
}

// newDetachedTaskContext returns the context a task runs under. It keeps the
// values of ctx but not its cancellation: ctx belongs to the tools/call request,
// which ends as soon as the CreateTaskResult is returned. The task is cancelled
// only through the returned cancel func, which tasks/cancel, TTL expiry and the
// shutdown of the transport that started the task call.
func newDetachedTaskContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithCancel(context.WithoutCancel(ctx))
}

// taskLifetimeKey is the context key for a context that ends when the
// transport serving a request shuts down. Each transport sets its own, so a
// task is cancelled with the transport that started it and not with another
// transport serving the same MCPServer.
type taskLifetimeKey struct{}

// withTaskLifetime returns a copy of ctx under which started tasks are
// cancelled when lifetime ends.
func withTaskLifetime(ctx, lifetime context.Context) context.Context {
	return context.WithValue(ctx, taskLifetimeKey{}, lifetime)
}

// cancelTaskOnShutdown cancels entry, as tasks/cancel does, once the lifetime
// set on ctx by withTaskLifetime ends. A worker calls the returned stop func
// when its handler returns. A nil stop means shutdown already cancelled the
// entry and the worker must skip its handler.
func (s *MCPServer) cancelTaskOnShutdown(ctx context.Context, entry *taskEntry) (stop func() bool) {
	lifetime, ok := ctx.Value(taskLifetimeKey{}).(context.Context)
	if !ok {
		return func() bool { return false }
	}
	hookCtx := context.WithoutCancel(ctx)
	cancel := func() {
		// AfterFunc runs outside the worker's recovery. The worker starts
		// after createTask returns, so cancellation hooks run inline here.
		defer func() {
			if r := recover(); r != nil {
				log.Printf("mcp-go: panic cancelling task %s on shutdown: %v", entry.task.TaskId, r)
			}
		}()
		_ = s.cancelTaskEntry(hookCtx, entry, "Task cancelled by server shutdown", false)
	}
	if lifetime.Err() != nil {
		cancel()
		return nil
	}
	return context.AfterFunc(lifetime, cancel)
}

// executeTaskTool executes a task tool handler asynchronously.
// It creates a cancellable context, stores the cancel function for potential cancellation,
// and executes the handler in the background, storing the result when complete.
func (s *MCPServer) executeTaskTool(
	ctx context.Context,
	entry *taskEntry,
	taskTool ServerTaskTool,
	request mcp.CallToolRequest,
) {
	defer func() {
		if r := recover(); r != nil {
			s.completeTask(entry, nil, fmt.Errorf("panic in task tool handler %s: %v", request.Params.Name, r))
		}
	}()

	// Create cancellable context for this task execution
	taskCtx, cancel := newDetachedTaskContext(ctx)
	defer cancel()

	// Register cancellation atomically with TTL cleanup, which may have
	// already removed the task, and with tasks/cancel, which may have ended
	// it while the created hook ran.
	s.tasksMu.Lock()
	entry.cancelFunc = cancel
	ended := s.tasks[entry.task.TaskId] != entry || entry.completed
	s.tasksMu.Unlock()
	if ended {
		cancel()
		_ = s.cancelTaskEntry(context.WithoutCancel(ctx), entry, context.Canceled.Error(), false)
		return
	}
	stop := s.cancelTaskOnShutdown(ctx, entry)
	if stop == nil {
		return
	}
	defer stop()

	// Execute the task tool handler
	result, err := taskTool.Handler(taskCtx, request)

	if err != nil {
		// If the error is due to context cancellation, don't mark as failed.
		// The cancelTask method will handle setting the proper status.
		// However, if cancelTask hasn't been called yet, we should still mark it.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			_ = s.cancelTaskEntry(context.WithoutCancel(ctx), entry, err.Error(), false)
			return
		}

		// Task failed - complete with error
		s.completeTask(entry, nil, err)
		return
	}

	// tasks/result has nothing to report for a handler that returned neither
	// a result nor an error, so the task fails.
	if result == nil {
		s.completeTask(entry, nil, noResultError("tool", request.Params.Name))
		return
	}

	if s.outputValidator != nil {
		if _, vErr := s.outputValidator.validateCreateTaskResult(taskTool.Tool, result); vErr != nil {
			s.completeTask(entry, validationToolResult(vErr), nil)
			return
		}
	}
	// Apply size limiting via limitCreateTaskResult, then convert to
	// *CallToolResult for storage. CreateTaskResult.Content/StructuredContent/IsError
	// are tagged json:"-" so marshalling *CreateTaskResult in handleGetTask would
	// silently drop all tool output; *CallToolResult marshals those fields correctly.
	limited := s.limitCreateTaskResult(result)
	callResult := &mcp.CallToolResult{
		Result:  mcp.Result{Meta: limited.Meta},
		Content: limited.Content,
		IsError: limited.IsError,
	}
	if limited.StructuredContent != nil {
		callResult.StructuredContent = limited.StructuredContent
	}
	s.completeTaskToolResult(entry, callResult)
}

// limitCreateTaskResult measures the payload tasks/result will copy out,
// including the handler's _meta. The content fields are omitted from
// CreateTaskResult's own JSON.
func (s *MCPServer) limitCreateTaskResult(result *mcp.CreateTaskResult) *mcp.CreateTaskResult {
	if result == nil {
		return nil
	}
	view := &mcp.CallToolResult{
		Result:            mcp.Result{Meta: result.Meta},
		Content:           result.Content,
		StructuredContent: result.StructuredContent,
		IsError:           result.IsError,
	}
	limited := s.limitToolResult(view)
	if limited == view {
		return result
	}
	stored := *result
	stored.Meta = nil
	stored.Content = limited.Content
	stored.StructuredContent = limited.StructuredContent
	stored.IsError = limited.IsError
	return &stored
}

// This is used for hybrid mode where a tool with TaskSupportOptional is called with task params.
func (s *MCPServer) executeRegularToolAsTask(
	ctx context.Context,
	entry *taskEntry,
	regularTool ServerTool,
	request mcp.CallToolRequest,
) {
	defer func() {
		if r := recover(); r != nil {
			s.completeTask(entry, nil, fmt.Errorf("panic in tool handler %s: %v", request.Params.Name, r))
		}
	}()

	// Create cancellable context for this task execution
	taskCtx, cancel := newDetachedTaskContext(ctx)
	defer cancel()

	// Register cancellation atomically with TTL cleanup, which may have
	// already removed the task, and with tasks/cancel, which may have ended
	// it while the created hook ran.
	s.tasksMu.Lock()
	entry.cancelFunc = cancel
	ended := s.tasks[entry.task.TaskId] != entry || entry.completed
	s.tasksMu.Unlock()
	if ended {
		cancel()
		_ = s.cancelTaskEntry(context.WithoutCancel(ctx), entry, context.Canceled.Error(), false)
		return
	}
	stop := s.cancelTaskOnShutdown(ctx, entry)
	if stop == nil {
		return
	}
	defer stop()

	// Execute the regular tool handler with middleware applied
	finalHandler := regularTool.Handler

	s.toolMiddlewareMu.RLock()
	mw := slices.Clone(s.toolHandlerMiddlewares)
	s.toolMiddlewareMu.RUnlock()
	for _, m := range slices.Backward(mw) {
		finalHandler = m(finalHandler)
	}

	// Drive the SEP-2322 multi round-trip on the task path: on an
	// input_required result the task parks (surfaced via tasks/get), waits for
	// the answer via tasks/update, and re-invokes the handler. Like the
	// synchronous resolveMultiRoundTrip, but spread across polls so the
	// originating request does not block.
	call := request
	for attempt := 0; ; attempt++ {
		// RLock prevent concurrent cancellation, completion, or TTL cleanup
		// from changing state during this check. Recheck before each round,
		// including after input has been claimed. Cancellation remains cooperative
		// once the handler starts.
		s.tasksMu.RLock()
		ended := entry.completed || s.tasks[entry.task.TaskId] != entry
		s.tasksMu.RUnlock()
		if ended {
			_ = s.cancelTaskEntry(context.WithoutCancel(ctx), entry, context.Canceled.Error(), false)
			return
		}
		result, err := finalHandler(taskCtx, call)
		if err != nil {
			// If the error is due to context cancellation, don't mark as failed.
			// The cancelTask method will handle setting the proper status.
			// However, if cancelTask hasn't been called yet, we should still mark it.
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				_ = s.cancelTaskEntry(context.WithoutCancel(ctx), entry, err.Error(), false)
				return
			}

			// Task failed, complete with error
			s.completeTask(entry, nil, err)
			return
		}

		// tasks/result has nothing to report for a handler that returned neither
		// a result nor an error, so the task fails.
		if result == nil {
			s.completeTask(entry, nil, noResultError("tool", request.Params.Name))
			return
		}

		if result.NeedsInput() {
			// An input_required result with no requests is the "retry later" /
			// load-shedding signal (see resolveMultiRoundTrip). There is nothing
			// for the client to answer, so parking would hang the task forever.
			// Fail fast, matching the synchronous path's ErrLoadShedding.
			if len(result.InputRequests) == 0 {
				s.completeTask(entry, nil, fmt.Errorf(
					"tool %q returned input_required with no input requests", request.Params.Name))
				return
			}
			// Parking in input_required is only answerable by modern clients
			// via tasks/update.
			if info := RequestProtocolInfoFromContext(ctx); info == nil || !info.Modern {
				// Fail the task with a clear error instead of parking.
				s.completeTask(entry, nil, fmt.Errorf(
					"tool %q requires client input, which is not supported for legacy task execution", request.Params.Name))
				return
			}
			if attempt >= maxLegacyInputRoundTrips {
				s.completeTask(entry, nil, fmt.Errorf(
					"tool %q exceeded %d input round trips", request.Params.Name, maxLegacyInputRoundTrips))
				return
			}
			responses, ok := s.awaitTaskInput(taskCtx, entry, result.InputRequests)
			if !ok {
				// Preserve an existing terminal state, otherwise record cancellation.
				_ = s.cancelTaskEntry(context.WithoutCancel(ctx), entry, "Task cancelled while awaiting input", false)
				return
			}
			call = request
			call.Params.MultiRoundTripParams = mcp.MultiRoundTripParams{
				InputResponses: responses,
				RequestState:   result.RequestState,
			}
			continue
		}

		// Validate the result's StructuredContent against the tool's declared output
		// schema when WithOutputSchemaValidation is enabled.
		if s.outputValidator != nil {
			if _, vErr := s.outputValidator.validate(regularTool.Tool, result); vErr != nil {
				// A validation failure replaces the result with a tool execution error
				// so the bad payload never reaches the client via tasks/result.
				s.completeTask(entry, validationToolResult(vErr), nil)
				return
			}
		}
		s.completeTaskToolResult(entry, s.limitToolResult(result))
		return
	}
}

func validateTaskInputCapabilities(ctx context.Context, requests mcp.InputRequests) error {
	info := RequestProtocolInfoFromContext(ctx)
	if info == nil || !info.Modern {
		return nil
	}
	caps := info.ClientCapabilities
	if caps == nil {
		caps = &mcp.ClientCapabilities{}
	}
	for key, request := range requests {
		supported := false
		switch request.Method {
		case mcp.MethodElicitationCreate:
			if caps.Elicitation != nil && request.Elicitation != nil {
				switch request.Elicitation.Mode {
				case "", mcp.ElicitationModeForm:
					supported = caps.Elicitation.Form != nil
				case mcp.ElicitationModeURL:
					supported = caps.Elicitation.URL != nil
				}
			}
		case mcp.MethodSamplingCreateMessage:
			supported = caps.Sampling != nil && request.Sampling != nil
			if supported && (len(request.Sampling.Tools) > 0 || request.Sampling.ToolChoice != nil) {
				supported = caps.Sampling.Tools != nil
			}
		case mcp.MethodListRoots:
			supported = caps.Roots != nil
		}
		if !supported {
			return fmt.Errorf("task input %q (%s) requires undeclared client capabilities", key, request.Method)
		}
	}
	return nil
}

// awaitTaskInput parks a task in input_required, publishing requests for the
// client to answer via tasks/update, and blocks until all answers arrive or the
// task is cancelled/expired (taskCtx done).
// Reusing a key from an earlier input round fails the task before publication.
func (s *MCPServer) awaitTaskInput(
	taskCtx context.Context,
	entry *taskEntry,
	requests mcp.InputRequests,
) (mcp.InputResponses, bool) {
	// Copy before parking; custom marshalers must run outside tasksMu.
	pending, err := copyTaskInputRequests(requests)
	if err != nil {
		s.completeTask(entry, nil, fmt.Errorf("tool %q input requests cannot be copied: %w", entry.toolName, err))
		return nil, false
	}
	if err := validateTaskInputCapabilities(taskCtx, pending); err != nil {
		s.completeTask(entry, nil, err)
		return nil, false
	}
	s.tasksMu.Lock()
	if entry.completed || s.tasks[entry.task.TaskId] != entry {
		s.tasksMu.Unlock()
		return nil, false
	}
	for key := range pending {
		if _, delivered := entry.deliveredInputKeys[key]; delivered {
			s.tasksMu.Unlock()
			s.completeTask(entry, nil, fmt.Errorf(
				"tool %q re-issued input request key %q; inputRequests keys must be unique over a task's lifetime",
				entry.toolName, key))
			return nil, false
		}
	}
	if entry.deliveredInputKeys == nil {
		entry.deliveredInputKeys = make(map[string]struct{}, len(pending))
	}
	for key := range pending {
		entry.deliveredInputKeys[key] = struct{}{}
	}
	entry.task.Status = mcp.TaskStatusInputRequired
	entry.task.LastUpdatedAt = time.Now().UTC().Format(time.RFC3339)
	entry.inputRequests = pending
	entry.inputResponses = nil
	// Drain any stale ready signal from a previous round so we wait for a fresh
	// tasks/update rather than returning immediately.
	select {
	case <-entry.inputReady:
	default:
	}
	task := entry.task
	s.tasksMu.Unlock()

	s.sendTaskStatusNotification(entry, task)

	select {
	case <-entry.inputReady:
	case <-taskCtx.Done():
		return nil, false
	}

	s.tasksMu.Lock()
	if entry.completed || s.tasks[entry.task.TaskId] != entry {
		s.tasksMu.Unlock()
		return nil, false
	}
	responses := entry.inputResponses
	entry.inputResponses = nil
	entry.inputRequests = nil
	entry.task.Status = mcp.TaskStatusWorking
	entry.task.LastUpdatedAt = time.Now().UTC().Format(time.RFC3339)
	task = entry.task
	s.tasksMu.Unlock()

	s.sendTaskStatusNotification(entry, task)
	return responses, true
}

func (s *MCPServer) handleNotification(
	ctx context.Context,
	notification mcp.JSONRPCNotification,
) mcp.JSONRPCMessage {
	// Handle cancellation notifications per MCP spec
	if notification.Method == string(mcp.MethodNotificationCancelled) {
		if reqID, ok := notification.Params.AdditionalFields["requestId"]; ok {
			s.cancelRequest(ctx, reqID)
		}
		return nil
	}

	s.notificationHandlersMu.RLock()
	handler, ok := s.notificationHandlers[notification.Method]
	s.notificationHandlersMu.RUnlock()

	if ok {
		handler(ctx, notification)
	}
	return nil
}

func createResponse(id any, result any) mcp.JSONRPCMessage {
	return mcp.NewJSONRPCResultResponse(mcp.NewRequestId(id), result)
}

func createErrorResponse(
	id any,
	code int,
	message string,
) mcp.JSONRPCMessage {
	return mcp.JSONRPCError{
		JSONRPC: mcp.JSONRPC_VERSION,
		ID:      mcp.NewRequestId(id),
		Error:   mcp.NewJSONRPCErrorDetails(code, message, nil),
	}
}

// marshalResponse encodes a message for the wire. A result that cannot be
// encoded, such as one holding NaN, becomes an INTERNAL_ERROR for the same
// request id, so the client is not left waiting for a response.
func marshalResponse(response mcp.JSONRPCMessage) ([]byte, error) {
	data, err := json.Marshal(response)
	if result, ok := response.(mcp.JSONRPCResponse); ok && err != nil {
		return json.Marshal(createErrorResponse(
			result.ID.Value(),
			mcp.INTERNAL_ERROR,
			fmt.Sprintf("failed to marshal response: %v", err),
		))
	}
	return data, err
}

//
// Task Request Handlers
//

// handleGetTask handles tasks/get requests to retrieve task status.
func (s *MCPServer) handleGetTask(
	ctx context.Context,
	id any,
	request mcp.GetTaskRequest,
) (*mcp.GetTaskResult, *requestError) {
	// For modern protocol (SEP-2663).
	if IsModernRequest(ctx) {
		entry, err := s.getTaskEntry(ctx, request.Params.TaskId)
		if err != nil {
			return nil, &requestError{
				id:   id,
				code: mcp.INVALID_PARAMS,
				err:  err,
			}
		}

		s.tasksMu.RLock()
		taskCopy := entry.task
		storedResult := entry.result
		resultErr := entry.resultErr
		pendingInputRequests := maps.Clone(entry.inputRequests)
		s.tasksMu.RUnlock()

		result := mcp.NewGetTaskResult(taskCopy)
		result.SetResultType(mcp.ResultTypeComplete)

		switch taskCopy.Status {
		case mcp.TaskStatusCompleted:
			if raw, ok := storedResult.(json.RawMessage); ok {
				result.TaskResult = slices.Clone(raw)
				break
			}
			if storedResult != nil {
				raw, marshalErr := json.Marshal(storedResult)
				if marshalErr != nil {
					// The result cannot be encoded. Report it as a task error
					// rather than returning a successful but empty result,
					// which would silently drop the tool output.
					return nil, &requestError{
						id:   id,
						code: mcp.INTERNAL_ERROR,
						err:  fmt.Errorf("task %q result is not JSON-encodable: %w", request.Params.TaskId, marshalErr),
					}
				}
				result.TaskResult = json.RawMessage(raw)
			}
		case mcp.TaskStatusFailed:
			if resultErr != nil {
				result.TaskError = taskErrorDetails(resultErr)
			}
		case mcp.TaskStatusInputRequired:
			var snapshotErr error
			result.InputRequests, snapshotErr = copyTaskInputRequests(pendingInputRequests)
			if snapshotErr != nil {
				return nil, &requestError{
					id:   id,
					code: mcp.INTERNAL_ERROR,
					err:  fmt.Errorf("task %q input requests cannot be copied: %w", request.Params.TaskId, snapshotErr),
				}
			}
		}

		return &result, nil
	}

	// Legacy path: return task state only.
	task, _, err := s.getTask(ctx, request.Params.TaskId)
	if err != nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_PARAMS,
			err:  err,
		}
	}

	r := mcp.NewGetTaskResult(task)
	r.Legacy = true
	return &r, nil
}

// handleUpdateTask handles tasks/update requests.
func (s *MCPServer) handleUpdateTask(
	ctx context.Context,
	id any,
	request mcp.UpdateTaskRequest,
) (*mcp.UpdateTaskResult, *requestError) {
	entry, err := s.getTaskEntry(ctx, request.Params.TaskId)
	if err != nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_PARAMS,
			err:  err,
		}
	}

	// Accumulate answers while retaining outstanding inputs.
	s.tasksMu.Lock()
	if s.tasks[request.Params.TaskId] != entry {
		s.tasksMu.Unlock()
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_PARAMS,
			err:  fmt.Errorf("task not found"),
		}
	}
	if status := entry.task.Status; status != mcp.TaskStatusInputRequired {
		s.tasksMu.Unlock()
		// No inputs are outstanding, acknowledge retries without applying them again.
		result := &mcp.UpdateTaskResult{}
		result.SetResultType(mcp.ResultTypeComplete)
		return result, nil
	}
	pending := maps.Clone(entry.inputRequests)
	s.tasksMu.Unlock()

	// Typed answers may invoke custom marshalers; validate outside tasksMu.
	type validatedAnswer struct {
		response mcp.InputResponse
		err      error
	}
	validated := make(map[string]validatedAnswer, len(request.Params.InputResponses))
	for key, response := range request.Params.InputResponses {
		req, outstanding := pending[key]
		if !outstanding {
			continue
		}
		err := response.DecodeFor(req.Method)
		if err == nil && req.Method == mcp.MethodElicitationCreate &&
			(response.Elicitation == nil ||
				(response.Elicitation.Action != mcp.ElicitationResponseActionAccept &&
					response.Elicitation.Action != mcp.ElicitationResponseActionDecline &&
					response.Elicitation.Action != mcp.ElicitationResponseActionCancel)) {
			err = fmt.Errorf("input response %s: action must be accept, decline, or cancel", req.Method)
		}
		if err == nil && req.Method == mcp.MethodListRoots &&
			(response.Roots == nil || response.Roots.Roots == nil) {
			err = fmt.Errorf("input response %s: roots must be an array", req.Method)
		}
		validated[key] = validatedAnswer{response: response, err: err}
	}

	s.tasksMu.Lock()
	if s.tasks[request.Params.TaskId] != entry {
		s.tasksMu.Unlock()
		return nil, &requestError{id: id, code: mcp.INVALID_PARAMS, err: fmt.Errorf("task not found")}
	}
	if entry.task.Status != mcp.TaskStatusInputRequired {
		s.tasksMu.Unlock()
		result := &mcp.UpdateTaskResult{}
		result.SetResultType(mcp.ResultTypeComplete)
		return result, nil
	}
	// Recheck outstanding keys after concurrent updates, cancellation, or expiry.
	pending = maps.Clone(entry.inputRequests)
	accepted := make(mcp.InputResponses, len(validated))
	for key, answer := range validated {
		if _, outstanding := pending[key]; !outstanding {
			continue
		}
		if answer.err != nil {
			s.tasksMu.Unlock()
			return nil, &requestError{
				id: id, code: mcp.INVALID_PARAMS,
				err: fmt.Errorf("input response %q: %w", key, answer.err),
			}
		}
		accepted[key] = answer.response
	}
	if entry.inputResponses == nil {
		entry.inputResponses = make(mcp.InputResponses)
	}
	for key, response := range accepted {
		entry.inputResponses[key] = response
		delete(pending, key)
	}
	if len(pending) != len(entry.inputRequests) {
		entry.inputRequests = pending
		entry.task.LastUpdatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	// Resume only after every outstanding request has been answered.
	if len(pending) == 0 && entry.inputReady != nil {
		entry.task.Status = mcp.TaskStatusWorking
		select {
		case entry.inputReady <- struct{}{}:
		default:
		}
	}
	s.tasksMu.Unlock()

	result := &mcp.UpdateTaskResult{}
	result.SetResultType(mcp.ResultTypeComplete)
	return result, nil
}

// handleListTasks handles tasks/list requests to list all tasks.
func (s *MCPServer) handleListTasks(
	ctx context.Context,
	id any,
	request mcp.ListTasksRequest,
) (*mcp.ListTasksResult, *requestError) {
	tasks := s.listTasks(ctx)

	// Sort tasks by TaskId for consistent pagination
	sort.Slice(tasks, func(i, j int) bool {
		return tasks[i].TaskId < tasks[j].TaskId
	})

	// Apply pagination
	tasksToReturn, nextCursor, err := listByPagination(
		ctx,
		s,
		request.Params.Cursor,
		tasks,
	)
	if err != nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_PARAMS,
			err:  err,
		}
	}

	result := mcp.ListTasksResult{
		Tasks: tasksToReturn,
		PaginatedResult: mcp.PaginatedResult{
			NextCursor: nextCursor,
		},
	}
	return &result, nil
}

// handleTaskResult handles tasks/result requests to get task results.
func (s *MCPServer) handleTaskResult(
	ctx context.Context,
	id any,
	request mcp.TaskResultRequest,
) (*mcp.TaskResultResult, *requestError) {
	task, done, err := s.getTask(ctx, request.Params.TaskId)
	if err != nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_PARAMS,
			err:  err,
		}
	}

	// Wait for task completion if not terminal
	if !task.Status.IsTerminal() {
		select {
		case <-done:
			// Task completed
		case <-ctx.Done():
			return nil, &requestError{
				id:   id,
				code: mcp.REQUEST_INTERRUPTED,
				err:  ctx.Err(),
			}
		}
	}

	// Re-fetch the task entry to get the final result/error under lock
	entry, err := s.getTaskEntry(ctx, request.Params.TaskId)
	if err != nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_PARAMS,
			err:  err,
		}
	}

	// Read result and error under lock
	s.tasksMu.RLock()
	storedResult := entry.result
	resultErr := entry.resultErr
	taskID := entry.task.TaskId
	s.tasksMu.RUnlock()

	// Return error if task failed
	if resultErr != nil {
		if errors.Is(resultErr, context.Canceled) {
			return nil, &requestError{
				id:   id,
				code: mcp.REQUEST_INTERRUPTED,
				err:  resultErr,
			}
		}
		// tasks/result must return the same JSON-RPC error the underlying
		// tools/call would have returned.
		return nil, handlerError(ctx, id, resultErr)
	}

	// Extract the CallToolResult and populate TaskResultResult
	result := &mcp.TaskResultResult{
		Result: mcp.Result{
			Meta: mcp.WithRelatedTask(taskID),
		},
	}

	switch taskResult := storedResult.(type) {
	case *mcp.CallToolResult:
		result.Content = taskResult.Content
		result.StructuredContent = taskResult.StructuredContent
		if len(taskResult.RawStructuredContent) > 0 {
			result.StructuredContent = append(json.RawMessage(nil), taskResult.RawStructuredContent...)
		}
		result.IsError = taskResult.IsError
		mergeTaskResultMeta(result, taskResult.Meta)
	case *mcp.CreateTaskResult:
		result.Content = taskResult.Content
		result.StructuredContent = taskResult.StructuredContent
		result.IsError = taskResult.IsError
		mergeTaskResultMeta(result, taskResult.Meta)
	}

	return result, nil
}

func mergeTaskResultMeta(result *mcp.TaskResultResult, meta *mcp.Meta) {
	if meta == nil {
		return
	}

	if result.Meta.AdditionalFields == nil {
		result.Meta.AdditionalFields = make(map[string]any)
	}

	for k, v := range meta.AdditionalFields {
		if k != mcp.RelatedTaskMetaKey {
			result.Meta.AdditionalFields[k] = v
		}
	}
}

// handleCancelTask handles tasks/cancel requests to cancel a task.
func (s *MCPServer) handleCancelTask(
	ctx context.Context,
	id any,
	request mcp.CancelTaskRequest,
) (*mcp.CancelTaskResult, *requestError) {
	// Legacy rejects cancelling a terminal task, modern acks. The
	// terminal check happens under the task lock to avoid racing completion.
	err := s.cancelTask(ctx, request.Params.TaskId, !IsModernRequest(ctx))
	if err != nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_PARAMS,
			err:  err,
		}
	}

	// Modern protocol (SEP-2663): ack-only, no task state in response.
	if IsModernRequest(ctx) {
		result := mcp.CancelTaskResult{}
		result.SetResultType(mcp.ResultTypeComplete)
		return &result, nil
	}

	// Legacy: return the cancelled task state.
	task, _, err := s.getTask(ctx, request.Params.TaskId)
	if err != nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_PARAMS,
			err:  err,
		}
	}

	result := mcp.NewCancelTaskResult(task)
	result.Legacy = true
	return &result, nil
}

const maxCompletionValues = 100

func (s *MCPServer) handleComplete(
	ctx context.Context,
	id any,
	request mcp.CompleteRequest,
) (*mcp.CompleteResult, *requestError) {
	var completion *mcp.Completion
	var err error
	switch ref := request.Params.Ref.(type) {
	case mcp.PromptReference:
		completion, err = s.promptCompletionProvider.CompletePromptArgument(
			ctx,
			ref.Name,
			request.Params.Argument,
			request.Params.Context,
		)
	case mcp.ResourceReference:
		completion, err = s.resourceCompletionProvider.CompleteResourceArgument(
			ctx,
			ref.URI,
			request.Params.Argument,
			request.Params.Context,
		)
	default:
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_REQUEST,
			err:  fmt.Errorf("unknown reference type: %v", ref),
		}
	}
	if err != nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INTERNAL_ERROR,
			err:  err,
		}
	}

	// Defensive nil check: default providers always return non-nil completions,
	// but custom providers might erroneously return nil. Treat as empty result.
	if completion == nil {
		completion = &mcp.Completion{}
	}

	result := &mcp.CompleteResult{
		Completion: *completion,
	}
	// values is a required array, so a provider with no matches still sends []
	// rather than null.
	if result.Completion.Values == nil {
		result.Completion.Values = []string{}
	}
	if n := len(result.Completion.Values); n > maxCompletionValues {
		result.Completion.Values = result.Completion.Values[:maxCompletionValues]
		result.Completion.Total = max(result.Completion.Total, n)
		result.Completion.HasMore = true
	}
	return result, nil
}

//
// Task Management Methods
//

// createTask creates a new task entry and returns it.
// Returns an error if the max concurrent tasks limit is exceeded.
func (s *MCPServer) createTask(ctx context.Context, taskID string, toolName string, ttl *int64, pollInterval *int64) (*taskEntry, error) {
	// Build task entry first (no lock needed)
	opts := []mcp.TaskOption{}
	if ttl != nil {
		opts = append(opts, mcp.WithTaskTTL(*ttl))
	}
	if pollInterval != nil {
		opts = append(opts, mcp.WithTaskPollInterval(*pollInterval))
	}
	task := mcp.NewTask(taskID, opts...)
	createdAt := time.Now()

	entry := &taskEntry{
		task:       task,
		sessionID:  getSessionID(ctx),
		toolName:   toolName,
		createdAt:  createdAt,
		modernTask: IsModernRequest(ctx),
		done:       make(chan struct{}),
		inputReady: make(chan struct{}, 1),
	}
	entry.stdioOwner, _ = ClientSessionFromContext(ctx).(*stdioListener)

	// Single critical section for check + increment + insert
	s.tasksMu.Lock()

	// Check concurrent task limit
	if s.maxConcurrentTasks != nil && *s.maxConcurrentTasks > 0 {
		if s.activeTasks >= *s.maxConcurrentTasks {
			s.tasksMu.Unlock()
			return nil, fmt.Errorf("max concurrent tasks limit reached (%d)", *s.maxConcurrentTasks)
		}
	}

	// Increment active task counter and insert task atomically
	s.activeTasks++
	s.tasks[taskID] = entry
	// With no hooks there is nothing to wait for.
	entry.createdHookDone = s.taskHooks == nil
	s.tasksMu.Unlock()

	// Fire task created hook, outside the lock: a hook may take time, or
	// read task state through the server.
	if s.taskHooks != nil {
		metrics := TaskMetrics{
			TaskID:    taskID,
			ToolName:  toolName,
			Status:    task.Status,
			CreatedAt: createdAt,
			SessionID: getSessionID(ctx),
		}
		func() {
			// However the hook ends: one that panics must not leave the
			// task's later hooks waiting.
			defer s.finishCreatedHook(entry)
			s.taskHooks.taskCreated(ctx, metrics)
		}()
	}

	// Start TTL cleanup if specified
	if ttl != nil && *ttl > 0 {
		if time.Since(createdAt).Milliseconds() >= *ttl {
			defer s.scheduleTaskCleanup(taskID, entry, 0)
			_ = s.cancelTaskEntry(context.WithoutCancel(ctx), entry, "Task expired during creation", false)
			return nil, fmt.Errorf("task expired before execution started")
		}
		go s.scheduleTaskCleanup(taskID, entry, *ttl)
	}

	return entry, nil
}

// finishCreatedHook records that entry's created hook has returned and runs
// the hooks that waited for it, in the order they arrived.
func (s *MCPServer) finishCreatedHook(entry *taskEntry) {
	s.tasksMu.Lock()
	entry.createdHookDone = true
	pending := entry.pendingHooks
	entry.pendingHooks = nil
	s.tasksMu.Unlock()
	for _, fire := range pending {
		fire()
	}
}

// fireTaskHook runs fire, a hook of entry, with ctx now, or after the
// created hook when that is still running. A hook that waits runs once
// the request that raised it may have ended, so it gets ctx's values
// without its cancellation. Never under tasksMu.
func (s *MCPServer) fireTaskHook(ctx context.Context, entry *taskEntry, fire func(context.Context)) {
	s.tasksMu.Lock()
	if !entry.createdHookDone {
		later := context.WithoutCancel(ctx)
		entry.pendingHooks = append(entry.pendingHooks, func() { fire(later) })
		s.tasksMu.Unlock()
		return
	}
	s.tasksMu.Unlock()
	fire(ctx)
}

// getTask retrieves a task by ID within the current session.
// Returns a copy of the task and the done channel for waiting on completion.
func (s *MCPServer) getTask(ctx context.Context, taskID string) (mcp.Task, chan struct{}, error) {
	s.tasksMu.RLock()
	entry, exists := s.tasks[taskID]
	if !exists {
		// Check if this task was recently expired
		if _, wasExpired := s.expiredTasks[taskID]; wasExpired {
			s.tasksMu.RUnlock()
			return mcp.Task{}, nil, fmt.Errorf("task has expired")
		}
		s.tasksMu.RUnlock()
		return mcp.Task{}, nil, fmt.Errorf("task not found")
	}

	// Cross-origin isolation, a request must not reach a task created under a
	// different protocol surface. This keeps modern (bearer-token) tasks
	// invisible to legacy callers and vice versa.
	if entry.modernTask != IsModernRequest(ctx) {
		s.tasksMu.RUnlock()
		return mcp.Task{}, nil, fmt.Errorf("task not found")
	}

	// Verify session isolation
	if entry.sessionID != getSessionID(ctx) {
		s.tasksMu.RUnlock()
		return mcp.Task{}, nil, fmt.Errorf("task not found")
	}
	taskCopy := entry.task
	done := entry.done
	s.tasksMu.RUnlock()

	return taskCopy, done, nil
}

// getTaskEntry retrieves the raw task entry for internal use (requires caller to handle synchronization).
func (s *MCPServer) getTaskEntry(ctx context.Context, taskID string) (*taskEntry, error) {
	s.tasksMu.RLock()
	entry, exists := s.tasks[taskID]
	if !exists {
		// Check if this task was recently expired
		if _, wasExpired := s.expiredTasks[taskID]; wasExpired {
			s.tasksMu.RUnlock()
			return nil, fmt.Errorf("task has expired")
		}
		s.tasksMu.RUnlock()
		return nil, fmt.Errorf("task not found")
	}
	s.tasksMu.RUnlock()

	// Cross-origin isolation. A legacy request must not reach a
	// modern-origin task or vice versa.
	if entry.modernTask != IsModernRequest(ctx) {
		return nil, fmt.Errorf("task not found")
	}

	// Verify session isolation
	if entry.sessionID != getSessionID(ctx) {
		return nil, fmt.Errorf("task not found")
	}

	return entry, nil
}

// listTasks returns copies of all tasks for the current session.
func (s *MCPServer) listTasks(ctx context.Context) []mcp.Task {
	modern := IsModernRequest(ctx)
	sessionID := getSessionID(ctx)

	s.tasksMu.RLock()
	defer s.tasksMu.RUnlock()

	var tasks []mcp.Task
	for _, entry := range s.tasks {
		// Cross-origin isolation, never expose a task created under a different
		// protocol surface.
		if entry.modernTask != modern {
			continue
		}
		if entry.sessionID == sessionID {
			tasks = append(tasks, entry.task)
		}
	}

	return tasks
}

// completeTaskToolResult checks the tool output before completing the task.
func (s *MCPServer) completeTaskToolResult(entry *taskEntry, result *mcp.CallToolResult) {
	raw, err := json.Marshal(result)
	if err != nil {
		s.completeTask(entry, nil, fmt.Errorf("tool result is not JSON-encodable: %w", err))
		return
	}
	if entry.modernTask {
		s.completeTask(entry, json.RawMessage(raw), nil)
		return
	}
	s.completeTask(entry, result, nil)
}

// completeTask marks a task as completed with the given result.
func (s *MCPServer) completeTask(entry *taskEntry, result any, err error) {
	s.tasksMu.Lock()

	// Guard against double completion
	if entry.completed {
		s.tasksMu.Unlock()
		return
	}

	completedAt := time.Now()
	duration := completedAt.Sub(entry.createdAt)

	if err != nil {
		entry.task.Status = mcp.TaskStatusFailed
		entry.task.StatusMessage = err.Error()
		entry.resultErr = err
	} else {
		entry.task.Status = mcp.TaskStatusCompleted
		entry.result = result
	}

	// Update the lastUpdatedAt timestamp
	entry.task.LastUpdatedAt = completedAt.UTC().Format(time.RFC3339)

	// Mark as completed and signal
	entry.completed = true
	close(entry.done)

	// Decrement active tasks counter
	s.activeTasks--
	task := entry.task
	metrics := TaskMetrics{
		TaskID:        task.TaskId,
		ToolName:      entry.toolName,
		Status:        task.Status,
		StatusMessage: task.StatusMessage,
		CreatedAt:     entry.createdAt,
		CompletedAt:   &completedAt,
		Duration:      duration,
		SessionID:     entry.sessionID,
		Error:         err,
	}
	s.tasksMu.Unlock()

	// Send task status notification
	s.sendTaskStatusNotification(entry, task)

	// Fire task hooks, after the created hook if it is still running
	if s.taskHooks != nil {
		s.fireTaskHook(context.Background(), entry, func(ctx context.Context) {
			if err != nil {
				s.taskHooks.taskFailed(ctx, metrics)
			} else {
				s.taskHooks.taskCompleted(ctx, metrics)
			}
		})
	}
}

// cancelTask cancels a running task. When rejectTerminal is set (legacy path),
// cancelling an already-terminal task fails with an error instead of acking.
func (s *MCPServer) cancelTask(ctx context.Context, taskID string, rejectTerminal bool) error {
	entry, err := s.getTaskEntry(ctx, taskID)
	if err != nil {
		return err
	}
	return s.cancelTaskEntry(ctx, entry, "Task cancelled by request", rejectTerminal)
}

// cancelTaskEntry records a cancellation and invokes observers after unlocking.
// TODO: When integrating #1388, update its shutdown callback to call
// s.cancelTaskEntry(hookCtx, entry, "Task cancelled by server shutdown", false).
func (s *MCPServer) cancelTaskEntry(ctx context.Context, entry *taskEntry, message string, rejectTerminal bool) error {
	s.tasksMu.Lock()

	// Already terminal. legacy (rejectTerminal) returns INVALID_PARAMS, modern acks.
	// Checked under the lock so a just-completed entry isn't raced.
	if entry.completed {
		status := entry.task.Status
		s.tasksMu.Unlock()
		if rejectTerminal {
			return fmt.Errorf("cannot cancel task in terminal status: %s", status)
		}
		return nil
	}
	cancel := entry.cancelFunc
	cancelledAt := time.Now()
	entry.task.Status = mcp.TaskStatusCancelled
	entry.task.StatusMessage = message
	entry.task.LastUpdatedAt = cancelledAt.UTC().Format(time.RFC3339)
	entry.resultErr = context.Canceled
	entry.inputResponses = nil
	entry.inputRequests = nil
	entry.completed = true
	close(entry.done)
	s.activeTasks--
	task := entry.task
	metrics := TaskMetrics{
		TaskID:        task.TaskId,
		ToolName:      entry.toolName,
		Status:        task.Status,
		StatusMessage: task.StatusMessage,
		CreatedAt:     entry.createdAt,
		CompletedAt:   &cancelledAt,
		Duration:      cancelledAt.Sub(entry.createdAt),
		SessionID:     entry.sessionID,
	}
	s.tasksMu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.sendTaskStatusNotification(entry, task)
	if s.taskHooks != nil {
		// After the created hook, if it is still running.
		s.fireTaskHook(ctx, entry, func(ctx context.Context) { s.taskHooks.taskCancelled(ctx, metrics) })
	}
	return nil
}

// scheduleTaskCleanup cancels unfinished task execution and removes the task from
// storage after its TTL expires so clients have the full TTL window to retrieve results.
// It only performs cleanup if the stored task entry matches expected.
func (s *MCPServer) scheduleTaskCleanup(taskID string, expected *taskEntry, ttlMs int64) {
	if ttlMs > 0 {
		ttlMs = max(0, ttlMs-time.Since(expected.createdAt).Milliseconds())
	}
	waitTaskTTL(ttlMs, time.Sleep)

	var cancel context.CancelFunc
	s.tasksMu.Lock()
	entry, ok := s.tasks[taskID]
	if !ok || entry != expected {
		s.tasksMu.Unlock()
		return
	}
	if !entry.completed {
		cancel = entry.cancelFunc
	}
	delete(s.tasks, taskID)
	s.expiredTasks[taskID] = time.Now()
	s.tasksMu.Unlock()

	if cancel != nil {
		cancel()
	}

	// Remove tombstone after 5 minutes.
	time.AfterFunc(5*time.Minute, func() {
		s.tasksMu.Lock()
		delete(s.expiredTasks, taskID)
		s.tasksMu.Unlock()
	})
}

func waitTaskTTL(ttlMs int64, sleep func(time.Duration)) {
	const maxChunkMs = int64((1<<63 - 1) / time.Millisecond)
	for ttlMs > 0 {
		chunkMs := min(ttlMs, maxChunkMs)
		sleep(time.Duration(chunkMs) * time.Millisecond)
		ttlMs -= chunkMs
	}
}

// sendTaskStatusNotification sends task status only to its originating session.
func (s *MCPServer) sendTaskStatusNotification(entry *taskEntry, task mcp.Task) {
	if entry.modernTask || entry.sessionID == "" {
		return
	}
	// Resolve the destination once. Even if Listen returns after this lookup,
	// the selected queue belongs to the original listener.
	value, _ := s.sessions.Load(entry.sessionID)
	session, ok := value.(ClientSession)
	if !ok || !session.Initialized() {
		return
	}
	if listener, _ := session.(*stdioListener); listener != entry.stdioOwner {
		return
	}

	// Convert task to map[string]any for notification params
	taskMap := map[string]any{
		"taskId":        task.TaskId,
		"status":        task.Status,
		"createdAt":     task.CreatedAt,
		"lastUpdatedAt": task.LastUpdatedAt,
	}

	if task.TTL != nil {
		taskMap["ttl"] = *task.TTL   // legacy field name (2025-11-25)
		taskMap["ttlMs"] = *task.TTL // SEP-2663 field name
	}

	if task.StatusMessage != "" {
		taskMap["statusMessage"] = task.StatusMessage
	}
	if task.PollInterval != nil {
		taskMap["pollInterval"] = *task.PollInterval   // legacy field name (2025-11-25)
		taskMap["pollIntervalMs"] = *task.PollInterval // SEP-2663 field name
	}

	_ = s.sendSessionNotification(session, mcp.MethodNotificationTasksStatus, taskMap)
}

// getSessionID extracts the session ID from the context.
func getSessionID(ctx context.Context) string {
	if session := ClientSessionFromContext(ctx); session != nil {
		return session.SessionID()
	}
	return ""
}

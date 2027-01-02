package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// modernMeta builds the per-request _meta every request must carry from
// protocol version 2026-07-28 onward.
func modernMeta() map[string]any {
	return map[string]any{
		mcp.MetaKeyProtocolVersion: mcp.ProtocolVersion20260728,
		mcp.MetaKeyClientInfo: map[string]any{
			"name":    "test-client",
			"version": "1.0.0",
		},
		mcp.MetaKeyClientCapabilities: map[string]any{},
	}
}

// postModern sends a modern JSON-RPC request with the headers SEP-2243
// requires, and returns the raw HTTP response.
func postModern(t *testing.T, url string, method mcp.MCPMethod, params map[string]any) *http.Response {
	t.Helper()
	return postModernWithMeta(t, url, method, params, modernMeta())
}

// postModernWithMeta is postModern with the request's _meta supplied by the
// caller.
func postModernWithMeta(t *testing.T, url string, method mcp.MCPMethod, params, meta map[string]any) *http.Response {
	t.Helper()

	if params == nil {
		params = map[string]any{}
	}
	params["_meta"] = meta

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
	req.Header.Set(mcp.HeaderMethod, string(method))

	rawParams, err := json.Marshal(params)
	require.NoError(t, err)
	if name, ok := mcp.ExtractHeaderName(method, rawParams); ok {
		encoded, ok := mcp.EncodeHeaderValue(name)
		require.True(t, ok)
		req.Header.Set(mcp.HeaderName, encoded)
	}

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func decodeJSONRPC(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	var message map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&message))
	return message
}

func TestStreamableHTTP_PromptPanicHidesDetails(t *testing.T) {
	panicErr := errors.New("private handler detail")
	var errorCalls atomic.Int32
	hooks := &Hooks{}
	hooks.AddOnError(func(_ context.Context, _ any, method mcp.MCPMethod, _ any, err error) {
		assert.Equal(t, mcp.MethodPromptsGet, method)
		assert.ErrorIs(t, err, panicErr)
		errorCalls.Add(1)
	})
	s := NewMCPServer("test", "1.0.0", WithHooks(hooks))
	s.AddPrompt(mcp.NewPrompt("boom"), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		panic(panicErr)
	})
	httpServer := NewTestStreamableHTTPServer(s)
	t.Cleanup(httpServer.Close)

	resp := postModern(t, httpServer.URL, mcp.MethodPromptsGet, map[string]any{"name": "boom"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var response mcp.JSONRPCError
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&response))
	assert.Equal(t, mcp.NewRequestId(int64(1)), response.ID)
	assert.Equal(t, mcp.INTERNAL_ERROR, response.Error.Code)
	assert.Equal(t, "internal error", response.Error.Message)
	assert.Nil(t, response.Error.Data)
	assert.EqualValues(t, 1, errorCalls.Load())
}

func TestModernProtocol_TaskSessionIsolation(t *testing.T) {
	s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
	s.AddTool(mcp.NewTool("work", mcp.WithTaskSupport(mcp.TaskSupportOptional)), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("private-result"), nil
	})
	httpServer := httptest.NewServer(NewStreamableHTTPServer(s, WithStateful(true)))
	defer httpServer.Close()
	sessionID := initializeSession(t, httpServer.URL)

	postLegacy := func(method mcp.MCPMethod, params map[string]any) map[string]any {
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL, bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set(HeaderKeySessionID, sessionID)
		req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20251125)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		if resp.Header.Get("Content-Type") != "text/event-stream" {
			return decodeJSONRPC(t, resp)
		}
		reader := bufio.NewReader(resp.Body)
		for {
			var message map[string]any
			readSSEData(t, reader, &message)
			if message["id"] == float64(1) {
				return message
			}
		}
	}

	legacyCreated := postLegacy(mcp.MethodToolsCall, map[string]any{"name": "work", "arguments": map[string]any{}, "task": map[string]any{}})
	legacyTaskID := legacyCreated["result"].(map[string]any)["task"].(map[string]any)["taskId"].(string)
	modernCreated := decodeJSONRPC(t, postModern(t, httpServer.URL, mcp.MethodToolsCall, map[string]any{"name": "work", "arguments": map[string]any{}, "task": map[string]any{}}))
	modernTaskID := modernCreated["result"].(map[string]any)["task"].(map[string]any)["taskId"].(string)

	modernLookup := decodeJSONRPC(t, postModern(t, httpServer.URL, mcp.MethodTasksGet, map[string]any{"taskId": legacyTaskID}))
	require.Contains(t, modernLookup, "error")
	assert.Equal(t, float64(mcp.INVALID_PARAMS), modernLookup["error"].(map[string]any)["code"])

	legacyList := postLegacy(mcp.MethodTasksList, map[string]any{})
	tasks := legacyList["result"].(map[string]any)["tasks"].([]any)
	require.Len(t, tasks, 1)
	assert.Equal(t, legacyTaskID, tasks[0].(map[string]any)["taskId"])

	for _, method := range []mcp.MCPMethod{mcp.MethodTasksGet, mcp.MethodTasksResult} {
		lookup := postLegacy(method, map[string]any{"taskId": modernTaskID})
		require.Contains(t, lookup, "error")
		assert.Equal(t, float64(mcp.INVALID_PARAMS), lookup["error"].(map[string]any)["code"])
	}

	legacyLookup := postLegacy(mcp.MethodTasksGet, map[string]any{"taskId": legacyTaskID})
	assert.Equal(t, legacyTaskID, legacyLookup["result"].(map[string]any)["taskId"])
	modernOwnLookup := decodeJSONRPC(t, postModern(t, httpServer.URL, mcp.MethodTasksGet, map[string]any{"taskId": modernTaskID}))
	assert.Equal(t, modernTaskID, modernOwnLookup["result"].(map[string]any)["taskId"])
}

func newModernTestServer(t *testing.T, opts ...ServerOption) *httptest.Server {
	t.Helper()

	base := []ServerOption{
		WithToolCapabilities(true),
		WithResourceCapabilities(true, true),
		WithPromptCapabilities(true),
		WithInstructions("be helpful"),
	}
	mcpServer := NewMCPServer("modern-test", "1.0.0", append(base, opts...)...)
	mcpServer.AddTool(
		mcp.NewTool("greet", mcp.WithString("name", mcp.Description("who to greet"))),
		func(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("hello " + request.GetString("name", "world")), nil
		},
	)

	httpServer := httptest.NewServer(NewStreamableHTTPServer(mcpServer))
	t.Cleanup(httpServer.Close)
	return httpServer
}

func TestModernProtocol_Discover(t *testing.T) {
	srv := newModernTestServer(t)

	resp := postModern(t, srv.URL, mcp.MethodServerDiscover, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	message := decodeJSONRPC(t, resp)
	result, ok := message["result"].(map[string]any)
	require.True(t, ok, "expected a result, got %v", message)

	// The server must advertise the versions it can serve, newest first.
	versions, ok := result["supportedVersions"].([]any)
	require.True(t, ok)
	assert.Equal(t, mcp.ProtocolVersion20260728, versions[0])

	// Every modern result carries resultType and the server identity.
	assert.Equal(t, string(mcp.ResultTypeComplete), result["resultType"])
	meta, ok := result["_meta"].(map[string]any)
	require.True(t, ok, "expected _meta on the result")
	serverInfo, ok := meta[mcp.MetaKeyServerInfo].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "modern-test", serverInfo["name"])

	// server/discover is a cacheable result (SEP-2549). With no hints
	// configured the scope is the fail-closed default.
	assert.Contains(t, result, "ttlMs")
	assert.Equal(t, string(mcp.CacheScopePrivate), result["cacheScope"])

	assert.Equal(t, "be helpful", result["instructions"])
}

func TestModernProtocol_NoSessionID(t *testing.T) {
	srv := newModernTestServer(t)

	resp := postModern(t, srv.URL, mcp.MethodServerDiscover, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	// Protocol version 2026-07-28 retired the session header: the server must
	// neither mint nor echo one.
	assert.Empty(t, resp.Header.Get(mcp.HeaderSessionID))
}

func TestModernProtocol_ToolsListIsCacheable(t *testing.T) {
	srv := newModernTestServer(t, WithCacheHints(60000, mcp.CacheScopePrivate))

	resp := postModern(t, srv.URL, mcp.MethodToolsList, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	result := decodeJSONRPC(t, resp)["result"].(map[string]any)
	assert.Equal(t, float64(60000), result["ttlMs"])
	assert.Equal(t, string(mcp.CacheScopePrivate), result["cacheScope"])
	assert.Equal(t, string(mcp.ResultTypeComplete), result["resultType"])
}

func TestModernProtocol_ToolCall(t *testing.T) {
	srv := newModernTestServer(t)

	resp := postModern(t, srv.URL, mcp.MethodToolsCall, map[string]any{
		"name":      "greet",
		"arguments": map[string]any{"name": "MCP"},
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)

	result := decodeJSONRPC(t, resp)["result"].(map[string]any)
	assert.Equal(t, string(mcp.ResultTypeComplete), result["resultType"])

	content := result["content"].([]any)
	require.Len(t, content, 1)
	assert.Equal(t, "hello MCP", content[0].(map[string]any)["text"])
}

func TestModernProtocol_RemovedMethodsRejected(t *testing.T) {
	srv := newModernTestServer(t, WithLogging())

	for _, method := range []mcp.MCPMethod{
		mcp.MethodInitialize,
		mcp.MethodPing,
		mcp.MethodSetLogLevel,
		mcp.MethodResourcesSubscribe,
		mcp.MethodResourcesUnsubscribe,
	} {
		t.Run(string(method), func(t *testing.T) {
			resp := postModern(t, srv.URL, method, nil)

			// SEP-2575 maps MethodNotFound onto HTTP 404.
			assert.Equal(t, http.StatusNotFound, resp.StatusCode)

			errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
			assert.Equal(t, float64(mcp.METHOD_NOT_FOUND), errDetails["code"])
			assert.Contains(t, errDetails["message"], "removed in protocol version")
		})
	}
}

func TestModernProtocol_ModernOnlyMethodsRejectedForLegacyClients(t *testing.T) {
	// Stateless, so a legacy request without a session ID still reaches the
	// dispatcher and is rejected on protocol grounds rather than session ones.
	mcpServer := NewMCPServer("modern-test", "1.0.0", WithToolCapabilities(true))
	srv := httptest.NewServer(NewStreamableHTTPServer(mcpServer, WithStateLess(true)))
	defer srv.Close()

	for _, method := range []mcp.MCPMethod{
		mcp.MethodServerDiscover,
		mcp.MethodSubscriptionsListen,
	} {
		t.Run(string(method), func(t *testing.T) {
			body, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"method":  method,
				"params":  map[string]any{},
			})
			require.NoError(t, err)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, bytes.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
			assert.Equal(t, float64(mcp.METHOD_NOT_FOUND), errDetails["code"])
			assert.Contains(t, errDetails["message"], "requires protocol version")
		})
	}
}

func TestModernProtocol_GetAndDeleteRejected(t *testing.T) {
	srv := newModernTestServer(t)

	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), method, srv.URL, nil)
			require.NoError(t, err)
			req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)

			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
			// RFC 9110 requires an Allow header on 405 responses.
			assert.Equal(t, http.MethodPost, resp.Header.Get("Allow"))
		})
	}
}

func TestModernProtocol_HeaderValidation(t *testing.T) {
	srv := newModernTestServer(t)

	newRequest := func(t *testing.T, mutate func(*http.Request)) *http.Response {
		t.Helper()
		body, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  mcp.MethodToolsCall,
			"params": map[string]any{
				"name":      "greet",
				"arguments": map[string]any{},
				"_meta":     modernMeta(),
			},
		})
		require.NoError(t, err)

		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
		req.Header.Set(mcp.HeaderMethod, string(mcp.MethodToolsCall))
		req.Header.Set(mcp.HeaderName, "greet")
		mutate(req)

		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}

	t.Run("missing Mcp-Method", func(t *testing.T) {
		resp := newRequest(t, func(r *http.Request) { r.Header.Del(mcp.HeaderMethod) })
		errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
		assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
	})

	t.Run("Mcp-Method disagrees with body", func(t *testing.T) {
		resp := newRequest(t, func(r *http.Request) { r.Header.Set(mcp.HeaderMethod, "tools/list") })
		errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
		assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
	})

	t.Run("Mcp-Name disagrees with body", func(t *testing.T) {
		resp := newRequest(t, func(r *http.Request) { r.Header.Set(mcp.HeaderName, "farewell") })
		errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
		assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
	})

	t.Run("missing protocol version header", func(t *testing.T) {
		resp := newRequest(t, func(r *http.Request) { r.Header.Del(mcp.HeaderProtocolVersion) })
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
		assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
	})

	t.Run("Last-Event-ID is refused", func(t *testing.T) {
		resp := newRequest(t, func(r *http.Request) { r.Header.Set(mcp.HeaderLastEventID, "42") })
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
		assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
	})

	t.Run("repeated Mcp-Name is refused in any order", func(t *testing.T) {
		for _, names := range [][]string{
			{"greet", "farewell"},
			{"farewell", "greet"},
			{"greet", "greet"},
		} {
			resp := newRequest(t, func(r *http.Request) {
				r.Header.Del(mcp.HeaderName)
				for _, n := range names {
					r.Header.Add(mcp.HeaderName, n)
				}
			})
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
			assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
		}
	})

	for _, name := range []string{
		mcp.HeaderProtocolVersion,
		mcp.HeaderMethod,
		mcp.HeaderName,
	} {
		t.Run("repeated "+name+" is refused", func(t *testing.T) {
			resp := newRequest(t, func(r *http.Request) {
				r.Header.Add(name, r.Header.Get(name))
			})
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
			assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
		})
	}
}

// Treat the request as modern if any protocol-version header specifies it,
// even when _meta is missing, so duplicate headers are rejected consistently.
func TestModernProtocol_RepeatedProtocolVersionHeaderWithoutModernMeta(t *testing.T) {
	srv := newModernTestServer(t)

	for _, versions := range [][]string{
		{mcp.ProtocolVersion20251125, mcp.ProtocolVersion20260728},
		{mcp.ProtocolVersion20260728, mcp.ProtocolVersion20251125},
	} {
		t.Run(strings.Join(versions, "+"), func(t *testing.T) {
			body, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"method":  mcp.MethodToolsList,
				"params":  map[string]any{}, // deliberately no _meta
			})
			require.NoError(t, err)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, bytes.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set(mcp.HeaderMethod, string(mcp.MethodToolsList))
			for _, v := range versions {
				req.Header.Add(mcp.HeaderProtocolVersion, v)
			}

			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
			assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
		})
	}
}

// A request missing a required _meta field is malformed, and over HTTP it is
// refused with 400 Bad Request and Invalid params.
func TestModernProtocol_ClientCapabilitiesRequired(t *testing.T) {
	srv := newModernTestServer(t)

	tests := []struct {
		name         string
		capabilities any
	}{
		{name: "missing"},
		{name: "not an object", capabilities: "all"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			meta := modernMeta()
			delete(meta, mcp.MetaKeyClientCapabilities)
			if tt.capabilities != nil {
				meta[mcp.MetaKeyClientCapabilities] = tt.capabilities
			}

			resp := postModernWithMeta(t, srv.URL, mcp.MethodToolsList, nil, meta)
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
			assert.Equal(t, float64(mcp.INVALID_PARAMS), errDetails["code"])
		})
	}
}

func TestModernProtocol_UnsupportedVersionNegotiation(t *testing.T) {
	mcpServer := NewMCPServer("modern-test", "1.0.0", WithToolCapabilities(true))
	// A deployment that depends on protocol-level session state pins itself to
	// the legacy revisions.
	streamable := NewStreamableHTTPServer(mcpServer,
		WithStreamableHTTPProtocolVersions(mcp.LegacyProtocolVersions()...))
	srv := httptest.NewServer(streamable)
	defer srv.Close()

	resp := postModern(t, srv.URL, mcp.MethodToolsList, nil)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
	assert.Equal(t, float64(mcp.UNSUPPORTED_PROTOCOL_VERSION), errDetails["code"])

	data := errDetails["data"].(map[string]any)
	assert.Equal(t, mcp.ProtocolVersion20260728, data["requested"])

	supported := data["supported"].([]any)
	assert.Equal(t, mcp.LATEST_LEGACY_PROTOCOL_VERSION, supported[0])
	assert.NotContains(t, supported, mcp.ProtocolVersion20260728)
}

// A request that declares its version in _meta uses the 2026-07-28
// transport, so a version this SDK does not know, dated or not, is answered
// with UnsupportedProtocolVersionError rather than the legacy plain-text 400.
func TestModernProtocol_UnknownDeclaredVersion(t *testing.T) {
	srv := newModernTestServer(t)

	for _, version := range []string{"v999.0.0", "invalid", "2026-99-99"} {
		t.Run(version, func(t *testing.T) {
			meta := modernMeta()
			meta[mcp.MetaKeyProtocolVersion] = version
			body, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"method":  mcp.MethodServerDiscover,
				"params":  map[string]any{"_meta": meta},
			})
			require.NoError(t, err)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, bytes.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set(mcp.HeaderProtocolVersion, version)
			req.Header.Set(mcp.HeaderMethod, string(mcp.MethodServerDiscover))

			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
			errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
			assert.Equal(t, float64(mcp.UNSUPPORTED_PROTOCOL_VERSION), errDetails["code"])
			data := errDetails["data"].(map[string]any)
			assert.Equal(t, version, data["requested"])
			assert.Contains(t, data["supported"], mcp.ProtocolVersion20260728)
		})
	}
}

func TestModernProtocol_LegacyClientsUnaffected(t *testing.T) {
	srv := newModernTestServer(t)

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  mcp.MethodInitialize,
		"params": map[string]any{
			"protocolVersion": mcp.LATEST_LEGACY_PROTOCOL_VERSION,
			"clientInfo":      map[string]any{"name": "legacy", "version": "1.0.0"},
			"capabilities":    map[string]any{},
		},
	})
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	result := decodeJSONRPC(t, resp)["result"].(map[string]any)

	// The handshake still works, still negotiates a legacy version, and still
	// mints a session.
	assert.Equal(t, mcp.LATEST_LEGACY_PROTOCOL_VERSION, result["protocolVersion"])
	assert.NotEmpty(t, resp.Header.Get(mcp.HeaderSessionID))

	// Legacy responses are untouched: no resultType, no server identity.
	assert.NotContains(t, result, "resultType")
	assert.NotContains(t, result, "ttlMs")
}

func TestModernProtocol_EventStoreDoesNotStrandTheForwarder(t *testing.T) {
	// Stream resumability was removed in 2026-07-28, so a modern request is
	// never resumable even when the server has an event store configured for
	// its legacy clients. The notification forwarder must still be stopped
	// when the request ends: a forwarder that outlives its request leaks a
	// goroutine and races the final response write.
	mcpServer := NewMCPServer("modern-test", "1.0.0",
		WithToolCapabilities(true),
		WithLogging(),
	)
	mcpServer.AddTool(
		mcp.NewTool("notify"),
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			server := ServerFromContext(ctx)
			_ = server.SendNotificationToClient(ctx, "notifications/progress", map[string]any{
				"progress": 1,
			})
			return mcp.NewToolResultText("notified"), nil
		},
	)

	httpServer := httptest.NewServer(NewStreamableHTTPServer(mcpServer,
		WithEventStore(NewInMemoryEventStore()),
	))
	defer httpServer.Close()

	before := runtime.NumGoroutine()

	const requests = 25
	for range requests {
		resp := postModern(t, httpServer.URL, mcp.MethodToolsCall, map[string]any{
			"name":      "notify",
			"arguments": map[string]any{},
		})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}

	// Each stranded forwarder blocks forever on its own request's channels, so
	// a leak shows up as a goroutine count that scales with the request count.
	var after int
	for range 20 {
		time.Sleep(100 * time.Millisecond)
		after = runtime.NumGoroutine()
		if after-before < requests/2 {
			break
		}
	}

	assert.Less(t, after-before, requests/2,
		"notification forwarders outlived their requests: %d goroutines before, %d after %d requests",
		before, after, requests)
}

// listenMessage is a notification read off a subscriptions/listen stream.
type listenMessage struct {
	Method string `json:"method"`
	Params struct {
		Meta map[string]any `json:"_meta"`
		URI  any            `json:"uri"`
	} `json:"params"`
}

// openListenStream opens a modern subscriptions/listen stream with the given
// request ID and notification filter, and returns the notifications it
// delivers. The stream closes when ctx is cancelled.
func openListenStream(ctx context.Context, t *testing.T, url string, id int, notifications map[string]any) <-chan listenMessage {
	t.Helper()

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  mcp.MethodSubscriptionsListen,
		"params": map[string]any{
			"notifications": notifications,
			"_meta":         modernMeta(),
		},
	})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
	req.Header.Set(mcp.HeaderMethod, string(mcp.MethodSubscriptionsListen))
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })

	messages := make(chan listenMessage, 8)
	go func() {
		defer close(messages)
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			data, ok := strings.CutPrefix(scanner.Text(), "data: ")
			if !ok {
				continue
			}
			var message listenMessage
			if json.Unmarshal([]byte(data), &message) == nil {
				messages <- message
			}
		}
	}()
	return messages
}

func nextListenMessage(t *testing.T, messages <-chan listenMessage) listenMessage {
	t.Helper()
	select {
	case message := <-messages:
		return message
	case <-time.After(5 * time.Second):
		t.Fatal("nothing arrived on the subscription stream")
		return listenMessage{}
	}
}

// A modern client receives the notifications the server broadcasts, such as
// notifications/tools/list_changed, on a subscriptions/listen stream: only the
// types it opted in to, each tagged with the stream's subscription ID. The
// stream's session is reachable by broadcasts while the stream is open, and it
// is not registered as a client session.
func TestModernProtocol_ListenStreamReceivesListChanged(t *testing.T) {
	var registered atomic.Int32
	hooks := &Hooks{}
	hooks.AddOnRegisterSession(func(context.Context, ClientSession) { registered.Add(1) })
	mcpServer := NewMCPServer("modern-test", "1.0.0",
		WithToolCapabilities(true),
		WithPromptCapabilities(true),
		WithHooks(hooks),
	)
	httpServer := httptest.NewServer(NewStreamableHTTPServer(mcpServer))
	defer httpServer.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	everything := openListenStream(ctx, t, httpServer.URL, 7,
		map[string]any{"toolsListChanged": true, "promptsListChanged": true})
	promptsOnly := openListenStream(ctx, t, httpServer.URL, 8,
		map[string]any{"promptsListChanged": true})

	for stream, id := range map[<-chan listenMessage]float64{everything: 7, promptsOnly: 8} {
		ack := nextListenMessage(t, stream)
		require.Equal(t, mcp.MethodNotificationSubscriptionsAcknowledged, ack.Method)
		require.Equal(t, id, ack.Params.Meta[mcp.MetaKeySubscriptionID])
	}

	mcpServer.SendNotificationToAllClients("notifications/custom", nil)
	mcpServer.AddTool(mcp.NewTool("added"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("added"), nil
	})
	mcpServer.AddPrompt(mcp.NewPrompt("added"), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return mcp.NewGetPromptResult("added", nil), nil
	})

	// Broadcasts arrive in order, so a type the stream did not ask for would
	// show up before the ones it did.
	toolsChanged := nextListenMessage(t, everything)
	assert.Equal(t, mcp.MethodNotificationToolsListChanged, toolsChanged.Method)
	assert.Equal(t, float64(7), toolsChanged.Params.Meta[mcp.MetaKeySubscriptionID])
	promptsChanged := nextListenMessage(t, everything)
	assert.Equal(t, mcp.MethodNotificationPromptsListChanged, promptsChanged.Method)
	assert.Equal(t, float64(7), promptsChanged.Params.Meta[mcp.MetaKeySubscriptionID])

	onlyPrompts := nextListenMessage(t, promptsOnly)
	assert.Equal(t, mcp.MethodNotificationPromptsListChanged, onlyPrompts.Method)
	assert.Equal(t, float64(8), onlyPrompts.Params.Meta[mcp.MetaKeySubscriptionID])

	cancel()
	assert.Eventually(t, func() bool {
		listening := 0
		mcpServer.listenSessions.Range(func(any, any) bool {
			listening++
			return true
		})
		return listening == 0
	}, 5*time.Second, 10*time.Millisecond, "a subscription stream stayed reachable after it closed")

	assert.Zero(t, registered.Load(), "a subscription stream registered a client session")
	mcpServer.sessions.Range(func(key, _ any) bool {
		t.Errorf("unexpected registered session %v", key)
		return true
	})
}

func TestModernProtocol_ListenStreamReceivesResourceUpdates(t *testing.T) {
	mcpServer := NewMCPServer("modern-test", "1.0.0", WithResourceCapabilities(true, true))
	httpServer := httptest.NewServer(NewStreamableHTTPServer(mcpServer))
	defer httpServer.Close()

	const uri = "file:///reports/today"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream := openListenStream(ctx, t, httpServer.URL, 7, map[string]any{
		"resourceSubscriptions": []string{uri},
		"resourcesListChanged":  true,
	})
	require.Equal(t, mcp.MethodNotificationSubscriptionsAcknowledged, nextListenMessage(t, stream).Method)

	// Any unwanted update would arrive before the subscribed one.
	mcpServer.SendNotificationToAllClients(mcp.MethodNotificationResourceUpdated, map[string]any{"uri": "file:///reports/yesterday"})
	mcpServer.SendNotificationToAllClients(mcp.MethodNotificationResourceUpdated, nil)
	mcpServer.SendNotificationToAllClients(mcp.MethodNotificationResourceUpdated, map[string]any{"uri": 42})
	mcpServer.SendNotificationToAllClients(mcp.MethodNotificationResourceUpdated, map[string]any{"uri": uri})
	mcpServer.SendNotificationToAllClients(mcp.MethodNotificationResourcesListChanged, nil)

	update := nextListenMessage(t, stream)
	require.Equal(t, mcp.MethodNotificationResourceUpdated, update.Method)
	assert.Equal(t, uri, update.Params.URI)
	assert.Equal(t, float64(7), update.Params.Meta[mcp.MetaKeySubscriptionID])
	changed := nextListenMessage(t, stream)
	assert.Equal(t, mcp.MethodNotificationResourcesListChanged, changed.Method)
	assert.Equal(t, float64(7), changed.Params.Meta[mcp.MetaKeySubscriptionID])
}

// A listen stream's session receives no broadcast before subscriptions/listen
// has recorded what the client asked for, nor after it is cleared.
func TestStreamableHTTPSessionListenStreamIsFilteredThroughout(t *testing.T) {
	session := newStreamableHttpSession("", nil, nil, nil, nil, new(atomic.Int64))
	assert.True(t, subscriptionAllowsNotification(session, mcp.MethodNotificationToolsListChanged),
		"a session that serves no subscription stream is unfiltered")

	session.serveSubscriptionStream()
	assert.False(t, subscriptionAllowsNotification(session, mcp.MethodNotificationToolsListChanged))

	session.SetSubscriptionFilter(mcp.SubscriptionFilter{ToolsListChanged: true})
	assert.True(t, subscriptionAllowsNotification(session, mcp.MethodNotificationToolsListChanged))
	assert.False(t, subscriptionAllowsNotification(session, mcp.MethodNotificationPromptsListChanged))

	session.SetSubscriptionFilter(mcp.SubscriptionFilter{})
	assert.False(t, subscriptionAllowsNotification(session, mcp.MethodNotificationToolsListChanged))
}

// A subscriptions/listen sent as a notification has no ID to tag the stream
// with, so it is not served as one.
func TestModernProtocol_ListenWithoutIDIsNotAStream(t *testing.T) {
	mcpServer := NewMCPServer("modern-test", "1.0.0", WithToolCapabilities(true))
	httpServer := httptest.NewServer(NewStreamableHTTPServer(mcpServer))
	defer httpServer.Close()

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  mcp.MethodSubscriptionsListen,
		"params": map[string]any{
			"notifications": map[string]any{"toolsListChanged": true},
			"_meta":         modernMeta(),
		},
	})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
	req.Header.Set(mcp.HeaderMethod, string(mcp.MethodSubscriptionsListen))
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	mcpServer.listenSessions.Range(func(key, _ any) bool {
		t.Errorf("unexpected subscription stream %v", key)
		return true
	})
}

// embeddingResponseWriter wraps an http.ResponseWriter the way ordinary
// middleware does, embedding it without re-exposing http.Flusher.
type embeddingResponseWriter struct {
	http.ResponseWriter
}

// A subscriptions/listen whose response writer cannot stream is refused at
// once instead of being held open with nothing ever written to it.
func TestModernProtocol_ListenWithoutStreamingFailsPromptly(t *testing.T) {
	mcpServer := NewMCPServer("modern-test", "1.0.0", WithToolCapabilities(true))
	handler := NewStreamableHTTPServer(mcpServer)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(&embeddingResponseWriter{ResponseWriter: w}, r)
	}))
	defer httpServer.Close()

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  mcp.MethodSubscriptionsListen,
		"params": map[string]any{
			"notifications": map[string]any{"toolsListChanged": true},
			"_meta":         modernMeta(),
		},
	})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, httpServer.URL, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
	req.Header.Set(mcp.HeaderMethod, string(mcp.MethodSubscriptionsListen))
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err, "subscriptions/listen was not answered")
	defer resp.Body.Close()

	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	message := decodeJSONRPC(t, resp)
	assert.Equal(t, float64(2), message["id"])
	rpcErr, ok := message["error"].(map[string]any)
	require.True(t, ok, "expected a JSON-RPC error, got %v", message)
	assert.Equal(t, float64(mcp.INTERNAL_ERROR), rpcErr["code"])
	assert.Contains(t, rpcErr["message"], "Streaming unsupported")
	mcpServer.listenSessions.Range(func(key, _ any) bool {
		t.Errorf("unexpected subscription stream %v", key)
		return true
	})
}

// establishLegacySession performs the legacy handshake and returns the minted
// session ID.
func establishLegacySession(t *testing.T, url string) string {
	t.Helper()

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  mcp.MethodInitialize,
		"params": map[string]any{
			"protocolVersion": mcp.LATEST_LEGACY_PROTOCOL_VERSION,
			"clientInfo":      map[string]any{"name": "legacy", "version": "1.0.0"},
			"capabilities":    map[string]any{},
		},
	})
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	sessionID := resp.Header.Get(mcp.HeaderSessionID)
	require.NotEmpty(t, sessionID, "the legacy handshake must mint a session")
	return sessionID
}

func TestClientToServerResponsesByProtocolEra(t *testing.T) {
	// A POST carrying an id plus a result is a client-to-server response,
	// answering a server-initiated request. Protocol version 2026-07-28
	// replaced that pattern with multi round-trip requests, so a modern
	// response is refused: otherwise a valid Mcp-Session-Id could steer a
	// modern message onto the legacy, session-scoped delivery path.
	tests := []struct {
		name string
		// stateful mints real sessions, so the replayed ID is genuinely valid.
		stateful bool
		// withSession performs the legacy handshake first and replays the
		// resulting session ID on the response message.
		withSession bool
		// protocolVersion is sent in the Mcp-Protocol-Version header.
		protocolVersion string
		wantRejected    bool
	}{
		{
			name:            "a modern response replaying a valid session is rejected",
			stateful:        true,
			withSession:     true,
			protocolVersion: mcp.ProtocolVersion20260728,
			wantRejected:    true,
		},
		{
			name:            "a modern response without a session is rejected",
			protocolVersion: mcp.ProtocolVersion20260728,
			wantRejected:    true,
		},
		{
			name:         "a legacy response still reaches the delivery path",
			wantRejected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mcpServer := NewMCPServer("modern-test", "1.0.0", WithToolCapabilities(true))

			var options []StreamableHTTPOption
			if tt.stateful {
				options = append(options, WithStateful(true))
			}
			httpServer := httptest.NewServer(NewStreamableHTTPServer(mcpServer, options...))
			defer httpServer.Close()

			var sessionID string
			if tt.withSession {
				sessionID = establishLegacySession(t, httpServer.URL)
			}

			body, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      42,
				"result":  map[string]any{"action": "accept"},
			})
			require.NoError(t, err)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL, bytes.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			if tt.protocolVersion != "" {
				req.Header.Set(mcp.HeaderProtocolVersion, tt.protocolVersion)
			}
			if sessionID != "" {
				req.Header.Set(mcp.HeaderSessionID, sessionID)
			}

			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			payload, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			if !tt.wantRejected {
				// The legacy path reports its own outcome; what matters is
				// that the modern-era rejection did not fire.
				assert.NotContains(t, string(payload), "not supported in protocol version",
					"legacy responses must still reach the session-scoped delivery path")
				return
			}

			assert.Equal(t, http.StatusBadRequest, resp.StatusCode,
				"a modern client-to-server response must not reach the session-scoped path")

			var message map[string]any
			require.NoError(t, json.Unmarshal(payload, &message))
			errDetails := message["error"].(map[string]any)
			assert.Equal(t, float64(mcp.INVALID_REQUEST), errDetails["code"])
			assert.Contains(t, errDetails["message"], "not supported in protocol version")
		})
	}
}

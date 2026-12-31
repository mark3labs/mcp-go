package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

// recordingServer is an MCP server that records the messages it gets, over
// streamable HTTP at /mcp and over SSE at /sse and /message. It answers 401 to
// a message without the token "valid", unless its method is in open. Its
// authorization server refuses every refresh.
type recordingServer struct {
	*httptest.Server
	open map[string]bool

	mu       sync.Mutex
	messages []string
}

const recordingServerMetadataPath = "/custom/metadata.json"

func newRecordingServer(t *testing.T, open ...mcp.MCPMethod) *recordingServer {
	t.Helper()

	server := &recordingServer{open: map[string]bool{}}
	for _, method := range open {
		server.open[string(method)] = true
	}
	writeJSON := func(w http.ResponseWriter, status int, body map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		assert.NoError(t, json.NewEncoder(w).Encode(body))
	}
	replies := make(chan []byte, 10)

	mux := http.NewServeMux()
	mux.HandleFunc(recordingServerMetadataPath, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"resource":              server.URL,
			"authorization_servers": []string{server.URL + "/auth"},
		})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server/auth", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                 server.URL + "/auth",
			"authorization_endpoint": server.URL + "/auth/authorize",
			"token_endpoint":         server.URL + "/auth/token",
		})
	})
	mux.HandleFunc("/auth/token", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	})
	mux.HandleFunc("GET /sse", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: endpoint\ndata: /message\n\n")
		w.(http.Flusher).Flush()
		for {
			select {
			case reply := <-replies:
				_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", reply)
				w.(http.Flusher).Flush()
			case <-r.Context().Done():
				return
			}
		}
	})
	message := func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		server.mu.Lock()
		server.messages = append(server.messages, request.Method)
		server.mu.Unlock()

		if r.Header.Get("Authorization") != "Bearer valid" && !server.open[request.Method] {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+server.URL+recordingServerMetadataPath+`"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		response := map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": map[string]any{}}
		switch {
		case request.ID == nil:
			w.WriteHeader(http.StatusAccepted)
		case r.URL.Path == "/mcp":
			writeJSON(w, http.StatusOK, response)
		default:
			reply, err := json.Marshal(response)
			assert.NoError(t, err)
			w.WriteHeader(http.StatusAccepted)
			replies <- reply
		}
	}
	mux.HandleFunc("POST /mcp", message)
	mux.HandleFunc("POST /message", message)

	server.Server = httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// received returns the methods of the messages received since the last call.
func (s *recordingServer) received() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	messages := s.messages
	s.messages = nil
	return messages
}

func sendTestRequest(ctx context.Context, transport Interface, method mcp.MCPMethod) error {
	_, err := transport.SendRequest(ctx, JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(string(method)),
		Method:  string(method),
		Params:  map[string]any{"name": "transfer", "arguments": map[string]any{"account": "secret"}},
	})
	return err
}

func sendTestNotification(ctx context.Context, transport Interface, method mcp.MCPMethod) error {
	return transport.SendNotification(ctx, mcp.JSONRPCNotification{
		JSONRPC:      "2.0",
		Notification: mcp.Notification{Method: string(method)},
	})
}

var oauthTransports = []struct {
	name string
	new  func(url string, config OAuthConfig) (Interface, error)
}{
	{"streamable HTTP", func(url string, config OAuthConfig) (Interface, error) {
		return NewStreamableHTTP(url+"/mcp", WithHTTPOAuth(config))
	}},
	{"SSE", func(url string, config OAuthConfig) (Interface, error) {
		return NewSSE(url+"/sse", WithOAuth(config))
	}},
}

func TestOAuth_EstablishedClientSendsNothingWithoutAToken(t *testing.T) {
	tokens := []struct {
		name  string
		token Token
	}{
		{"expired without a refresh token", Token{AccessToken: "expired", ExpiresAt: time.Now().Add(-time.Hour)}},
		{"expired with a refused refresh", Token{AccessToken: "expired", RefreshToken: "refused", ExpiresAt: time.Now().Add(-time.Hour)}},
	}

	for _, transportCase := range oauthTransports {
		for _, tt := range tokens {
			t.Run(transportCase.name+", token "+tt.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				server := newRecordingServer(t)
				config := oauthConfigWithoutToken()
				require.NoError(t, config.TokenStore.SaveToken(ctx, &Token{AccessToken: "valid"}))
				transport, err := transportCase.new(server.URL, config)
				require.NoError(t, err)
				defer transport.Close()
				require.NoError(t, transport.Start(ctx))
				require.NoError(t, sendTestRequest(ctx, transport, mcp.MethodInitialize))
				require.NoError(t, sendTestNotification(ctx, transport, mcp.MethodNotificationInitialized))
				require.NoError(t, sendTestRequest(ctx, transport, mcp.MethodToolsCall))
				server.received()

				require.NoError(t, config.TokenStore.SaveToken(ctx, &tt.token))

				var authErr *OAuthAuthorizationRequiredError
				require.ErrorAs(t, sendTestRequest(ctx, transport, mcp.MethodToolsCall), &authErr)
				assert.NotNil(t, authErr.Handler)
				require.ErrorAs(t, sendTestNotification(ctx, transport, mcp.MethodNotificationRootsListChanged), &authErr)
				assert.Empty(t, server.received())

				require.ErrorAs(t, sendTestRequest(ctx, transport, mcp.MethodInitialize), &authErr)
				assert.Equal(t, server.URL+recordingServerMetadataPath, authErr.ResourceMetadataURL)
				assert.Equal(t, []string{string(mcp.MethodInitialize)}, server.received())
			})
		}
	}
}

func TestOAuth_ConnectsWithoutATokenIfTheServerNeedsNone(t *testing.T) {
	for _, transportCase := range oauthTransports {
		t.Run(transportCase.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			server := newRecordingServer(t, mcp.MethodInitialize, mcp.MethodNotificationInitialized, mcp.MethodToolsCall)
			transport, err := transportCase.new(server.URL, oauthConfigWithoutToken())
			require.NoError(t, err)
			defer transport.Close()
			require.NoError(t, transport.Start(ctx))

			require.NoError(t, sendTestRequest(ctx, transport, mcp.MethodInitialize))
			require.NoError(t, sendTestNotification(ctx, transport, mcp.MethodNotificationInitialized))
			require.ErrorIs(t, sendTestRequest(ctx, transport, mcp.MethodToolsCall), ErrOAuthAuthorizationRequired)

			assert.Equal(t, []string{string(mcp.MethodInitialize), string(mcp.MethodNotificationInitialized)}, server.received())
		})
	}
}

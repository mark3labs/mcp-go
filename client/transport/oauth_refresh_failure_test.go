package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

// refreshTestServer is an MCP server at /mcp whose authorization server is
// at /auth and answers a token request with tokenResponse. The metadata is at
// metadataPath, which the 401 response of the MCP server advertises.
type refreshTestServer struct {
	*httptest.Server
	mcpRequests atomic.Int32
}

func newRefreshTestServer(t *testing.T, metadataPath string, tokenResponse http.HandlerFunc) *refreshTestServer {
	t.Helper()

	server := &refreshTestServer{}
	writeJSON := func(w http.ResponseWriter, body map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(body))
	}
	server.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case metadataPath:
			writeJSON(w, map[string]any{
				"resource":              server.URL + "/mcp",
				"authorization_servers": []string{server.URL + "/auth"},
			})
		case "/.well-known/oauth-authorization-server/auth":
			writeJSON(w, map[string]any{
				"issuer":                 server.URL + "/auth",
				"authorization_endpoint": server.URL + "/auth/authorize",
				"token_endpoint":         server.URL + "/auth/token",
			})
		case "/auth/token":
			tokenResponse(w, r)
		case "/mcp":
			server.mcpRequests.Add(1)
			assert.NotContains(t, r.Header, "Authorization")
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+server.URL+metadataPath+`"`)
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func (s *refreshTestServer) configWithExpiredToken(t *testing.T) OAuthConfig {
	t.Helper()

	config := oauthConfigWithoutToken()
	require.NoError(t, config.TokenStore.SaveToken(t.Context(), &Token{
		AccessToken:  "expired",
		RefreshToken: "refresh",
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().Add(-time.Hour),
		Issuer:       s.URL + "/auth",
	}))
	return config
}

func sendInitialize(ctx context.Context, t *testing.T, url string, config OAuthConfig) error {
	t.Helper()

	transport, err := NewStreamableHTTP(url, WithHTTPOAuth(config))
	require.NoError(t, err)
	defer transport.Close()
	_, err = transport.SendRequest(ctx, JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId(1), Method: "initialize"})
	return err
}

// secondReadFails is a token store that can be read once.
type secondReadFails struct {
	TokenStore
	reads atomic.Int32
}

func (s *secondReadFails) GetToken(ctx context.Context) (*Token, error) {
	if s.reads.Add(1) > 1 {
		return nil, errTokenStore
	}
	return s.TokenStore.GetToken(ctx)
}

func respondWith(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

const wellKnownMetadataPath = "/.well-known/oauth-protected-resource/mcp"

func TestOAuth_RefreshFailingForNowSendsNoRequest(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{"plain 503", http.StatusServiceUnavailable, "down for maintenance"},
		{"503 with an OAuth error", http.StatusServiceUnavailable, `{"error":"server_error","error_description":"down for maintenance"}`},
		{"429 with an OAuth error", http.StatusTooManyRequests, `{"error":"slow_down","error_description":"down for maintenance"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newRefreshTestServer(t, wellKnownMetadataPath, respondWith(tt.status, tt.body))

			err := sendInitialize(t.Context(), t, server.URL+"/mcp", server.configWithExpiredToken(t))

			require.ErrorContains(t, err, "down for maintenance")
			var authErr *OAuthAuthorizationRequiredError
			require.ErrorAs(t, err, &authErr)
			assert.NotNil(t, authErr.Handler)
			assert.Zero(t, server.mcpRequests.Load())
		})
	}

	t.Run("token store failing", func(t *testing.T) {
		server := newRefreshTestServer(t, wellKnownMetadataPath, respondWith(http.StatusServiceUnavailable, ""))
		config := server.configWithExpiredToken(t)
		config.TokenStore = &secondReadFails{TokenStore: config.TokenStore}

		err := sendInitialize(t.Context(), t, server.URL+"/mcp", config)

		require.ErrorIs(t, err, errTokenStore)
		require.ErrorIs(t, err, ErrOAuthAuthorizationRequired)
		assert.Zero(t, server.mcpRequests.Load())
	})
}

func TestOAuth_UnusableRefreshTokenSendsTheRequest(t *testing.T) {
	tests := []struct {
		name         string
		metadataPath string
	}{
		{"refused by the authorization server", wellKnownMetadataPath},
		{"metadata only known from the 401 response", "/custom/metadata.json"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newRefreshTestServer(t, tt.metadataPath, respondWith(http.StatusBadRequest, `{"error":"invalid_grant"}`))

			err := sendInitialize(t.Context(), t, server.URL+"/mcp", server.configWithExpiredToken(t))

			var authErr *OAuthAuthorizationRequiredError
			require.ErrorAs(t, err, &authErr)
			assert.Equal(t, server.URL+tt.metadataPath, authErr.ResourceMetadataURL)
			assert.EqualValues(t, 1, server.mcpRequests.Load())
		})
	}
}

func TestStreamableHTTP_UnauthorizedGET(t *testing.T) {
	const metadataPath = "/custom/metadata.json"

	newServer := func(t *testing.T) *httptest.Server {
		t.Helper()
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+server.URL+metadataPath+`"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "id: 1\nretry: 10\ndata:\n\n")
		}))
		t.Cleanup(server.Close)
		return server
	}

	tests := []struct {
		name string
		send func(ctx context.Context, transport *StreamableHTTP) error
	}{
		{
			name: "resuming the stream of a response",
			send: func(ctx context.Context, transport *StreamableHTTP) error {
				_, err := transport.SendRequest(ctx, JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId(1), Method: "tools/call"})
				return err
			},
		},
		{
			name: "listening",
			send: func(ctx context.Context, transport *StreamableHTTP) error {
				_, err := transport.createGETConnectionToServer(ctx, ctx)
				return err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name+" with OAuth", func(t *testing.T) {
			server := newServer(t)
			config := oauthConfigWithoutToken()
			require.NoError(t, config.TokenStore.SaveToken(t.Context(), &Token{AccessToken: "revoked"}))
			transport, err := NewStreamableHTTP(server.URL, WithHTTPOAuth(config))
			require.NoError(t, err)
			defer transport.Close()

			err = tt.send(t.Context(), transport)

			var authErr *OAuthAuthorizationRequiredError
			require.ErrorAs(t, err, &authErr)
			assert.Equal(t, server.URL+metadataPath, authErr.ResourceMetadataURL)
			assert.Equal(t, server.URL+metadataPath, transport.GetOAuthHandler().config.ProtectedResourceMetadataURL)
		})

		t.Run(tt.name+" without OAuth", func(t *testing.T) {
			server := newServer(t)
			transport, err := NewStreamableHTTP(server.URL)
			require.NoError(t, err)
			defer transport.Close()

			err = tt.send(t.Context(), transport)

			var authErr *AuthorizationRequiredError
			require.ErrorAs(t, err, &authErr)
			assert.Equal(t, server.URL+metadataPath, authErr.ResourceMetadataURL)
		})
	}
}

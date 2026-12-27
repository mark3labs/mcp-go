package transport

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

// oauthProtectedServer is an MCP server at /mcp that needs a token for every
// method but "ping". Its 401 response advertises the metadata at metadataPath,
// which declares serverURL+resourcePath as the resource and serverURL+"/auth"
// as the authorization server.
func oauthProtectedServer(t *testing.T, metadataPath, resourcePath string) *httptest.Server {
	t.Helper()

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body any
		switch r.URL.Path {
		case metadataPath:
			body = map[string]any{
				"resource":              server.URL + resourcePath,
				"authorization_servers": []string{server.URL + "/auth"},
			}
		case "/.well-known/oauth-authorization-server/auth":
			body = map[string]any{
				"issuer":                 server.URL + "/auth",
				"authorization_endpoint": server.URL + "/auth/authorize",
				"token_endpoint":         server.URL + "/auth/token",
			}
		case "/mcp":
			var request struct {
				ID     any    `json:"id"`
				Method string `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&request)
			if request.Method != "ping" {
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+server.URL+metadataPath+`"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			assert.NotContains(t, r.Header, "Authorization")
			body = map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": map[string]any{}}
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func oauthConfigWithoutToken() OAuthConfig {
	return OAuthConfig{
		ClientID:    "test-client",
		RedirectURI: "http://localhost:8085/callback",
		TokenStore:  NewMemoryTokenStore(),
		PKCEEnabled: true,
	}
}

func TestOAuth_FirstRequestDiscoversAdvertisedMetadata(t *testing.T) {
	const metadataPath = "/custom/metadata.json"

	tests := []struct {
		name string
		send func(ctx context.Context, url string) error
	}{
		{
			name: "streamable HTTP",
			send: func(ctx context.Context, url string) error {
				transport, err := NewStreamableHTTP(url, WithHTTPOAuth(oauthConfigWithoutToken()))
				require.NoError(t, err)
				defer transport.Close()
				_, err = transport.SendRequest(ctx, JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId(1), Method: "initialize"})
				return err
			},
		},
		{
			name: "SSE",
			send: func(ctx context.Context, url string) error {
				transport, err := NewSSE(url, WithOAuth(oauthConfigWithoutToken()))
				require.NoError(t, err)
				defer transport.Close()
				return transport.Start(ctx)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			server := oauthProtectedServer(t, metadataPath, "/mcp")

			err := tt.send(ctx, server.URL+"/mcp")

			var authErr *OAuthAuthorizationRequiredError
			require.ErrorAs(t, err, &authErr)
			assert.Equal(t, server.URL+metadataPath, authErr.ResourceMetadataURL)

			authURL, err := authErr.Handler.GetAuthorizationURL(ctx, "state", "challenge")
			require.NoError(t, err)
			assert.Contains(t, authURL, server.URL+"/auth/authorize?")
		})
	}
}

func TestOAuth_RequestThatNeedsNoToken(t *testing.T) {
	server := oauthProtectedServer(t, "/custom/metadata.json", "/mcp")
	transport, err := NewStreamableHTTP(server.URL+"/mcp", WithHTTPOAuth(oauthConfigWithoutToken()))
	require.NoError(t, err)
	defer transport.Close()

	response, err := transport.SendRequest(t.Context(), JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId(1), Method: "ping"})

	require.NoError(t, err)
	assert.JSONEq(t, `{}`, string(response.Result))
}

type failingTokenStore struct{ TokenStore }

var errTokenStore = errors.New("token store is locked")

func (failingTokenStore) GetToken(context.Context) (*Token, error) { return nil, errTokenStore }

func TestOAuth_TokenStoreErrorIsReported(t *testing.T) {
	server := oauthProtectedServer(t, "/custom/metadata.json", "/mcp")
	config := oauthConfigWithoutToken()
	config.TokenStore = failingTokenStore{}
	transport, err := NewStreamableHTTP(server.URL+"/mcp", WithHTTPOAuth(config))
	require.NoError(t, err)
	defer transport.Close()

	_, err = transport.SendRequest(t.Context(), JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId(1), Method: "ping"})

	require.ErrorIs(t, err, errTokenStore)
}

func TestOAuth_AdvertisedMetadataDeclaringTheOrigin(t *testing.T) {
	tests := []struct {
		name         string
		metadataPath string
		accepted     bool
	}{
		{"at the well-known path of the endpoint", "/.well-known/oauth-protected-resource/mcp", true},
		{"at the well-known root", "/.well-known/oauth-protected-resource", true},
		{"at the well-known path of another endpoint", "/.well-known/oauth-protected-resource/other", false},
		{"anywhere else", "/custom/metadata.json", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := oauthProtectedServer(t, tt.metadataPath, "")
			transport, err := NewStreamableHTTP(server.URL+"/mcp", WithHTTPOAuth(oauthConfigWithoutToken()))
			require.NoError(t, err)
			defer transport.Close()
			_, err = transport.SendRequest(t.Context(), JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId(1), Method: "initialize"})
			require.ErrorIs(t, err, ErrOAuthAuthorizationRequired)

			metadata, err := transport.GetOAuthHandler().GetServerMetadata(t.Context())

			if !tt.accepted {
				require.ErrorContains(t, err, "does not match base URL")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, server.URL+"/auth", metadata.Issuer)
		})
	}
}

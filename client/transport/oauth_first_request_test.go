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

// oauthProtectedServer is an MCP server at /mcp that answers 401 to every
// request. The response advertises the metadata at metadataPath, which declares
// serverURL+resourcePath as the resource and serverURL+"/auth" as the
// authorization server.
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
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+server.URL+metadataPath+`"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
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

	_, err = transport.SendRequest(t.Context(), JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId(1), Method: "initialize"})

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

func TestOAuth_RepeatedChallengeDuringDiscovery(t *testing.T) {
	challenge := func(url string) *http.Response {
		return &http.Response{Header: http.Header{"Www-Authenticate": {`Bearer resource_metadata="` + url + `"`}}}
	}
	tests := []struct {
		name     string
		again    string
		accepted bool
	}{
		{"with the same metadata URL", "/slow", true},
		{"with another metadata URL", "/other", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			discovering, release := make(chan struct{}), make(chan struct{})
			protected := oauthProtectedServer(t, "/metadata", "/mcp")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/slow" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				close(discovering)
				select {
				case <-release:
				case <-r.Context().Done():
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resource":              "http://" + r.Host + "/mcp",
					"authorization_servers": []string{protected.URL + "/auth"},
				})
			}))
			defer server.Close()
			transport, err := NewStreamableHTTP(server.URL+"/mcp", WithHTTPOAuth(oauthConfigWithoutToken()))
			require.NoError(t, err)
			defer transport.Close()
			handler := transport.GetOAuthHandler()
			handler.HandleUnauthorizedResponse(challenge(server.URL + "/slow"))
			result := make(chan error, 1)
			go func() {
				_, err := handler.GetServerMetadata(t.Context())
				result <- err
			}()
			<-discovering

			handler.HandleUnauthorizedResponse(challenge(server.URL + tt.again))
			close(release)

			err = <-result
			assert.Equal(t, server.URL+tt.again, handler.config.ProtectedResourceMetadataURL)
			if tt.accepted {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

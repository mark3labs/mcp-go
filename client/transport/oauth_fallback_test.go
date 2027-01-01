package transport

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOAuthHandler_DefaultEndpointsDiscardURLComponents(t *testing.T) {
	tests := []struct {
		name   string
		suffix string
	}{
		{name: "origin"},
		{name: "path", suffix: "/mcp"},
		{name: "query", suffix: "/mcp?tenant=acme"},
		{name: "empty query", suffix: "/mcp?"},
		{name: "fragment", suffix: "/mcp#section"},
		{name: "query and fragment", suffix: "/mcp?tenant=acme#section"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/token" {
					http.NotFound(w, r)
					return
				}
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Empty(t, r.URL.RawQuery)
				assert.Equal(t, "authorization_code", r.FormValue("grant_type"))
				assert.Equal(t, "test-code", r.FormValue("code"))
				assert.Equal(t, "test-verifier", r.FormValue("code_verifier"))
				w.Header().Set("Content-Type", "application/json")
				assert.NoError(t, json.NewEncoder(w).Encode(Token{
					AccessToken: "test-token",
					TokenType:   "Bearer",
					ExpiresIn:   3600,
				}))
			}))
			defer server.Close()

			store := NewMemoryTokenStore()
			handler := NewOAuthHandler(OAuthConfig{
				ClientID:    "test-client",
				RedirectURI: "http://localhost/callback",
				TokenStore:  store,
				PKCEEnabled: true,
			})
			handler.SetBaseURL(server.URL + tt.suffix)

			metadata, err := handler.GetServerMetadata(t.Context())
			require.NoError(t, err)
			assert.Equal(t, server.URL, metadata.Issuer)
			assert.Equal(t, server.URL+"/authorize", metadata.AuthorizationEndpoint)
			assert.Equal(t, server.URL+"/token", metadata.TokenEndpoint)
			assert.Equal(t, server.URL+"/register", metadata.RegistrationEndpoint)

			authorizationURL, err := handler.GetAuthorizationURL(t.Context(), "test-state", "test-challenge")
			require.NoError(t, err)
			parsedURL, err := url.Parse(authorizationURL)
			require.NoError(t, err)
			assert.Equal(t, "/authorize", parsedURL.Path)
			assert.Empty(t, parsedURL.Fragment)
			assert.Equal(t, "test-client", parsedURL.Query().Get("client_id"))
			assert.Equal(t, "test-state", parsedURL.Query().Get("state"))

			require.NoError(t, handler.ProcessAuthorizationResponse(t.Context(), "test-code", "test-state", "test-verifier"))
			token, err := store.GetToken(t.Context())
			require.NoError(t, err)
			assert.Equal(t, "test-token", token.AccessToken)
		})
	}
}

// TestOAuthHandler_HostMetadataAtTheRoot covers servers of protocol version
// 2025-03-26. They have no protected resource metadata and publish the
// authorization server metadata at the root, whatever the path of the MCP
// endpoint.
func TestOAuthHandler_HostMetadataAtTheRoot(t *testing.T) {
	const (
		pathPRM  = "/.well-known/oauth-protected-resource/v1/mcp"
		rootPRM  = "/.well-known/oauth-protected-resource"
		pathAS   = "/.well-known/oauth-authorization-server/v1/mcp"
		pathOIDC = "/.well-known/openid-configuration/v1/mcp"
		oidcPath = "/v1/mcp/.well-known/openid-configuration"
		rootAS   = "/.well-known/oauth-authorization-server"
		rootOIDC = "/.well-known/openid-configuration"
	)

	tests := []struct {
		name     string
		endpoint string
		// docs maps a path to the authorization endpoint its metadata names, or
		// to a body that is served as it is. All other paths answer 404.
		docs          map[string]string
		wantEndpoint  string
		wantRequested []string
	}{
		{
			name:          "metadata only at the root is used",
			endpoint:      "/v1/mcp",
			docs:          map[string]string{rootAS: "/v1/authorize"},
			wantEndpoint:  "/v1/authorize",
			wantRequested: []string{pathPRM, rootPRM, pathAS, pathOIDC, oidcPath, rootAS},
		},
		{
			name:          "OpenID configuration only at the root is used",
			endpoint:      "/v1/mcp",
			docs:          map[string]string{rootOIDC: "/oidc-authorize"},
			wantEndpoint:  "/oidc-authorize",
			wantRequested: []string{pathPRM, rootPRM, pathAS, pathOIDC, oidcPath, rootAS, rootOIDC},
		},
		{
			name:          "metadata at the endpoint path wins and the root is not requested",
			endpoint:      "/v1/mcp",
			docs:          map[string]string{pathAS: "/path-authorize", rootAS: "/root-authorize"},
			wantEndpoint:  "/path-authorize",
			wantRequested: []string{pathPRM, rootPRM, pathAS},
		},
		{
			name:          "JSON without an issuer is skipped",
			endpoint:      "/v1/mcp",
			docs:          map[string]string{pathAS: `{}`, rootAS: `{"error":"not_found"}`, rootOIDC: "/oidc-authorize"},
			wantEndpoint:  "/oidc-authorize",
			wantRequested: []string{pathPRM, rootPRM, pathAS, pathOIDC, oidcPath, rootAS, rootOIDC},
		},
		{
			name:     "root metadata that names another issuer is skipped",
			endpoint: "/v1/mcp",
			docs: map[string]string{
				rootAS:   `{"issuer":"https://other.example.com","authorization_endpoint":"https://other.example.com/authorize"}`,
				rootOIDC: "/oidc-authorize",
			},
			wantEndpoint:  "/oidc-authorize",
			wantRequested: []string{pathPRM, rootPRM, pathAS, pathOIDC, oidcPath, rootAS, rootOIDC},
		},
		{
			name:          "root answering with something other than metadata leaves the default endpoints",
			endpoint:      "/v1/mcp",
			docs:          map[string]string{rootAS: "<!doctype html><title>app</title>", rootOIDC: `{}`},
			wantEndpoint:  "/authorize",
			wantRequested: []string{pathPRM, rootPRM, pathAS, pathOIDC, oidcPath, rootAS, rootOIDC},
		},
		{
			name:          "endpoint at the root is not requested twice",
			endpoint:      "/",
			wantEndpoint:  "/authorize",
			wantRequested: []string{rootPRM, rootAS, rootOIDC},
		},
		{
			name:          "host that answers unknown paths with empty JSON does not hide the root",
			endpoint:      "/v1/mcp",
			docs:          map[string]string{pathPRM: `{}`, rootPRM: `{}`, pathAS: `{}`, pathOIDC: `{}`, oidcPath: `{}`, rootAS: "/v1/authorize"},
			wantEndpoint:  "/v1/authorize",
			wantRequested: []string{pathPRM, rootPRM, pathAS, pathOIDC, oidcPath, rootAS},
		},
		{
			name:          "empty JSON for an endpoint at the root does not hide its metadata",
			endpoint:      "/",
			docs:          map[string]string{rootPRM: `{}`, rootAS: "/v1/authorize"},
			wantEndpoint:  "/v1/authorize",
			wantRequested: []string{rootPRM, rootAS},
		},
		{
			name:          "empty JSON everywhere leaves the default endpoints",
			endpoint:      "/v1/mcp",
			docs:          map[string]string{pathPRM: `{}`, rootPRM: `{}`, pathAS: `{}`, pathOIDC: `{}`, oidcPath: `{}`, rootAS: `{}`, rootOIDC: `{}`},
			wantEndpoint:  "/authorize",
			wantRequested: []string{pathPRM, rootPRM, pathAS, pathOIDC, oidcPath, rootAS, rootOIDC},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				mu        sync.Mutex
				requested []string
			)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				requested = append(requested, r.URL.Path)
				mu.Unlock()
				doc, ok := tt.docs[r.URL.Path]
				switch {
				case !ok:
					http.NotFound(w, r)
				case strings.HasPrefix(doc, "/"):
					origin := "http://" + r.Host
					assert.NoError(t, json.NewEncoder(w).Encode(AuthServerMetadata{
						Issuer:                origin,
						AuthorizationEndpoint: origin + doc,
						TokenEndpoint:         origin + "/v1/token",
					}))
				default:
					_, _ = w.Write([]byte(doc))
				}
			}))
			defer server.Close()

			handler := NewOAuthHandler(OAuthConfig{
				ClientID:    "test-client",
				RedirectURI: "http://localhost/callback",
				TokenStore:  NewMemoryTokenStore(),
				PKCEEnabled: true,
			})
			handler.SetBaseURL(server.URL + tt.endpoint)

			metadata, err := handler.GetServerMetadata(t.Context())
			require.NoError(t, err)
			assert.Equal(t, server.URL+tt.wantEndpoint, metadata.AuthorizationEndpoint)

			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, tt.wantRequested, requested)
		})
	}
}

// TestOAuthHandler_AdvertisedEmptyResourceMetadataIsAnError is the counterpart:
// a server that advertises a metadata URL has said where to look, so nothing
// else is tried when that URL answers with empty JSON.
func TestOAuthHandler_AdvertisedEmptyResourceMetadataIsAnError(t *testing.T) {
	var (
		mu        sync.Mutex
		requested []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requested = append(requested, r.URL.Path)
		mu.Unlock()
		if r.URL.Path != "/.well-known/oauth-authorization-server" {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		origin := "http://" + r.Host
		assert.NoError(t, json.NewEncoder(w).Encode(AuthServerMetadata{
			Issuer:                origin,
			AuthorizationEndpoint: origin + "/v1/authorize",
			TokenEndpoint:         origin + "/v1/token",
		}))
	}))
	defer server.Close()

	handler := NewOAuthHandler(OAuthConfig{
		ClientID:    "test-client",
		RedirectURI: "http://localhost/callback",
		TokenStore:  NewMemoryTokenStore(),
		PKCEEnabled: true,
	})
	handler.SetBaseURL(server.URL + "/v1/mcp")
	handler.SetProtectedResourceMetadataURL(server.URL + "/advertised")

	_, err := handler.GetServerMetadata(t.Context())
	require.ErrorContains(t, err, "omits required resource field")

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"/advertised"}, requested)
}

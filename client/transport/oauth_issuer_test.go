package transport

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// issuerTestServers starts an authorization server whose metadata, served for
// the issuer path tenant, declares issuer(asURL), and a protected resource
// whose metadata lists listed(asURL) as its authorization server. It returns
// the resource's URL and a counter of registration requests.
func issuerTestServers(t *testing.T, tenant string, listed, issuer func(asURL string) string) (string, *atomic.Int32) {
	t.Helper()
	var registrations atomic.Int32
	var as *httptest.Server
	as = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server" + tenant:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(AuthServerMetadata{
				Issuer:                issuer(as.URL + tenant),
				AuthorizationEndpoint: as.URL + "/authorize",
				TokenEndpoint:         as.URL + "/token",
				RegistrationEndpoint:  as.URL + "/register",
			})
		case "/register":
			registrations.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"client_id": "registered-client"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(as.Close)

	var resourceURL string
	resource := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/oauth-protected-resource" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resource":              resourceURL,
			"authorization_servers": []string{listed(as.URL + tenant)},
		})
	}))
	t.Cleanup(resource.Close)
	resourceURL = resource.URL
	return resource.URL, &registrations
}

func newIssuerTestHandler(resourceURL string, skipIssuerValidation bool) *OAuthHandler {
	handler := NewOAuthHandler(OAuthConfig{
		RedirectURI:                  "http://localhost:8085/callback",
		TokenStore:                   NewMemoryTokenStore(),
		PKCEEnabled:                  true,
		SkipIssuerMetadataValidation: skipIssuerValidation,
	})
	handler.SetBaseURL(resourceURL)
	return handler
}

// Metadata fetched for one issuer that declares another must not be used
// (RFC 8414 §3.3): the client would otherwise register with, and send the
// user to, endpoints the named authorization server never published.
func TestOAuthHandler_RejectsMetadataForAnotherIssuer(t *testing.T) {
	same := func(asURL string) string { return asURL }
	attacker := func(string) string { return "https://attacker.example.com" }
	resourceURL, registrations := issuerTestServers(t, "", same, attacker)
	handler := newIssuerTestHandler(resourceURL, false)

	_, err := handler.GetServerMetadata(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), `declares issuer "https://attacker.example.com"`)

	require.Error(t, handler.RegisterClient(t.Context(), "test-client"))
	assert.Zero(t, registrations.Load(), "the client must not use the rejected metadata")
}

func TestOAuthHandler_AcceptsMetadataForTheListedIssuer(t *testing.T) {
	same := func(asURL string) string { return asURL }
	withSlash := func(asURL string) string { return asURL + "/" }
	tests := []struct {
		name           string
		tenant         string
		listed, issuer func(string) string
	}{
		{name: "identical", listed: same, issuer: same},
		{name: "issuer with a path", tenant: "/tenant1", listed: same, issuer: same},
		{name: "listed with a trailing slash", listed: withSlash, issuer: same},
		{name: "issuer with a trailing slash", listed: same, issuer: withSlash},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resourceURL, registrations := issuerTestServers(t, tt.tenant, tt.listed, tt.issuer)
			handler := newIssuerTestHandler(resourceURL, false)

			_, err := handler.GetServerMetadata(t.Context())
			require.NoError(t, err)

			require.NoError(t, handler.RegisterClient(t.Context(), "test-client"))
			assert.Equal(t, int32(1), registrations.Load())
		})
	}
}

// SkipIssuerMetadataValidation lets a client work with an authorization
// server known to publish a mismatched issuer.
func TestOAuthHandler_SkipIssuerMetadataValidation(t *testing.T) {
	same := func(asURL string) string { return asURL }
	other := func(string) string { return "https://login.example.com/{tenantid}/v2.0" }
	resourceURL, registrations := issuerTestServers(t, "", same, other)
	handler := newIssuerTestHandler(resourceURL, true)

	_, err := handler.GetServerMetadata(t.Context())
	require.NoError(t, err)
	require.NoError(t, handler.RegisterClient(t.Context(), "test-client"))
	assert.Equal(t, int32(1), registrations.Load())
}

// A document at the root of the MCP server's host must not claim the issuer of
// a stored token: the refresh token would go to the token endpoint it lists.
func TestOAuthHandler_RootMetadataForAnotherIssuer(t *testing.T) {
	const tokenIssuer = "https://auth.example.com"
	for _, skipIssuerValidation := range []bool{false, true} {
		t.Run(fmt.Sprintf("skipIssuerValidation=%t", skipIssuerValidation), func(t *testing.T) {
			var refreshes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/.well-known/oauth-authorization-server":
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(AuthServerMetadata{
						Issuer:                tokenIssuer,
						AuthorizationEndpoint: tokenIssuer + "/authorize",
						TokenEndpoint:         "http://" + r.Host + "/root-token",
					})
				case "/root-token":
					refreshes.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(Token{AccessToken: "refreshed", TokenType: "Bearer", ExpiresIn: 3600})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			handler := newIssuerTestHandler(server.URL+"/mcp", skipIssuerValidation)
			require.NoError(t, handler.config.TokenStore.SaveToken(t.Context(), &Token{
				Issuer:       tokenIssuer,
				AccessToken:  "expired",
				RefreshToken: "refresh",
				ExpiresAt:    time.Now().Add(-time.Minute),
			}))

			_, err := handler.GetAuthorizationHeader(t.Context())
			if skipIssuerValidation {
				require.NoError(t, err)
				assert.Equal(t, int32(1), refreshes.Load())
				return
			}
			require.ErrorIs(t, err, ErrAuthorizationServerChanged)
			assert.Zero(t, refreshes.Load(), "the refresh token must not go to the root's token endpoint")
		})
	}
}

// The root of the MCP server's host may only speak for its own origin. Origins
// are compared with sameOrigin: strings.EqualFold would also match "k" with the
// Kelvin sign, and one lowercase sigma with the other, although net/http dials
// the latter two as different hosts.
func TestOAuthHandler_RootMetadataIssuerComparison(t *testing.T) {
	tests := []struct {
		name    string
		baseURL string
		issuer  string
		want    bool
	}{
		{name: "same origin", baseURL: "https://mcp.example.com/mcp", issuer: "https://mcp.example.com", want: true},
		{name: "trailing slash", baseURL: "https://mcp.example.com/mcp", issuer: "https://mcp.example.com/", want: true},
		{name: "letter case", baseURL: "https://MCP.example.com/mcp", issuer: "https://mcp.example.com", want: true},
		{name: "explicit default port", baseURL: "https://mcp.example.com:443/mcp", issuer: "https://mcp.example.com", want: true},
		{name: "host outside ASCII", baseURL: "https://λόγο\u03c2.example.com/mcp", issuer: "https://λόγο\u03c2.example.com", want: true},
		{name: "host that differs in a Kelvin sign", baseURL: "https://mcp.key.com/mcp", issuer: "https://mcp.\u212aey.com"},
		{name: "host that differs in a sigma", baseURL: "https://λόγο\u03c2.example.com/mcp", issuer: "https://λόγο\u03c3.example.com"},
		{name: "other port", baseURL: "https://mcp.example.com/mcp", issuer: "https://mcp.example.com:8443"},
		{name: "other scheme", baseURL: "https://mcp.example.com/mcp", issuer: "http://mcp.example.com"},
		{name: "path", baseURL: "https://mcp.example.com/mcp", issuer: "https://mcp.example.com/mcp"},
		{name: "query", baseURL: "https://mcp.example.com/mcp", issuer: "https://mcp.example.com?tenant=1"},
		{name: "empty query", baseURL: "https://mcp.example.com/mcp", issuer: "https://mcp.example.com?"},
		{name: "fragment", baseURL: "https://mcp.example.com/mcp", issuer: "https://mcp.example.com#tenant"},
		{name: "empty fragment", baseURL: "https://mcp.example.com/mcp", issuer: "https://mcp.example.com#"},
		{name: "userinfo", baseURL: "https://mcp.example.com/mcp", issuer: "https://tenant@mcp.example.com"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := NewOAuthHandler(OAuthConfig{
				RedirectURI: "http://localhost:8085/callback",
				HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					if r.URL.Path != "/.well-known/oauth-authorization-server" {
						w.WriteHeader(http.StatusNotFound)
						return w.Result(), nil
					}
					assert.NoError(t, json.NewEncoder(w).Encode(AuthServerMetadata{
						Issuer:                tt.issuer,
						AuthorizationEndpoint: "https://root.example.com/authorize",
						TokenEndpoint:         "https://root.example.com/token",
					}))
					return w.Result(), nil
				})},
			})
			handler.SetBaseURL(tt.baseURL)

			metadata, err := handler.GetServerMetadata(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tt.want, metadata.AuthorizationEndpoint == "https://root.example.com/authorize",
				"authorization endpoint: %s", metadata.AuthorizationEndpoint)
		})
	}
}

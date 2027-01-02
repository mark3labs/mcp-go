package transport

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestOAuth_ConfiguredMetadataURLSendsResource checks that the RFC 8707
// resource parameter names the MCP server when AuthServerMetadataURL is set,
// which skips protected resource metadata.
func TestOAuth_ConfiguredMetadataURLSendsResource(t *testing.T) {
	const metadataPath = "/.well-known/oauth-authorization-server"

	streamable := func(t *testing.T, serverURL string, config OAuthConfig) *OAuthHandler {
		client, err := NewStreamableHTTP(serverURL, WithHTTPOAuth(config))
		require.NoError(t, err)
		t.Cleanup(func() { _ = client.Close() })
		return client.GetOAuthHandler()
	}
	sse := func(t *testing.T, serverURL string, config OAuthConfig) *OAuthHandler {
		client, err := NewSSE(serverURL, WithOAuth(config))
		require.NoError(t, err)
		t.Cleanup(func() { _ = client.Close() })
		return client.GetOAuthHandler()
	}
	standalone := func(_ *testing.T, serverURL string, config OAuthConfig) *OAuthHandler {
		handler := NewOAuthHandler(config)
		handler.SetBaseURL(serverURL)
		return handler
	}

	tests := []struct {
		name      string
		serverURL string
		handler   func(*testing.T, string, OAuthConfig) *OAuthHandler
		want      []string
	}{
		{"streamable HTTP", "https://mcp.example.com/mcp", streamable, []string{"https://mcp.example.com/mcp"}},
		{"SSE", "https://mcp.example.com/sse", sse, []string{"https://mcp.example.com/sse"}},
		{"query is left out", "https://mcp.example.com/mcp?key=secret", streamable, []string{"https://mcp.example.com/mcp"}},
		{"credentials are left out", "https://user:secret@mcp.example.com/mcp", streamable, []string{"https://mcp.example.com/mcp"}},
		{"standalone handler", "https://user:secret@mcp.example.com/mcp?key=secret#secret", standalone, []string{"https://mcp.example.com/mcp"}},
		{"bare origin has no trailing slash", "https://mcp.example.com:8443/", streamable, []string{"https://mcp.example.com:8443"}},
		{"path keeps its trailing slash and escapes", "https://mcp.example.com/a%2Fb/", streamable, []string{"https://mcp.example.com/a%2Fb/"}},
		{"host is in lower case", "HTTPS://MCP.Example.com/Mcp", streamable, []string{"https://mcp.example.com/Mcp"}},
		{"IPv6 host", "http://[2001:DB8::1]:8080/mcp", streamable, []string{"http://[2001:db8::1]:8080/mcp"}},
		{"IPv6 zone keeps its case", "http://[FE80::1%25En0]:8080/mcp", streamable, []string{"http://[fe80::1%25En0]:8080/mcp"}},
		{"IPv6 zone and port keep their form", "http://[FE80::1%25En%200]:08080/mcp", streamable, []string{"http://[fe80::1%25En%200]:08080/mcp"}},
		{"Kelvin sign is not a k", "https://MCP.\u212Aexample.com:8443/mcp", streamable, []string{"https://mcp.%E2%84%AAexample.com:8443/mcp"}},
		{"dotted capital I is not an i", "https://MCP.%C4%B0example.com/mcp", streamable, []string{"https://mcp.%C4%B0example.com/mcp"}},
		{"relative URL names no server", "/mcp?key=secret", standalone, nil},
		{"redirect URI does not stand in for an unknown server", "", standalone, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tokenRequests := make(chan url.Values, 2)
			registrations := make(chan map[string]any, 1)
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				var body map[string]any
				switch r.URL.Path {
				case metadataPath:
					body = map[string]any{
						"issuer":                 server.URL,
						"authorization_endpoint": server.URL + "/authorize",
						"token_endpoint":         server.URL + "/token",
						"registration_endpoint":  server.URL + "/register",
					}
				case "/register":
					var request map[string]any
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&request))
					registrations <- request
					w.WriteHeader(http.StatusCreated)
					body = map[string]any{"client_id": "client"}
				case "/token":
					assert.NoError(t, r.ParseForm())
					tokenRequests <- r.PostForm
					body = map[string]any{"access_token": "access", "token_type": "Bearer", "refresh_token": "refresh"}
				default:
					w.WriteHeader(http.StatusNotFound)
					return
				}
				assert.NoError(t, json.NewEncoder(w).Encode(body))
			}))
			defer server.Close()

			handler := tt.handler(t, tt.serverURL, OAuthConfig{
				RedirectURI:           "http://localhost:8085/callback",
				AuthServerMetadataURL: server.URL + metadataPath,
			})

			require.NoError(t, handler.RegisterClient(t.Context(), "test"))
			registration := <-registrations
			if tt.want == nil {
				assert.NotContains(t, registration, "resource", "registration request")
			} else {
				assert.Equal(t, tt.want[0], registration["resource"], "registration request")
			}

			authURL, err := handler.GetAuthorizationURL(t.Context(), "state", "")
			require.NoError(t, err)
			parsed, err := url.Parse(authURL)
			require.NoError(t, err)
			assert.Equal(t, tt.want, parsed.Query()["resource"], "authorization request")
			assert.NotContains(t, authURL, "secret")
			if tt.want != nil {
				connected, err := url.Parse(tt.serverURL)
				require.NoError(t, err)
				named, err := url.Parse(parsed.Query().Get("resource"))
				require.NoError(t, err)
				assert.True(t, sameOrigin(connected, named), "the resource names another host")
			}

			require.NoError(t, handler.ProcessAuthorizationCallback(t.Context(),
				url.Values{"code": {"code"}, "state": {"state"}}, ""))
			assert.Equal(t, tt.want, (<-tokenRequests)["resource"], "token request")

			_, err = handler.RefreshToken(t.Context(), "refresh")
			require.NoError(t, err)
			assert.Equal(t, tt.want, (<-tokenRequests)["resource"], "refresh request")
		})
	}
}

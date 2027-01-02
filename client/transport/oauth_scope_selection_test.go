package transport

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestOAuth_ScopeSelection checks which scopes the client registers and
// requests: the configured ones, or else all that the protected resource
// metadata lists in scopes_supported.
func TestOAuth_ScopeSelection(t *testing.T) {
	const (
		wellKnown = "/.well-known/oauth-protected-resource"
		list      = `, "scopes_supported": ["files:read", "files:write"]`
		listed    = "files:read files:write"
	)
	tests := []struct {
		name       string
		configured []string
		path       string   // where the protected resource metadata is
		fields     string   // its fields besides resource and authorization_servers
		advertised []string // paths of the metadata URLs the server advertises, one after the other
		noServer   bool     // it names no authorization server
		noMetadata bool     // the authorization server publishes no metadata
		want       string
	}{
		{name: "no list", path: wellKnown + "/mcp"},
		{name: "empty list", path: wellKnown + "/mcp", fields: `, "scopes_supported": []`},
		{name: "list", path: wellKnown + "/mcp", fields: list, want: listed},
		{name: "list at the root of the host", path: wellKnown, fields: list, want: listed},
		{name: "list at an advertised URL", path: "/a", fields: list, advertised: []string{"/a"}, want: listed},
		{name: "list only in an earlier document", path: "/a", fields: list, advertised: []string{"/a", "/no-list"}},
		{name: "no authorization server named", path: wellKnown + "/mcp", fields: list, noServer: true, want: listed},
		{name: "no authorization server metadata", path: wellKnown + "/mcp", fields: list, noMetadata: true, want: listed},
		{
			name: "configured", configured: []string{"mcp:read", "mcp:write"},
			path: wellKnown + "/mcp", fields: list, want: "mcp:read mcp:write",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registrations := make(chan map[string]any, 1)
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				resource := `{"resource": "` + server.URL + `/mcp"`
				if !tt.noServer {
					resource += `, "authorization_servers": ["` + server.URL + `"]`
				}
				switch {
				case r.URL.Path == tt.path:
					_, _ = io.WriteString(w, resource+tt.fields+"}")
				case r.URL.Path == "/no-list":
					_, _ = io.WriteString(w, resource+"}")
				case r.URL.Path == "/.well-known/oauth-authorization-server" && !tt.noServer && !tt.noMetadata:
					_ = json.NewEncoder(w).Encode(AuthServerMetadata{
						Issuer:                server.URL,
						AuthorizationEndpoint: server.URL + "/authorize",
						TokenEndpoint:         server.URL + "/token",
						RegistrationEndpoint:  server.URL + "/register",
						// The server's own list also covers other resources.
						ScopesSupported: []string{"files:read", "files:write", "mail:read"},
					})
				case r.URL.Path == "/register":
					var registration map[string]any
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&registration))
					registrations <- registration
					w.WriteHeader(http.StatusCreated)
					_, _ = io.WriteString(w, `{"client_id": "registered-client"}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			handler := NewOAuthHandler(OAuthConfig{
				RedirectURI: "http://localhost:8085/callback",
				Scopes:      tt.configured,
			})
			handler.SetBaseURL(server.URL + "/mcp")
			for _, path := range tt.advertised {
				handler.SetProtectedResourceMetadataURL(server.URL + path)
				_, err := handler.GetServerMetadata(t.Context())
				require.NoError(t, err)
			}

			require.NoError(t, handler.RegisterClient(t.Context(), "test-client"))
			scope, sent := (<-registrations)["scope"]
			assert.Equal(t, tt.want != "", sent)
			if sent {
				assert.Equal(t, tt.want, scope)
			}

			authURL, err := handler.GetAuthorizationURL(t.Context(), "state", "challenge")
			require.NoError(t, err)
			parsed, err := url.Parse(authURL)
			require.NoError(t, err)
			assert.Equal(t, tt.want != "", parsed.Query().Has("scope"))
			assert.Equal(t, tt.want, parsed.Query().Get("scope"))
		})
	}
}

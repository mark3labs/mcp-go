package transport

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The authorization endpoint advertised in the metadata may already carry a
// query (tenancy routing is a common case) or a fragment. Parameters must be
// merged into the query per RFC 6749 §3.1 instead of appended after a second "?".
func TestOAuthHandler_GetAuthorizationURLMergesEndpointQuery(t *testing.T) {
	const redirectURI = "http://localhost:8085/callback?next=%2Fhome&lang=zh"

	tests := []struct {
		name         string
		endpoint     string // path, query and fragment advertised as the authorization endpoint
		wantFragment string
		wantQuery    url.Values
	}{
		{name: "no query", endpoint: "/authorize"},
		{name: "existing query", endpoint: "/authorize?tenant=acme", wantQuery: url.Values{"tenant": {"acme"}}},
		{name: "existing response_type is replaced", endpoint: "/authorize?response_type=token"},
		{name: "existing fragment", endpoint: "/authorize#section", wantFragment: "section"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/.well-known/oauth-authorization-server" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
					"issuer":                 server.URL,
					"authorization_endpoint": server.URL + tt.endpoint,
					"token_endpoint":         server.URL + "/token",
				}))
			}))
			t.Cleanup(server.Close)

			handler := NewOAuthHandler(OAuthConfig{
				ClientID:              "client",
				RedirectURI:           redirectURI,
				TokenStore:            NewMemoryTokenStore(),
				AuthServerMetadataURL: server.URL + "/.well-known/oauth-authorization-server",
				PKCEEnabled:           true,
			})
			authURL, err := handler.GetAuthorizationURL(t.Context(), "state", "challenge")
			require.NoError(t, err)

			assert.Equal(t, 1, strings.Count(authURL, "?"), "only one query separator, got %s", authURL)

			parsed, err := url.Parse(authURL)
			require.NoError(t, err)
			assert.Equal(t, "/authorize", parsed.Path)
			assert.Equal(t, tt.wantFragment, parsed.Fragment)

			query := parsed.Query()
			for key, values := range tt.wantQuery {
				assert.Equal(t, values, query[key])
			}
			for key, want := range map[string]string{
				"response_type":         "code",
				"client_id":             "client",
				"redirect_uri":          redirectURI,
				"state":                 "state",
				"code_challenge":        "challenge",
				"code_challenge_method": "S256",
			} {
				assert.Equal(t, []string{want}, query[key], "parameter %q", key)
			}
		})
	}
}

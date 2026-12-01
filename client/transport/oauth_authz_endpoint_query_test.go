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

// newAuthzEndpointHandler returns a handler whose authorization server
// advertises serverURL+endpointSuffix as its authorization endpoint.
func newAuthzEndpointHandler(t *testing.T, endpointSuffix string, pkce bool) *OAuthHandler {
	t.Helper()
	var serverURL string
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 serverURL,
			"authorization_endpoint": serverURL + endpointSuffix,
			"token_endpoint":         serverURL + "/token",
		})
	}))
	serverURL = as.URL
	t.Cleanup(as.Close)

	return NewOAuthHandler(OAuthConfig{
		ClientID:              "public-client",
		RedirectURI:           "http://127.0.0.1:33418/callback",
		TokenStore:            NewMemoryTokenStore(),
		AuthServerMetadataURL: as.URL + "/.well-known/oauth-authorization-server",
		PKCEEnabled:           pkce,
	})
}

// RFC 6749 section 3.1: the authorization endpoint may carry a query
// component, which must be retained when adding the request parameters.
// Parameters the client sets replace endpoint keys of the same name, so no
// parameter is sent twice.
func TestGetAuthorizationURL_EndpointWithQuery(t *testing.T) {
	h := newAuthzEndpointHandler(t,
		"/authorize?tenant=acme&state=evil&client_id=other&redirect_uri=https://evil.example&code_challenge=x&code_challenge_method=plain", true)

	authURL, err := h.GetAuthorizationURL(t.Context(), "st", "challenge")
	require.NoError(t, err)

	parsed, err := url.Parse(authURL)
	require.NoError(t, err)
	assert.Equal(t, "/authorize", parsed.Path)
	query := parsed.Query()
	assert.Equal(t, []string{"acme"}, query["tenant"])
	assert.Equal(t, []string{"code"}, query["response_type"])
	assert.Equal(t, []string{"public-client"}, query["client_id"])
	assert.Equal(t, []string{"http://127.0.0.1:33418/callback"}, query["redirect_uri"])
	assert.Equal(t, []string{"st"}, query["state"])
	assert.Equal(t, []string{"challenge"}, query["code_challenge"])
	assert.Equal(t, []string{"S256"}, query["code_challenge_method"])
}

// RFC 6749 section 3.1: the authorization endpoint must not include a
// fragment. Appending parameters after one would hide them from the server.
func TestGetAuthorizationURL_EndpointWithFragment(t *testing.T) {
	h := newAuthzEndpointHandler(t, "/authorize?tenant=acme#frag", true)

	authURL, err := h.GetAuthorizationURL(t.Context(), "st", "challenge")
	require.ErrorContains(t, err, "fragment")
	assert.Empty(t, authURL)
}

// With PKCE disabled no code_verifier is sent at token exchange, so a
// challenge from the endpoint query must not reach the server.
func TestGetAuthorizationURL_EndpointWithQueryPKCEDisabled(t *testing.T) {
	h := newAuthzEndpointHandler(t,
		"/authorize?tenant=acme&code_challenge=x&code_challenge_method=plain", false)

	authURL, err := h.GetAuthorizationURL(t.Context(), "st", "")
	require.NoError(t, err)

	parsed, err := url.Parse(authURL)
	require.NoError(t, err)
	query := parsed.Query()
	assert.Equal(t, []string{"acme"}, query["tenant"])
	assert.NotContains(t, query, "code_challenge")
	assert.NotContains(t, query, "code_challenge_method")
}

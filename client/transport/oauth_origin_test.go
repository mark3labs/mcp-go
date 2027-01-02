package transport

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestOAuthHandler_HandleUnauthorizedResponse_OriginComparison(t *testing.T) {
	tests := []struct {
		name      string
		baseURL   string
		candidate string
		want      string
	}{
		{
			name:      "rejects Unicode Kelvin sign host fold",
			baseURL:   "https://mcp.key.com/mcp",
			candidate: "https://mcp.\u212aey.com/.well-known/oauth-protected-resource",
			want:      "",
		},
		{
			name:      "rejects Unicode long s host fold",
			baseURL:   "https://mcp.server.com/mcp",
			candidate: "https://mcp.\u017ferver.com/.well-known/oauth-protected-resource",
			want:      "",
		},
		{
			name:      "accepts explicit default https port",
			baseURL:   "https://example.com/mcp",
			candidate: "https://example.com:443/.well-known/oauth-protected-resource",
			want:      "https://example.com:443/.well-known/oauth-protected-resource",
		},
		{
			name:      "accepts explicit default http port",
			baseURL:   "http://example.com/mcp",
			candidate: "http://example.com:80/.well-known/oauth-protected-resource",
			want:      "http://example.com:80/.well-known/oauth-protected-resource",
		},
		{
			name:      "accepts leading zero on default port",
			baseURL:   "https://example.com/mcp",
			candidate: "https://example.com:0443/.well-known/oauth-protected-resource",
			want:      "https://example.com:0443/.well-known/oauth-protected-resource",
		},
		{
			name:      "accepts canonicalized IPv6 literal",
			baseURL:   "http://[::1]:8080/mcp",
			candidate: "http://[0:0::1]:8080/.well-known/oauth-protected-resource",
			want:      "http://[0:0::1]:8080/.well-known/oauth-protected-resource",
		},
		{
			name:      "rejects different port",
			baseURL:   "https://example.com/mcp",
			candidate: "https://example.com:8443/.well-known/oauth-protected-resource",
			want:      "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handler := NewOAuthHandler(OAuthConfig{
				ClientID:    "test-client",
				RedirectURI: "http://localhost/callback",
			})
			handler.SetBaseURL(tc.baseURL)
			handler.HandleUnauthorizedResponse(&http.Response{
				Header: http.Header{
					"Www-Authenticate": []string{fmt.Sprintf(`Bearer resource_metadata=%q`, tc.candidate)},
				},
			})
			assert.Equal(t, tc.want, handler.config.ProtectedResourceMetadataURL)
		})
	}
}

func TestResourceBinding_OriginComparison(t *testing.T) {
	tests := []struct {
		name      string
		resource  string
		addressed string
		wantEqual bool
		wantBind  bool
	}{
		{
			name:      "rejects Unicode Kelvin sign host fold",
			resource:  "https://mcp.\u212aey.com/mcp",
			addressed: "https://mcp.key.com/mcp",
			wantEqual: false,
			wantBind:  false,
		},
		{
			name:      "rejects Unicode long s host fold",
			resource:  "https://mcp.\u017ferver.com/mcp",
			addressed: "https://mcp.server.com/mcp",
			wantEqual: false,
			wantBind:  false,
		},
		{
			name:      "accepts explicit default https port",
			resource:  "https://example.com:443/mcp",
			addressed: "https://example.com/mcp",
			wantEqual: true,
			wantBind:  true,
		},
		{
			name:      "accepts explicit default http port on origin prefix",
			resource:  "http://example.com:80",
			addressed: "http://example.com/mcp",
			wantEqual: false,
			wantBind:  true,
		},
		{
			name:      "accepts canonicalized IPv6 literal",
			resource:  "http://[0:0::1]:8080/mcp",
			addressed: "http://[::1]:8080/mcp",
			wantEqual: true,
			wantBind:  true,
		},
		{
			name:      "rejects different port",
			resource:  "https://example.com:8443/mcp",
			addressed: "https://example.com/mcp",
			wantEqual: false,
			wantBind:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.wantEqual, resourceIdentifiersEqual(tc.resource, tc.addressed), "resourceIdentifiersEqual")
			assert.Equal(t, tc.wantBind, resourceBindsToURL(tc.resource, tc.addressed), "resourceBindsToURL")
		})
	}
}

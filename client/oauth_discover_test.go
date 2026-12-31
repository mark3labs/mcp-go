package client

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestClient_InitializeReportsAuthorizationRequiredByDiscover(t *testing.T) {
	tests := []struct {
		name  string
		token *Token
	}{
		{"no token", nil},
		{"token the server rejects", &Token{AccessToken: "revoked", TokenType: "Bearer"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var methods []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					ID     any    `json:"id"`
					Method string `json:"method"`
				}
				_ = json.NewDecoder(r.Body).Decode(&request)
				mu.Lock()
				methods = append(methods, request.Method)
				mu.Unlock()

				w.Header().Set("Content-Type", "application/json")
				switch {
				case request.Method != string(mcp.MethodServerDiscover):
					w.WriteHeader(http.StatusBadRequest)
				case r.Header.Get("Authorization") != "Bearer valid":
					w.WriteHeader(http.StatusUnauthorized)
				default:
					assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
						"jsonrpc": "2.0",
						"id":      request.ID,
						"result": map[string]any{
							"resultType":        "complete",
							"supportedVersions": []string{mcp.LATEST_PROTOCOL_VERSION},
							"capabilities":      map[string]any{},
						},
					}))
				}
			}))
			defer server.Close()

			store := NewMemoryTokenStore()
			if tt.token != nil {
				require.NoError(t, store.SaveToken(t.Context(), tt.token))
			}
			client, err := NewOAuthStreamableHttpClient(server.URL, OAuthConfig{ClientID: "test-client", TokenStore: store})
			require.NoError(t, err)
			defer client.Close()
			require.NoError(t, client.Start(t.Context()))

			_, err = client.Initialize(t.Context(), mcp.InitializeRequest{})
			require.True(t, IsOAuthAuthorizationRequiredError(err), "got %v", err)

			require.NoError(t, store.SaveToken(t.Context(), &Token{AccessToken: "valid", TokenType: "Bearer"}))
			result, err := client.Initialize(t.Context(), mcp.InitializeRequest{})
			require.NoError(t, err)
			assert.Equal(t, mcp.LATEST_PROTOCOL_VERSION, result.ProtocolVersion)

			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, []string{string(mcp.MethodServerDiscover), string(mcp.MethodServerDiscover)}, methods)
		})
	}
}

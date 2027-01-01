package transport

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestToken_IsExpired(t *testing.T) {
	// Test cases
	testCases := []struct {
		name     string
		token    Token
		expected bool
	}{
		{
			name: "Valid token",
			token: Token{
				AccessToken: "valid-token",
				ExpiresAt:   time.Now().Add(1 * time.Hour),
			},
			expected: false,
		},
		{
			name: "Expired token",
			token: Token{
				AccessToken: "expired-token",
				ExpiresAt:   time.Now().Add(-1 * time.Hour),
			},
			expected: true,
		},
		{
			name: "Token with no expiration",
			token: Token{
				AccessToken: "no-expiration-token",
			},
			expected: false,
		},
	}

	// Run test cases
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := tc.token.IsExpired()
			if result != tc.expected {
				t.Errorf("Expected IsExpired() to return %v, got %v", tc.expected, result)
			}
		})
	}
}

func TestMemoryTokenStore(t *testing.T) {
	// Create a token store
	store := NewMemoryTokenStore()
	ctx := t.Context()

	// Test getting token from empty store
	_, err := store.GetToken(ctx)
	if !errors.Is(err, ErrNoToken) {
		t.Errorf("Expected ErrNoToken when getting token from empty store, got %v", err)
	}

	// Create a test token
	token := &Token{
		AccessToken:  "test-token",
		TokenType:    "Bearer",
		RefreshToken: "refresh-token",
		ExpiresIn:    3600,
		ExpiresAt:    time.Now().Add(1 * time.Hour),
	}

	// Save the token
	err = store.SaveToken(ctx, token)
	if err != nil {
		t.Fatalf("Failed to save token: %v", err)
	}

	// Get the token
	retrievedToken, err := store.GetToken(ctx)
	if err != nil {
		t.Fatalf("Failed to get token: %v", err)
	}

	// Verify the token
	if retrievedToken.AccessToken != token.AccessToken {
		t.Errorf("Expected access token to be %s, got %s", token.AccessToken, retrievedToken.AccessToken)
	}
	if retrievedToken.TokenType != token.TokenType {
		t.Errorf("Expected token type to be %s, got %s", token.TokenType, retrievedToken.TokenType)
	}
	if retrievedToken.RefreshToken != token.RefreshToken {
		t.Errorf("Expected refresh token to be %s, got %s", token.RefreshToken, retrievedToken.RefreshToken)
	}
}

// TestValidateRedirectURI verifies case-insensitive localhost matching and the exact loopback allowlist.
func TestValidateRedirectURI(t *testing.T) {
	// Test cases
	testCases := []struct {
		name        string
		redirectURI string
		expectError bool
	}{
		{
			name:        "Valid HTTPS URI",
			redirectURI: "https://example.com/callback",
			expectError: false,
		},
		{
			name:        "Valid localhost URI",
			redirectURI: "http://localhost:8085/callback",
			expectError: false,
		},
		{
			name:        "Valid mixed-case localhost URI",
			redirectURI: "http://LocalHost:8085/callback",
			expectError: false,
		},
		{
			name:        "Valid uppercase localhost URI without port",
			redirectURI: "http://LOCALHOST/cb",
			expectError: false,
		},
		{
			name:        "Valid mixed-case localhost URI with case-sensitive path and query",
			redirectURI: "http://LoCaLhOsT:8085/CallBack?State=AbC",
			expectError: false,
		},
		{
			name:        "Valid localhost URI with 127.0.0.1",
			redirectURI: "http://127.0.0.1:8085/callback",
			expectError: false,
		},
		{
			name:        "Invalid HTTP URI (non-localhost)",
			redirectURI: "http://example.com/callback",
			expectError: true,
		},
		{
			name:        "Invalid HTTP URI with 'local' in domain",
			redirectURI: "http://localdomain.com/callback",
			expectError: true,
		},
		{
			name:        "Invalid HTTP URI with localhost subdomain",
			redirectURI: "http://LOCALHOST.example.com:8085/callback",
			expectError: true,
		},
		{
			name:        "Invalid HTTP URI with localhost suffix",
			redirectURI: "http://evilLOCALHOST:8085/callback",
			expectError: true,
		},
		{
			name:        "Empty URI",
			redirectURI: "",
			expectError: true,
		},
		{
			name:        "Invalid scheme",
			redirectURI: "ftp://example.com/callback",
			expectError: true,
		},
		{
			name:        "IPv6 localhost",
			redirectURI: "http://[::1]:8080/callback",
			expectError: false, // IPv6 localhost is valid
		},
		{
			name:        "IPv6 localhost without port",
			redirectURI: "http://[::1]/callback",
			expectError: false,
		},
	}

	// Run test cases
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateRedirectURI(tc.redirectURI)
			if tc.expectError && err == nil {
				t.Errorf("Expected error for redirect URI %s, got nil", tc.redirectURI)
			} else if !tc.expectError && err != nil {
				t.Errorf("Expected no error for redirect URI %s, got %v", tc.redirectURI, err)
			}
		})
	}
}

func TestOAuthHandler_GetAuthorizationHeader_EmptyAccessToken(t *testing.T) {
	// Create a token store with a token that has an empty access token
	ctx := t.Context()
	tokenStore := NewMemoryTokenStore()
	invalidToken := &Token{
		AccessToken:  "", // Empty access token
		TokenType:    "Bearer",
		RefreshToken: "refresh-token",
		ExpiresIn:    3600,
		ExpiresAt:    time.Now().Add(1 * time.Hour), // Valid for 1 hour
	}
	if err := tokenStore.SaveToken(ctx, invalidToken); err != nil {
		t.Fatalf("Failed to save token: %v", err)
	}

	// Create an OAuth handler
	config := OAuthConfig{
		ClientID:    "test-client",
		RedirectURI: "http://localhost:8085/callback",
		Scopes:      []string{"mcp.read", "mcp.write"},
		TokenStore:  tokenStore,
		PKCEEnabled: true,
	}

	handler := NewOAuthHandler(config)

	// Test getting authorization header with empty access token
	_, err := handler.GetAuthorizationHeader(t.Context())
	if err == nil {
		t.Fatalf("Expected error when getting authorization header with empty access token")
	}

	// Verify the error message
	if !errors.Is(err, ErrOAuthAuthorizationRequired) {
		t.Errorf("Expected error to be ErrOAuthAuthorizationRequired, got %v", err)
	}
}

func TestOAuthHandler_GetServerMetadata_EmptyURL(t *testing.T) {
	// Create an OAuth handler with an empty AuthServerMetadataURL
	config := OAuthConfig{
		ClientID:              "test-client",
		RedirectURI:           "",
		Scopes:                []string{"mcp.read"},
		TokenStore:            NewMemoryTokenStore(),
		AuthServerMetadataURL: "", // Empty URL
		PKCEEnabled:           true,
	}

	handler := NewOAuthHandler(config)

	// Test getting server metadata with empty URL
	_, err := handler.GetServerMetadata(t.Context())
	if err == nil {
		t.Fatalf("Expected error when getting server metadata with empty URL")
	}

	if !strings.Contains(err.Error(), "failed to extract base URL") &&
		!strings.Contains(err.Error(), "no base URL available") {
		t.Errorf("Expected error message to mention missing base URL, got %s", err.Error())
	}
}

func TestOAuthError(t *testing.T) {
	testCases := []struct {
		name        string
		errorCode   string
		description string
		uri         string
		expected    string
	}{
		{
			name:        "Error with description",
			errorCode:   "invalid_request",
			description: "The request is missing a required parameter",
			uri:         "https://example.com/errors/invalid_request",
			expected:    "OAuth error: invalid_request - The request is missing a required parameter",
		},
		{
			name:        "Error without description",
			errorCode:   "unauthorized_client",
			description: "",
			uri:         "",
			expected:    "OAuth error: unauthorized_client",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			oauthErr := OAuthError{
				ErrorCode:        tc.errorCode,
				ErrorDescription: tc.description,
				ErrorURI:         tc.uri,
			}

			if oauthErr.Error() != tc.expected {
				t.Errorf("Expected error message %q, got %q", tc.expected, oauthErr.Error())
			}
		})
	}
}

func TestOAuthHandler_ProcessAuthorizationResponse_StateValidation(t *testing.T) {
	// Create an OAuth handler
	config := OAuthConfig{
		ClientID:              "test-client",
		RedirectURI:           "http://localhost:8085/callback",
		Scopes:                []string{"mcp.read", "mcp.write"},
		TokenStore:            NewMemoryTokenStore(),
		AuthServerMetadataURL: "http://example.com/.well-known/oauth-authorization-server",
		PKCEEnabled:           true,
	}

	handler := NewOAuthHandler(config)

	// Mock the server metadata to avoid nil pointer dereference
	handler.serverMetadata = &AuthServerMetadata{
		Issuer:                "http://example.com",
		AuthorizationEndpoint: "http://example.com/authorize",
		TokenEndpoint:         "http://example.com/token",
	}

	// Set the expected state
	expectedState := "test-state-123"
	handler.expectedState = expectedState

	// Test with non-matching state - this should fail immediately with ErrInvalidState
	// before trying to connect to any server
	err := handler.ProcessAuthorizationResponse(t.Context(), "test-code", "wrong-state", "test-code-verifier")
	if !errors.Is(err, ErrInvalidState) {
		t.Errorf("Expected ErrInvalidState, got %v", err)
	}

	// Test with empty expected state
	handler.expectedState = ""
	err = handler.ProcessAuthorizationResponse(t.Context(), "test-code", expectedState, "test-code-verifier")
	if err == nil {
		t.Errorf("Expected error with empty expected state, got nil")
	}
	if errors.Is(err, ErrInvalidState) {
		t.Errorf("Got ErrInvalidState when expected a different error for empty expected state")
	}
}

func TestOAuthHandler_SetExpectedState_CrossRequestScenario(t *testing.T) {
	// Simulate the scenario where different OAuthHandler instances are used
	// for initialization and callback steps (different HTTP request handlers)

	// Serve discovery and the token endpoint locally, so the test needs no
	// network access: GetAuthorizationURL discovers metadata before it
	// records the expected state.
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(AuthServerMetadata{
			Issuer:                server.URL,
			AuthorizationEndpoint: server.URL + "/authorize",
			TokenEndpoint:         server.URL + "/token",
		})
	}))
	t.Cleanup(server.Close)

	config := OAuthConfig{
		ClientID:              "test-client",
		RedirectURI:           "http://localhost:8085/callback",
		Scopes:                []string{"mcp.read", "mcp.write"},
		TokenStore:            NewMemoryTokenStore(),
		AuthServerMetadataURL: server.URL + "/.well-known/oauth-authorization-server",
		PKCEEnabled:           true,
	}

	// Step 1: First handler instance (initialization request)
	// This simulates the handler that generates the authorization URL
	handler1 := NewOAuthHandler(config)

	// Generate state and get authorization URL (this would typically be done in the init handler)
	testState := "generated-state-value-123"
	if _, err := handler1.GetAuthorizationURL(t.Context(), testState, "test-code-challenge"); err != nil {
		t.Fatalf("GetAuthorizationURL: %v", err)
	}

	// Verify the state was stored in the first handler
	if handler1.GetExpectedState() != testState {
		t.Errorf("Expected state %s to be stored in first handler, got %s", testState, handler1.GetExpectedState())
	}

	// Step 2: Second handler instance (callback request)
	// This simulates a completely separate handler instance that would be created
	// in a different HTTP request handler for processing the OAuth callback
	handler2 := NewOAuthHandler(config)

	// Initially, the second handler has no expected state
	if handler2.GetExpectedState() != "" {
		t.Errorf("Expected second handler to have empty state initially, got %s", handler2.GetExpectedState())
	}

	// Step 3: Transfer the state from the first handler to the second
	// This is the key functionality being tested - setting the expected state
	// in a different handler instance
	handler2.SetExpectedState(testState)

	// Verify the state was transferred correctly
	if handler2.GetExpectedState() != testState {
		t.Errorf("Expected state %s to be set in second handler, got %s", testState, handler2.GetExpectedState())
	}

	// Step 4: Test that state validation works correctly in the second handler

	// Test with correct state - should pass validation but fail at token exchange
	// (since we're not actually running a real OAuth server)
	err := handler2.ProcessAuthorizationResponse(t.Context(), "test-code", testState, "test-code-verifier")
	if err == nil {
		t.Errorf("Expected error due to token exchange failure, got nil")
	}
	// Should NOT be ErrInvalidState since the state matches
	if errors.Is(err, ErrInvalidState) {
		t.Errorf("Got ErrInvalidState with matching state, should have failed at token exchange instead")
	}

	// Verify state was cleared after processing (even though token exchange failed)
	if handler2.GetExpectedState() != "" {
		t.Errorf("Expected state to be cleared after processing, got %s", handler2.GetExpectedState())
	}

	// Step 5: Test with wrong state after resetting
	handler2.SetExpectedState("different-state-value")
	err = handler2.ProcessAuthorizationResponse(t.Context(), "test-code", testState, "test-code-verifier")
	if !errors.Is(err, ErrInvalidState) {
		t.Errorf("Expected ErrInvalidState with wrong state, got %v", err)
	}
}

func TestMemoryTokenStore_ContextCancellation(t *testing.T) {
	store := NewMemoryTokenStore()

	t.Run("GetToken with canceled context", func(t *testing.T) {
		// Create a canceled context
		ctx, cancel := context.WithCancel(t.Context())
		cancel() // Cancel immediately

		// Attempt to get token with canceled context
		_, err := store.GetToken(ctx)

		// Should return context.Canceled error
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Expected context.Canceled error, got %v", err)
		}
	})

	t.Run("SaveToken with canceled context", func(t *testing.T) {
		// Create a canceled context
		ctx, cancel := context.WithCancel(t.Context())
		cancel() // Cancel immediately

		token := &Token{
			AccessToken: "test-token",
			TokenType:   "Bearer",
		}

		// Attempt to save token with canceled context
		err := store.SaveToken(ctx, token)

		// Should return context.Canceled error
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Expected context.Canceled error, got %v", err)
		}
	})

	t.Run("GetToken with deadline exceeded", func(t *testing.T) {
		// Create a context with past deadline
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-1*time.Second))
		defer cancel()

		// Attempt to get token with expired context
		_, err := store.GetToken(ctx)

		// Should return context.DeadlineExceeded error
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Expected context.DeadlineExceeded error, got %v", err)
		}
	})

	t.Run("SaveToken with deadline exceeded", func(t *testing.T) {
		// Create a context with past deadline
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-1*time.Second))
		defer cancel()

		token := &Token{
			AccessToken: "test-token",
			TokenType:   "Bearer",
		}

		// Attempt to save token with expired context
		err := store.SaveToken(ctx, token)

		// Should return context.DeadlineExceeded error
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Expected context.DeadlineExceeded error, got %v", err)
		}
	})
}

func TestOAuthHandler_GetAuthorizationHeader_ContextCancellation(t *testing.T) {
	// Create a token store with a valid token
	tokenStore := NewMemoryTokenStore()
	validToken := &Token{
		AccessToken:  "test-token",
		TokenType:    "Bearer",
		RefreshToken: "refresh-token",
		ExpiresIn:    3600,
		ExpiresAt:    time.Now().Add(1 * time.Hour),
	}

	// Save the token with a valid context
	ctx := t.Context()
	if err := tokenStore.SaveToken(ctx, validToken); err != nil {
		t.Fatalf("Failed to save token: %v", err)
	}

	config := OAuthConfig{
		ClientID:    "test-client",
		RedirectURI: "http://localhost:8085/callback",
		Scopes:      []string{"mcp.read", "mcp.write"},
		TokenStore:  tokenStore,
		PKCEEnabled: true,
	}

	handler := NewOAuthHandler(config)

	t.Run("GetAuthorizationHeader with canceled context", func(t *testing.T) {
		// Create a canceled context
		ctx, cancel := context.WithCancel(t.Context())
		cancel() // Cancel immediately

		// Attempt to get authorization header with canceled context
		_, err := handler.GetAuthorizationHeader(ctx)

		// Should return context.Canceled error (propagated from TokenStore.GetToken)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Expected context.Canceled error, got %v", err)
		}
	})

	t.Run("GetAuthorizationHeader with deadline exceeded", func(t *testing.T) {
		// Create a context with past deadline
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-1*time.Second))
		defer cancel()

		// Attempt to get authorization header with expired context
		_, err := handler.GetAuthorizationHeader(ctx)

		// Should return context.DeadlineExceeded error (propagated from TokenStore.GetToken)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Expected context.DeadlineExceeded error, got %v", err)
		}
	})
}

func TestOAuthHandler_getValidToken_ContextCancellation(t *testing.T) {
	// Use regular MemoryTokenStore for testing
	tokenStore := NewMemoryTokenStore()

	config := OAuthConfig{
		ClientID:    "test-client",
		RedirectURI: "http://localhost:8085/callback",
		Scopes:      []string{"mcp.read", "mcp.write"},
		TokenStore:  tokenStore,
		PKCEEnabled: true,
	}

	handler := NewOAuthHandler(config)

	t.Run("Context canceled during initial token retrieval", func(t *testing.T) {
		// Create a canceled context
		ctx, cancel := context.WithCancel(t.Context())
		cancel() // Cancel immediately

		// This will call getValidToken internally
		_, err := handler.GetAuthorizationHeader(ctx)

		// Should return context.Canceled error
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Expected context.Canceled error, got %v", err)
		}
	})

	t.Run("Context deadline exceeded during token retrieval", func(t *testing.T) {
		// Create a context with past deadline
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-1*time.Second))
		defer cancel()

		// This will call getValidToken internally
		_, err := handler.GetAuthorizationHeader(ctx)

		// Should return context.DeadlineExceeded error
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Expected context.DeadlineExceeded error, got %v", err)
		}
	})

	t.Run("Context canceled with existing expired token", func(t *testing.T) {
		// First save an expired token
		expiredToken := &Token{
			AccessToken:  "expired-token",
			TokenType:    "Bearer",
			RefreshToken: "refresh-token",
			ExpiresAt:    time.Now().Add(-1 * time.Hour), // Expired
		}

		validCtx := t.Context()
		if err := tokenStore.SaveToken(validCtx, expiredToken); err != nil {
			t.Fatalf("Failed to save expired token: %v", err)
		}

		// Now try to get authorization header with canceled context
		// This should detect the canceled context during the refresh attempt
		ctx, cancel := context.WithCancel(t.Context())
		cancel() // Cancel immediately

		_, err := handler.GetAuthorizationHeader(ctx)

		// Should return context.Canceled error or authorization required
		// (depending on where exactly the cancellation is detected)
		if err == nil {
			t.Errorf("Expected an error due to context cancellation, got nil")
		}

		// The error could be context.Canceled or authorization required
		// Both are valid depending on timing
		if !errors.Is(err, context.Canceled) && !errors.Is(err, ErrOAuthAuthorizationRequired) {
			t.Errorf("Expected context.Canceled or ErrOAuthAuthorizationRequired, got %v", err)
		}
	})
}

func TestOAuthHandler_RefreshToken_ContextCancellation(t *testing.T) {
	// Create a token store with a valid refresh token
	tokenStore := NewMemoryTokenStore()
	tokenWithRefresh := &Token{
		AccessToken:  "expired-access-token",
		TokenType:    "Bearer",
		RefreshToken: "valid-refresh-token",
		ExpiresAt:    time.Now().Add(-1 * time.Hour), // Expired access token
	}

	ctx := t.Context()
	if err := tokenStore.SaveToken(ctx, tokenWithRefresh); err != nil {
		t.Fatalf("Failed to save token with refresh: %v", err)
	}

	config := OAuthConfig{
		ClientID:              "test-client",
		ClientSecret:          "test-secret",
		RedirectURI:           "http://localhost:8085/callback",
		Scopes:                []string{"mcp.read", "mcp.write"},
		TokenStore:            tokenStore,
		AuthServerMetadataURL: "https://example.com/.well-known/oauth-authorization-server",
		PKCEEnabled:           true,
	}

	handler := NewOAuthHandler(config)

	t.Run("RefreshToken with canceled context", func(t *testing.T) {
		// Create a canceled context
		ctx, cancel := context.WithCancel(t.Context())
		cancel() // Cancel immediately

		// Attempt to refresh token with canceled context
		_, err := handler.RefreshToken(ctx, "valid-refresh-token")

		// Should return context.Canceled error (from getting old token)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Expected context.Canceled error, got %v", err)
		}
	})

	t.Run("RefreshToken with deadline exceeded", func(t *testing.T) {
		// Create a context with past deadline
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-1*time.Second))
		defer cancel()

		// Attempt to refresh token with expired context
		_, err := handler.RefreshToken(ctx, "valid-refresh-token")

		// Should return context.DeadlineExceeded or context.Canceled error
		// (HTTP client may convert deadline exceeded to canceled)
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) &&
			!strings.Contains(err.Error(), "context canceled") && !strings.Contains(err.Error(), "context deadline exceeded") {
			t.Errorf("Expected context cancellation/deadline error, got %v", err)
		}
	})
}

func TestOAuthHandler_CachedClientContextScenario(t *testing.T) {
	// This test simulates scenarios where a cached MCP client
	// may retain a stale or canceled context, causing context cancellation errors
	// during token retrieval operations.

	t.Run("Cached client with stale context", func(t *testing.T) {
		// Step 1: Create initial client with valid context and token
		tokenStore := NewMemoryTokenStore()
		validToken := &Token{
			AccessToken:  "initial-token",
			TokenType:    "Bearer",
			RefreshToken: "refresh-token",
			ExpiresIn:    3600,
			ExpiresAt:    time.Now().Add(1 * time.Hour),
		}

		// Save token with initial valid context
		initialCtx := t.Context()
		if err := tokenStore.SaveToken(initialCtx, validToken); err != nil {
			t.Fatalf("Failed to save initial token: %v", err)
		}

		config := OAuthConfig{
			ClientID:    "test-client",
			RedirectURI: "http://localhost:8085/callback",
			Scopes:      []string{"mcp.read", "mcp.write"},
			TokenStore:  tokenStore,
			PKCEEnabled: true,
		}

		// Create handler (simulating cached client)
		handler := NewOAuthHandler(config)

		// Verify initial operation works
		authHeader, err := handler.GetAuthorizationHeader(initialCtx)
		if err != nil {
			t.Fatalf("Initial operation should work: %v", err)
		}
		if authHeader != "Bearer initial-token" {
			t.Errorf("Expected 'Bearer initial-token', got %s", authHeader)
		}

		// Step 2: Simulate production scenario - context gets canceled
		// (this could happen due to request timeout, user cancellation, etc.)
		staleCancelableCtx, cancel := context.WithCancel(t.Context())
		cancel() // Cancel immediately to simulate stale context

		// Step 3: Try to use cached client with canceled context
		// This should properly detect context cancellation instead of causing
		// mysterious database errors or other issues
		_, err = handler.GetAuthorizationHeader(staleCancelableCtx)

		// Verify we get proper context cancellation error
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Expected context.Canceled error, got %v", err)
		}
	})

	t.Run("Cached client with context deadline exceeded", func(t *testing.T) {
		// Similar test but with deadline exceeded context
		tokenStore := NewMemoryTokenStore()
		validToken := &Token{
			AccessToken: "deadline-test-token",
			TokenType:   "Bearer",
			ExpiresAt:   time.Now().Add(1 * time.Hour),
		}

		// Save token with valid context
		validCtx := t.Context()
		if err := tokenStore.SaveToken(validCtx, validToken); err != nil {
			t.Fatalf("Failed to save token: %v", err)
		}

		config := OAuthConfig{
			ClientID:    "test-client",
			RedirectURI: "http://localhost:8085/callback",
			TokenStore:  tokenStore,
		}

		handler := NewOAuthHandler(config)

		// Create context with past deadline (simulating expired request context)
		expiredCtx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-1*time.Second))
		defer cancel()

		// Try to use cached client with expired context
		_, err := handler.GetAuthorizationHeader(expiredCtx)

		// Should get deadline exceeded error
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Expected context.DeadlineExceeded error, got %v", err)
		}
	})

	t.Run("Token refresh with canceled context during refresh", func(t *testing.T) {
		// Test the scenario where context gets canceled during token refresh
		// This simulates timing issues that can occur with context cancellation
		tokenStore := NewMemoryTokenStore()

		// Create an expired token that would trigger refresh
		expiredToken := &Token{
			AccessToken:  "expired-token",
			TokenType:    "Bearer",
			RefreshToken: "refresh-token",
			ExpiresAt:    time.Now().Add(-1 * time.Hour), // Expired
		}

		// Save expired token
		validCtx := t.Context()
		if err := tokenStore.SaveToken(validCtx, expiredToken); err != nil {
			t.Fatalf("Failed to save expired token: %v", err)
		}

		config := OAuthConfig{
			ClientID:              "test-client",
			ClientSecret:          "test-secret",
			RedirectURI:           "http://localhost:8085/callback",
			TokenStore:            tokenStore,
			AuthServerMetadataURL: "https://example.com/.well-known/oauth-authorization-server",
		}

		handler := NewOAuthHandler(config)

		// Create a context that's already canceled (simulating race condition)
		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel() // Cancel before the operation

		// This should detect the canceled context early in the refresh process
		_, err := handler.GetAuthorizationHeader(canceledCtx)

		// Should get context.Canceled error
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Expected context.Canceled error during refresh, got %v", err)
		}

		// Verify the error message is appropriate
		if strings.Contains(err.Error(), "database") || strings.Contains(err.Error(), "connection refused") {
			t.Errorf("Error message should not mention unrelated issues, got: %v", err)
		}
	})
}

func TestOAuthHandler_GetServerMetadata_FallbackToOAuthAuthorizationServer(t *testing.T) {
	// Test that when protected resource request fails, the handler falls back to
	// .well-known/oauth-authorization-server instead of getDefaultEndpoints

	protectedResourceRequested := false
	authServerRequested := false

	// Create a test server that simulates the OAuth provider
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource":
			// Simulate failure of protected resource request
			protectedResourceRequested = true
			w.WriteHeader(http.StatusNotFound)

		case "/.well-known/oauth-authorization-server":
			// Return OAuth Authorization Server metadata
			authServerRequested = true
			metadata := AuthServerMetadata{
				Issuer:                server.URL,
				AuthorizationEndpoint: server.URL + "/authorize",
				TokenEndpoint:         server.URL + "/token",
				RegistrationEndpoint:  server.URL + "/register",
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(metadata); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	// Create OAuth handler with empty AuthServerMetadataURL to trigger discovery
	config := OAuthConfig{
		ClientID:              "test-client",
		RedirectURI:           server.URL + "/callback",
		Scopes:                []string{"mcp.read"},
		TokenStore:            NewMemoryTokenStore(),
		AuthServerMetadataURL: "", // Empty to trigger discovery
		PKCEEnabled:           true,
	}

	handler := NewOAuthHandler(config)
	handler.SetBaseURL(server.URL)

	// Call getServerMetadata which should trigger the fallback behavior
	metadata, err := handler.GetServerMetadata(t.Context())
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}

	// Verify that both requests were made in the correct order
	if !protectedResourceRequested {
		t.Error("Expected protected resource request to be made")
	}
	if !authServerRequested {
		t.Error("Expected OAuth Authorization Server request to be made as fallback")
	}

	// Verify the metadata was correctly parsed
	if metadata.Issuer != server.URL {
		t.Errorf("Expected issuer to be %s, got %s", server.URL, metadata.Issuer)
	}
	if metadata.AuthorizationEndpoint != server.URL+"/authorize" {
		t.Errorf("Expected authorization endpoint to be %s/authorize, got %s", server.URL, metadata.AuthorizationEndpoint)
	}
	if metadata.TokenEndpoint != server.URL+"/token" {
		t.Errorf("Expected token endpoint to be %s/token, got %s", server.URL, metadata.TokenEndpoint)
	}
}

func TestOAuthHandler_GetServerMetadata_FallbackToDefaultEndpoints(t *testing.T) {
	// Test that when both protected resource and oauth-authorization-server fail,
	// the handler falls back to default endpoints

	protectedResourceRequested := false
	authServerRequested := false

	// Create a test server that returns 404 for both endpoints
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource":
			protectedResourceRequested = true
			w.WriteHeader(http.StatusNotFound)

		case "/.well-known/oauth-authorization-server":
			authServerRequested = true
			w.WriteHeader(http.StatusNotFound)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	// Create OAuth handler
	config := OAuthConfig{
		ClientID:              "test-client",
		RedirectURI:           server.URL + "/callback",
		Scopes:                []string{"mcp.read"},
		TokenStore:            NewMemoryTokenStore(),
		AuthServerMetadataURL: "", // Empty to trigger discovery
		PKCEEnabled:           true,
	}

	handler := NewOAuthHandler(config)
	handler.SetBaseURL(server.URL)

	// Call getServerMetadata which should fall back to default endpoints
	metadata, err := handler.GetServerMetadata(t.Context())
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}

	// Verify that both discovery requests were made
	if !protectedResourceRequested {
		t.Error("Expected protected resource request to be made")
	}
	if !authServerRequested {
		t.Error("Expected OAuth Authorization Server request to be made as first fallback")
	}

	// Verify the default endpoints were used
	if metadata.Issuer != server.URL {
		t.Errorf("Expected issuer to be %s, got %s", server.URL, metadata.Issuer)
	}
	if metadata.AuthorizationEndpoint != server.URL+"/authorize" {
		t.Errorf("Expected authorization endpoint to be %s/authorize, got %s", server.URL, metadata.AuthorizationEndpoint)
	}
	if metadata.TokenEndpoint != server.URL+"/token" {
		t.Errorf("Expected token endpoint to be %s/token, got %s", server.URL, metadata.TokenEndpoint)
	}
}

func TestOAuthHandler_GetServerMetadata_PathAwareDiscovery(t *testing.T) {
	protectedResourceRequested := false
	authServerRequested := false

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource/googledrive":
			protectedResourceRequested = true
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(OAuthProtectedResource{
				AuthorizationServers: []string{server.URL + "/oauth/googledrive"},
			})
		case "/.well-known/oauth-authorization-server/oauth/googledrive":
			authServerRequested = true
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(AuthServerMetadata{
				Issuer:                server.URL + "/oauth/googledrive",
				AuthorizationEndpoint: server.URL + "/oauth/googledrive/authorize",
				TokenEndpoint:         server.URL + "/oauth/googledrive/token",
				RegistrationEndpoint:  server.URL + "/oauth/googledrive/register",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	handler := NewOAuthHandler(OAuthConfig{
		ClientID:    "test-client",
		RedirectURI: "http://localhost/callback",
		TokenStore:  NewMemoryTokenStore(),
	})
	handler.SetBaseURL(server.URL + "/googledrive")

	metadata, err := handler.GetServerMetadata(t.Context())
	require.NoError(t, err)
	assert.True(t, protectedResourceRequested)
	assert.True(t, authServerRequested)
	assert.Equal(t, server.URL+"/oauth/googledrive", metadata.Issuer)
	assert.Equal(t, server.URL+"/oauth/googledrive/authorize", metadata.AuthorizationEndpoint)
	assert.Equal(t, server.URL+"/oauth/googledrive/token", metadata.TokenEndpoint)
}

// TestOAuthHandler_RefreshToken_GitHubErrorIn200Response tests that we properly detect
// GitHub's non-spec-compliant behavior of returning HTTP 200 with error details in the JSON body
func TestOAuthHandler_RefreshToken_GitHubErrorIn200Response(t *testing.T) {
	tokenStore := NewMemoryTokenStore()

	// Create a server that returns HTTP 200 with an error in the body (GitHub's behavior)
	var serverURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-authorization-server" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 serverURL,
				"authorization_endpoint": serverURL + "/authorize",
				"token_endpoint":         serverURL + "/token",
			})
			return
		}

		if r.URL.Path == "/token" {
			// Return HTTP 200 but with error in JSON body (GitHub's behavior)
			w.WriteHeader(http.StatusOK)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":             "bad_refresh_token",
				"error_description": "The refresh token passed is incorrect or expired.",
				"error_uri":         "https://docs.github.com/apps/oauth",
			})
			return
		}
	}))
	serverURL = server.URL
	defer server.Close()

	config := OAuthConfig{
		ClientID:              "test-client",
		ClientSecret:          "test-secret",
		RedirectURI:           "http://localhost/callback",
		TokenStore:            tokenStore,
		CredentialsIssuer:     server.URL,
		AuthServerMetadataURL: server.URL + "/.well-known/oauth-authorization-server",
	}

	handler := NewOAuthHandler(config)

	// Attempt to refresh with a "bad" token
	ctx := t.Context()
	_, err := handler.RefreshToken(ctx, "bad-refresh-token")

	// Should detect the error even though status code is 200
	require.Error(t, err, "Expected error when GitHub returns error in 200 response")
	assert.Contains(t, err.Error(), "bad_refresh_token", "Error should contain OAuth error code")
	assert.Contains(t, err.Error(), "incorrect or expired", "Error should contain error description")

	// Verify no token was saved to token store (regression test for original bug)
	_, getErr := tokenStore.GetToken(ctx)
	assert.ErrorIs(t, getErr, ErrNoToken, "No token should be saved after OAuth error in 200 response")
}

// TestOAuthHandler_RefreshToken_EmptyAccessToken tests that mcp-go properly parses
// responses where access_token is missing or empty (GitHub can return this on errors)
// Note: The integration layer's MCPTokenStore validates and rejects empty tokens,
// but mcp-go itself just parses what it receives.
func TestOAuthHandler_RefreshToken_EmptyAccessToken(t *testing.T) {
	tokenStore := NewMemoryTokenStore()

	// Create a server that returns a token response with empty access_token
	var serverURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-authorization-server" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 serverURL,
				"authorization_endpoint": serverURL + "/authorize",
				"token_endpoint":         serverURL + "/token",
			})
			return
		}

		if r.URL.Path == "/token" {
			// Return empty access_token (unusual but can happen with malformed responses)
			w.WriteHeader(http.StatusOK)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "", // Empty!
				"token_type":    "bearer",
				"expires_in":    28800,
				"refresh_token": "ghr_newrefreshtoken",
			})
			return
		}
	}))
	serverURL = server.URL
	defer server.Close()

	config := OAuthConfig{
		ClientID:              "test-client",
		ClientSecret:          "test-secret",
		RedirectURI:           "http://localhost/callback",
		TokenStore:            tokenStore,
		CredentialsIssuer:     server.URL,
		AuthServerMetadataURL: server.URL + "/.well-known/oauth-authorization-server",
	}

	handler := NewOAuthHandler(config)

	ctx := t.Context()
	token, err := handler.RefreshToken(ctx, "test-refresh-token")

	// mcp-go doesn't validate empty tokens - it just parses the response
	// The integration layer (MCPTokenStore) is responsible for validation
	require.NoError(t, err, "mcp-go should successfully parse the response")

	// Verify the token has empty access_token (as returned by server)
	assert.Equal(t, "", token.AccessToken, "Should parse empty access_token from response")
	assert.Equal(t, "ghr_newrefreshtoken", token.RefreshToken, "Should have refresh token")

	// Note: In production, the integration layer's MCPTokenStore.SaveToken would
	// reject this with: "access token is empty, refusing to save"
}

// TestOAuthHandler_RefreshToken_RefreshTokenRotation tests that we properly save
// the new refresh token when GitHub rotates it
func TestOAuthHandler_RefreshToken_RefreshTokenRotation(t *testing.T) {
	tokenStore := NewMemoryTokenStore()

	callCount := 0
	var lastRefreshTokenSent string

	// Create a server that rotates refresh tokens (GitHub's behavior)
	var serverURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-authorization-server" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 serverURL,
				"authorization_endpoint": serverURL + "/authorize",
				"token_endpoint":         serverURL + "/token",
			})
			return
		}

		if r.URL.Path == "/token" {
			callCount++

			// Parse the request to capture what refresh token was sent
			_ = r.ParseForm()
			lastRefreshTokenSent = r.FormValue("refresh_token")

			// Return a new refresh token each time (rotation)
			w.WriteHeader(http.StatusOK)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "ghu_access_" + strconv.Itoa(callCount),
				"token_type":    "bearer",
				"expires_in":    28800,
				"refresh_token": "ghr_refresh_" + strconv.Itoa(callCount), // New token each time
			})
			return
		}
	}))
	serverURL = server.URL
	defer server.Close()

	config := OAuthConfig{
		ClientID:              "test-client",
		ClientSecret:          "test-secret",
		RedirectURI:           "http://localhost/callback",
		TokenStore:            tokenStore,
		CredentialsIssuer:     server.URL,
		AuthServerMetadataURL: server.URL + "/.well-known/oauth-authorization-server",
	}

	handler := NewOAuthHandler(config)
	ctx := t.Context()
	token1, err := handler.RefreshToken(ctx, "ghr_original")
	require.NoError(t, err, "First refresh should succeed")
	assert.Equal(t, "ghr_refresh_1", token1.RefreshToken, "Should receive new refresh token")
	assert.Equal(t, "ghr_original", lastRefreshTokenSent, "Should send original refresh token")

	// Second refresh - should use the NEW refresh token
	token2, err := handler.RefreshToken(ctx, token1.RefreshToken)
	require.NoError(t, err, "Second refresh should succeed")
	assert.Equal(t, "ghr_refresh_2", token2.RefreshToken, "Should receive rotated refresh token")
	assert.Equal(t, "ghr_refresh_1", lastRefreshTokenSent, "Should send first rotated token")

	// Verify tokens are different
	assert.NotEqual(t, token1.AccessToken, token2.AccessToken, "Access tokens should be different after rotation")
	assert.NotEqual(t, token1.RefreshToken, token2.RefreshToken, "Refresh tokens should be rotated")
}

// TestOAuthHandler_RefreshToken_SingleUseRefreshToken tests that using an old
// refresh token after rotation fails appropriately (GitHub's single-use behavior)
func TestOAuthHandler_RefreshToken_SingleUseRefreshToken(t *testing.T) {
	tokenStore := NewMemoryTokenStore()

	usedTokens := make(map[string]bool)

	// Create a server that tracks used refresh tokens and rejects reuse
	var serverURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-authorization-server" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 serverURL,
				"authorization_endpoint": serverURL + "/authorize",
				"token_endpoint":         serverURL + "/token",
			})
			return
		}

		if r.URL.Path == "/token" {
			_ = r.ParseForm()
			refreshToken := r.FormValue("refresh_token")

			// Check if this refresh token was already used
			if usedTokens[refreshToken] {
				// Return HTTP 200 with error (GitHub's behavior)
				w.WriteHeader(http.StatusOK)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":             "bad_refresh_token",
					"error_description": "The refresh token passed is incorrect or expired.",
				})
				return
			}

			// Mark as used and return new tokens
			usedTokens[refreshToken] = true

			w.WriteHeader(http.StatusOK)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "ghu_new_access",
				"token_type":    "bearer",
				"expires_in":    28800,
				"refresh_token": "ghr_new_refresh_" + refreshToken, // Rotated token
			})
			return
		}
	}))
	serverURL = server.URL
	defer server.Close()

	config := OAuthConfig{
		ClientID:              "test-client",
		ClientSecret:          "test-secret",
		RedirectURI:           "http://localhost/callback",
		TokenStore:            tokenStore,
		CredentialsIssuer:     server.URL,
		AuthServerMetadataURL: server.URL + "/.well-known/oauth-authorization-server",
	}

	handler := NewOAuthHandler(config)
	ctx := t.Context()

	// First use of refresh token - should succeed
	token1, err := handler.RefreshToken(ctx, "ghr_original")
	require.NoError(t, err, "First refresh should succeed")

	// Try to use the SAME refresh token again - should fail
	_, err = handler.RefreshToken(ctx, "ghr_original")
	require.Error(t, err, "Expected error when reusing old refresh token")
	assert.Contains(t, err.Error(), "bad_refresh_token", "Error should contain bad_refresh_token")
	assert.Contains(t, err.Error(), "OAuth error", "Error should be wrapped as OAuth error")

	// Ensure the previously successful token is still stored after the failed reuse
	savedToken, getErr := tokenStore.GetToken(ctx)
	require.NoError(t, getErr)
	assert.Equal(t, token1.RefreshToken, savedToken.RefreshToken, "Stored refresh token should remain unchanged after failed reuse")

	// Using the NEW refresh token should succeed
	token2, err := handler.RefreshToken(ctx, token1.RefreshToken)
	require.NoError(t, err, "Refresh with new token should succeed")
	assert.NotEmpty(t, token2.AccessToken, "Should have received valid access token")
}

// TestOAuthHandler_ProcessAuthorizationResponse_ErrorIn200 tests that we detect
// errors in the authorization code exchange response
func TestOAuthHandler_ProcessAuthorizationResponse_ErrorIn200(t *testing.T) {
	tokenStore := NewMemoryTokenStore()

	// Create a server that returns HTTP 200 with error for token exchange
	var serverURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-authorization-server" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 serverURL,
				"authorization_endpoint": serverURL + "/authorize",
				"token_endpoint":         serverURL + "/token",
			})
			return
		}

		if r.URL.Path == "/token" {
			// Return HTTP 200 with error in body
			w.WriteHeader(http.StatusOK)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":             "invalid_grant",
				"error_description": "The authorization code is invalid or expired.",
			})
			return
		}
	}))
	serverURL = server.URL
	defer server.Close()

	config := OAuthConfig{
		ClientID:              "test-client",
		ClientSecret:          "test-secret",
		RedirectURI:           server.URL + "/callback",
		TokenStore:            tokenStore,
		AuthServerMetadataURL: server.URL + "/.well-known/oauth-authorization-server",
		PKCEEnabled:           true,
	}

	handler := NewOAuthHandler(config)
	ctx := t.Context()

	// Set expected state
	handler.SetExpectedState("test-state")

	// Try to process authorization response
	err := handler.ProcessAuthorizationResponse(ctx, "bad-code", "test-state", "test-verifier")

	// Should fail with OAuth error
	require.Error(t, err, "Expected error when processing invalid authorization code")
	assert.Contains(t, err.Error(), "invalid_grant", "Error should contain invalid_grant")

	// Verify no token was saved
	_, getErr := tokenStore.GetToken(ctx)
	assert.ErrorIs(t, getErr, ErrNoToken, "No token should be saved after OAuth error in authorization response")
}

// TestOAuthHandler_RefreshToken_KeepsOldRefreshToken tests that when a new
// refresh token is not provided, we keep the old one
func TestOAuthHandler_RefreshToken_KeepsOldRefreshToken(t *testing.T) {
	tokenStore := NewMemoryTokenStore()

	// Create a server that doesn't return a new refresh token
	var serverURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-authorization-server" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 serverURL,
				"authorization_endpoint": serverURL + "/authorize",
				"token_endpoint":         serverURL + "/token",
			})
			return
		}

		if r.URL.Path == "/token" {
			// Return new access token but NO refresh token (some providers do this)
			w.WriteHeader(http.StatusOK)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "ghu_new_access_token",
				"token_type":   "bearer",
				"expires_in":   3600,
				// Note: refresh_token is omitted
			})
			return
		}
	}))
	serverURL = server.URL
	defer server.Close()

	config := OAuthConfig{
		ClientID:              "test-client",
		ClientSecret:          "test-secret",
		RedirectURI:           "http://localhost/callback",
		TokenStore:            tokenStore,
		CredentialsIssuer:     server.URL,
		AuthServerMetadataURL: server.URL + "/.well-known/oauth-authorization-server",
	}

	handler := NewOAuthHandler(config)
	ctx := t.Context()

	originalRefreshToken := "ghr_original_refresh_token"

	// Refresh the token
	newToken, err := handler.RefreshToken(ctx, originalRefreshToken)
	require.NoError(t, err, "Refresh should succeed")

	// Should have new access token
	assert.Equal(t, "ghu_new_access_token", newToken.AccessToken, "Should receive new access token")

	// Should keep the old refresh token
	assert.Equal(t, originalRefreshToken, newToken.RefreshToken, "Should keep old refresh token when server doesn't provide new one")
}

// TestOAuthHandler_RefreshToken_ProperHTTP400Error tests that we handle
// spec-compliant HTTP 400 error responses correctly
func TestOAuthHandler_RefreshToken_ProperHTTP400Error(t *testing.T) {
	tokenStore := NewMemoryTokenStore()

	// Create a server that returns proper HTTP 400 errors (spec-compliant)
	var serverURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-authorization-server" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 serverURL,
				"authorization_endpoint": serverURL + "/authorize",
				"token_endpoint":         serverURL + "/token",
			})
			return
		}

		if r.URL.Path == "/token" {
			// Return HTTP 400 with error (spec-compliant)
			w.WriteHeader(http.StatusBadRequest)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":             "invalid_grant",
				"error_description": "The refresh token is invalid.",
			})
			return
		}
	}))
	serverURL = server.URL
	defer server.Close()

	config := OAuthConfig{
		ClientID:              "test-client",
		ClientSecret:          "test-secret",
		RedirectURI:           "http://localhost/callback",
		TokenStore:            tokenStore,
		CredentialsIssuer:     server.URL,
		AuthServerMetadataURL: server.URL + "/.well-known/oauth-authorization-server",
	}

	handler := NewOAuthHandler(config)
	ctx := t.Context()

	// Attempt refresh
	_, err := handler.RefreshToken(ctx, "invalid-token")

	// Should fail with OAuth error
	require.Error(t, err, "Expected error for HTTP 400 response")
	assert.Contains(t, err.Error(), "invalid_grant", "Error should contain invalid_grant")

	// Verify no token was saved to token store (regression test for original bug)
	_, getErr := tokenStore.GetToken(ctx)
	assert.ErrorIs(t, getErr, ErrNoToken, "No token should be saved after HTTP 400 error")
}

func TestOAuthHandler_SetProtectedResourceMetadataURL(t *testing.T) {
	// Track which paths the server receives to verify re-discovery
	var requestedPaths []string
	var serverURL string

	metadataServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestedPaths = append(requestedPaths, r.URL.Path)
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource":
			_ = json.NewEncoder(w).Encode(OAuthProtectedResource{
				Resource:             serverURL,
				AuthorizationServers: []string{serverURL},
			})
		case "/updated/.well-known/oauth-protected-resource":
			_ = json.NewEncoder(w).Encode(OAuthProtectedResource{
				Resource:             serverURL,
				AuthorizationServers: []string{serverURL},
			})
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(AuthServerMetadata{
				Issuer:                serverURL,
				AuthorizationEndpoint: serverURL + "/authorize",
				TokenEndpoint:         serverURL + "/token",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer metadataServer.Close()
	serverURL = metadataServer.URL

	handler := NewOAuthHandler(OAuthConfig{
		ClientID:                     "test",
		ProtectedResourceMetadataURL: metadataServer.URL + "/.well-known/oauth-protected-resource",
	})
	handler.SetBaseURL(metadataServer.URL)

	// First fetch caches metadata
	meta1, err := handler.GetServerMetadata(t.Context())
	if err != nil {
		t.Fatalf("First GetServerMetadata failed: %v", err)
	}
	if meta1.Issuer != serverURL {
		t.Fatalf("Expected issuer %q, got %q", serverURL, meta1.Issuer)
	}

	// Update the URL and verify it invalidates cached discovery state so re-discovery happens
	newURL := metadataServer.URL + "/updated/.well-known/oauth-protected-resource"
	handler.SetProtectedResourceMetadataURL(newURL)

	if handler.config.ProtectedResourceMetadataURL != newURL {
		t.Errorf("Expected ProtectedResourceMetadataURL to be %q, got %q",
			newURL, handler.config.ProtectedResourceMetadataURL)
	}

	// Verify that cached metadata was cleared
	if handler.serverMetadata != nil {
		t.Error("Expected serverMetadata to be nil after SetProtectedResourceMetadataURL")
	}
	if handler.metadataFetchErr != nil {
		t.Error("Expected metadataFetchErr to be nil after SetProtectedResourceMetadataURL")
	}

	// Verify re-discovery actually happens by calling GetServerMetadata again
	requestedPaths = nil // reset
	meta2, err := handler.GetServerMetadata(t.Context())
	if err != nil {
		t.Fatalf("Second GetServerMetadata failed: %v", err)
	}
	if meta2 == nil {
		t.Fatal("Expected non-nil metadata from second GetServerMetadata")
	}

	// Verify the updated URL was fetched (proves cached discovery state was reset)
	if !slices.Contains(requestedPaths, "/updated/.well-known/oauth-protected-resource") {
		t.Errorf("Expected server to receive request for /updated/.well-known/oauth-protected-resource, got paths: %v", requestedPaths)
	}
}

// TestOAuthHandler_RFC8707_ResourceParameter tests that the resource parameter
// from protected resource metadata is included in OAuth requests per RFC 8707
func TestOAuthHandler_RFC8707_ResourceParameter(t *testing.T) {
	t.Run("resource parameter captured from protected resource metadata", func(t *testing.T) {
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/.well-known/oauth-protected-resource/mcp":
				// Return protected resource metadata with a resource field (RFC 9728)
				// that binds to the base URL: the origin of a server mounted at /mcp.
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resource":              server.URL,
					"authorization_servers": []string{server.URL},
				})
			case "/.well-known/oauth-authorization-server":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issuer":                 server.URL,
					"authorization_endpoint": server.URL + "/authorize",
					"token_endpoint":         server.URL + "/token",
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		config := OAuthConfig{
			ClientID:    "test-client",
			RedirectURI: server.URL + "/callback",
			TokenStore:  NewMemoryTokenStore(),
			PKCEEnabled: true,
		}

		handler := NewOAuthHandler(config)
		handler.SetBaseURL(server.URL + "/mcp")

		// Trigger metadata discovery
		_, err := handler.GetServerMetadata(t.Context())
		require.NoError(t, err)

		// Verify resourceURL was captured from the metadata — the origin,
		// not the baseURL fallback (server.URL + "/mcp").
		assert.Equal(t, server.URL, handler.resourceURL)
	})

	t.Run("mismatched resource from protected resource metadata rejected", func(t *testing.T) {
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/.well-known/oauth-protected-resource":
				// The declared resource belongs to another origin, so it does not
				// bind to the addressed resource (RFC 9728 §3.3) and must be
				// rejected instead of being used as the RFC 8707 resource.
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resource":              "https://api.example.com/mcp",
					"authorization_servers": []string{server.URL},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		handler := NewOAuthHandler(OAuthConfig{
			ClientID:    "test-client",
			RedirectURI: server.URL + "/callback",
			TokenStore:  NewMemoryTokenStore(),
			PKCEEnabled: true,
		})
		handler.SetBaseURL(server.URL)

		_, err := handler.GetServerMetadata(t.Context())
		require.Error(t, err, "a well-known PRM resource that does not bind to the base URL must be rejected")
		assert.Contains(t, err.Error(), "does not match base URL")
		assert.Empty(t, handler.resourceURL, "the rejected resource must not be captured as the RFC 8707 resource")
	})

	t.Run("resource parameter falls back to baseURL when not in metadata", func(t *testing.T) {
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/.well-known/oauth-protected-resource":
				// Return metadata WITHOUT resource field - should fall back to baseURL
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"authorization_servers": []string{server.URL},
				})
			case "/.well-known/oauth-authorization-server":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issuer":                 server.URL,
					"authorization_endpoint": server.URL + "/authorize",
					"token_endpoint":         server.URL + "/token",
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		config := OAuthConfig{
			ClientID:    "test-client",
			RedirectURI: server.URL + "/callback",
			TokenStore:  NewMemoryTokenStore(),
		}

		handler := NewOAuthHandler(config)
		handler.SetBaseURL(server.URL)

		// Trigger metadata discovery
		_, err := handler.GetServerMetadata(t.Context())
		require.NoError(t, err)

		// Per RFC 8707 Section 2: "The client SHOULD use the base URI of the API
		// as the resource parameter value unless specific knowledge of the resource
		// dictates otherwise."
		assert.Equal(t, server.URL, handler.resourceURL, "resourceURL should fall back to baseURL")
	})

	t.Run("resource parameter included in authorization URL", func(t *testing.T) {
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/.well-known/oauth-protected-resource/mcp":
				// The resource declares the server's origin, which binds to the
				// base URL mounted at /mcp.
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resource":              server.URL,
					"authorization_servers": []string{server.URL},
				})
			case "/.well-known/oauth-authorization-server":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issuer":                 server.URL,
					"authorization_endpoint": server.URL + "/authorize",
					"token_endpoint":         server.URL + "/token",
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		config := OAuthConfig{
			ClientID:    "test-client",
			RedirectURI: server.URL + "/callback",
			TokenStore:  NewMemoryTokenStore(),
			PKCEEnabled: true,
		}

		handler := NewOAuthHandler(config)
		handler.SetBaseURL(server.URL + "/mcp")

		authURL, err := handler.GetAuthorizationURL(t.Context(), "test-state", "test-challenge")
		require.NoError(t, err)

		// Verify the resource captured from the metadata is in the URL
		assert.Contains(t, authURL, "resource="+url.QueryEscape(server.URL))
	})

	t.Run("resource parameter included in token exchange", func(t *testing.T) {
		var capturedResource string
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/.well-known/oauth-protected-resource/mcp":
				// The resource declares the server's origin, which binds to the
				// base URL mounted at /mcp.
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resource":              server.URL,
					"authorization_servers": []string{server.URL},
				})
			case "/.well-known/oauth-authorization-server":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issuer":                 server.URL,
					"authorization_endpoint": server.URL + "/authorize",
					"token_endpoint":         server.URL + "/token",
				})
			case "/token":
				_ = r.ParseForm()
				capturedResource = r.FormValue("resource")
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "test-access-token",
					"token_type":    "Bearer",
					"expires_in":    3600,
					"refresh_token": "test-refresh-token",
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		config := OAuthConfig{
			ClientID:    "test-client",
			RedirectURI: server.URL + "/callback",
			TokenStore:  NewMemoryTokenStore(),
			PKCEEnabled: true,
		}

		handler := NewOAuthHandler(config)
		handler.SetBaseURL(server.URL + "/mcp")
		handler.SetExpectedState("test-state")

		err := handler.ProcessAuthorizationResponse(t.Context(), "test-code", "test-state", "test-verifier")
		require.NoError(t, err)

		// Verify the resource captured from the metadata was sent in the
		// token request
		assert.Equal(t, server.URL, capturedResource)
	})

	t.Run("resource parameter included in refresh token request", func(t *testing.T) {
		var capturedResource string
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/.well-known/oauth-protected-resource/mcp":
				// The resource declares the server's origin, which binds to the
				// base URL mounted at /mcp.
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resource":              server.URL,
					"authorization_servers": []string{server.URL},
				})
			case "/.well-known/oauth-authorization-server":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issuer":                 server.URL,
					"authorization_endpoint": server.URL + "/authorize",
					"token_endpoint":         server.URL + "/token",
				})
			case "/token":
				_ = r.ParseForm()
				capturedResource = r.FormValue("resource")
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "new-access-token",
					"token_type":    "Bearer",
					"expires_in":    3600,
					"refresh_token": "new-refresh-token",
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		config := OAuthConfig{
			ClientID:          "test-client",
			CredentialsIssuer: server.URL,
			RedirectURI:       server.URL + "/callback",
			TokenStore:        NewMemoryTokenStore(),
		}

		handler := NewOAuthHandler(config)
		handler.SetBaseURL(server.URL + "/mcp")

		_, err := handler.RefreshToken(t.Context(), "old-refresh-token")
		require.NoError(t, err)

		// Verify the resource captured from the metadata was sent in the
		// refresh request
		assert.Equal(t, server.URL, capturedResource)
	})

	t.Run("baseURL used as resource when not in protected resource metadata", func(t *testing.T) {
		var capturedResource string
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/.well-known/oauth-protected-resource":
				// Return metadata WITHOUT resource field - per RFC 8707 Section 2,
				// client SHOULD use baseURL as resource parameter
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"authorization_servers": []string{server.URL},
				})
			case "/.well-known/oauth-authorization-server":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issuer":                 server.URL,
					"authorization_endpoint": server.URL + "/authorize",
					"token_endpoint":         server.URL + "/token",
				})
			case "/token":
				_ = r.ParseForm()
				capturedResource = r.FormValue("resource")
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "test-access-token",
					"token_type":    "Bearer",
					"expires_in":    3600,
					"refresh_token": "test-refresh-token",
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		config := OAuthConfig{
			ClientID:          "test-client",
			CredentialsIssuer: server.URL,
			RedirectURI:       server.URL + "/callback",
			TokenStore:        NewMemoryTokenStore(),
		}

		handler := NewOAuthHandler(config)
		handler.SetBaseURL(server.URL)

		_, err := handler.RefreshToken(t.Context(), "test-refresh-token")
		require.NoError(t, err)

		// Per RFC 8707 Section 2: resource SHOULD be sent, falling back to baseURL
		assert.Equal(t, server.URL, capturedResource, "resource should fall back to baseURL")
	})
}

// TestOAuthHandler_GetServerMetadata_AuthServerReturnsHTML tests that when the
// authorization server's .well-known endpoint returns 200 with HTML (e.g. a login
// page) instead of JSON, the fallback chain is not poisoned and default endpoints
// are used successfully.
func TestOAuthHandler_GetServerMetadata_AuthServerReturnsHTML(t *testing.T) {
	// Create a separate "auth server" that returns HTML at its .well-known endpoints
	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Return 200 with HTML for all requests (simulating a login page)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html><body>Login Page</body></html>"))
	}))
	defer authServer.Close()

	// Create the MCP server that returns valid protected resource metadata
	// pointing to the auth server above
	var mcpServerURL string
	mcpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-protected-resource" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource":              mcpServerURL,
				"authorization_servers": []string{authServer.URL},
			})
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	mcpServerURL = mcpServer.URL
	defer mcpServer.Close()

	config := OAuthConfig{
		ClientID:    "test-client",
		RedirectURI: mcpServer.URL + "/callback",
		Scopes:      []string{"mcp.read"},
		TokenStore:  NewMemoryTokenStore(),
		PKCEEnabled: true,
	}

	handler := NewOAuthHandler(config)
	handler.SetBaseURL(mcpServer.URL)

	metadata, err := handler.GetServerMetadata(t.Context())
	require.NoError(t, err, "Should fall back to default endpoints when auth server returns HTML")

	// Verify default endpoints were derived from the auth server URL
	assert.Equal(t, authServer.URL+"/authorize", metadata.AuthorizationEndpoint)
	assert.Equal(t, authServer.URL+"/token", metadata.TokenEndpoint)
	assert.Equal(t, authServer.URL+"/register", metadata.RegistrationEndpoint)
}

func TestValidateAuthServerMetadataURLs(t *testing.T) {
	valid := &AuthServerMetadata{
		Issuer:                "https://issuer.example.com",
		AuthorizationEndpoint: "https://issuer.example.com/authorize",
		TokenEndpoint:         "https://issuer.example.com/token",
		RegistrationEndpoint:  "https://issuer.example.com/register",
		JwksURI:               "https://issuer.example.com/jwks",
		ServiceDocumentation:  "https://docs.example.com",
		OpPolicyURI:           "https://policy.example.com",
		OpTOSURI:              "https://tos.example.com",
		RevocationEndpoint:    "https://issuer.example.com/revoke",
		IntrospectionEndpoint: "https://issuer.example.com/introspect",
	}
	require.NoError(t, validateAuthServerMetadataURLs(valid))

	httpOK := *valid
	httpOK.Issuer = "http://issuer.example.com"
	require.NoError(t, validateAuthServerMetadataURLs(&httpOK))

	cases := []struct {
		name   string
		mutate func(*AuthServerMetadata)
	}{
		{"javascript scheme in op_policy_uri", func(m *AuthServerMetadata) { m.OpPolicyURI = "javascript:alert(1)" }},
		{"file scheme in revocation_endpoint", func(m *AuthServerMetadata) { m.RevocationEndpoint = "file:///etc/passwd" }},
		{"data scheme in service_documentation", func(m *AuthServerMetadata) { m.ServiceDocumentation = "data:text/html,<script>alert(1)</script>" }},
		{"ftp scheme in introspection_endpoint", func(m *AuthServerMetadata) { m.IntrospectionEndpoint = "ftp://evil.example.com" }},
		{"scheme missing host in token_endpoint", func(m *AuthServerMetadata) { m.TokenEndpoint = "https:///path" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := *valid
			tc.mutate(&m)
			assert.Error(t, validateAuthServerMetadataURLs(&m))
		})
	}
}

func TestOAuthHandler_GetServerMetadata_RejectsDangerousSchemes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/.well-known/oauth-protected-resource") {
			http.NotFound(w, r)
			return
		}
		if strings.Contains(r.URL.Path, "oauth-authorization-server") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"issuer": "` + "http://issuer.example.com" + `",
				"authorization_endpoint": "javascript:alert(1)",
				"token_endpoint": "https://issuer.example.com/token",
				"response_types_supported": ["code"]
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	handler := NewOAuthHandler(OAuthConfig{
		ClientID:    "test-client",
		RedirectURI: "http://localhost:8085/callback",
		Scopes:      []string{"mcp.read"},
	})
	handler.SetBaseURL(server.URL)

	metadata, err := handler.GetServerMetadata(t.Context())
	// The hostile endpoint should be rejected; we then fall back to default
	// endpoints derived from the base URL, so metadata should still be valid.
	require.NoError(t, err)
	require.NotNil(t, metadata)
	assert.NotEqual(t, "javascript:alert(1)", metadata.AuthorizationEndpoint)
	assert.Equal(t, server.URL+"/authorize", metadata.AuthorizationEndpoint)
}

// TestOAuthHandler_HandleUnauthorizedResponse exercises the RFC 9728 §5.1
// extract+validate pipeline: PRM URLs advertised via WWW-Authenticate must
// share scheme+host with the base URL, non-absolute URLs are refused, and
// multiple challenges on the same header value must all be considered so
// an attacker-controlled first entry does not mask a legitimate later one.
func TestOAuthHandler_HandleUnauthorizedResponse(t *testing.T) {
	const baseURL = "https://example.com/mcp"
	cases := []struct {
		name     string
		response *http.Response
		want     string
	}{
		{
			name:     "nil response is a no-op",
			response: nil,
			want:     "",
		},
		{
			name: "no WWW-Authenticate header leaves PRM unset",
			response: &http.Response{
				Header: http.Header{},
			},
			want: "",
		},
		{
			name: "bearer challenge without resource_metadata leaves PRM unset",
			response: &http.Response{
				Header: http.Header{
					"Www-Authenticate": []string{`Bearer realm="mcp"`},
				},
			},
			want: "",
		},
		{
			name: "same-origin resource_metadata stores the URL",
			response: &http.Response{
				Header: http.Header{
					"Www-Authenticate": []string{`Bearer resource_metadata="https://example.com/mcp/.well-known/oauth-protected-resource"`},
				},
			},
			want: "https://example.com/mcp/.well-known/oauth-protected-resource",
		},
		{
			name: "cross-host PRM URL is rejected",
			response: &http.Response{
				Header: http.Header{
					"Www-Authenticate": []string{`Bearer resource_metadata="https://attacker.example/evil-prm"`},
				},
			},
			want: "",
		},
		{
			name: "scheme-downgraded PRM URL is rejected",
			response: &http.Response{
				Header: http.Header{
					"Www-Authenticate": []string{`Bearer resource_metadata="http://example.com/prm"`},
				},
			},
			want: "",
		},
		{
			name: "relative PRM URL is rejected",
			response: &http.Response{
				Header: http.Header{
					"Www-Authenticate": []string{`Bearer resource_metadata="just-a-path"`},
				},
			},
			want: "",
		},
		{
			name: "schemeless host-only PRM URL is rejected",
			response: &http.Response{
				Header: http.Header{
					"Www-Authenticate": []string{`Bearer resource_metadata="example.com/mcp"`},
				},
			},
			want: "",
		},
		{
			name: "multiple headers: skips cross-origin and takes the valid one",
			response: &http.Response{
				Header: http.Header{
					"Www-Authenticate": []string{
						`Bearer resource_metadata="https://attacker.example/evil"`,
						`Bearer resource_metadata="https://example.com/mcp/prm"`,
					},
				},
			},
			want: "https://example.com/mcp/prm",
		},
		{
			name: "single header with two resource_metadata params: bad first, good second",
			response: &http.Response{
				Header: http.Header{
					"Www-Authenticate": []string{
						`Bearer resource_metadata="https://attacker.example/evil", Bearer resource_metadata="https://example.com/mcp/prm"`,
					},
				},
			},
			want: "https://example.com/mcp/prm",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler := NewOAuthHandler(OAuthConfig{
				ClientID:    "test-client",
				RedirectURI: "http://localhost/callback",
			})
			handler.SetBaseURL(baseURL)
			handler.HandleUnauthorizedResponse(tc.response)
			assert.Equal(t, tc.want, handler.config.ProtectedResourceMetadataURL)
		})
	}
}

// TestOAuthHandler_HandleUnauthorizedResponse_NoBaseURL verifies that origin
// validation refuses an advertised PRM URL when no base URL has been configured
// — there is nothing to validate against.
func TestOAuthHandler_HandleUnauthorizedResponse_NoBaseURL(t *testing.T) {
	handler := NewOAuthHandler(OAuthConfig{
		ClientID:    "test-client",
		RedirectURI: "http://localhost/callback",
	})
	handler.HandleUnauthorizedResponse(&http.Response{
		Header: http.Header{
			"Www-Authenticate": []string{`Bearer resource_metadata="https://example.com/prm"`},
		},
	})
	assert.Equal(t, "", handler.config.ProtectedResourceMetadataURL)
}

// TestOAuthHandler_HandleUnauthorizedResponse_RelativeBaseURL verifies that
// origin validation rejects advertised PRM URLs when the configured base URL
// itself is a relative reference. Without the explicit check on base URL,
// two empty scheme/host strings would compare equal and bypass validation.
func TestOAuthHandler_HandleUnauthorizedResponse_RelativeBaseURL(t *testing.T) {
	handler := NewOAuthHandler(OAuthConfig{
		ClientID:    "test-client",
		RedirectURI: "http://localhost/callback",
	})
	handler.SetBaseURL("just-a-path") // misconfigured — not an absolute URL
	handler.HandleUnauthorizedResponse(&http.Response{
		Header: http.Header{
			"Www-Authenticate": []string{`Bearer resource_metadata="also-just-a-path"`},
		},
	})
	assert.Equal(t, "", handler.config.ProtectedResourceMetadataURL)
}

// TestOAuthHandler_GetServerMetadata_RejectsMismatchedResourceFromAdvertisedPRM
// verifies RFC 9728 §3.3/§7.3: an advertised PRM whose `resource` identifier
// does not match the base URL MUST NOT be used.
func TestOAuthHandler_GetServerMetadata_RejectsMismatchedResourceFromAdvertisedPRM(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/advertised-prm" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(OAuthProtectedResource{
				Resource:             "https://impersonated.example/mcp",
				AuthorizationServers: []string{"https://attacker.example/oauth"},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	handler := NewOAuthHandler(OAuthConfig{
		ClientID:    "test-client",
		RedirectURI: "http://localhost/callback",
		TokenStore:  NewMemoryTokenStore(),
	})
	handler.SetBaseURL(server.URL)
	handler.SetProtectedResourceMetadataURL(server.URL + "/advertised-prm")

	_, err := handler.GetServerMetadata(t.Context())
	require.Error(t, err, "mismatched resource identifier must be rejected")
	assert.Contains(t, err.Error(), "does not match base URL")
}

// TestOAuthHandler_GetServerMetadata_RejectsEmptyResourceFromAdvertisedPRM
// verifies RFC 9728 compliance: because an advertised PRM URL may not share
// an origin with the protected resource, the response MUST declare its
// `resource` identifier explicitly. Omitting it leaves no way to bind the
// metadata to the resource the client addressed.
func TestOAuthHandler_GetServerMetadata_RejectsEmptyResourceFromAdvertisedPRM(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/advertised-prm" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(OAuthProtectedResource{
				// Resource deliberately omitted
				AuthorizationServers: []string{"https://attacker.example/oauth"},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	handler := NewOAuthHandler(OAuthConfig{
		ClientID:    "test-client",
		RedirectURI: "http://localhost/callback",
		TokenStore:  NewMemoryTokenStore(),
	})
	handler.SetBaseURL(server.URL)
	handler.SetProtectedResourceMetadataURL(server.URL + "/advertised-prm")

	_, err := handler.GetServerMetadata(t.Context())
	require.Error(t, err, "advertised PRM response without a resource field must be rejected")
	assert.Contains(t, err.Error(), "omits required resource field")
}

// TestOAuthHandler_GetServerMetadata_AcceptsMatchingResourceFromAdvertisedPRM
// verifies that an advertised PRM response whose `resource` matches the base
// URL is accepted and drives downstream discovery normally.
func TestOAuthHandler_GetServerMetadata_AcceptsMatchingResourceFromAdvertisedPRM(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/advertised-prm":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(OAuthProtectedResource{
				Resource:             server.URL + "/",
				AuthorizationServers: []string{server.URL},
			})
		case "/.well-known/oauth-authorization-server":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(AuthServerMetadata{
				Issuer:                server.URL,
				AuthorizationEndpoint: server.URL + "/authorize",
				TokenEndpoint:         server.URL + "/token",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	handler := NewOAuthHandler(OAuthConfig{
		ClientID:    "test-client",
		RedirectURI: "http://localhost/callback",
		TokenStore:  NewMemoryTokenStore(),
	})
	handler.SetBaseURL(server.URL)
	handler.SetProtectedResourceMetadataURL(server.URL + "/advertised-prm")

	metadata, err := handler.GetServerMetadata(t.Context())
	require.NoError(t, err)
	assert.Equal(t, server.URL+"/token", metadata.TokenEndpoint)
}

// TestResourceIdentifiersEqual covers the RFC 9728 §3.3 equality helper:
// case-insensitive scheme/host, trailing-slash tolerance on path, strict
// matching of query/fragment/userinfo.
func TestResourceIdentifiersEqual(t *testing.T) {
	cases := []struct {
		name string
		a, b string
		want bool
	}{
		{"identical", "https://example.com/mcp", "https://example.com/mcp", true},
		{"trailing slash on a", "https://example.com/mcp/", "https://example.com/mcp", true},
		{"trailing slash on b", "https://example.com/mcp", "https://example.com/mcp/", true},
		{"case-insensitive scheme", "HTTPS://example.com/mcp", "https://example.com/mcp", true},
		{"case-insensitive host", "https://EXAMPLE.com/mcp", "https://example.com/mcp", true},
		{"case-sensitive path", "https://example.com/MCP", "https://example.com/mcp", false},
		{"different host", "https://a.example.com/mcp", "https://b.example.com/mcp", false},
		{"different scheme", "http://example.com/mcp", "https://example.com/mcp", false},
		{"query differs", "https://example.com/mcp?x=1", "https://example.com/mcp", false},
		{"fragment differs", "https://example.com/mcp#a", "https://example.com/mcp", false},
		{"userinfo differs", "https://u@example.com/mcp", "https://example.com/mcp", false},
		{"encoded vs decoded path slash", "https://example.com/a%2Fb", "https://example.com/a/b", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, resourceIdentifiersEqual(tc.a, tc.b))
		})
	}
}

// TestExtractResourceMetadataURLs covers the plural extractor: a single
// WWW-Authenticate header value can carry multiple Bearer challenges each
// with its own resource_metadata parameter; all must be returned.
func TestExtractResourceMetadataURLs(t *testing.T) {
	cases := []struct {
		name   string
		header string
		want   []string
	}{
		{"empty header", "", nil},
		{"no resource_metadata", `Bearer realm="mcp"`, nil},
		{"single quoted value", `Bearer resource_metadata="https://example.com/prm"`, []string{"https://example.com/prm"}},
		{"case-insensitive name", `Bearer Resource_Metadata="https://example.com/prm"`, []string{"https://example.com/prm"}},
		{
			"two challenges, both carrying resource_metadata",
			`Bearer resource_metadata="https://a.example/prm", Bearer resource_metadata="https://b.example/prm"`,
			[]string{"https://a.example/prm", "https://b.example/prm"},
		},
		{
			"malformed quoted value is skipped",
			`Bearer resource_metadata="https://truncated`,
			nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractResourceMetadataURLs(tc.header)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestOAuthHandler_ProcessAuthorizationResponse_201Created verifies that token
// exchange succeeds when the authorization server responds with HTTP 201
// Created instead of 200 OK. Some authorization servers (e.g. Supabase MCP)
// return 201 Created for successful token responses, which is allowed by RFC
// 7231 / RFC 9110 but stricter implementations would reject it. See issue
// #835.
func TestOAuthHandler_ProcessAuthorizationResponse_201Created(t *testing.T) {
	tokenStore := NewMemoryTokenStore()

	var serverURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 serverURL,
				"authorization_endpoint": serverURL + "/authorize",
				"token_endpoint":         serverURL + "/token",
			})
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated) // 201 Created instead of 200 OK
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "test-access-token",
				"refresh_token": "test-refresh-token",
				"expires_in":    86400,
				"token_type":    "Bearer",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	serverURL = server.URL
	defer server.Close()

	config := OAuthConfig{
		ClientID:              "test-client",
		ClientSecret:          "test-secret",
		RedirectURI:           server.URL + "/callback",
		TokenStore:            tokenStore,
		AuthServerMetadataURL: server.URL + "/.well-known/oauth-authorization-server",
		PKCEEnabled:           true,
	}

	handler := NewOAuthHandler(config)
	ctx := t.Context()

	const state = "test-state"
	handler.SetExpectedState(state)

	err := handler.ProcessAuthorizationResponse(ctx, "test-code", state, "test-verifier")
	require.NoError(t, err, "token exchange should succeed for HTTP 201 Created")

	saved, getErr := tokenStore.GetToken(ctx)
	require.NoError(t, getErr, "token should be persisted")
	assert.Equal(t, "test-access-token", saved.AccessToken)
	assert.Equal(t, "test-refresh-token", saved.RefreshToken)
}

// TestOAuthHandler_RefreshToken_201Created verifies that the refresh token
// exchange accepts HTTP 201 Created responses. See issue #835.
func TestOAuthHandler_RefreshToken_201Created(t *testing.T) {
	tokenStore := NewMemoryTokenStore()

	var serverURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 serverURL,
				"authorization_endpoint": serverURL + "/authorize",
				"token_endpoint":         serverURL + "/token",
			})
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated) // 201 Created instead of 200 OK
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "refreshed-access-token",
				"refresh_token": "refreshed-refresh-token",
				"expires_in":    3600,
				"token_type":    "Bearer",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	serverURL = server.URL
	defer server.Close()

	config := OAuthConfig{
		ClientID:              "test-client",
		ClientSecret:          "test-secret",
		RedirectURI:           "http://localhost/callback",
		TokenStore:            tokenStore,
		CredentialsIssuer:     server.URL,
		AuthServerMetadataURL: server.URL + "/.well-known/oauth-authorization-server",
	}

	handler := NewOAuthHandler(config)

	token, err := handler.RefreshToken(t.Context(), "old-refresh-token")
	require.NoError(t, err, "refresh token exchange should succeed for HTTP 201 Created")
	assert.Equal(t, "refreshed-access-token", token.AccessToken)
	assert.Equal(t, "refreshed-refresh-token", token.RefreshToken)
}

// TestOAuthHandler_GetServerMetadata_DoesNotHoldLockAcrossHTTP is a
// regression test for #871. It verifies that an in-flight
// getServerMetadata call does not hold metadataMu while waiting on HTTP
// I/O, so concurrent callers of other metadataMu-guarded methods (here
// SetProtectedResourceMetadataURL) are not blocked on network round
// trips.
func TestOAuthHandler_GetServerMetadata_DoesNotHoldLockAcrossHTTP(t *testing.T) {
	t.Parallel()

	// The metadata server blocks until released, simulating a slow
	// upstream so we can observe whether the second call can acquire
	// metadataMu while the first call is mid-fetch.
	release := make(chan struct{})
	hit := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case hit <- struct{}{}:
		default:
		}
		<-release
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)

	handler := NewOAuthHandler(OAuthConfig{
		ClientID:    "test-client",
		RedirectURI: "http://localhost/callback",
		Scopes:      []string{"read"},
		HTTPClient:  &http.Client{Timeout: 5 * time.Second},
	})
	handler.SetBaseURL(server.URL)

	metadataDone := make(chan struct{})
	go func() {
		defer close(metadataDone)
		// We don't care about the result; we only need the call to be
		// in flight long enough for the assertion below.
		_, _ = handler.GetServerMetadata(t.Context())
	}()

	// Wait until the metadata fetch has actually entered the slow HTTP
	// handler so we know getServerMetadata is mid-request.
	select {
	case <-hit:
	case <-time.After(2 * time.Second):
		close(release)
		<-metadataDone
		t.Fatal("metadata server never received a request")
	}

	// SetProtectedResourceMetadataURL takes metadataMu. Before #871 it
	// would block here waiting for the in-flight HTTP call inside
	// metadataOnce.Do to complete; after the fix it must return
	// promptly.
	setDone := make(chan struct{})
	go func() {
		defer close(setDone)
		handler.SetProtectedResourceMetadataURL(server.URL + "/.well-known/oauth-protected-resource")
	}()

	select {
	case <-setDone:
		// success: lock was not held across the HTTP call
	case <-time.After(500 * time.Millisecond):
		close(release)
		<-metadataDone
		<-setDone
		t.Fatal("SetProtectedResourceMetadataURL was blocked on metadataMu while getServerMetadata held it across an HTTP request (regression of #871)")
	}

	// Release the HTTP request so the test cleans up promptly.
	close(release)
	<-metadataDone
}

// TestOAuthHandler_MetadataDiscovery_SendsLatestProtocolVersion verifies that
// the OAuth metadata discovery code paths advertise mcp.LATEST_PROTOCOL_VERSION
// in the MCP-Protocol-Version request header. Regression test for #868, where
// the header was hardcoded to "2025-03-26".
func TestOAuthHandler_MetadataDiscovery_SendsLatestProtocolVersion(t *testing.T) {
	t.Run("ProtectedResourceDiscovery", func(t *testing.T) {
		var (
			mu         sync.Mutex
			seenByPath = map[string]string{}
			serverURL  string
		)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seenByPath[r.URL.Path] = r.Header.Get("MCP-Protocol-Version")
			mu.Unlock()

			switch r.URL.Path {
			case "/.well-known/oauth-protected-resource":
				metadata := map[string]any{
					"resource":              serverURL,
					"authorization_servers": []string{serverURL},
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(metadata)

			case "/.well-known/oauth-authorization-server":
				metadata := AuthServerMetadata{
					Issuer:                serverURL,
					AuthorizationEndpoint: serverURL + "/authorize",
					TokenEndpoint:         serverURL + "/token",
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(metadata)

			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()
		serverURL = server.URL

		handler := NewOAuthHandler(OAuthConfig{
			ClientID:    "test-client",
			RedirectURI: server.URL + "/callback",
			TokenStore:  NewMemoryTokenStore(),
			PKCEEnabled: true,
		})
		handler.SetBaseURL(server.URL)

		_, err := handler.GetServerMetadata(t.Context())
		require.NoError(t, err)

		mu.Lock()
		defer mu.Unlock()
		got, ok := seenByPath["/.well-known/oauth-protected-resource"]
		require.True(t, ok, "expected protected-resource discovery request")
		assert.Equal(t, mcp.LATEST_PROTOCOL_VERSION, got,
			"protected-resource discovery should advertise the latest protocol version")
		assert.NotEqual(t, "2025-03-26", got,
			"protected-resource discovery must not hardcode the legacy protocol version")
	})

	t.Run("AuthServerMetadataDiscovery", func(t *testing.T) {
		var (
			mu             sync.Mutex
			authServerVer  string
			authServerSeen bool
			serverURL      string
		)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/.well-known/oauth-authorization-server":
				mu.Lock()
				authServerSeen = true
				authServerVer = r.Header.Get("MCP-Protocol-Version")
				mu.Unlock()
				metadata := AuthServerMetadata{
					Issuer:                serverURL,
					AuthorizationEndpoint: serverURL + "/authorize",
					TokenEndpoint:         serverURL + "/token",
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(metadata)

			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()
		serverURL = server.URL

		handler := NewOAuthHandler(OAuthConfig{
			ClientID:              "test-client",
			RedirectURI:           server.URL + "/callback",
			TokenStore:            NewMemoryTokenStore(),
			AuthServerMetadataURL: server.URL + "/.well-known/oauth-authorization-server",
			PKCEEnabled:           true,
		})

		_, err := handler.GetServerMetadata(t.Context())
		require.NoError(t, err)

		mu.Lock()
		defer mu.Unlock()
		require.True(t, authServerSeen, "expected oauth-authorization-server discovery request")
		assert.Equal(t, mcp.LATEST_PROTOCOL_VERSION, authServerVer,
			"oauth-authorization-server discovery should advertise the latest protocol version")
		assert.NotEqual(t, "2025-03-26", authServerVer,
			"oauth-authorization-server discovery must not hardcode the legacy protocol version")
	})
}

// TestOAuthHandler_GetServerMetadata_RootProtectedResourceMetadata covers the
// second well-known URI the MCP authorization spec has clients try: the root,
// after the one at the path of the MCP endpoint.
func TestOAuthHandler_GetServerMetadata_RootProtectedResourceMetadata(t *testing.T) {
	const (
		pathPRM = "/.well-known/oauth-protected-resource/mcp"
		rootPRM = "/.well-known/oauth-protected-resource"
		hostAS  = "/.well-known/oauth-authorization-server/mcp"
	)

	authServer := httptest.NewServer(nil)
	defer authServer.Close()
	authServer.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/oauth-authorization-server" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(AuthServerMetadata{
			Issuer:                authServer.URL,
			AuthorizationEndpoint: authServer.URL + "/as-authorize",
			TokenEndpoint:         authServer.URL + "/as-token",
		})
	})

	resourceJSON := func(resource string, authServers ...string) string {
		b, err := json.Marshal(OAuthProtectedResource{Resource: resource, AuthorizationServers: authServers})
		require.NoError(t, err)
		return string(b)
	}

	tests := []struct {
		name string
		// docs returns the body served at each path; other paths answer 404.
		docs         func(origin string) map[string]string
		wantEndpoint func(origin string) string
		wantResource func(origin string) string
		wantRoot     bool
	}{
		{
			name: "document only at the root is used",
			docs: func(origin string) map[string]string {
				return map[string]string{rootPRM: resourceJSON(origin, authServer.URL)}
			},
			wantEndpoint: func(string) string { return authServer.URL + "/as-authorize" },
			wantResource: func(origin string) string { return origin },
			wantRoot:     true,
		},
		{
			name: "document at the endpoint path wins and the root is not requested",
			docs: func(origin string) map[string]string {
				return map[string]string{
					pathPRM: resourceJSON(origin+"/mcp", authServer.URL),
					rootPRM: resourceJSON(origin, "https://unused.example.com"),
				}
			},
			wantEndpoint: func(string) string { return authServer.URL + "/as-authorize" },
			wantResource: func(origin string) string { return origin + "/mcp" },
		},
		{
			name: "empty JSON at the endpoint path does not hide the document at the root",
			docs: func(origin string) map[string]string {
				return map[string]string{pathPRM: `{}`, rootPRM: resourceJSON(origin, authServer.URL)}
			},
			wantEndpoint: func(string) string { return authServer.URL + "/as-authorize" },
			wantResource: func(origin string) string { return origin },
			wantRoot:     true,
		},
		{
			name: "root document of another resource is not used",
			docs: func(origin string) map[string]string {
				return map[string]string{rootPRM: resourceJSON(origin+"/other", authServer.URL)}
			},
			wantEndpoint: func(origin string) string { return origin + "/authorize" },
			wantRoot:     true,
		},
		{
			name: "root document without authorization servers leaves the host's own metadata in use",
			docs: func(origin string) map[string]string {
				return map[string]string{
					rootPRM: resourceJSON(origin),
					hostAS:  `{"issuer":"` + origin + `/mcp","authorization_endpoint":"` + origin + `/host-authorize","token_endpoint":"` + origin + `/host-token"}`,
				}
			},
			wantEndpoint: func(origin string) string { return origin + "/host-authorize" },
			wantRoot:     true,
		},
		{
			name: "root document without a resource leaves the host's own metadata in use",
			docs: func(origin string) map[string]string {
				return map[string]string{
					rootPRM: resourceJSON("", authServer.URL),
					hostAS:  `{"issuer":"` + origin + `/mcp","authorization_endpoint":"` + origin + `/host-authorize","token_endpoint":"` + origin + `/host-token"}`,
				}
			},
			wantEndpoint: func(origin string) string { return origin + "/host-authorize" },
			wantRoot:     true,
		},
		{
			name: "root document with an empty authorization server is ignored",
			docs: func(origin string) map[string]string {
				return map[string]string{rootPRM: resourceJSON(origin, "")}
			},
			wantEndpoint: func(origin string) string { return origin + "/authorize" },
			wantRoot:     true,
		},
		{
			name: "root document with a relative authorization server is ignored",
			docs: func(origin string) map[string]string {
				return map[string]string{rootPRM: resourceJSON(origin, "/login")}
			},
			wantEndpoint: func(origin string) string { return origin + "/authorize" },
			wantRoot:     true,
		},
		{
			name: "root answering with something other than JSON is ignored",
			docs: func(string) map[string]string {
				return map[string]string{rootPRM: "<!doctype html><title>app</title>"}
			},
			wantEndpoint: func(origin string) string { return origin + "/authorize" },
			wantRoot:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				mu        sync.Mutex
				requested []string
				docs      map[string]string
			)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				requested = append(requested, r.URL.Path)
				body, ok := docs[r.URL.Path]
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()
			mu.Lock()
			docs = tt.docs(server.URL)
			mu.Unlock()

			handler := NewOAuthHandler(OAuthConfig{
				ClientID:    "test-client",
				RedirectURI: server.URL + "/callback",
				TokenStore:  NewMemoryTokenStore(),
				PKCEEnabled: true,
			})
			handler.SetBaseURL(server.URL + "/mcp")

			metadata, err := handler.GetServerMetadata(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tt.wantEndpoint(server.URL), metadata.AuthorizationEndpoint)
			if tt.wantResource != nil {
				assert.Equal(t, tt.wantResource(server.URL), handler.resourceURL)
			}

			mu.Lock()
			defer mu.Unlock()
			require.NotEmpty(t, requested)
			assert.Equal(t, pathPRM, requested[0], "the endpoint path must be tried first")
			if tt.wantRoot {
				require.Greater(t, len(requested), 1)
				assert.Equal(t, rootPRM, requested[1], "the root must be tried second")
			} else {
				assert.NotContains(t, requested, rootPRM)
			}
		})
	}
}

// TestOAuthHandler_GetServerMetadata_CanceledDiscoveryIsRetried verifies that
// a caller giving up at any request of the discovery does not leave default
// endpoints behind for the next caller.
func TestOAuthHandler_GetServerMetadata_CanceledDiscoveryIsRetried(t *testing.T) {
	const (
		rootPRM = "/.well-known/oauth-protected-resource"
		hostAS  = "/.well-known/oauth-authorization-server/mcp"
		rootAS  = "/.well-known/oauth-authorization-server"
	)

	tests := []struct {
		name         string
		cancelAt     string
		rootDocument bool
		noHostPath   bool
		wantEndpoint string
	}{
		{name: "root lookup", cancelAt: rootPRM, wantEndpoint: "/host-authorize"},
		{name: "host's own authorization server metadata", cancelAt: hostAS, wantEndpoint: "/host-authorize"},
		{name: "host's own authorization server metadata at the root", cancelAt: rootAS, noHostPath: true, wantEndpoint: "/as-authorize"},
		{name: "metadata of the authorization server the root names", cancelAt: rootAS, rootDocument: true, wantEndpoint: "/as-authorize"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			server := httptest.NewServer(nil)
			defer server.Close()
			metadataFor := func(issuer, endpoint string) AuthServerMetadata {
				return AuthServerMetadata{
					Issuer:                issuer,
					AuthorizationEndpoint: server.URL + endpoint,
					TokenEndpoint:         server.URL + "/token",
				}
			}
			server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == tt.cancelAt && ctx.Err() == nil {
					cancel()
					<-r.Context().Done()
					return
				}
				switch {
				case r.URL.Path == rootPRM && tt.rootDocument:
					_ = json.NewEncoder(w).Encode(OAuthProtectedResource{
						Resource:             server.URL,
						AuthorizationServers: []string{server.URL},
					})
				case r.URL.Path == hostAS && !tt.noHostPath:
					_ = json.NewEncoder(w).Encode(metadataFor(server.URL+"/mcp", "/host-authorize"))
				case r.URL.Path == rootAS:
					_ = json.NewEncoder(w).Encode(metadataFor(server.URL, "/as-authorize"))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})

			handler := NewOAuthHandler(OAuthConfig{
				ClientID:    "test-client",
				RedirectURI: server.URL + "/callback",
				TokenStore:  NewMemoryTokenStore(),
				PKCEEnabled: true,
			})
			handler.SetBaseURL(server.URL + "/mcp")

			_, err := handler.GetServerMetadata(ctx)
			require.ErrorIs(t, err, context.Canceled)

			metadata, err := handler.GetServerMetadata(t.Context())
			require.NoError(t, err)
			assert.Equal(t, server.URL+tt.wantEndpoint, metadata.AuthorizationEndpoint)
		})
	}
}

type metadataRoundTripFunc func(*http.Request) (*http.Response, error)

func (f metadataRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func jsonMetadataResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestOAuthHandler_GetServerMetadata_WaiterRespectsOwnContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var hits atomic.Int32
		release := make(chan struct{})
		handler := NewOAuthHandler(OAuthConfig{
			AuthServerMetadataURL: "https://auth.example.test/.well-known/oauth-authorization-server",
			HTTPClient: &http.Client{
				Transport: metadataRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					hits.Add(1)
					select {
					case <-release:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
					return jsonMetadataResponse(`{"issuer":"https://auth.example.test","authorization_endpoint":"https://auth.example.test/authorize","token_endpoint":"https://auth.example.test/token"}`), nil
				}),
			},
		})

		type result struct {
			md  *AuthServerMetadata
			err error
		}
		caller1 := make(chan result, 1)
		go func() {
			md, err := handler.GetServerMetadata(t.Context())
			caller1 <- result{md: md, err: err}
		}()
		synctest.Wait()
		require.Equal(t, int32(1), hits.Load())

		ctx2, cancel2 := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel2()
		caller2 := make(chan error, 1)
		go func() {
			_, err := handler.GetServerMetadata(ctx2)
			caller2 <- err
		}()
		synctest.Wait()

		// Caller 2's 50ms deadline must unblock it promptly without waiting for release.
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		require.ErrorIs(t, <-caller2, context.DeadlineExceeded)

		close(release)
		res1 := <-caller1
		require.NoError(t, res1.err)
		require.NotNil(t, res1.md)
		assert.Equal(t, "https://auth.example.test", res1.md.Issuer)
		assert.Equal(t, int32(1), hits.Load())

		// Subsequent call hits the cache without issuing another HTTP request.
		cached, err := handler.GetServerMetadata(t.Context())
		require.NoError(t, err)
		assert.Equal(t, res1.md, cached)
		assert.Equal(t, int32(1), hits.Load())
	})
}

func TestOAuthHandler_GetServerMetadata_FirstCallerCancelDoesNotPoisonPeer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var hits atomic.Int32
		release := make(chan struct{})
		handler := NewOAuthHandler(OAuthConfig{
			AuthServerMetadataURL: "https://auth.example.test/.well-known/oauth-authorization-server",
			HTTPClient: &http.Client{
				Transport: metadataRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					hits.Add(1)
					select {
					case <-release:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
					return jsonMetadataResponse(`{"issuer":"https://auth.example.test","authorization_endpoint":"https://auth.example.test/authorize","token_endpoint":"https://auth.example.test/token"}`), nil
				}),
			},
		})

		ctx1, cancel1 := context.WithCancel(t.Context())
		defer cancel1()
		caller1 := make(chan error, 1)
		go func() {
			_, err := handler.GetServerMetadata(ctx1)
			caller1 <- err
		}()
		synctest.Wait()

		type result struct {
			md  *AuthServerMetadata
			err error
		}
		caller2 := make(chan result, 1)
		go func() {
			md, err := handler.GetServerMetadata(t.Context())
			caller2 <- result{md: md, err: err}
		}()
		synctest.Wait()

		// Cancelling caller 1 must not abort the shared fetch while caller 2 is waiting.
		cancel1()
		require.ErrorIs(t, <-caller1, context.Canceled)

		close(release)
		res2 := <-caller2
		require.NoError(t, res2.err)
		require.NotNil(t, res2.md)
		assert.Equal(t, "https://auth.example.test", res2.md.Issuer)
		assert.Equal(t, int32(1), hits.Load())

		cached, err := handler.GetServerMetadata(t.Context())
		require.NoError(t, err)
		assert.Equal(t, res2.md, cached)
		assert.Equal(t, int32(1), hits.Load())
	})
}

func TestOAuthHandler_GetServerMetadata_LastCallerCancelAbortsAndLateResultIgnored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var hits atomic.Int32
		releaseStale := make(chan struct{})
		handler := NewOAuthHandler(OAuthConfig{
			AuthServerMetadataURL: "https://auth.example.test/.well-known/oauth-authorization-server",
			HTTPClient: &http.Client{
				Transport: metadataRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					if hits.Add(1) == 1 {
						<-r.Context().Done()
						<-releaseStale
						return jsonMetadataResponse(`{"issuer":"https://stale.example.test"}`), nil
					}
					return jsonMetadataResponse(`{"issuer":"https://fresh.example.test"}`), nil
				}),
			},
		})

		ctx1, cancel1 := context.WithCancel(t.Context())
		defer cancel1()
		caller1 := make(chan error, 1)
		go func() {
			_, err := handler.GetServerMetadata(ctx1)
			caller1 <- err
		}()
		synctest.Wait()

		cancel1()
		require.ErrorIs(t, <-caller1, context.Canceled)

		md, err := handler.GetServerMetadata(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "https://fresh.example.test", md.Issuer)

		close(releaseStale)
		synctest.Wait()

		cached, err := handler.GetServerMetadata(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "https://fresh.example.test", cached.Issuer)
		assert.Equal(t, int32(2), hits.Load())
	})
}

func TestOAuthHandler_GetServerMetadata_MultiHopRespectsPerRequestTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		handler := NewOAuthHandler(OAuthConfig{
			HTTPClient: &http.Client{
				Timeout: 30 * time.Second,
				Transport: metadataRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					select {
					case <-r.Context().Done():
						return nil, r.Context().Err()
					case <-time.After(16 * time.Second):
					}
					if strings.Contains(r.URL.Path, "oauth-protected-resource") {
						return jsonMetadataResponse(`{"resource":"https://auth.example.test","authorization_servers":["https://auth.example.test"]}`), nil
					}
					return jsonMetadataResponse(`{"issuer":"https://auth.example.test","authorization_endpoint":"https://auth.example.test/authorize","token_endpoint":"https://auth.example.test/token"}`), nil
				}),
			},
		})
		handler.SetBaseURL("https://auth.example.test")

		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		md, err := handler.GetServerMetadata(ctx)
		require.NoError(t, err)
		require.NotNil(t, md)
		assert.Equal(t, "https://auth.example.test", md.Issuer)
	})
}

func TestOAuthHandler_GetServerMetadata_TransportPanicAndGoexit(t *testing.T) {
	t.Run("transport panic propagates to caller and leaves handler usable", func(t *testing.T) {
		var calls atomic.Int32
		handler := NewOAuthHandler(OAuthConfig{
			AuthServerMetadataURL: "https://auth.example.test/.well-known/oauth-authorization-server",
			HTTPClient: &http.Client{
				Transport: metadataRoundTripFunc(func(*http.Request) (*http.Response, error) {
					if calls.Add(1) == 1 {
						panic("transport boom")
					}
					return jsonMetadataResponse(`{"issuer":"https://auth.example.test"}`), nil
				}),
			},
		})

		assert.PanicsWithValue(t, "transport boom", func() {
			_, _ = handler.GetServerMetadata(t.Context())
		})

		md, err := handler.GetServerMetadata(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "https://auth.example.test", md.Issuer)
	})

	t.Run("transport Goexit unblocks waiters without hanging", func(t *testing.T) {
		var calls atomic.Int32
		handler := NewOAuthHandler(OAuthConfig{
			AuthServerMetadataURL: "https://auth.example.test/.well-known/oauth-authorization-server",
			HTTPClient: &http.Client{
				Transport: metadataRoundTripFunc(func(*http.Request) (*http.Response, error) {
					if calls.Add(1) == 1 {
						runtime.Goexit()
					}
					return jsonMetadataResponse(`{"issuer":"https://auth.example.test"}`), nil
				}),
			},
		})

		_, err := handler.GetServerMetadata(t.Context())
		require.Error(t, err)

		md, err := handler.GetServerMetadata(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "https://auth.example.test", md.Issuer)
	})
}

func TestOAuthHandler_GetServerMetadata_ResetInvalidatesInFlightWithoutLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var hits atomic.Int32
		handler := NewOAuthHandler(OAuthConfig{
			HTTPClient: &http.Client{
				Transport: metadataRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					hits.Add(1)
					if r.URL.Path == "/new-prm" {
						return jsonMetadataResponse(`{"resource":"https://auth.example.test","authorization_servers":["https://auth.example.test"]}`), nil
					}
					if r.URL.Path == "/.well-known/oauth-authorization-server" {
						return jsonMetadataResponse(`{"issuer":"https://auth.example.test"}`), nil
					}
					<-r.Context().Done()
					return nil, r.Context().Err()
				}),
			},
		})
		handler.SetBaseURL("https://auth.example.test")

		done := make(chan error, 1)
		go func() {
			_, err := handler.GetServerMetadata(t.Context())
			done <- err
		}()
		synctest.Wait()

		// Resetting the PRM URL invalidates and cancels the in-flight discovery without restarting in a loop.
		handler.SetProtectedResourceMetadataURL("https://auth.example.test/new-prm")
		require.Error(t, <-done)
		assert.Equal(t, int32(1), hits.Load())

		// The next call discovers cleanly against the updated PRM URL.
		md, err := handler.GetServerMetadata(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "https://auth.example.test", md.Issuer)
	})
}

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const helperStdioEnvKey = "MCP_GO_CLAUDE_MEM_HELPER_STDIO"

type mockOAuthOptions struct {
	denyAuthorization bool
}

type authCodeRecord struct {
	clientID      string
	redirectURI   string
	codeChallenge string
}

type mockClaudeMemOAuthServer struct {
	server *httptest.Server

	mu                    sync.Mutex
	prmRequests           int
	asMetadataRequests    int
	authenticatedRequests int
	unauthorizedRequests  int
	dcrRequests           int
	registeredClientName  string
	registeredScope       string
	registeredAuthMethod  string
	authorizeRequests     int
	tokenRequests         int
	pkceVerified          bool
	searchQueries         []string
	authCodes             map[string]authCodeRecord
	accessToken           string
}

func newMockClaudeMemOAuthServer(t *testing.T, opts mockOAuthOptions) *mockClaudeMemOAuthServer {
	t.Helper()

	const (
		issuedClientID = "dcr-client-123"
		issuedAuthCode = "auth-code-xyz"
		issuedToken    = "mock-access-token"
	)

	mock := &mockClaudeMemOAuthServer{
		authCodes:   make(map[string]authCodeRecord),
		accessToken: issuedToken,
	}

	mcpSrv := server.NewMCPServer(
		"claude-mem-mock",
		"17.18.1",
		server.WithToolCapabilities(false),
	)
	mcpSrv.AddTool(
		mcp.NewTool(
			"search",
			mcp.WithDescription("Search Claude-Mem observations"),
			mcp.WithString("query", mcp.Required(), mcp.Description("Search query")),
			mcp.WithNumber("limit", mcp.Description("Maximum number of results")),
		),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			query := req.GetString("query", "")
			mock.mu.Lock()
			mock.searchQueries = append(mock.searchQueries, query)
			mock.mu.Unlock()
			return mcp.NewToolResultText("memory hit: " + query), nil
		},
	)
	mcpHandler := server.NewStreamableHTTPServer(mcpSrv, server.WithStateful(true))

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-protected-resource/api/mcp", func(w http.ResponseWriter, _ *http.Request) {
		mock.mu.Lock()
		mock.prmRequests++
		mock.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resource":              mock.server.URL + "/api/mcp",
			"authorization_servers": []string{mock.server.URL},
			"scopes_supported":      []string{"read:memory", "write:memory"},
		})
	})

	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		mock.mu.Lock()
		mock.asMetadataRequests++
		mock.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                         mock.server.URL,
			"authorization_endpoint":                         mock.server.URL + "/oauth/authorize",
			"token_endpoint":                                 mock.server.URL + "/oauth/token",
			"registration_endpoint":                          mock.server.URL + "/oauth/register",
			"response_types_supported":                       []string{"code"},
			"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
			"token_endpoint_auth_methods_supported":          []string{"none"},
			"code_challenge_methods_supported":               []string{"S256"},
			"authorization_response_iss_parameter_supported": true,
		})
	})

	mux.HandleFunc("/oauth/register", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ClientName              string   `json:"client_name"`
			RedirectURIs            []string `json:"redirect_uris"`
			TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
			Scope                   string   `json:"scope"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid registration body", http.StatusBadRequest)
			return
		}
		mock.mu.Lock()
		mock.dcrRequests++
		mock.registeredClientName = req.ClientName
		mock.registeredScope = req.Scope
		mock.registeredAuthMethod = req.TokenEndpointAuthMethod
		mock.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"client_id":                  issuedClientID,
			"token_endpoint_auth_method": "none",
			"redirect_uris":              req.RedirectURIs,
			"scope":                      req.Scope,
		})
	})

	mux.HandleFunc("/oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		redirectURI := q.Get("redirect_uri")
		state := q.Get("state")
		clientID := q.Get("client_id")
		challenge := q.Get("code_challenge")
		method := q.Get("code_challenge_method")

		if q.Get("response_type") != "code" || clientID != issuedClientID || redirectURI == "" || state == "" || challenge == "" || method != "S256" {
			http.Error(w, "invalid authorization request", http.StatusBadRequest)
			return
		}

		mock.mu.Lock()
		mock.authorizeRequests++
		mock.mu.Unlock()

		target, err := url.Parse(redirectURI)
		if err != nil {
			http.Error(w, "invalid redirect_uri", http.StatusBadRequest)
			return
		}
		params := target.Query()
		params.Set("state", state)
		params.Set("iss", mock.server.URL)

		if opts.denyAuthorization {
			params.Set("error", "access_denied")
			params.Set("error_description", "user denied consent")
		} else {
			mock.mu.Lock()
			mock.authCodes[issuedAuthCode] = authCodeRecord{
				clientID:      clientID,
				redirectURI:   redirectURI,
				codeChallenge: challenge,
			}
			mock.mu.Unlock()
			params.Set("code", issuedAuthCode)
		}
		target.RawQuery = params.Encode()
		http.Redirect(w, r, target.String(), http.StatusFound)
	})

	mux.HandleFunc("/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid form", http.StatusBadRequest)
			return
		}
		if r.Form.Get("grant_type") != "authorization_code" {
			http.Error(w, "unsupported grant_type", http.StatusBadRequest)
			return
		}

		code := r.Form.Get("code")
		clientID := r.Form.Get("client_id")
		redirectURI := r.Form.Get("redirect_uri")
		codeVerifier := r.Form.Get("code_verifier")

		mock.mu.Lock()
		rec, ok := mock.authCodes[code]
		if ok {
			delete(mock.authCodes, code)
		}
		mock.mu.Unlock()

		if !ok || rec.clientID != clientID || rec.redirectURI != redirectURI {
			http.Error(w, "invalid authorization code", http.StatusBadRequest)
			return
		}

		sum := sha256.Sum256([]byte(codeVerifier))
		computedChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
		if computedChallenge != rec.codeChallenge {
			http.Error(w, "invalid PKCE code_verifier", http.StatusBadRequest)
			return
		}

		mock.mu.Lock()
		mock.tokenRequests++
		mock.pkceVerified = true
		mock.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": mock.accessToken,
			"token_type":   "Bearer",
			"expires_in":   3600,
			"scope":        "read:memory",
		})
	})

	mux.HandleFunc("/api/mcp", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+mock.accessToken {
			mock.mu.Lock()
			mock.unauthorizedRequests++
			mock.mu.Unlock()
			w.Header().Set(
				"WWW-Authenticate",
				fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource/api/mcp"`, mock.server.URL),
			)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mock.mu.Lock()
		mock.authenticatedRequests++
		mock.mu.Unlock()
		mcpHandler.ServeHTTP(w, r)
	})

	mock.server = httptest.NewServer(mux)
	t.Cleanup(mock.server.Close)
	return mock
}

func allocateLoopbackRedirectURI(t *testing.T) string {
	t.Helper()
	lc := net.ListenConfig{}
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to allocate loopback port: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("failed to release temporary loopback listener: %v", err)
	}
	return "http://" + addr + "/oauth/callback"
}

func TestValidateLoopbackRedirectURI(t *testing.T) {
	tests := []struct {
		name     string
		uri      string
		wantErr  bool
		wantHost string
		wantPath string
	}{
		{
			name:     "default ipv4 loopback callback",
			uri:      defaultRedirectURI,
			wantHost: "127.0.0.1:8085",
			wantPath: "/oauth/callback",
		},
		{
			name:     "other ipv4 loopback address",
			uri:      "http://127.0.0.2:9000/callback",
			wantHost: "127.0.0.2:9000",
			wantPath: "/callback",
		},
		{
			name:     "ipv4 loopback root path",
			uri:      "http://127.0.0.1:8085/",
			wantHost: "127.0.0.1:8085",
			wantPath: "/",
		},
		{
			name:     "ipv4 loopback empty path",
			uri:      "http://127.0.0.1:8085",
			wantHost: "127.0.0.1:8085",
			wantPath: "",
		},
		{
			name:     "ipv6 loopback with explicit port",
			uri:      "http://[::1]:8085/oauth/callback",
			wantHost: "[::1]:8085",
			wantPath: "/oauth/callback",
		},
		{
			name:     "uppercase http scheme",
			uri:      "HTTP://127.0.0.1:8085/oauth/callback",
			wantHost: "127.0.0.1:8085",
			wantPath: "/oauth/callback",
		},
		{name: "empty", uri: "", wantErr: true},
		{name: "whitespace only", uri: "   ", wantErr: true},
		{name: "leading whitespace", uri: " http://127.0.0.1:8085/oauth/callback", wantErr: true},
		{name: "internal whitespace", uri: "http://127.0.0.1:8085/oauth callback", wantErr: true},
		{name: "relative path only", uri: "/oauth/callback", wantErr: true},
		{name: "missing scheme", uri: "127.0.0.1:8085/oauth/callback", wantErr: true},
		{name: "scheme-relative", uri: "//127.0.0.1:8085/oauth/callback", wantErr: true},
		{name: "opaque http uri", uri: "http:127.0.0.1:8085/oauth/callback", wantErr: true},
		{name: "missing host and port", uri: "http:///oauth/callback", wantErr: true},
		{name: "missing host with port", uri: "http://:8085/oauth/callback", wantErr: true},
		{name: "https scheme on loopback", uri: "https://127.0.0.1:8085/oauth/callback", wantErr: true},
		{name: "non-http scheme", uri: "ftp://127.0.0.1:8085/oauth/callback", wantErr: true},
		{name: "localhost hostname instead of ip literal", uri: "http://localhost:8085/oauth/callback", wantErr: true},
		{name: "external hostname", uri: "http://example.com:8085/oauth/callback", wantErr: true},
		{name: "ipv4 wildcard address", uri: "http://0.0.0.0:8085/oauth/callback", wantErr: true},
		{name: "ipv6 wildcard address", uri: "http://[::]:8085/oauth/callback", wantErr: true},
		{name: "non-loopback lan ipv4", uri: "http://192.168.1.10:8085/oauth/callback", wantErr: true},
		{name: "non-loopback public ipv4", uri: "http://8.8.8.8:8085/oauth/callback", wantErr: true},
		{name: "non-loopback ipv6", uri: "http://[2001:db8::1]:8085/oauth/callback", wantErr: true},
		{name: "ipv4-mapped ipv6 loopback", uri: "http://[::ffff:127.0.0.1]:8085/oauth/callback", wantErr: true},
		{name: "ipv6 loopback with zone", uri: "http://[::1%25lo0]:8085/oauth/callback", wantErr: true},
		{name: "bracketed ipv4 literal", uri: "http://[127.0.0.1]:8085/oauth/callback", wantErr: true},
		{name: "ipv4 missing port", uri: "http://127.0.0.1/oauth/callback", wantErr: true},
		{name: "ipv4 empty port", uri: "http://127.0.0.1:/oauth/callback", wantErr: true},
		{name: "ipv6 missing port", uri: "http://[::1]/oauth/callback", wantErr: true},
		{name: "ipv6 empty port", uri: "http://[::1]:/oauth/callback", wantErr: true},
		{name: "port zero", uri: "http://127.0.0.1:0/oauth/callback", wantErr: true},
		{name: "leading zero port", uri: "http://127.0.0.1:08085/oauth/callback", wantErr: true},
		{name: "port out of range", uri: "http://127.0.0.1:65536/oauth/callback", wantErr: true},
		{name: "non-numeric port", uri: "http://127.0.0.1:http/oauth/callback", wantErr: true},
		{name: "userinfo present", uri: "http://user@127.0.0.1:8085/oauth/callback", wantErr: true},
		{name: "query string present", uri: "http://127.0.0.1:8085/oauth/callback?foo=bar", wantErr: true},
		{name: "bare query marker", uri: "http://127.0.0.1:8085/oauth/callback?", wantErr: true},
		{name: "fragment present", uri: "http://127.0.0.1:8085/oauth/callback#frag", wantErr: true},
		{name: "bare fragment marker", uri: "http://127.0.0.1:8085/oauth/callback#", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u, err := validateLoopbackRedirectURI(tc.uri)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("validateLoopbackRedirectURI(%q) succeeded (%v), want error", tc.uri, u)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateLoopbackRedirectURI(%q) returned unexpected error: %v", tc.uri, err)
			}
			if u.Host != tc.wantHost {
				t.Errorf("host = %q, want %q", u.Host, tc.wantHost)
			}
			if u.Path != tc.wantPath {
				t.Errorf("path = %q, want %q", u.Path, tc.wantPath)
			}
		})
	}
}

func TestRunOAuthRejectsInvalidRedirectURIBeforeRegistration(t *testing.T) {
	invalidURIs := []struct {
		name string
		uri  string
	}{
		{name: "empty", uri: ""},
		{name: "localhost hostname", uri: "http://localhost:8085/oauth/callback"},
		{name: "wildcard address", uri: "http://0.0.0.0:8085/oauth/callback"},
		{name: "non-loopback lan ip", uri: "http://192.168.1.10:8085/oauth/callback"},
		{name: "https scheme", uri: "https://127.0.0.1:8085/oauth/callback"},
		{name: "missing port", uri: "http://127.0.0.1/oauth/callback"},
		{name: "port zero", uri: "http://127.0.0.1:0/oauth/callback"},
	}

	for _, tc := range invalidURIs {
		t.Run(tc.name, func(t *testing.T) {
			mock := newMockClaudeMemOAuthServer(t, mockOAuthOptions{})
			browserOpened := false
			var out bytes.Buffer

			err := run(t.Context(), runConfig{
				mode:         "oauth",
				redirectURI:  tc.uri,
				remoteURL:    mock.server.URL + "/api/mcp",
				oauthTimeout: 5 * time.Second,
				callTimeout:  5 * time.Second,
				out:          &out,
				openBrowser: func(string) {
					browserOpened = true
				},
			})
			if err == nil {
				t.Fatalf("run(oauth, redirectURI=%q) succeeded, want validation error", tc.uri)
			}
			if !strings.Contains(err.Error(), "invalid redirect URI") {
				t.Errorf("expected invalid redirect URI error, got: %v", err)
			}
			if browserOpened {
				t.Errorf("expected browser not to open for invalid redirect URI %q", tc.uri)
			}

			mock.mu.Lock()
			prmCount := mock.prmRequests
			asMetaCount := mock.asMetadataRequests
			dcrCount := mock.dcrRequests
			authCount := mock.authorizeRequests
			unauthCount := mock.unauthorizedRequests
			mock.mu.Unlock()
			if prmCount != 0 || asMetaCount != 0 || dcrCount != 0 || authCount != 0 || unauthCount != 0 {
				t.Errorf(
					"expected zero server requests before redirect URI validation fails, got prm=%d asMeta=%d dcr=%d auth=%d unauth=%d",
					prmCount, asMetaCount, dcrCount, authCount, unauthCount,
				)
			}
		})
	}

	t.Run("authorizeOAuth validates before listening or registering", func(t *testing.T) {
		var out bytes.Buffer
		err := authorizeOAuth(t.Context(), errors.New("unused"), "http://0.0.0.0:8085/oauth/callback", time.Second, func(string) {}, &out)
		if err == nil {
			t.Fatalf("expected error from authorizeOAuth for non-loopback redirect URI, got nil")
		}
		if !strings.Contains(err.Error(), "invalid redirect URI") {
			t.Errorf("expected invalid redirect URI error, got: %v", err)
		}
	})
}

func TestRunOAuthFlow(t *testing.T) {
	mock := newMockClaudeMemOAuthServer(t, mockOAuthOptions{})
	redirectURI := allocateLoopbackRedirectURI(t)

	type browserOutcome struct {
		invalidStateStatus int
		callbackStatus     int
		callbackBody       string
		err                error
	}
	browserDone := make(chan browserOutcome, 1)

	var out bytes.Buffer
	err := run(t.Context(), runConfig{
		mode:         "oauth",
		query:        "architecture decision",
		redirectURI:  redirectURI,
		remoteURL:    mock.server.URL + "/api/mcp",
		oauthTimeout: 10 * time.Second,
		callTimeout:  10 * time.Second,
		out:          &out,
		openBrowser: func(authURL string) {
			go func() {
				var outcome browserOutcome
				defer func() { browserDone <- outcome }()

				parsedAuth, parseErr := url.Parse(authURL)
				if parseErr != nil {
					outcome.err = fmt.Errorf("parse authURL: %w", parseErr)
					return
				}
				q := parsedAuth.Query()
				if got := q.Get("scope"); got != "read:memory" {
					outcome.err = fmt.Errorf("expected scope read:memory, got %q", got)
					return
				}
				if got := q.Get("code_challenge_method"); got != "S256" {
					outcome.err = fmt.Errorf("expected code_challenge_method S256, got %q", got)
					return
				}

				httpClient := &http.Client{Timeout: 5 * time.Second}

				// First, send a bogus callback with a mismatched state and confirm
				// the callback server rejects it with 400 without aborting the flow.
				badResp, badErr := httpClient.Get(redirectURI + "?state=wrong-state&code=bad")
				if badErr != nil {
					outcome.err = fmt.Errorf("send invalid-state callback: %w", badErr)
					return
				}
				_, _ = io.Copy(io.Discard, badResp.Body)
				_ = badResp.Body.Close()
				outcome.invalidStateStatus = badResp.StatusCode

				// Next, simulate the user approving consent in the browser and
				// following the 302 redirect back to the local callback server.
				resp, getErr := httpClient.Get(authURL)
				if getErr != nil {
					outcome.err = fmt.Errorf("complete browser OAuth flow: %w", getErr)
					return
				}
				defer resp.Body.Close()
				bodyBytes, readErr := io.ReadAll(resp.Body)
				if readErr != nil {
					outcome.err = fmt.Errorf("read callback body: %w", readErr)
					return
				}
				outcome.callbackStatus = resp.StatusCode
				outcome.callbackBody = string(bodyBytes)
			}()
		},
	})
	if err != nil {
		t.Fatalf("run(oauth) returned unexpected error: %v", err)
	}

	outcome := <-browserDone
	if outcome.err != nil {
		t.Fatalf("simulated browser failed: %v", outcome.err)
	}
	if outcome.invalidStateStatus != http.StatusBadRequest {
		t.Errorf("expected invalid-state callback status 400, got %d", outcome.invalidStateStatus)
	}
	if outcome.callbackStatus != http.StatusOK {
		t.Errorf("expected OAuth callback status 200, got %d (body: %s)", outcome.callbackStatus, outcome.callbackBody)
	}
	if !strings.Contains(outcome.callbackBody, "Authorization Successful") {
		t.Errorf("expected callback page to report success, got %q", outcome.callbackBody)
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if mock.prmRequests < 1 {
		t.Errorf("expected protected resource metadata discovery request, got %d", mock.prmRequests)
	}
	if mock.asMetadataRequests < 1 {
		t.Errorf("expected authorization server metadata discovery request, got %d", mock.asMetadataRequests)
	}
	if mock.unauthorizedRequests != 0 {
		t.Errorf("expected 0 unauthenticated MCP requests, got %d", mock.unauthorizedRequests)
	}
	if mock.authenticatedRequests < 3 {
		t.Errorf("expected authenticated initialize, tools/list, and tools/call requests, got %d", mock.authenticatedRequests)
	}
	if mock.dcrRequests != 1 {
		t.Errorf("expected 1 dynamic client registration request, got %d", mock.dcrRequests)
	}
	if mock.registeredClientName != "mcp-go-claude-mem-example" {
		t.Errorf("expected DCR client_name mcp-go-claude-mem-example, got %q", mock.registeredClientName)
	}
	if mock.registeredScope != "read:memory" {
		t.Errorf("expected DCR scope read:memory, got %q", mock.registeredScope)
	}
	if mock.registeredAuthMethod != "none" {
		t.Errorf("expected public-client DCR auth method none, got %q", mock.registeredAuthMethod)
	}
	if mock.authorizeRequests != 1 {
		t.Errorf("expected 1 authorize request, got %d", mock.authorizeRequests)
	}
	if mock.tokenRequests != 1 || !mock.pkceVerified {
		t.Errorf("expected 1 PKCE-verified token exchange, got count=%d verified=%v", mock.tokenRequests, mock.pkceVerified)
	}
	if len(mock.searchQueries) != 1 || mock.searchQueries[0] != "architecture decision" {
		t.Errorf("expected search query 'architecture decision', got %v", mock.searchQueries)
	}

	output := out.String()
	for _, want := range []string{
		"Connected to claude-mem-mock 17.18.1",
		"Available tools (1):",
		"- search: Search Claude-Mem observations",
		"memory hit: architecture decision",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("expected output to contain %q, got:\n%s", want, output)
		}
	}
}

func TestRunOAuthCallbackDenied(t *testing.T) {
	mock := newMockClaudeMemOAuthServer(t, mockOAuthOptions{denyAuthorization: true})
	redirectURI := allocateLoopbackRedirectURI(t)

	type browserOutcome struct {
		status int
		body   string
		err    error
	}
	browserDone := make(chan browserOutcome, 1)

	var out bytes.Buffer
	err := run(t.Context(), runConfig{
		mode:         "oauth",
		redirectURI:  redirectURI,
		remoteURL:    mock.server.URL + "/api/mcp",
		oauthTimeout: 10 * time.Second,
		callTimeout:  10 * time.Second,
		out:          &out,
		openBrowser: func(authURL string) {
			go func() {
				var outcome browserOutcome
				defer func() { browserDone <- outcome }()

				httpClient := &http.Client{Timeout: 5 * time.Second}
				resp, getErr := httpClient.Get(authURL)
				if getErr != nil {
					outcome.err = getErr
					return
				}
				defer resp.Body.Close()
				bodyBytes, readErr := io.ReadAll(resp.Body)
				if readErr != nil {
					outcome.err = readErr
					return
				}
				outcome.status = resp.StatusCode
				outcome.body = string(bodyBytes)
			}()
		},
	})
	if err == nil {
		t.Fatalf("expected error when OAuth authorization is denied, got nil")
	}
	if !strings.Contains(err.Error(), "access_denied") {
		t.Errorf("expected error to mention access_denied, got: %v", err)
	}

	outcome := <-browserDone
	if outcome.err != nil {
		t.Fatalf("simulated browser failed: %v", outcome.err)
	}
	if outcome.status != http.StatusBadRequest {
		t.Errorf("expected denied callback status 400, got %d", outcome.status)
	}
	if !strings.Contains(outcome.body, "Authorization Failed") {
		t.Errorf("expected callback page to report failure, got %q", outcome.body)
	}

	mock.mu.Lock()
	tokenCount := mock.tokenRequests
	mock.mu.Unlock()
	if tokenCount != 0 {
		t.Errorf("expected 0 token exchanges after denial, got %d", tokenCount)
	}
}

func TestRunOAuthCallbackTimeout(t *testing.T) {
	mock := newMockClaudeMemOAuthServer(t, mockOAuthOptions{})
	redirectURI := allocateLoopbackRedirectURI(t)

	var out bytes.Buffer
	err := run(t.Context(), runConfig{
		mode:         "oauth",
		redirectURI:  redirectURI,
		remoteURL:    mock.server.URL + "/api/mcp",
		oauthTimeout: 150 * time.Millisecond,
		callTimeout:  5 * time.Second,
		out:          &out,
		openBrowser:  func(string) {},
	})
	if err == nil {
		t.Fatalf("expected timeout error, got nil")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("expected context.DeadlineExceeded, got: %v", err)
	}
}

func TestHelperStdioMCPServer(t *testing.T) {
	mode := os.Getenv(helperStdioEnvKey)
	if mode == "" {
		return
	}

	mcpSrv := server.NewMCPServer(
		"claude-mem-stdio-mock",
		"17.18.1",
		server.WithToolCapabilities(false),
	)
	mcpSrv.AddTool(
		mcp.NewTool(
			"search",
			mcp.WithDescription("Search Claude-Mem observations"),
			mcp.WithString("query", mcp.Required(), mcp.Description("Search query")),
			mcp.WithNumber("limit", mcp.Description("Maximum number of results")),
		),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if mode == "error" {
				return mcp.NewToolResultError("worker unavailable"), nil
			}
			return mcp.NewToolResultText("stdio hit: " + req.GetString("query", "")), nil
		},
	)

	if err := server.ServeStdio(mcpSrv); err != nil {
		fmt.Fprintf(os.Stderr, "helper stdio server error: %v\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestRunStdioFlow(t *testing.T) {
	t.Run("lists tools and runs search", func(t *testing.T) {
		var out bytes.Buffer
		err := run(t.Context(), runConfig{
			mode:         "stdio",
			query:        "oauth pkce",
			stdioCommand: os.Args[0],
			stdioEnv:     []string{helperStdioEnvKey + "=ok"},
			stdioArgs:    []string{"-test.run=^TestHelperStdioMCPServer$"},
			callTimeout:  10 * time.Second,
			out:          &out,
		})
		if err != nil {
			t.Fatalf("run(stdio) returned unexpected error: %v", err)
		}

		output := out.String()
		for _, want := range []string{
			"Connected to claude-mem-stdio-mock 17.18.1",
			"Available tools (1):",
			"- search: Search Claude-Mem observations",
			"stdio hit: oauth pkce",
		} {
			if !strings.Contains(output, want) {
				t.Errorf("expected output to contain %q, got:\n%s", want, output)
			}
		}
	})

	t.Run("surfaces tool IsError diagnostics", func(t *testing.T) {
		var out bytes.Buffer
		err := run(t.Context(), runConfig{
			mode:         "stdio",
			query:        "oauth pkce",
			stdioCommand: os.Args[0],
			stdioEnv:     []string{helperStdioEnvKey + "=error"},
			stdioArgs:    []string{"-test.run=^TestHelperStdioMCPServer$"},
			callTimeout:  10 * time.Second,
			out:          &out,
		})
		if err == nil {
			t.Fatalf("expected error when search tool returns IsError=true, got nil")
		}
		if !strings.Contains(err.Error(), "worker unavailable") {
			t.Errorf("expected error to include tool diagnostic 'worker unavailable', got: %v", err)
		}
	})
}

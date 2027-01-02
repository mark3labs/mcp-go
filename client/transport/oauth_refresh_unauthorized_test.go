package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

// TestOAuth_UnauthorizedResponseKeepsRefreshedToken covers a request that is
// refused while another one refreshes the token. Its 401 resets discovery,
// which must not discard the token that the refresh got from the same
// authorization server: the single-use refresh token is already spent.
func TestOAuth_UnauthorizedResponseKeepsRefreshedToken(t *testing.T) {
	type sender interface {
		SendNotification(ctx context.Context, notification mcp.JSONRPCNotification) error
		Close() error
	}
	tests := []struct {
		name    string
		connect func(t *testing.T, url string, config OAuthConfig) sender
	}{
		{"streamable HTTP", func(t *testing.T, url string, config OAuthConfig) sender {
			client, err := NewStreamableHTTP(url, WithHTTPOAuth(config))
			require.NoError(t, err)
			require.NoError(t, client.Start(t.Context()))
			return client
		}},
		{"SSE", func(t *testing.T, url string, config OAuthConfig) sender {
			client, err := NewSSE(url, WithOAuth(config))
			require.NoError(t, err)
			require.NoError(t, client.Start(t.Context()))
			return client
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			oldRequest, answerOld := make(chan struct{}, 1), make(chan struct{})
			refreshing, answerRefresh := make(chan struct{}, 1), make(chan struct{})
			await := func(c <-chan struct{}) {
				select {
				case <-c:
				case <-ctx.Done():
				}
			}

			issue := singleUseTokens(0)
			authServer := newRefreshServer(t, func(w http.ResponseWriter, refreshToken string) {
				refreshing <- struct{}{}
				await(answerRefresh)
				issue(w, refreshToken)
			})

			const metadataPath = "/.well-known/oauth-protected-resource/mcp"
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == metadataPath:
					assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
						"resource":              server.URL + "/mcp",
						"authorization_servers": []string{authServer.URL},
					}))
				case r.Method == http.MethodGet:
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "event: endpoint\ndata: /mcp\n\n")
					assert.NoError(t, http.NewResponseController(w).Flush())
					<-r.Context().Done()
				case r.Header.Get("Authorization") == "Bearer new-access":
					w.WriteHeader(http.StatusAccepted)
				default:
					oldRequest <- struct{}{}
					await(answerOld)
					w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token", resource_metadata="`+server.URL+metadataPath+`"`)
					w.WriteHeader(http.StatusUnauthorized)
				}
			}))
			defer server.Close()

			store := NewMemoryTokenStore()
			token := Token{
				Issuer: authServer.URL, AccessToken: "old-access", TokenType: "Bearer",
				RefreshToken: "single-use", ExpiresAt: time.Now().Add(time.Hour),
			}
			require.NoError(t, store.SaveToken(ctx, &token))
			client := tt.connect(t, server.URL+"/mcp", OAuthConfig{ClientID: "client", TokenStore: store})
			defer client.Close()
			send := func() <-chan error {
				done := make(chan error, 1)
				go func() {
					done <- client.SendNotification(ctx, mcp.JSONRPCNotification{
						JSONRPC:      mcp.JSONRPC_VERSION,
						Notification: mcp.Notification{Method: "notifications/test"},
					})
				}()
				return done
			}

			oldDone := send()
			await(oldRequest)
			expiring := token
			expiring.ExpiresAt = time.Now().Add(-time.Second)
			require.NoError(t, store.SaveToken(ctx, &expiring))
			newDone := send()
			await(refreshing)

			close(answerOld)
			require.ErrorIs(t, <-oldDone, ErrOAuthAuthorizationRequired)
			close(answerRefresh)
			require.NoError(t, <-newDone)

			saved, err := store.GetToken(ctx)
			require.NoError(t, err)
			assert.Equal(t, "new-access", saved.AccessToken)
			assert.Equal(t, "next-single-use", saved.RefreshToken)
			assert.Equal(t, authServer.URL, saved.Issuer)
			require.NoError(t, <-send(), "the new token stays usable")
			assert.EqualValues(t, 1, authServer.refreshes.Load())
		})
	}
}

// TestOAuth_DiscoveryResetKeepsExchangedToken covers the code exchange of a
// login, which keeps its token in the same way.
func TestOAuth_DiscoveryResetKeepsExchangedToken(t *testing.T) {
	server := newBindingServer(t, "a", "")
	prm, _ := bindingResource(t, server, server)
	h := NewOAuthHandler(OAuthConfig{RedirectURI: prm + "/callback", ProtectedResourceMetadataURL: prm})
	require.NoError(t, h.RegisterClient(t.Context(), "name"))
	_, err := h.GetAuthorizationURL(t.Context(), "state", "")
	require.NoError(t, err)

	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	server.tokenGate, server.entered = gate, make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() { done <- h.ProcessAuthorizationResponse(t.Context(), "code", "state", "") }()
	select {
	case <-server.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("code exchange was not sent")
	}
	h.SetProtectedResourceMetadataURL(prm)
	release()

	require.NoError(t, <-done)
	header, err := h.GetAuthorizationHeader(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "Bearer a-access", header)
}

// TestOAuth_DiscoveryResetKeepsNewerLogin covers a login that finishes while a
// refresh is in flight. It keeps its token when discovery was reset meanwhile.
func TestOAuth_DiscoveryResetKeepsNewerLogin(t *testing.T) {
	server := newBindingServer(t, "a", "")
	prm, _ := bindingResource(t, server, server)
	h := NewOAuthHandler(OAuthConfig{ClientID: "client", RedirectURI: prm + "/callback", ProtectedResourceMetadataURL: prm})
	require.NoError(t, h.config.TokenStore.SaveToken(t.Context(), &Token{Issuer: server.URL, RefreshToken: "old"}))

	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	server.tokenGate, server.entered = gate, make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() { _, err := h.RefreshToken(t.Context(), "old"); done <- err }()
	select {
	case <-server.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh was not sent")
	}
	h.SetProtectedResourceMetadataURL(prm)
	metadata, err := h.getServerMetadata(t.Context())
	require.NoError(t, err)
	credentials, err := h.boundCredentials(metadata)
	require.NoError(t, err)
	require.NoError(t, h.saveBoundToken(t.Context(), metadata, credentials, &Token{AccessToken: "login"}))
	release()

	require.ErrorIs(t, <-done, ErrAuthorizationServerChanged)
	token, err := h.config.TokenStore.GetToken(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "login", token.AccessToken)
}

// TestOAuth_DiscoveryResetKeepsBoundResource covers a reset, which clears the
// resource URL, just before a token request is sent. The request must not lose
// its resource parameter, since its token is now kept.
func TestOAuth_DiscoveryResetKeepsBoundResource(t *testing.T) {
	server := newBindingServer(t, "a", "")
	prm, _ := bindingResource(t, server, server)
	h := NewOAuthHandler(OAuthConfig{ClientID: "client", RedirectURI: prm + "/callback", ProtectedResourceMetadataURL: prm})
	metadata, err := h.getServerMetadata(t.Context())
	require.NoError(t, err)
	resource := h.getResourceURL()
	require.NotEmpty(t, resource)

	credentials, err := h.boundCredentials(metadata)
	require.NoError(t, err)
	h.SetProtectedResourceMetadataURL(prm)
	assert.Empty(t, h.getResourceURL())
	assert.Equal(t, resource, credentials.resourceURL)
}

// gatedTokenStore blocks in SaveToken, before the token is stored.
type gatedTokenStore struct {
	*MemoryTokenStore
	saving, release chan struct{}
}

func (s *gatedTokenStore) SaveToken(ctx context.Context, token *Token) error {
	close(s.saving)
	<-s.release
	return s.MemoryTokenStore.SaveToken(ctx, token)
}

// TestOAuth_DiscoveryDoesNotOvertakeTokenSave covers a discovery that finds a
// new authorization server after saveBoundToken has checked the issuer and
// before the token is stored. The stale token must not replace one that another
// user of the store saves for the new server.
func TestOAuth_DiscoveryDoesNotOvertakeTokenSave(t *testing.T) {
	a, b := newBindingServer(t, "a", ""), newBindingServer(t, "b", "")
	prm, migrate := bindingResource(t, a, b)
	store := &gatedTokenStore{NewMemoryTokenStore(), make(chan struct{}), make(chan struct{})}
	require.NoError(t, store.MemoryTokenStore.SaveToken(t.Context(), &Token{Issuer: a.URL, RefreshToken: "old"}))
	h := NewOAuthHandler(OAuthConfig{
		ClientID: "client", RedirectURI: prm + "/callback", ProtectedResourceMetadataURL: prm, TokenStore: store,
	})

	gate := make(chan struct{})
	releaseRefresh := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(releaseRefresh)
	releaseSave := sync.OnceFunc(func() { close(store.release) })
	t.Cleanup(releaseSave)
	a.tokenGate, a.entered = gate, make(chan struct{}, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	await := func(c <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-c:
		case <-ctx.Done():
			t.Fatal(what)
		}
	}

	refreshed := make(chan error, 1)
	go func() { _, err := h.RefreshToken(ctx, "old"); refreshed <- err }()
	await(a.entered, "refresh was not sent")
	migrate()
	h.SetProtectedResourceMetadataURL(prm)
	releaseRefresh()
	await(store.saving, "token was not saved")

	published := make(chan error, 1)
	go func() {
		metadata, err := h.getServerMetadata(ctx)
		if err == nil {
			err = store.MemoryTokenStore.SaveToken(ctx, &Token{Issuer: metadata.Issuer, AccessToken: "current"})
		}
		published <- err
	}()
	// Another user of the store must not learn of the new server yet, or it
	// could save a token that the stale one then replaces.
	_, err := h.GetServerMetadata(ctx)
	assert.ErrorIs(t, err, ErrAuthorizationServerChanged)
	assert.Empty(t, published, "discovery published another issuer during the save")
	releaseSave()

	require.NoError(t, <-refreshed)
	require.NoError(t, <-published)
	token, err := store.GetToken(ctx)
	require.NoError(t, err)
	assert.Equal(t, "current", token.AccessToken)
	assert.Equal(t, b.URL, token.Issuer)
}

// lookupTokenStore runs lookup in SaveToken, before the token is stored.
type lookupTokenStore struct {
	*MemoryTokenStore
	lookup func(ctx context.Context) error
}

func (s *lookupTokenStore) SaveToken(ctx context.Context, token *Token) error {
	if err := s.lookup(ctx); err != nil {
		return err
	}
	return s.MemoryTokenStore.SaveToken(ctx, token)
}

// TestOAuth_TokenStoreLooksUpMetadataAfterReset covers a store that calls
// GetServerMetadata from SaveToken when discovery was reset during the token
// request. The store and the discovery must not wait for each other.
func TestOAuth_TokenStoreLooksUpMetadataAfterReset(t *testing.T) {
	direct := func(ctx context.Context, h *OAuthHandler) error {
		_, err := h.GetServerMetadata(ctx)
		return err
	}
	tests := []struct {
		name    string
		lookup  func(ctx context.Context, h *OAuthHandler) error
		migrate bool // the resource names another authorization server
		fail    bool // the next discovery fails
		running bool // another caller started the discovery
		wantErr error
	}{
		{name: "same server", lookup: direct},
		{name: "discovery already running", lookup: direct, running: true},
		{name: "context without deadline", lookup: func(_ context.Context, h *OAuthHandler) error {
			return direct(context.WithoutCancel(t.Context()), h)
		}},
		{name: "another goroutine", lookup: func(ctx context.Context, h *OAuthHandler) error {
			done := make(chan error, 1)
			go func() { done <- direct(ctx, h) }()
			return <-done
		}},
		{name: "twice", lookup: func(ctx context.Context, h *OAuthHandler) error {
			return errors.Join(direct(ctx, h), direct(ctx, h))
		}},
		{name: "failing discovery", lookup: func(ctx context.Context, h *OAuthHandler) error {
			if direct(ctx, h) == nil {
				return errors.New("discovery did not fail")
			}
			return nil
		}, fail: true},
		{name: "changed server", lookup: direct, migrate: true, wantErr: ErrAuthorizationServerChanged},
		{name: "changed server, discovery already running", lookup: direct, migrate: true, running: true, wantErr: ErrAuthorizationServerChanged},
		{name: "changed server, lookup twice", lookup: func(ctx context.Context, h *OAuthHandler) error {
			return errors.Join(direct(ctx, h), direct(ctx, h))
		}, migrate: true, wantErr: ErrAuthorizationServerChanged},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, b := newBindingServer(t, "a", ""), newBindingServer(t, "b", "")
			prm, migrate := bindingResource(t, a, b)
			store := &lookupTokenStore{MemoryTokenStore: NewMemoryTokenStore()}
			require.NoError(t, store.MemoryTokenStore.SaveToken(t.Context(), &Token{Issuer: a.URL, RefreshToken: "old"}))
			h := NewOAuthHandler(OAuthConfig{
				ClientID: "client", RedirectURI: prm + "/callback", ProtectedResourceMetadataURL: prm, TokenStore: store,
			})
			others := make(chan error, 1)
			store.lookup = func(ctx context.Context) error { return tt.lookup(ctx, h) }

			metadata, err := h.getServerMetadata(t.Context())
			require.NoError(t, err)
			credentials, err := h.boundCredentials(metadata)
			require.NoError(t, err)
			next := prm
			if tt.fail {
				next = a.URL + "/missing"
			}
			if tt.migrate {
				migrate()
			}
			h.SetProtectedResourceMetadataURL(next)
			if tt.running {
				lookup := store.lookup
				store.lookup = func(ctx context.Context) error {
					go func() { _, err := h.getServerMetadata(t.Context()); others <- err }()
					assert.Eventually(t, func() bool {
						h.metadataMu.Lock()
						defer h.metadataMu.Unlock()
						return h.metadataFlight != nil || h.serverMetadata != nil
					}, time.Second, time.Millisecond)
					return lookup(ctx)
				}
			}

			saved := make(chan error, 1)
			go func() {
				saved <- h.saveBoundToken(t.Context(), metadata, credentials, &Token{AccessToken: "new"})
			}()
			select {
			case err = <-saved:
			case <-time.After(3 * time.Second):
				t.Fatal("SaveToken and discovery wait for each other")
			}
			require.ErrorIs(t, err, tt.wantErr)
			if tt.running {
				require.NoError(t, <-others)
			}

			token, err := store.GetToken(t.Context())
			require.NoError(t, err)
			if tt.wantErr != nil {
				assert.Equal(t, "old", token.RefreshToken, "the stale token was stored")
			} else {
				assert.Equal(t, "new", token.AccessToken)
			}
			if !tt.fail {
				metadata, err = h.GetServerMetadata(t.Context())
				require.NoError(t, err)
				assert.Equal(t, tt.migrate, metadata.Issuer == b.URL)
			}
		})
	}
}

// TestOAuth_TokenStoreLooksUpMetadataInConcurrentSaves covers two saves and a
// reset at once, with a store that calls GetServerMetadata in each save.
func TestOAuth_TokenStoreLooksUpMetadataInConcurrentSaves(t *testing.T) {
	a, b := newBindingServer(t, "a", ""), newBindingServer(t, "b", "")
	prm, migrate := bindingResource(t, a, b)
	store := &lookupTokenStore{MemoryTokenStore: NewMemoryTokenStore()}
	h := NewOAuthHandler(OAuthConfig{
		ClientID: "client", RedirectURI: prm + "/callback", ProtectedResourceMetadataURL: prm, TokenStore: store,
	})
	metadata, err := h.getServerMetadata(t.Context())
	require.NoError(t, err)
	credentials, err := h.boundCredentials(metadata)
	require.NoError(t, err)

	var resets sync.WaitGroup
	store.lookup = func(ctx context.Context) error {
		// This reset waits for the save to end.
		resets.Go(func() { h.SetProtectedResourceMetadataURL(prm) })
		_, err := h.GetServerMetadata(ctx)
		return err
	}
	migrate()
	h.SetProtectedResourceMetadataURL(prm)
	saves := make(chan error, 2)
	for range 2 {
		go func() { saves <- h.saveBoundToken(t.Context(), metadata, credentials, &Token{AccessToken: "stale"}) }()
	}
	for range 2 {
		select {
		case err := <-saves:
			require.ErrorIs(t, err, ErrAuthorizationServerChanged)
		case <-time.After(3 * time.Second):
			t.Fatal("SaveToken and discovery wait for each other")
		}
	}
	resets.Wait()
	_, err = store.GetToken(t.Context())
	require.ErrorIs(t, err, ErrNoToken, "a stale token was stored")
	current, err := h.getServerMetadata(t.Context())
	require.NoError(t, err)
	assert.Equal(t, b.URL, current.Issuer)
}

// readHookTokenStore runs afterRead in GetToken, once the token has been read.
type readHookTokenStore struct {
	*MemoryTokenStore
	afterRead func()
}

func (s *readHookTokenStore) GetToken(ctx context.Context) (*Token, error) {
	token, err := s.MemoryTokenStore.GetToken(ctx)
	s.afterRead()
	return token, err
}

// TestOAuth_DiscoveryResetKeepsLoginSavedAfterTokenRead covers a login that
// saves its token after a refresh has read the old one and before the refresh
// binds its credentials. The login keeps its token when discovery is reset
// during the refresh request.
func TestOAuth_DiscoveryResetKeepsLoginSavedAfterTokenRead(t *testing.T) {
	tests := []struct {
		name    string
		refresh func(ctx context.Context, h *OAuthHandler) error
	}{
		{"stored token", func(ctx context.Context, h *OAuthHandler) error {
			_, err := h.refreshStoredToken(ctx)
			return err
		}},
		{"RefreshToken", func(ctx context.Context, h *OAuthHandler) error {
			_, err := h.RefreshToken(ctx, "old")
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			server := newBindingServer(t, "a", "")
			prm, _ := bindingResource(t, server, server)
			store := &readHookTokenStore{MemoryTokenStore: NewMemoryTokenStore()}
			require.NoError(t, store.SaveToken(ctx, &Token{Issuer: server.URL, RefreshToken: "old"}))
			h := NewOAuthHandler(OAuthConfig{
				ClientID: "client", RedirectURI: prm + "/callback", ProtectedResourceMetadataURL: prm, TokenStore: store,
			})
			metadata, err := h.getServerMetadata(ctx)
			require.NoError(t, err)
			credentials, err := h.boundCredentials(metadata)
			require.NoError(t, err)
			store.afterRead = sync.OnceFunc(func() {
				assert.NoError(t, h.saveBoundToken(ctx, metadata, credentials, &Token{AccessToken: "login"}))
			})

			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			t.Cleanup(release)
			server.tokenGate, server.entered = gate, make(chan struct{}, 1)
			done := make(chan error, 1)
			go func() { done <- tt.refresh(ctx, h) }()
			select {
			case <-server.entered:
			case <-ctx.Done():
				t.Fatal("refresh was not sent")
			}
			h.SetProtectedResourceMetadataURL(prm)
			release()

			assert.ErrorIs(t, <-done, ErrAuthorizationServerChanged)
			token, err := store.GetToken(ctx)
			require.NoError(t, err)
			assert.Equal(t, "login", token.AccessToken)
		})
	}
}

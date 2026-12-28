package transport

import (
	"io"
	"math"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Some authorization servers add a non-standard expires_at to the token
// response, as Unix seconds. RFC 6749 §5.1 defines only expires_in, so the
// handler must not fail the exchange over it (issue #1213).
const numericExpiresAtBody = `{"access_token":"new-access","token_type":"Bearer","expires_in":3600,"refresh_token":"next","expires_at":1794307530}`

func answer(body string) func(http.ResponseWriter, string) {
	return func(w http.ResponseWriter, _ string) { _, _ = io.WriteString(w, body) }
}

func TestOAuthHandler_RefreshAcceptsNumericExpiresAt(t *testing.T) {
	server := newRefreshServer(t, answer(numericExpiresAtBody))
	handler, store := newRefreshTestHandler(t, server)

	header, err := handler.GetAuthorizationHeader(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "Bearer new-access", header)

	saved, err := store.GetToken(t.Context())
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now().Add(time.Hour), saved.ExpiresAt, time.Minute,
		"expires_in wins over expires_at")
}

func TestOAuthHandler_CodeExchangeAcceptsNumericExpiresAt(t *testing.T) {
	server := newRefreshServer(t, answer(numericExpiresAtBody))
	store := NewMemoryTokenStore()
	handler := NewOAuthHandler(OAuthConfig{
		ClientID:              "client",
		RedirectURI:           "http://127.0.0.1:33418/callback",
		TokenStore:            store,
		AuthServerMetadataURL: server.URL + "/.well-known/oauth-authorization-server",
	})

	_, err := handler.GetAuthorizationURL(t.Context(), "st", "")
	require.NoError(t, err)
	require.NoError(t, handler.ProcessAuthorizationResponse(t.Context(), "CODE", "st", ""))

	saved, err := store.GetToken(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "new-access", saved.AccessToken)
	assert.WithinDuration(t, time.Now().Add(time.Hour), saved.ExpiresAt, time.Minute)
}

// Without expires_in, a readable expires_at is the only expiry the server
// gave; one that can't be read is ignored rather than failing the refresh.
func TestOAuthHandler_RefreshUsesExpiresAtWithoutExpiresIn(t *testing.T) {
	at := time.Unix(1794307530, 0)
	tests := []struct {
		name      string
		expiresAt string
		want      time.Time
	}{
		{"unix seconds", `1794307530`, at},
		{"RFC 3339 string", `"` + at.UTC().Format(time.RFC3339) + `"`, at},
		{"overflows a duration", `32503680000`, time.Unix(32503680000, 0)},
		{"unreadable", `"soon"`, time.Time{}},
		{"null", `null`, time.Time{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newRefreshServer(t, answer(
				`{"access_token":"new-access","token_type":"Bearer","refresh_token":"next","expires_at":`+tt.expiresAt+`}`))
			handler, store := newRefreshTestHandler(t, server)

			_, err := handler.GetAuthorizationHeader(t.Context())
			require.NoError(t, err)

			saved, err := store.GetToken(t.Context())
			require.NoError(t, err)
			assert.True(t, tt.want.Equal(saved.ExpiresAt), "ExpiresAt = %v, want %v", saved.ExpiresAt, tt.want)
			assert.True(t, saved.ExpiresIn >= 0 && saved.ExpiresIn <= math.MaxInt32, "ExpiresIn = %d", saved.ExpiresIn)
		})
	}
}

// A short-lived token given only an expires_at is not refreshed again on the
// next request: its lifetime caps the refresh margin as expires_in would.
func TestOAuthHandler_ShortLivedExpiresAtIsNotRefreshedAgain(t *testing.T) {
	expiresAt := strconv.FormatInt(time.Now().Add(5*time.Second).Unix(), 10)
	server := newRefreshServer(t, answer(
		`{"access_token":"new-access","token_type":"Bearer","refresh_token":"next","expires_at":`+expiresAt+`}`))
	handler, _ := newRefreshTestHandler(t, server)

	for range 2 {
		header, err := handler.GetAuthorizationHeader(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "Bearer new-access", header)
	}
	assert.Equal(t, int32(1), server.refreshes.Load(), "refresh requests")
}

// Some authorization servers send expires_in as a string, a float or a value
// too large for a time.Duration. One that can't be read counts as absent.
func TestOAuthHandler_RefreshAcceptsExpiresInForms(t *testing.T) {
	tests := []struct {
		name      string
		expiresIn string
		want      int64 // seconds, or 0 for no expiry
	}{
		{"integer", `3600`, 3600},
		{"string", `"3600"`, 3600},
		{"whole-number float", `3600.0`, 3600},
		{"fraction", `3599.5`, 3600},
		{"string fraction", `"3599.5"`, 3600},
		{"overflows a duration", `10000000000`, math.MaxInt32},
		{"overflows an int64", `1e30`, math.MaxInt32},
		{"overflows a float64", `1e400`, math.MaxInt32},
		{"string overflows a float64", `"1e400"`, math.MaxInt32},
		{"null", `null`, 0},
		{"empty string", `""`, 0},
		{"not a number", `"soon"`, 0},
		{"negative", `-1`, 0},
		{"negative overflows a float64", `-1e400`, 0},
		{"NaN string", `"NaN"`, 0},
		{"wrong type", `{}`, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newRefreshServer(t, answer(
				`{"access_token":"new-access","token_type":"Bearer","refresh_token":"next","expires_in":`+tt.expiresIn+`}`))
			handler, store := newRefreshTestHandler(t, server)

			// The new token is used as it is on the second request.
			for range 2 {
				header, err := handler.GetAuthorizationHeader(t.Context())
				require.NoError(t, err)
				assert.Equal(t, "Bearer new-access", header)
			}
			assert.Equal(t, int32(1), server.refreshes.Load(), "refresh requests")

			saved, err := store.GetToken(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tt.want, saved.ExpiresIn)
			if tt.want == 0 {
				assert.True(t, saved.ExpiresAt.IsZero(), "ExpiresAt = %v, want zero", saved.ExpiresAt)
				return
			}
			assert.WithinDuration(t, time.Now().Add(time.Duration(tt.want)*time.Second), saved.ExpiresAt, time.Minute)
		})
	}
}

func TestOAuthHandler_CodeExchangeAcceptsExpiresInForms(t *testing.T) {
	for expiresIn, want := range map[string]int64{`"3600"`: 3600, `0.5`: 1, `"0.5"`: 1} {
		t.Run(expiresIn, func(t *testing.T) {
			server := newRefreshServer(t, answer(
				`{"access_token":"new-access","token_type":"Bearer","refresh_token":"next","expires_in":`+expiresIn+`}`))
			store := NewMemoryTokenStore()
			handler := NewOAuthHandler(OAuthConfig{
				ClientID:              "client",
				RedirectURI:           "http://127.0.0.1:33418/callback",
				TokenStore:            store,
				AuthServerMetadataURL: server.URL + "/.well-known/oauth-authorization-server",
			})

			_, err := handler.GetAuthorizationURL(t.Context(), "st", "")
			require.NoError(t, err)
			start := time.Now()
			require.NoError(t, handler.ProcessAuthorizationResponse(t.Context(), "CODE", "st", ""))

			saved, err := store.GetToken(t.Context())
			require.NoError(t, err)
			assert.Equal(t, "new-access", saved.AccessToken)
			assert.Equal(t, want, saved.ExpiresIn)
			lifetime := time.Duration(want) * time.Second
			assert.WithinRange(t, saved.ExpiresAt, start.Add(lifetime), time.Now().Add(lifetime))

			// Once that lifetime is over, the token is refreshed.
			saved.ExpiresAt = saved.ExpiresAt.Add(-lifetime)
			assert.True(t, saved.needsRefresh())
		})
	}
}

// An expires_in that can't be read leaves the expiry to expires_at.
func TestOAuthHandler_RefreshUsesExpiresAtWithUnreadableExpiresIn(t *testing.T) {
	at := time.Unix(1794307530, 0)
	server := newRefreshServer(t, answer(
		`{"access_token":"new-access","token_type":"Bearer","refresh_token":"next","expires_in":"soon","expires_at":1794307530}`))
	handler, store := newRefreshTestHandler(t, server)

	_, err := handler.GetAuthorizationHeader(t.Context())
	require.NoError(t, err)

	saved, err := store.GetToken(t.Context())
	require.NoError(t, err)
	assert.True(t, at.Equal(saved.ExpiresAt), "ExpiresAt = %v, want %v", saved.ExpiresAt, at)
}

package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingSessionIdManager struct {
	InsecureStatefulSessionIdManager
	generated []string
}

func (m *recordingSessionIdManager) Generate() string {
	id := m.InsecureStatefulSessionIdManager.Generate()
	m.generated = append(m.generated, id)
	return id
}

type fixedSessionIdManager struct {
	StatelessGeneratingSessionIdManager
	id         string
	terminated bool
}

func (m *fixedSessionIdManager) Generate() string { return m.id }

func (m *fixedSessionIdManager) Terminate(string) (bool, error) {
	m.terminated = true
	return false, nil
}

func postInitialize(handler http.Handler, params string) *httptest.ResponseRecorder {
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":` + params + `}`
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

const (
	validInitializeParams   = `{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"c","version":"1"}}`
	invalidInitializeParams = `{"protocolVersion":5}`
)

func countSessions(s *MCPServer) int {
	n := 0
	s.sessions.Range(func(_, _ any) bool { n++; return true })
	return n
}

func TestStreamableHTTP_FailedInitializeCreatesNoSession(t *testing.T) {
	rejecting := func() *Hooks {
		hooks := &Hooks{}
		hooks.AddOnRequestInitialization(func(context.Context, any, any) error {
			return errors.New("rejected")
		})
		return hooks
	}
	tests := []struct {
		name   string
		hooks  *Hooks
		params string
		opts   []StreamableHTTPOption
	}{
		{name: "invalid params", hooks: &Hooks{}, params: invalidInitializeParams},
		{name: "rejected by a hook", hooks: rejecting(), params: validInitializeParams},
		{
			name: "event store", hooks: &Hooks{}, params: invalidInitializeParams,
			opts: []StreamableHTTPOption{WithEventStore(NewInMemoryEventStore())},
		},
		{
			name: "idle TTL and session owner", hooks: &Hooks{}, params: invalidInitializeParams,
			opts: []StreamableHTTPOption{
				WithSessionIdleTTL(time.Hour),
				WithSessionOwner(func(*http.Request) string { return "alice" }),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registered := 0
			tt.hooks.AddOnRegisterSession(func(context.Context, ClientSession) { registered++ })
			srv := NewMCPServer("test", "1.0.0", WithHooks(tt.hooks))
			mgr := &recordingSessionIdManager{}
			handler := NewStreamableHTTPServer(srv, append(tt.opts, WithSessionIdManager(mgr))...)
			t.Cleanup(func() { _ = handler.Shutdown(t.Context()) })

			rec := postInitialize(handler, tt.params)

			assert.Contains(t, rec.Body.String(), `"error"`)
			assert.Empty(t, rec.Header().Get(HeaderKeySessionID))
			assert.Zero(t, registered)
			assert.Zero(t, countSessions(srv))

			require.Len(t, mgr.generated, 1)
			id := mgr.generated[0]
			terminated, err := mgr.Validate(id)
			require.NoError(t, err)
			assert.True(t, terminated)
			_, active := handler.activeSessions.Load(id)
			assert.False(t, active)
			_, tracked := handler.sessionLastActive.Load(id)
			assert.False(t, tracked)
			_, owned := handler.sessionOwners.load(id)
			assert.False(t, owned)
		})
	}
}

// A notification sent before the failure has already put the session ID on the
// response, so the ID must at least stop working.
func TestStreamableHTTP_FailedInitializeAfterNotification(t *testing.T) {
	var srv *MCPServer
	hooks := &Hooks{}
	hooks.AddOnRequestInitialization(func(ctx context.Context, _ any, _ any) error {
		_ = srv.SendNotificationToClient(ctx, "notifications/message", map[string]any{"level": "info", "data": "no"})
		return errors.New("rejected")
	})
	srv = NewMCPServer("test", "1.0.0", WithHooks(hooks))
	mgr := &recordingSessionIdManager{}
	store := NewInMemoryEventStore()
	handler := NewStreamableHTTPServer(srv, WithSessionIdManager(mgr), WithEventStore(store))

	rec := postInitialize(handler, validInitializeParams)

	assert.Contains(t, rec.Body.String(), "notifications/message")
	assert.Contains(t, rec.Body.String(), `"error"`)
	assert.Zero(t, countSessions(srv))
	require.Len(t, mgr.generated, 1)
	terminated, err := mgr.Validate(mgr.generated[0])
	require.NoError(t, err)
	assert.True(t, terminated)
	streams := 0
	handler.resumableStreams.Range(func(_, _ any) bool { streams++; return true })
	assert.Zero(t, streams)
	store.mu.Lock()
	defer store.mu.Unlock()
	assert.Empty(t, store.sessions)
}

func TestStreamableHTTP_FailedInitializeEndsGETOpenedMeanwhile(t *testing.T) {
	for name, opts := range map[string][]StreamableHTTPOption{
		"plain":       nil,
		"event store": {WithEventStore(NewInMemoryEventStore())},
	} {
		t.Run(name, func(t *testing.T) {
			var srv *MCPServer
			fail := make(chan struct{})
			hooks := &Hooks{}
			hooks.AddOnRequestInitialization(func(ctx context.Context, _ any, _ any) error {
				_ = srv.SendNotificationToClient(ctx, "notifications/message", map[string]any{"level": "info", "data": "no"})
				select {
				case <-fail:
				case <-ctx.Done():
				}
				return errors.New("rejected")
			})
			srv = NewMCPServer("test", "1.0.0", WithHooks(hooks))
			mgr := &recordingSessionIdManager{}
			handler := NewStreamableHTTPServer(srv, append(opts,
				WithSessionIdManager(mgr),
				WithSessionOwner(func(*http.Request) string { return "alice" }),
			)...)
			ts := httptest.NewServer(handler)
			t.Cleanup(ts.Close)

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			t.Cleanup(cancel)
			do := func(method, sessionID, body string) *http.Response {
				req, err := http.NewRequestWithContext(ctx, method, ts.URL, strings.NewReader(body))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json, text/event-stream")
				if sessionID != "" {
					req.Header.Set(HeaderKeySessionID, sessionID)
				}
				resp, err := ts.Client().Do(req)
				require.NoError(t, err)
				t.Cleanup(func() { _ = resp.Body.Close() })
				return resp
			}

			initialize := do(http.MethodPost, "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":`+validInitializeParams+`}`)
			id := initialize.Header.Get(HeaderKeySessionID)
			require.NotEmpty(t, id)
			get := do(http.MethodGet, id, "")
			require.Equal(t, http.StatusOK, get.StatusCode)

			close(fail)
			body, err := io.ReadAll(initialize.Body)
			require.NoError(t, err)
			assert.Contains(t, string(body), `"error"`)
			_, err = io.ReadAll(get.Body)
			require.NoError(t, err, "the GET stream must end with the session")

			assert.Zero(t, countSessions(srv))
			terminated, err := mgr.Validate(id)
			require.NoError(t, err)
			assert.True(t, terminated)
			assert.Equal(t, http.StatusNotFound, do(http.MethodPost, id, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`).StatusCode)
		})
	}
}

// endingSessionIdManager ends the session right after the first check of its ID.
type endingSessionIdManager struct {
	InsecureStatefulSessionIdManager
	once sync.Once
	end  func()
	// forget reports an ended session as unknown rather than terminated.
	forget bool
}

func (m *endingSessionIdManager) Validate(sessionID string) (bool, error) {
	terminated, err := m.InsecureStatefulSessionIdManager.Validate(sessionID)
	m.once.Do(m.end)
	if terminated && m.forget {
		return false, errors.New("session not found")
	}
	return terminated, err
}

func TestStreamableHTTP_GETKeepsJoinedSessionWhenLookupFails(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0")
	mgr := &endingSessionIdManager{end: func() {}, forget: true}
	handler := NewStreamableHTTPServer(srv, WithSessionIdManager(mgr))
	id := postInitialize(handler, validInitializeParams).Header().Get(HeaderKeySessionID)
	require.Equal(t, 1, countSessions(srv))
	mgr.once = sync.Once{}
	mgr.end = func() { mgr.terminated.Store(id, true) }

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/mcp", nil)
	req.Header.Set(HeaderKeySessionID, id)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, 1, countSessions(srv))
}

func TestStreamableHTTP_GETRacingWithSessionEndLeavesNoSession(t *testing.T) {
	ends := map[string]func(*StreamableHTTPServer, SessionIdManager, string){
		"failed initialize": func(h *StreamableHTTPServer, mgr SessionIdManager, id string) {
			h.discardFailedSession(t.Context(), mgr, id)
		},
		"delete": func(h *StreamableHTTPServer, _ SessionIdManager, id string) {
			req := httptest.NewRequest(http.MethodDelete, "/mcp", nil)
			req.Header.Set(HeaderKeySessionID, id)
			h.ServeHTTP(httptest.NewRecorder(), req)
		},
	}
	for name, end := range ends {
		for i := range 4 {
			resumable, forget := i&1 != 0, i&2 != 0
			t.Run(fmt.Sprintf("%s/event store %t/forgets ID %t", name, resumable, forget), func(t *testing.T) {
				mgr := &endingSessionIdManager{forget: forget}
				opts := []StreamableHTTPOption{WithSessionIdManager(mgr)}
				if resumable {
					opts = append(opts, WithEventStore(NewInMemoryEventStore()))
				}
				srv := NewMCPServer("test", "1.0.0")
				handler := NewStreamableHTTPServer(srv, opts...)
				id := mgr.Generate()
				mgr.end = func() { end(handler, mgr, id) }

				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/mcp", nil)
				req.Header.Set("Accept", "text/event-stream")
				req.Header.Set(HeaderKeySessionID, id)
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)

				assert.Equal(t, http.StatusNotFound, rec.Code)
				assert.Zero(t, countSessions(srv))
				_, active := handler.activeSessions.Load(id)
				assert.False(t, active)
			})
		}
	}
}

func TestStreamableHTTP_FailedInitializeKeepsLiveSessionWithSameID(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0")
	mgr := &fixedSessionIdManager{id: idPrefix + "3e7c1f0a-6f0b-4f5e-9d53-0d6c6f0f7a11"}
	handler := NewStreamableHTTPServer(srv, WithSessionIdManager(mgr))

	rec := postInitialize(handler, validInitializeParams)
	require.Equal(t, mgr.id, rec.Header().Get(HeaderKeySessionID))
	require.Equal(t, 1, countSessions(srv))

	rec = postInitialize(handler, invalidInitializeParams)
	assert.Empty(t, rec.Header().Get(HeaderKeySessionID))
	assert.Equal(t, 1, countSessions(srv))
	assert.False(t, mgr.terminated)
}

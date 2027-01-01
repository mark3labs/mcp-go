package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// mockProtocolTransport implements transport.Interface for testing protocol negotiation
type mockProtocolTransport struct {
	responses           map[string]string
	notificationHandler func(mcp.JSONRPCNotification)
	started             bool
	closed              bool
}

func (m *mockProtocolTransport) Start(ctx context.Context) error {
	m.started = true
	return nil
}

func (m *mockProtocolTransport) SendRequest(ctx context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	responseStr, ok := m.responses[request.Method]
	if !ok {
		return nil, fmt.Errorf("no mock response for method %s", request.Method)
	}

	return transport.NewJSONRPCResultResponse(request.ID, json.RawMessage(responseStr)), nil
}

func (m *mockProtocolTransport) SendNotification(ctx context.Context, notification mcp.JSONRPCNotification) error {
	return nil
}

func (m *mockProtocolTransport) SetNotificationHandler(handler func(notification mcp.JSONRPCNotification)) {
	m.notificationHandler = handler
}

func (m *mockProtocolTransport) Close() error {
	m.closed = true
	return nil
}

func (m *mockProtocolTransport) GetSessionId() string {
	return "mock-session"
}

func TestProtocolVersionNegotiation(t *testing.T) {
	tests := []struct {
		name          string
		serverVersion string
		expectError   bool
		errorContains string
	}{
		{
			name:          "supported latest version",
			serverVersion: mcp.LATEST_PROTOCOL_VERSION,
			expectError:   false,
		},
		{
			name:          "supported older version 2025-03-26",
			serverVersion: "2025-03-26",
			expectError:   false,
		},
		{
			name:          "supported older version 2024-11-05",
			serverVersion: "2024-11-05",
			expectError:   false,
		},
		{
			name:          "unsupported version",
			serverVersion: "2023-01-01",
			expectError:   true,
			errorContains: "unsupported protocol version",
		},
		{
			name:          "unsupported future version",
			serverVersion: "2030-01-01",
			expectError:   true,
			errorContains: "unsupported protocol version",
		},
		{
			name:          "empty protocol version",
			serverVersion: "",
			expectError:   true,
			errorContains: "unsupported protocol version",
		},
		{
			name:          "malformed protocol version - invalid format",
			serverVersion: "not-a-date",
			expectError:   true,
			errorContains: "unsupported protocol version",
		},
		{
			name:          "malformed protocol version - partial date",
			serverVersion: "2025-06",
			expectError:   true,
			errorContains: "unsupported protocol version",
		},
		{
			name:          "malformed protocol version - just numbers",
			serverVersion: "20250618",
			expectError:   true,
			errorContains: "unsupported protocol version",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create mock transport that returns specific version
			mockTransport := &mockProtocolTransport{
				responses: map[string]string{
					"initialize": fmt.Sprintf(`{
						"protocolVersion": "%s",
						"capabilities": {},
						"serverInfo": {"name": "test", "version": "1.0"}
					}`, tt.serverVersion),
				},
			}

			client := NewClient(mockTransport)

			_, err := client.Initialize(t.Context(), mcp.InitializeRequest{
				Params: mcp.InitializeParams{
					ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
					ClientInfo:      mcp.Implementation{Name: "test-client", Version: "1.0"},
					Capabilities:    mcp.ClientCapabilities{},
				},
			})

			if tt.expectError {
				if err == nil {
					t.Errorf("expected error but got none")
				} else if !strings.Contains(err.Error(), tt.errorContains) {
					t.Errorf("expected error containing %q, got %q", tt.errorContains, err.Error())
				}
				// Verify it's the correct error type
				if !mcp.IsUnsupportedProtocolVersion(err) {
					t.Errorf("expected UnsupportedProtocolVersionError, got %T", err)
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				// Verify the protocol version was stored
				if client.protocolVersion != tt.serverVersion {
					t.Errorf("expected protocol version %q, got %q", tt.serverVersion, client.protocolVersion)
				}
			}
		})
	}
}

// mockHTTPTransport implements both transport.Interface and transport.HTTPConnection
type mockHTTPTransport struct {
	mockProtocolTransport
	protocolVersion string
}

func (m *mockHTTPTransport) SetProtocolVersion(version string) {
	m.protocolVersion = version
}

func TestProtocolVersionHeaderSetting(t *testing.T) {
	// Create mock HTTP transport
	mockTransport := &mockHTTPTransport{
		mockProtocolTransport: mockProtocolTransport{
			responses: map[string]string{
				"initialize": fmt.Sprintf(`{
					"protocolVersion": "%s",
					"capabilities": {},
					"serverInfo": {"name": "test", "version": "1.0"}
				}`, mcp.LATEST_PROTOCOL_VERSION),
			},
		},
	}

	client := NewClient(mockTransport)

	_, err := client.Initialize(t.Context(), mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
			ClientInfo:      mcp.Implementation{Name: "test-client", Version: "1.0"},
			Capabilities:    mcp.ClientCapabilities{},
		},
	})

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify SetProtocolVersion was called on HTTP transport
	if mockTransport.protocolVersion != mcp.LATEST_PROTOCOL_VERSION {
		t.Errorf("expected SetProtocolVersion to be called with %q, got %q",
			mcp.LATEST_PROTOCOL_VERSION, mockTransport.protocolVersion)
	}
}

func TestUnsupportedProtocolVersionError_Is(t *testing.T) {
	// Test that errors.Is works correctly with UnsupportedProtocolVersionError
	err1 := mcp.UnsupportedProtocolVersionError{Version: "2023-01-01"}
	err2 := mcp.UnsupportedProtocolVersionError{Version: "2024-01-01"}

	// Test Is method
	if !err1.Is(err2) {
		t.Error("expected UnsupportedProtocolVersionError.Is to return true for same error type")
	}

	// Test with different error type
	otherErr := fmt.Errorf("some other error")
	if err1.Is(otherErr) {
		t.Error("expected UnsupportedProtocolVersionError.Is to return false for different error type")
	}

	// Test IsUnsupportedProtocolVersion helper
	if !mcp.IsUnsupportedProtocolVersion(err1) {
		t.Error("expected IsUnsupportedProtocolVersion to return true")
	}
	if mcp.IsUnsupportedProtocolVersion(otherErr) {
		t.Error("expected IsUnsupportedProtocolVersion to return false for different error type")
	}
}

// TestWithRequestClientCapabilities verifies that a request declares the
// capabilities on its context in place of the client's own.
func TestWithRequestClientCapabilities(t *testing.T) {
	own := mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapability{}}
	samplingOnly := mcp.ClientCapabilities{Sampling: &mcp.SamplingCapability{}}
	tests := []struct {
		name     string
		version  string
		ctx      func(context.Context) context.Context
		wantMeta bool
		want     mcp.ClientCapabilities
	}{
		{"client capabilities by default", mcp.ProtocolVersion20260728, func(ctx context.Context) context.Context { return ctx }, true, own},
		{"context capabilities replace them", mcp.ProtocolVersion20260728, func(ctx context.Context) context.Context {
			return WithRequestClientCapabilities(ctx, samplingOnly)
		}, true, samplingOnly},
		{"an empty override declares none", mcp.ProtocolVersion20260728, func(ctx context.Context) context.Context {
			return WithRequestClientCapabilities(ctx, mcp.ClientCapabilities{})
		}, true, mcp.ClientCapabilities{}},
		{"legacy connections carry no _meta", mcp.ProtocolVersion20251125, func(ctx context.Context) context.Context {
			return WithRequestClientCapabilities(ctx, samplingOnly)
		}, false, mcp.ClientCapabilities{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := &initialRoundTripTransport{result: json.RawMessage(`{"content":[]}`)}
			c := NewClient(tr, WithClientCapabilities(own))
			c.initialized.Store(true)
			c.protocolVersion = tt.version

			if _, err := c.CallTool(tt.ctx(t.Context()), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "tool"}}); err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			var sent struct {
				Meta map[string]json.RawMessage `json:"_meta"`
			}
			if err := json.Unmarshal(tr.params, &sent); err != nil {
				t.Fatalf("decode params %s: %v", tr.params, err)
			}
			raw, ok := sent.Meta[mcp.MetaKeyClientCapabilities]
			if ok != tt.wantMeta {
				t.Fatalf("clientCapabilities in _meta = %v, want %v (params %s)", ok, tt.wantMeta, tr.params)
			}
			if !tt.wantMeta {
				return
			}
			want, err := json.Marshal(tt.want)
			if err != nil {
				t.Fatalf("marshal want: %v", err)
			}
			if string(raw) != string(want) {
				t.Errorf("clientCapabilities = %s, want %s", raw, want)
			}
		})
	}
}

type legacyOnlyDiscoverRejectTransport struct {
	supportedVersions []string
	initCalled        bool
	initVersion       string
}

func (m *legacyOnlyDiscoverRejectTransport) Start(ctx context.Context) error { return nil }
func (m *legacyOnlyDiscoverRejectTransport) Close() error                    { return nil }
func (m *legacyOnlyDiscoverRejectTransport) SendNotification(ctx context.Context, notification mcp.JSONRPCNotification) error {
	return nil
}
func (m *legacyOnlyDiscoverRejectTransport) SetNotificationHandler(handler func(notification mcp.JSONRPCNotification)) {
}
func (m *legacyOnlyDiscoverRejectTransport) GetSessionId() string { return "" }
func (m *legacyOnlyDiscoverRejectTransport) SendRequest(ctx context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	switch request.Method {
	case "server/discover":
		return &transport.JSONRPCResponse{
			JSONRPC: mcp.JSONRPC_VERSION,
			ID:      request.ID,
			Error: &mcp.JSONRPCErrorDetails{
				Code:    mcp.UNSUPPORTED_PROTOCOL_VERSION,
				Message: "Unsupported protocol version",
				Data: map[string]any{
					"supported": m.supportedVersions,
				},
			},
		}, nil
	case "initialize":
		m.initCalled = true
		b, _ := json.Marshal(request.Params)
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(b, &p)
		m.initVersion = p.ProtocolVersion
		res := json.RawMessage(fmt.Sprintf(`{
			"protocolVersion": "%s",
			"capabilities": {},
			"serverInfo": {"name": "legacy-only", "version": "1.0"}
		}`, p.ProtocolVersion))
		return &transport.JSONRPCResponse{
			JSONRPC: mcp.JSONRPC_VERSION,
			ID:      request.ID,
			Result:  res,
		}, nil
	default:
		return nil, fmt.Errorf("unexpected method: %s", request.Method)
	}
}

func TestInitialize_LegacyFallbackOnUnsupportedProtocolVersion(t *testing.T) {
	t.Run("falls back to legacy initialize when server advertises only legacy versions", func(t *testing.T) {
		tr := &legacyOnlyDiscoverRejectTransport{
			supportedVersions: []string{"2025-11-25", "2025-06-18", "2025-03-26"},
		}
		c := NewClient(tr)
		res, err := c.Initialize(t.Context(), mcp.InitializeRequest{
			Params: mcp.InitializeParams{
				ClientInfo: mcp.Implementation{Name: "test-client", Version: "1.0"},
			},
		})
		if err != nil {
			t.Fatalf("Initialize() unexpected error: %v", err)
		}
		if !tr.initCalled {
			t.Fatal("expected legacy initialize handshake to be called")
		}
		if tr.initVersion != "2025-11-25" || res.ProtocolVersion != "2025-11-25" {
			t.Errorf("got initVersion=%q, result.ProtocolVersion=%q; want 2025-11-25", tr.initVersion, res.ProtocolVersion)
		}
	})

	t.Run("uses mutually supported older legacy version during fallback", func(t *testing.T) {
		tr := &legacyOnlyDiscoverRejectTransport{
			supportedVersions: []string{"2025-03-26"},
		}
		c := NewClient(tr)
		res, err := c.Initialize(t.Context(), mcp.InitializeRequest{
			Params: mcp.InitializeParams{
				ClientInfo: mcp.Implementation{Name: "test-client", Version: "1.0"},
			},
		})
		if err != nil {
			t.Fatalf("Initialize() unexpected error: %v", err)
		}
		if !tr.initCalled {
			t.Fatal("expected legacy initialize handshake to be called")
		}
		if tr.initVersion != "2025-03-26" || res.ProtocolVersion != "2025-03-26" {
			t.Errorf("got initVersion=%q, result.ProtocolVersion=%q; want 2025-03-26", tr.initVersion, res.ProtocolVersion)
		}
	})

	t.Run("returns error without legacy fallback when no version is mutually supported", func(t *testing.T) {
		tr := &legacyOnlyDiscoverRejectTransport{
			supportedVersions: []string{"2099-01-01"},
		}
		c := NewClient(tr)
		_, err := c.Initialize(t.Context(), mcp.InitializeRequest{
			Params: mcp.InitializeParams{
				ClientInfo: mcp.Implementation{Name: "test-client", Version: "1.0"},
			},
		})
		if err == nil {
			t.Fatal("expected error when no protocol version is mutually supported")
		}
		if !mcp.IsUnsupportedProtocolVersion(err) {
			t.Errorf("expected UnsupportedProtocolVersionError, got %T: %v", err, err)
		}
		if tr.initCalled {
			t.Error("legacy initialize should not be called when no version is mutually supported")
		}
	})

	t.Run("does not fall back to legacy when server advertises an unsupported modern version alongside a legacy version", func(t *testing.T) {
		tr := &legacyOnlyDiscoverRejectTransport{
			supportedVersions: []string{"2099-01-01", "2025-06-18"},
		}
		c := NewClient(tr)
		_, err := c.Initialize(t.Context(), mcp.InitializeRequest{
			Params: mcp.InitializeParams{
				ClientInfo: mcp.Implementation{Name: "test-client", Version: "1.0"},
			},
		})
		if err == nil {
			t.Fatal("expected error when server advertises a modern version")
		}
		if !mcp.IsUnsupportedProtocolVersion(err) {
			t.Errorf("expected UnsupportedProtocolVersionError, got %T: %v", err, err)
		}
		if tr.initCalled {
			t.Error("legacy initialize must not be called when server advertises any modern version")
		}
	})
}

// TestRequestClientCapabilitiesGateMRTRElicitation verifies that a
// per-request capability override gates multi round-trip elicitation the same
// way it is declared in the request's _meta: a caller that omits elicitation
// does not have the client's handler invoked for a URL request, while a caller
// that declares URL elicitation does.
func TestRequestClientCapabilitiesGateMRTRElicitation(t *testing.T) {
	urlRequest := mcp.NewElicitationInputRequest(mcp.ElicitationParams{
		Mode:          mcp.ElicitationModeURL,
		Message:       "Sign in",
		ElicitationID: "e1",
		URL:           "https://example.com/login",
	})
	callerURL := WithRequestClientCapabilities(t.Context(), mcp.ClientCapabilities{
		Elicitation: &mcp.ElicitationCapability{URL: &struct{}{}},
	})
	callerNone := WithRequestClientCapabilities(t.Context(), mcp.ClientCapabilities{})

	tests := []struct {
		name    string
		ctx     context.Context
		wantErr bool
	}{
		{"caller omitted elicitation", callerNone, true},
		{"caller declared url elicitation", callerURL, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := &mockElicitationHandler{result: &mcp.ElicitationResult{}}
			c := &Client{
				protocolVersion: mcp.ProtocolVersion20260728,
				// The client itself declared URL elicitation; the
				// per-request override is what must decide.
				clientCapabilities: mcp.ClientCapabilities{
					Elicitation: &mcp.ElicitationCapability{URL: &struct{}{}},
				},
				elicitationHandler: handler,
			}
			_, err := c.fulfillInputRequest(tt.ctx, urlRequest)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected an error for a caller that declared no elicitation")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

type reinitializingTransport struct {
	legacyOnlyDiscoverRejectTransport
	version     string
	wireVersion string
	initParams  string
	fail        bool
}

func (tr *reinitializingTransport) SetProtocolVersion(version string) { tr.version = version }

func (tr *reinitializingTransport) SendRequest(ctx context.Context, req transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	if req.Method == "server/discover" && tr.supportedVersions == nil {
		return transport.NewJSONRPCResultResponse(req.ID, json.RawMessage(`{"supportedVersions":["2026-07-28"],"capabilities":{}}`)), nil
	}
	if req.Method == "initialize" {
		tr.wireVersion = tr.version
		params, err := json.Marshal(req.Params)
		if err != nil {
			return nil, err
		}
		tr.initParams = string(params)
		if tr.fail {
			return nil, fmt.Errorf("legacy handshake failed")
		}
	}
	return tr.legacyOnlyDiscoverRejectTransport.SendRequest(ctx, req)
}

func TestReinitializeLegacyWireVersion(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail=%t", fail), func(t *testing.T) {
			tr := &reinitializingTransport{fail: fail}
			c := NewClient(tr)
			req := mcp.InitializeRequest{}
			if _, err := c.Initialize(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if tr.version != "2026-07-28" {
				t.Fatalf("initial version = %q", tr.version)
			}
			tr.supportedVersions = []string{"2025-03-26"}
			_, err := c.Initialize(t.Context(), req)
			if (err != nil) != fail {
				t.Fatalf("unexpected reinitialization error: %v", err)
			}
			if tr.wireVersion != "2025-03-26" || strings.Contains(tr.initParams, `"_meta"`) {
				t.Errorf("wire version = %q, params = %s", tr.wireVersion, tr.initParams)
			}
			want := "2025-03-26"
			if fail {
				want = "2026-07-28"
			}
			if c.protocolVersion != want || tr.version != want {
				t.Errorf("client = %q, transport = %q; want %q", c.protocolVersion, tr.version, want)
			}
		})
	}
}

func TestLegacyFallbackNotificationFailure(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var probes, deletes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				session := r.Header.Get(transport.HeaderKeySessionID)
				version := r.Header.Get(transport.HeaderKeyProtocolVersion)
				if r.Method == http.MethodDelete {
					assert.Equal(t, "legacy", session)
					assert.Equal(t, "2025-03-26", version)
					deletes.Add(1)
					w.WriteHeader(http.StatusNoContent)
					return
				}
				var req struct {
					ID     json.RawMessage
					Method string
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch req.Method {
				case "server/discover":
					if probes.Add(1) == 1 {
						fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"supportedVersions":["2026-07-28"],"capabilities":{"tools":{}}}}`, req.ID)
					} else {
						fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":%d,"message":"Unsupported protocol version","data":{"supported":["2025-03-26"]}}}`, req.ID, mcp.UNSUPPORTED_PROTOCOL_VERSION)
					}
				case "initialize":
					w.Header().Set(transport.HeaderKeySessionID, "legacy")
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-03-26","capabilities":{}}}`, req.ID)
				case "notifications/initialized":
					assert.Equal(t, "legacy", session)
					w.WriteHeader(status)
				case "tools/list":
					assert.Empty(t, session)
					assert.Equal(t, "2026-07-28", version)
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[]}}`, req.ID)
				default:
					t.Errorf("unexpected method %s", req.Method)
				}
			}))
			defer srv.Close()
			tr, err := transport.NewStreamableHTTP(srv.URL)
			require.NoError(t, err)
			c := NewClient(transport.NewLogging(tr, nil))
			require.NoError(t, c.Start(t.Context()))
			defer c.Close()
			_, err = c.Initialize(t.Context(), mcp.InitializeRequest{})
			require.NoError(t, err)
			_, err = c.Initialize(t.Context(), mcp.InitializeRequest{})
			require.ErrorContains(t, err, "failed to send initialized notification")
			assert.Equal(t, "2026-07-28", c.protocolVersion)
			assert.NotNil(t, c.serverCapabilities.Tools)
			assert.Empty(t, tr.GetSessionId())
			_, err = c.ListTools(t.Context(), mcp.ListToolsRequest{})
			assert.NoError(t, err)
			var want int32 = 1
			if status == http.StatusNotFound {
				want = 0
			}
			assert.Equal(t, want, deletes.Load())
			require.NoError(t, c.Close())
			assert.Equal(t, want, deletes.Load())
		})
	}
}

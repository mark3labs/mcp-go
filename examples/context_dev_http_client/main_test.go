package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func TestRun(t *testing.T) {
	tests := []struct {
		name, answer, output, wantErr string
		mode                          string
		wantCalls                     int32
	}{
		{name: "confirmed", answer: "y\n", output: "# Example Domain (mock)", wantCalls: 1},
		{name: "modern protocol", answer: "y\n", output: "# Example Domain (mock)", mode: "modern", wantCalls: 1},
		{name: "structured content", answer: "Y\n", output: `"markdown":"mock"`, mode: "structured", wantCalls: 1},
		{name: "null content", answer: "y\n", mode: "null", wantErr: "scrape returned no text or structured content", wantCalls: 1},
		{name: "declined", answer: "n\n", output: "Skipped tool call."},
		{name: "blank", answer: "\n", output: "Skipped tool call."},
		{name: "EOF", output: "Skipped tool call."},
		{name: "missing scrape", answer: "y\n", mode: "missing", wantErr: `did not advertise "scrape"`},
		{name: "tool error", answer: "y\n", mode: "error", wantErr: "scrape reported a tool error: \"mock failure\"", wantCalls: 1},
		{name: "call timeout", answer: "y\n", mode: "timeout", wantErr: "call scrape:", wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls, otherCalls, deletes, modernCalls atomic.Int32
			s := server.NewMCPServer("Offline fixture", "1.0.0")
			s.AddTool(mcp.NewTool("search"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				otherCalls.Add(1)
				return mcp.NewToolResultError("search should not be called"), nil
			})
			if tt.mode != "missing" {
				s.AddTool(mcp.NewTool("scrape"), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					calls.Add(1)
					args, err := json.Marshal(req.GetRawArguments())
					if assert.NoError(t, err) {
						assert.JSONEq(t, `{"url":"https://example.com/","formats":["markdown"]}`, string(args))
					}
					switch tt.mode {
					case "error":
						return mcp.NewToolResultError("mock failure"), nil
					case "timeout":
						<-ctx.Done()
						return nil, ctx.Err()
					case "structured":
						return &mcp.CallToolResult{Content: []mcp.Content{}, StructuredContent: map[string]string{"markdown": "mock"}}, nil
					case "null":
						return &mcp.CallToolResult{Content: []mcp.Content{mcp.NewTextContent(" ")}, RawStructuredContent: json.RawMessage("null")}, nil
					default:
						return mcp.NewToolResultText("# Example Domain (mock)\x1b[0m"), nil
					}
				})
			}
			version := mcp.LATEST_LEGACY_PROTOCOL_VERSION
			if tt.mode == "modern" {
				version = mcp.LATEST_PROTOCOL_VERSION
			}
			handler := server.NewStreamableHTTPServer(s, server.WithStreamableHTTPProtocolVersions(version))
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Empty(t, r.Header.Get("Authorization"))
				if tt.mode == "modern" && r.Header.Get("Mcp-Method") == "tools/call" {
					modernCalls.Add(1)
					assert.Equal(t, version, r.Header.Get("Mcp-Protocol-Version"))
					assert.Empty(t, r.Header.Get("Mcp-Session-Id"))
				}
				if r.Method == http.MethodDelete {
					deletes.Add(1)
					assert.NotEmpty(t, r.Header.Get("Mcp-Session-Id"))
				}
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(ts.Close)

			var out bytes.Buffer
			args := []string{"-endpoint", ts.URL}
			if tt.mode == "timeout" {
				args = append(args, "-timeout", "500ms")
			}
			err := run(t.Context(), strings.NewReader(tt.answer), &out, args)
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
			if tt.mode == "timeout" {
				require.ErrorIs(t, err, context.DeadlineExceeded)
			}
			assert.Contains(t, out.String(), "Discovered tools:\n")
			assert.Contains(t, out.String(), `"search"`)
			if tt.output != "" {
				assert.Contains(t, out.String(), tt.output)
			}
			assert.NotContains(t, out.String(), "\x1b")
			assert.Equal(t, tt.wantCalls, calls.Load())
			assert.Zero(t, otherCalls.Load())
			if tt.mode == "modern" {
				assert.EqualValues(t, 1, modernCalls.Load())
				assert.Zero(t, deletes.Load())
			} else {
				assert.EqualValues(t, 1, deletes.Load())
			}
		})
	}
}

func TestRunRequiresExplicitEndpoint(t *testing.T) {
	for _, endpoint := range []string{"", "ftp://example.com", "https://user@example.com"} {
		t.Run(endpoint, func(t *testing.T) {
			var out bytes.Buffer
			err := run(t.Context(), strings.NewReader("y\n"), &out, []string{"-endpoint", endpoint})
			require.ErrorContains(t, err, "provide an HTTP(S) -endpoint")
		})
	}
}

package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

type unwrappingResponseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (w *unwrappingResponseWriter) WriteHeader(code int) {
	w.statusCode = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *unwrappingResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

type customFlushUnwrappingWriter struct {
	http.ResponseWriter
	flushed bool
}

func (w *customFlushUnwrappingWriter) Flush() {
	w.flushed = true
}

func (w *customFlushUnwrappingWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

type flushErrorResponseWriter struct {
	http.ResponseWriter
	flushed bool
}

func (w *flushErrorResponseWriter) FlushError() error {
	w.flushed = true
	return nil
}

type cyclicUnwrappingWriter struct {
	http.ResponseWriter
}

func (w *cyclicUnwrappingWriter) Unwrap() http.ResponseWriter {
	return w
}

func TestStreamableHTTP_UnwrappingMiddlewareSupportsStreaming(t *testing.T) {
	t.Run("GET SSE stream succeeds through Unwrap middleware", func(t *testing.T) {
		mcpServer := NewMCPServer("test-server", "1.0.0")
		handler := NewStreamableHTTPServer(mcpServer)
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(&unwrappingResponseWriter{ResponseWriter: w}, r)
		}))
		defer ts.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, nil)
		require.NoError(t, err)
		req.Header.Set("Accept", "text/event-stream")

		resp, err := ts.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")
	})

	t.Run("subscriptions/listen streams through Unwrap middleware", func(t *testing.T) {
		mcpServer := NewMCPServer("test-server", "1.0.0", WithToolCapabilities(true))
		handler := NewStreamableHTTPServer(mcpServer)
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(&unwrappingResponseWriter{ResponseWriter: w}, r)
		}))
		defer ts.Close()

		body, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  mcp.MethodSubscriptionsListen,
			"params": map[string]any{
				"notifications": map[string]any{"toolsListChanged": true},
				"_meta":         modernMeta(),
			},
		})
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL, bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
		req.Header.Set(mcp.HeaderMethod, string(mcp.MethodSubscriptionsListen))

		resp, err := ts.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")

		scanner := bufio.NewScanner(resp.Body)
		var ackLine string
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "data:") {
				ackLine = line
				break
			}
		}
		require.NotEmpty(t, ackLine)
		assert.Contains(t, ackLine, mcp.MethodNotificationSubscriptionsAcknowledged)
	})
}

func TestSSEServer_UnwrappingMiddlewareSupportsStreaming(t *testing.T) {
	mcpServer := NewMCPServer("test-server", "1.0.0")
	sseServer := NewSSEServer(mcpServer)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sseServer.ServeHTTP(&unwrappingResponseWriter{ResponseWriter: w}, r)
	}))
	defer ts.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/sse", nil)
	require.NoError(t, err)

	resp, err := ts.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")

	scanner := bufio.NewScanner(resp.Body)
	var foundEndpoint bool
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), "event: endpoint") {
			foundEndpoint = true
			break
		}
	}
	assert.True(t, foundEndpoint)
}

func TestResolveFlusher_UnwrapPrecedenceAndFallbacks(t *testing.T) {
	t.Run("nested Unwrap reaches underlying Flusher", func(t *testing.T) {
		rec := httptest.NewRecorder()
		wrapped := &unwrappingResponseWriter{
			ResponseWriter: &unwrappingResponseWriter{ResponseWriter: rec},
		}
		adapter := newHTTPResponseWriterAdapter(wrapped)
		require.True(t, adapter.CanStream())
		adapter.Flush()
		assert.True(t, rec.Flushed)
	})

	t.Run("outer Flush takes precedence over Unwrap", func(t *testing.T) {
		rec := httptest.NewRecorder()
		outer := &customFlushUnwrappingWriter{ResponseWriter: rec}
		adapter := newHTTPResponseWriterAdapter(outer)
		require.True(t, adapter.CanStream())
		adapter.Flush()
		assert.True(t, outer.flushed)
		assert.False(t, rec.Flushed)
	})

	t.Run("Unwrap finds FlushError implementation", func(t *testing.T) {
		fe := &flushErrorResponseWriter{
			ResponseWriter: &nonFlushingResponseWriter{ResponseWriter: httptest.NewRecorder()},
		}
		wrapped := &unwrappingResponseWriter{ResponseWriter: fe}
		adapter := newHTTPResponseWriterAdapter(wrapped)
		require.True(t, adapter.CanStream())
		adapter.Flush()
		assert.True(t, fe.flushed)
	})

	t.Run("non-flushing and cyclic Unwrap cannot stream", func(t *testing.T) {
		nonFlushing := &unwrappingResponseWriter{
			ResponseWriter: &nonFlushingResponseWriter{ResponseWriter: httptest.NewRecorder()},
		}
		assert.False(t, newHTTPResponseWriterAdapter(nonFlushing).CanStream())

		cyclic := &cyclicUnwrappingWriter{ResponseWriter: httptest.NewRecorder()}
		assert.False(t, newHTTPResponseWriterAdapter(cyclic).CanStream())
	})
}

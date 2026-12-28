package transport

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestSSEColonlessEvent(t *testing.T) {
	tests := []struct {
		name  string
		reset string
	}{
		{name: "with colon", reset: "event:"},
		{name: "without colon", reset: "event"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			messageReceived := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					w.WriteHeader(http.StatusAccepted)
					close(messageReceived)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "event: endpoint\ndata: /message\n\n")
				w.(http.Flusher).Flush()
				select {
				case <-messageReceived:
					_, _ = fmt.Fprintf(w, "event: ignored\n%s\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n\n", tt.reset)
					w.(http.Flusher).Flush()
				case <-r.Context().Done():
					return
				}
				<-r.Context().Done()
			}))
			t.Cleanup(srv.Close)

			client, err := NewSSE(srv.URL, WithResponseTimeout(time.Second))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			require.NoError(t, client.Start(ctx))
			response, err := client.SendRequest(ctx, JSONRPCRequest{
				JSONRPC: "2.0", ID: mcp.NewRequestId(int64(1)), Method: "ping",
			})
			require.NoError(t, err)
			require.JSONEq(t, "{}", string(response.Result))
		})
	}
}

func TestStreamableHTTPColonlessID(t *testing.T) {
	tests := []struct {
		name  string
		reset string
	}{
		{name: "with colon", reset: "id:"},
		{name: "without colon", reset: "id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var resumes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if r.Method == http.MethodGet {
					resumes.Add(1)
					_, _ = fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n\n")
					return
				}
				_, _ = fmt.Fprintf(w, "retry: 1\nid: old-cursor\n\n%s\n\n", tt.reset)
			}))
			t.Cleanup(srv.Close)
			client, err := NewStreamableHTTP(srv.URL)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, err = client.SendRequest(ctx, JSONRPCRequest{
				JSONRPC: "2.0", ID: mcp.NewRequestId(int64(1)), Method: "ping",
			})
			require.EqualError(t, err, "SSE stream ended without a response")
			require.Zero(t, resumes.Load())
		})
	}
}

func TestSSEEventWhitespacePreserved(t *testing.T) {
	t.Run("legacy SSE ignores event types with significant whitespace", func(t *testing.T) {
		messageReceived := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusAccepted)
				close(messageReceived)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: endpoint\ndata: /message\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-messageReceived:
				// Per the W3C SSE spec, only a single leading U+0020 SPACE after ':'
				// is removed; none of these event types equals "message".
				for _, evt := range []string{"event:  ", "event:  message", "event: message ", "event:\tmessage"} {
					_, _ = fmt.Fprintf(w, "%s\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"error\":{\"code\":-32603,\"message\":\"wrong event\"}}\n\n", evt)
				}
				_, _ = fmt.Fprint(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n\n")
				w.(http.Flusher).Flush()
			case <-r.Context().Done():
				return
			}
			<-r.Context().Done()
		}))
		t.Cleanup(srv.Close)

		client, err := NewSSE(srv.URL, WithResponseTimeout(2*time.Second))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, client.Close()) })
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		require.NoError(t, client.Start(ctx))

		response, err := client.SendRequest(ctx, JSONRPCRequest{
			JSONRPC: "2.0", ID: mcp.NewRequestId(int64(1)), Method: "ping",
		})
		require.NoError(t, err)
		require.Nil(t, response.Error)
		require.JSONEq(t, "{}", string(response.Result))
	})

	t.Run("StreamableHTTP readSSE strips at most one leading space from event", func(t *testing.T) {
		type dispatched struct {
			event string
			data  string
		}
		body := "event: \ndata: a\n\n" +
			"event:  \ndata: b\n\n" +
			"event:  custom \ndata: c\n\n" +
			"event:\tcustom\ndata: d\n\n"

		c := &StreamableHTTP{}
		var got []dispatched
		err := c.readSSE(t.Context(), io.NopCloser(strings.NewReader(body)), func(event, data string) {
			got = append(got, dispatched{event: event, data: data})
		})
		require.NoError(t, err)
		require.Equal(t, []dispatched{
			{event: "message", data: "a"},
			{event: " ", data: "b"},
			{event: " custom ", data: "c"},
			{event: "\tcustom", data: "d"},
		}, got)
	})
}

func TestSSEDataLeadingEmptyLines(t *testing.T) {
	t.Run("StreamableHTTP readSSE preserves empty data events and leading empty data lines", func(t *testing.T) {
		type dispatched struct {
			event string
			data  string
		}
		body := "data:\n\n" +
			"data\n\n" +
			"data:\ndata:\n\n" +
			"data:\ndata: second\n\n" +
			"data\ndata: third\n\n"

		c := &StreamableHTTP{}
		var got []dispatched
		err := c.readSSE(t.Context(), io.NopCloser(strings.NewReader(body)), func(event, data string) {
			got = append(got, dispatched{event: event, data: data})
		})
		require.NoError(t, err)
		require.Equal(t, []dispatched{
			{event: "message", data: ""},
			{event: "message", data: ""},
			{event: "message", data: "\n"},
			{event: "message", data: "\nsecond"},
			{event: "message", data: "\nthird"},
		}, got)
	})

	t.Run("legacy SSE preserves leading newline in multi-line endpoint data", func(t *testing.T) {
		sse := newBareSSE()
		body := "event: endpoint\ndata:\ndata: /wrong\n\n"
		sse.readSSE(io.NopCloser(strings.NewReader(body)), make(chan struct{}), &sync.Once{})
		require.Nil(t, sse.GetEndpoint())
	})

	t.Run("repeated empty data lines count toward maxMessageBytes", func(t *testing.T) {
		payload := strings.Repeat("data:\n", 6) + "\n"

		c := &StreamableHTTP{maxMessageBytes: 4, logger: newBareSSE().logger}
		err := c.readSSE(t.Context(), io.NopCloser(strings.NewReader(payload)), func(string, string) {})
		require.ErrorIs(t, err, ErrMessageTooLarge)

		sse := newBareSSE()
		sse.maxMessageBytes = 4
		var lostErr error
		sse.SetConnectionLostHandler(func(err error) { lostErr = err })
		sse.readSSE(io.NopCloser(strings.NewReader(payload)), make(chan struct{}), &sync.Once{})
		require.ErrorIs(t, lostErr, ErrMessageTooLarge)
	})

	t.Run("unterminated empty data line at EOF does not dispatch", func(t *testing.T) {
		for _, body := range []string{"data:", "data:\n", "data: \n"} {
			c := &StreamableHTTP{}
			calls := 0
			err := c.readSSE(t.Context(), io.NopCloser(strings.NewReader(body)), func(string, string) {
				calls++
			})
			require.NoError(t, err)
			require.Zero(t, calls, "body=%q", body)

			var logBuf bytes.Buffer
			sse := newBareSSE()
			sse.logger = slog.New(slog.NewTextHandler(&logBuf, nil))
			sse.readSSE(io.NopCloser(strings.NewReader(body)), make(chan struct{}), &sync.Once{})
			require.NotContains(t, logBuf.String(), "Error unmarshaling message", "body=%q", body)
		}
	})

	t.Run("empty endpoint event is rejected without closing endpointChan", func(t *testing.T) {
		sse := newBareSSE()
		endpointChan := make(chan struct{})
		sse.readSSE(io.NopCloser(strings.NewReader("event: endpoint\ndata:\n\n")), endpointChan, &sync.Once{})
		require.Nil(t, sse.GetEndpoint())
		select {
		case <-endpointChan:
			t.Fatal("empty endpoint event must not close endpointChan")
		default:
		}

		// A subsequent valid endpoint event still completes handshake cleanly.
		sse2 := newBareSSE()
		endpointChan2 := make(chan struct{})
		body := "event: endpoint\ndata:\n\nevent: endpoint\ndata: /messages\n\n"
		sse2.readSSE(io.NopCloser(strings.NewReader(body)), endpointChan2, &sync.Once{})
		select {
		case <-endpointChan2:
		default:
			t.Fatal("valid endpoint event after empty endpoint event was not processed")
		}
		require.NotNil(t, sse2.GetEndpoint())
		require.Equal(t, "http://127.0.0.1:1/messages", sse2.GetEndpoint().String())
	})
}

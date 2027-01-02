package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	listenEvent7 = "id: 7\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/seven\"}\n\n"
	listenEvent8 = "id: 8\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/eight\"}\n\n"
)

// listenReply is how listenServer answers one GET.
type listenReply struct {
	status  int           // 200 if zero
	body    string        // what the stream sends at once
	hold    time.Duration // how long the stream stays open after that
	breaks  bool          // the stream breaks off, rather than ending cleanly
	refused bool          // the connection fails before any answer
	noSSE   bool          // the answer is JSON, not a stream
}

type listenGET struct {
	at          time.Duration // since the server started
	session     string
	lastEventID string
}

// listenServer is an http.RoundTripper that answers each GET with the next
// reply, and keeps the stream open once it has none left. A POST starts the
// session named in its New-Session header, or else gets a 404. No real
// connection is involved, so that it can run in a synctest bubble, where time
// is fake.
type listenServer struct {
	replies []listenReply
	started time.Time

	mu   sync.Mutex
	gets []listenGET
}

func (s *listenServer) RoundTrip(r *http.Request) (*http.Response, error) {
	resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: r}
	switch {
	case r.Method == http.MethodGet:
		return s.listen(r, resp)
	case r.Header.Get("New-Session") != "":
		resp.Header.Set("Content-Type", "application/json")
		resp.Header.Set(HeaderKeySessionID, r.Header.Get("New-Session"))
		resp.Body = io.NopCloser(strings.NewReader(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	default:
		resp.StatusCode = http.StatusNotFound
	}
	return resp, nil
}

func (s *listenServer) listen(r *http.Request, resp *http.Response) (*http.Response, error) {
	lastEventID := r.Header.Get("Last-Event-ID")
	if lastEventID == "" && r.Header.Values("Last-Event-ID") != nil {
		lastEventID = "empty header"
	}
	s.mu.Lock()
	n := len(s.gets)
	s.gets = append(s.gets, listenGET{
		at:          time.Since(s.started),
		session:     r.Header.Get(HeaderKeySessionID),
		lastEventID: lastEventID,
	})
	s.mu.Unlock()

	reply := listenReply{hold: math.MaxInt64}
	if n < len(s.replies) {
		reply = s.replies[n]
	}
	if reply.refused {
		return nil, errors.New("connection refused")
	}
	if reply.status != 0 {
		resp.StatusCode = reply.status
		return resp, nil
	}
	if reply.noSSE {
		resp.Header.Set("Content-Type", "application/json")
		return resp, nil
	}
	resp.Header.Set("Content-Type", "text/event-stream")
	body, stream := io.Pipe()
	resp.Body = body
	go func() {
		_, _ = io.WriteString(stream, reply.body)
		select {
		case <-time.After(reply.hold):
		case <-r.Context().Done():
		}
		if reply.breaks {
			_ = stream.CloseWithError(io.ErrUnexpectedEOF)
			return
		}
		_ = stream.Close()
	}()
	return resp, nil
}

func (s *listenServer) received() []listenGET {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.gets)
}

func (s *listenServer) lastEventIDs() []string {
	var ids []string
	for _, get := range s.received() {
		ids = append(ids, get.lastEventID)
	}
	return ids
}

// waits returns the time between each GET and the next.
func (s *listenServer) waits() []time.Duration {
	gets := s.received()
	var waits []time.Duration
	for i := 1; i < len(gets); i++ {
		waits = append(waits, gets[i].at-gets[i-1].at)
	}
	return waits
}

// startListening starts a client that listens on session "session".
func startListening(t *testing.T, replies []listenReply, options ...StreamableHTTPCOption) (*StreamableHTTP, *listenServer) {
	t.Helper()
	server := &listenServer{replies: replies, started: time.Now()}
	options = append([]StreamableHTTPCOption{
		WithContinuousListening(),
		WithSession("session"),
		WithHTTPBasicClient(&http.Client{Transport: server}),
	}, options...)
	client, err := NewStreamableHTTP("http://mcp.example.test", options...)
	require.NoError(t, err)
	client.retryInterval = time.Second
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.Start(t.Context()))
	return client, server
}

// The listener resumes the stream from the last event it received, unless
// that would keep it from receiving anything new.
func TestStreamableHTTP_ListenerSendsLastEventID(t *testing.T) {
	empty := listenReply{}
	tests := []struct {
		name    string
		replies []listenReply
		options []StreamableHTTPCOption
		want    []string
	}{
		{
			name:    "stream ended",
			replies: []listenReply{{body: listenEvent7}},
			want:    []string{"", "7"},
		},
		{
			name:    "stream broke off",
			replies: []listenReply{{body: listenEvent7, breaks: true}},
			want:    []string{"", "7"},
		},
		{
			name:    "event with no data",
			replies: []listenReply{{body: "id: 7\ndata:\n\n"}},
			want:    []string{"", "7"},
		},
		{
			name:    "server sends no event IDs",
			replies: []listenReply{{body: "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/seven\"}\n\n"}, empty},
			want:    []string{"", "", ""},
		},
		{
			name:    "each stream continues from the one before",
			replies: []listenReply{{body: listenEvent7}, {body: listenEvent8}},
			want:    []string{"", "7", "8"},
		},
		{
			name:    "no connection",
			replies: []listenReply{{body: listenEvent7}, {refused: true}, {refused: true}},
			want:    []string{"", "7", "7", "7"},
		},
		{
			name:    "resumed stream breaks off with nothing new",
			replies: []listenReply{{body: listenEvent7}, {breaks: true}},
			want:    []string{"", "7", "7"},
		},
		{
			name:    "server ends idle streams",
			replies: []listenReply{{body: listenEvent7}, {hold: completeStreamWindow}, {hold: time.Minute}},
			want:    []string{"", "7", "7", "7"},
		},
		{
			name:    "server has the client poll",
			replies: []listenReply{{body: listenEvent7}, {body: "retry: 100\n\n"}, {body: "retry: 100\n\n"}},
			want:    []string{"", "7", "7", "7"},
		},
		{
			name:    "server repeats the event ID",
			replies: []listenReply{{body: listenEvent7}, {body: "id: 7\ndata:\n\n"}},
			want:    []string{"", "7", "7"},
		},
		{
			name:    "resumed stream is complete",
			replies: []listenReply{{body: listenEvent7}, empty, {body: listenEvent8}},
			want:    []string{"", "7", "", "8"},
		},
		{
			name:    "resumed stream is complete after a slow search",
			replies: []listenReply{{body: listenEvent7}, {hold: 5 * time.Second}, {body: listenEvent8}},
			want:    []string{"", "7", "", "8"},
		},
		{
			name:    "next event is too large",
			replies: []listenReply{{body: listenEvent7}, {body: "id: 8\ndata: " + strings.Repeat("x", 200) + "\n\n"}},
			options: []StreamableHTTPCOption{WithHTTPMaxMessageBytes(100)},
			want:    []string{"", "7", ""},
		},
		{
			name:    "event ID can't be sent in a header",
			replies: []listenReply{{body: "id: 7\x01\ndata:\n\n"}},
			want:    []string{"", ""},
		},
		{
			name:    "event ID with a DEL character",
			replies: []listenReply{{body: "id: 7\x7f\ndata:\n\n"}},
			want:    []string{"", ""},
		},
		{
			name:    "answer is not a stream",
			replies: []listenReply{{body: listenEvent7}, {noSSE: true}, {noSSE: true}},
			want:    []string{"", "7", "", ""},
		},
		{
			name:    "event ID with a tab",
			replies: []listenReply{{body: "id: 7\t8\ndata:\n\n"}},
			want:    []string{"", "7\t8"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, server := startListening(t, tt.replies, tt.options...)
				time.Sleep(time.Hour)
				assert.Equal(t, tt.want, server.lastEventIDs())
			})
		})
	}
}

// A server that doesn't accept the event ID must not keep the listener out
// for good. An answer that isn't about the ID, as from a proxy while the
// server is down, must not lose it.
func TestStreamableHTTP_ListenerDropsRejectedEventID(t *testing.T) {
	tests := []struct {
		status int
		want   []string
	}{
		{status: http.StatusNoContent, want: []string{"", "7", "", ""}},
		{status: http.StatusBadRequest, want: []string{"", "7", "", ""}},
		{status: http.StatusGone, want: []string{"", "7", "", ""}},
		{status: http.StatusUnprocessableEntity, want: []string{"", "7", "", ""}},
		{status: http.StatusInternalServerError, want: []string{"", "7", "", ""}},
		{status: http.StatusUnauthorized, want: []string{"", "7", "7", "7"}},
		{status: http.StatusForbidden, want: []string{"", "7", "7", "7"}},
		{status: http.StatusRequestTimeout, want: []string{"", "7", "7", "7"}},
		{status: http.StatusConflict, want: []string{"", "7", "7", "7"}},
		{status: http.StatusTooEarly, want: []string{"", "7", "7", "7"}},
		{status: http.StatusTooManyRequests, want: []string{"", "7", "7", "7"}},
		{status: http.StatusBadGateway, want: []string{"", "7", "7", "7"}},
		{status: http.StatusServiceUnavailable, want: []string{"", "7", "7", "7"}},
		{status: http.StatusGatewayTimeout, want: []string{"", "7", "7", "7"}},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprint(tt.status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, server := startListening(t, []listenReply{{body: listenEvent7}, {status: tt.status}, {status: tt.status}})
				time.Sleep(time.Hour)
				assert.Equal(t, tt.want, server.lastEventIDs())
			})
		})
	}
}

// A notification that makes the handler panic is not asked for again.
func TestStreamableHTTP_ListenerResumesAfterHandlerPanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &listenServer{replies: []listenReply{{body: listenEvent7 + listenEvent8}}, started: time.Now()}
		client, err := NewStreamableHTTP("http://mcp.example.test", WithContinuousListening(), WithSession("session"),
			WithHTTPBasicClient(&http.Client{Transport: server}))
		require.NoError(t, err)
		defer client.Close()
		client.SetNotificationHandler(func(mcp.JSONRPCNotification) { panic("boom") })
		require.NoError(t, client.Start(t.Context()))
		time.Sleep(time.Hour)
		assert.Equal(t, []string{"", "7"}, server.lastEventIDs())
	})
}

// The client waits the retry time the server asked for before it reconnects.
func TestStreamableHTTP_ListenerWaitsRetryTime(t *testing.T) {
	retry := func(value string) listenReply { return listenReply{body: "retry: " + value + "\n\n"} }
	unavailable := listenReply{status: http.StatusServiceUnavailable}
	tests := []struct {
		name    string
		replies []listenReply
		options []StreamableHTTPCOption
		want    []time.Duration
	}{
		{name: "none", replies: []listenReply{{}}, want: []time.Duration{time.Second}},
		{name: "longer than the default", replies: []listenReply{retry("5000")}, want: []time.Duration{5 * time.Second}},
		{name: "shorter than the default", replies: []listenReply{retry("200")}, want: []time.Duration{200 * time.Millisecond}},
		{name: "zero", replies: []listenReply{retry("0")}, want: []time.Duration{minSSEReconnectDelay}},
		{name: "negative", replies: []listenReply{retry("-5000")}, want: []time.Duration{time.Second}},
		{name: "largest", replies: []listenReply{retry("2147483647")}, want: []time.Duration{math.MaxInt32 * time.Millisecond}},
		{name: "out of range", replies: []listenReply{retry("99999999999999999999")}, want: []time.Duration{time.Second}},
		{
			name:    "stays in effect on later streams",
			replies: []listenReply{retry("5000"), {}},
			want:    []time.Duration{5 * time.Second, 5 * time.Second},
		},
		{
			name:    "stays in effect when the event ID is rejected",
			replies: []listenReply{{body: "retry: 5000\n" + listenEvent7}, {status: http.StatusBadRequest}},
			want:    []time.Duration{5 * time.Second, 5 * time.Second},
		},
		{
			name:    "does not shorten the delay after a failure",
			replies: []listenReply{retry("200"), unavailable},
			want:    []time.Duration{200 * time.Millisecond, time.Second},
		},
		{
			name:    "longer than the first backoff delays",
			replies: []listenReply{retry("3000"), unavailable, unavailable, unavailable, unavailable, {}, unavailable},
			options: []StreamableHTTPCOption{WithContinuousListeningBackoff(time.Second, 8*time.Second)},
			want:    []time.Duration{3 * time.Second, 3 * time.Second, 3 * time.Second, 4 * time.Second, 8 * time.Second, 3 * time.Second, 3 * time.Second},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, server := startListening(t, tt.replies, tt.options...)
				time.Sleep(30 * 24 * time.Hour)
				assert.Equal(t, tt.want, server.waits())
			})
		})
	}
}

// The event ID and the retry time belong to one session. The next one starts
// without them, and doesn't wait for a retry time of the one before.
func TestStreamableHTTP_ListenerForgetsCursorWithSession(t *testing.T) {
	tests := []struct {
		name      string
		terminate bool
		next      string
	}{
		{name: "client initialized again", next: "next-session"},
		{name: "session terminated by the server", terminate: true, next: "next-session"},
		{name: "same session ID used again", terminate: true, next: "session"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, server := startListening(t, []listenReply{{body: "retry: 3600000\n" + listenEvent7}, {}})
				time.Sleep(time.Minute)
				if tt.terminate {
					_, err := client.SendRequest(t.Context(), JSONRPCRequest{
						JSONRPC: mcp.JSONRPC_VERSION,
						ID:      mcp.NewRequestId(int64(1)),
						Method:  string(mcp.MethodPing),
					})
					require.ErrorIs(t, err, ErrSessionTerminated)
				}
				_, err := client.SendRequest(t.Context(), JSONRPCRequest{
					JSONRPC: mcp.JSONRPC_VERSION,
					ID:      mcp.NewRequestId(int64(1)),
					Method:  string(mcp.MethodInitialize),
					Header:  http.Header{"New-Session": {tt.next}},
				})
				require.NoError(t, err)
				time.Sleep(time.Minute)

				assert.Equal(t, []listenGET{
					{session: "session"},
					{at: time.Minute, session: tt.next},
					{at: time.Minute + time.Second, session: tt.next},
				}, server.received())
			})
		})
	}
}

// However long the retry time, Close ends the listener.
func TestStreamableHTTP_CloseEndsListenerRetryWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &listenServer{replies: []listenReply{{body: "retry: 2147483647\n\n"}}, started: time.Now()}
		client, err := NewStreamableHTTP("http://mcp.example.test", WithSession("session"),
			WithHTTPBasicClient(&http.Client{Transport: server}))
		require.NoError(t, err)
		ctx, cancel := client.contextAwareOfClientClose(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			client.listenForever(ctx, 0)
		}()
		time.Sleep(time.Minute)

		require.NoError(t, client.Close())
		<-done
		assert.Equal(t, time.Minute, time.Since(server.started))
		assert.Len(t, server.received(), 1)
	})
}

// A handler can hold up the reader of a stream past the end of its context.
// What the reader goes on to read must not reach the caller's cursor.
func TestStreamableHTTP_CursorStaysAfterContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, err := NewStreamableHTTP("http://mcp.example.test")
		require.NoError(t, err)
		called, release := make(chan struct{}), make(chan struct{})
		client.SetNotificationHandler(func(mcp.JSONRPCNotification) {
			close(called)
			<-release
		})
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			<-called
			cancel()
		}()

		cursor := sseCursor{lastEventID: "6"}
		_, err = client.handleSSEResponse(ctx, ctx, io.NopCloser(strings.NewReader(listenEvent7+"id: 8\nretry: 5\n\n")), nil, &cursor)
		require.ErrorIs(t, err, context.Canceled)
		close(release)
		synctest.Wait()
		assert.Equal(t, sseCursor{lastEventID: "6"}, cursor)
	})
}

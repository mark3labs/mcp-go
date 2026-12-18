package transport

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

const bom = "\xEF\xBB\xBF"

// chunkReader returns its chunks one per Read, then err.
type chunkReader struct {
	chunks []string
	err    error
	reads  int
}

func (c *chunkReader) Read(p []byte) (int, error) {
	c.reads++
	if len(c.chunks) == 0 {
		return 0, c.err
	}
	n := copy(p, c.chunks[0])
	c.chunks[0] = c.chunks[0][n:]
	if c.chunks[0] == "" {
		c.chunks = c.chunks[1:]
	}
	return n, nil
}

func TestBOMStripReader(t *testing.T) {
	tests := []struct {
		name   string
		chunks []string
		want   string
	}{
		{name: "leading BOM", chunks: []string{bom + "data: x\n"}, want: "data: x\n"},
		{name: "BOM split across reads", chunks: []string{"\xEF", "\xBB", "\xBF" + "data: x\n"}, want: "data: x\n"},
		{name: "no BOM", chunks: []string{"data: x\n"}, want: "data: x\n"},
		{name: "only the first BOM is removed", chunks: []string{bom + bom + "data: " + bom + "\n"}, want: bom + "data: " + bom + "\n"},
		{name: "BOM later in the stream is kept", chunks: []string{"data: x\n", bom + "data: y\n"}, want: "data: x\n" + bom + "data: y\n"},
		{name: "partial BOM is kept", chunks: []string{"\xEF\xBB"}, want: "\xEF\xBB"},
		{name: "partial BOM then other bytes", chunks: []string{"\xEF", "A"}, want: "\xEFA"},
		{name: "empty stream", chunks: nil, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := io.ReadAll(newBOMStripReader(&chunkReader{chunks: tt.chunks, err: io.EOF}))
			require.NoError(t, err)
			require.Equal(t, tt.want, string(got))
		})
	}
}

func TestBOMStripReaderDoesNotWaitOnShortFirstLine(t *testing.T) {
	// The first read is a complete line shorter than a BOM. Reading it must
	// not need a second read from the source, which on an open stream could
	// block until the server sends more.
	src := &chunkReader{chunks: []string{":\n"}, err: errors.New("second read")}
	br := bufio.NewReader(newBOMStripReader(src))
	line, err := br.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, ":\n", line)
	require.Equal(t, 1, src.reads)
}

func TestBOMStripReaderKeepsErrors(t *testing.T) {
	boom := errors.New("boom")
	r := newBOMStripReader(&chunkReader{chunks: []string{"\xEF"}, err: boom})
	buf := make([]byte, 8)
	n, err := r.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "\xEF", string(buf[:n]))
	for range 2 {
		_, err = r.Read(buf)
		require.ErrorIs(t, err, boom)
	}

	// EOF seen while checking stays EOF, even if the source would return a
	// different error when read again.
	src := &onceEOFReader{}
	got, err := io.ReadAll(newBOMStripReader(src))
	require.NoError(t, err)
	require.Empty(t, got)
	require.Equal(t, 1, src.reads)
}

type onceEOFReader struct{ reads int }

func (o *onceEOFReader) Read([]byte) (int, error) {
	o.reads++
	if o.reads == 1 {
		return 0, io.EOF
	}
	return 0, errors.New("read after EOF")
}

func TestSSELeadingBOM(t *testing.T) {
	for _, prefix := range []string{"", bom} {
		name := "without BOM"
		if prefix != "" {
			name = "with BOM"
		}
		t.Run(name, func(t *testing.T) {
			messageReceived := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					w.WriteHeader(http.StatusAccepted)
					close(messageReceived)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, prefix+"event: endpoint\ndata: /message\n\n")
				w.(http.Flusher).Flush()
				select {
				case <-messageReceived:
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
			require.JSONEq(t, "{}", string(response.Result))
		})
	}
}

func TestStreamableHTTPLeadingBOM(t *testing.T) {
	for _, prefix := range []string{"", bom} {
		name := "without BOM"
		if prefix != "" {
			name = "with BOM"
		}
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, prefix+"data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n\n")
			}))
			t.Cleanup(srv.Close)

			client, err := NewStreamableHTTP(srv.URL)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			response, err := client.SendRequest(ctx, JSONRPCRequest{
				JSONRPC: "2.0", ID: mcp.NewRequestId(int64(1)), Method: "ping",
			})
			require.NoError(t, err)
			require.JSONEq(t, "{}", string(response.Result))
		})
	}
}

func TestBOMStripReaderStopsOnEmptyReads(t *testing.T) {
	// After one BOM byte the source returns no data and no error forever.
	src := &chunkReader{chunks: []string{"\xEF"}}
	r := newBOMStripReader(src)
	buf := make([]byte, 8)
	n, err := r.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "\xEF", string(buf[:n]))
	_, err = r.Read(buf)
	require.ErrorIs(t, err, io.ErrNoProgress)
	require.LessOrEqual(t, src.reads, maxBOMEmptyReads+1)
}

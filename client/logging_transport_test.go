package client

import (
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/server"
	"github.com/mark3labs/mcp-go/server/servertest"
)

// stderrWrapper is a transport wrapper with a stderr reader of its own.
type stderrWrapper struct {
	transport.Interface
	stderr io.Reader
}

func (w stderrWrapper) Unwrap() transport.Interface { return w.Interface }
func (w stderrWrapper) Stderr() io.Reader           { return w.stderr }

func TestGetStderr_LoggingTransport(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	stderr, stderrWriter := io.Pipe()
	stdio := transport.NewIO(nil, nil, stderr)
	http, err := transport.NewStreamableHTTP("http://localhost")
	require.NoError(t, err)

	tests := []struct {
		name  string
		inner transport.Interface
		want  bool
	}{
		{name: "logged stdio", inner: stdio, want: true},
		{name: "stdio logged twice", inner: transport.NewLogging(stdio, logger), want: true},
		{name: "logged wrapper with its own stderr", inner: stderrWrapper{Interface: http, stderr: stderr}, want: true},
		{name: "logged streamable HTTP", inner: http, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := GetStderr(NewClient(transport.NewLogging(tt.inner, logger)))
			require.Equal(t, tt.want, ok)
			if !tt.want {
				assert.Nil(t, got)
				return
			}
			go func() { _, _ = stderrWriter.Write([]byte("hello")) }()
			buf := make([]byte, len("hello"))
			_, err := io.ReadFull(got, buf)
			require.NoError(t, err)
			assert.Equal(t, "hello", string(buf))
		})
	}
}

func TestGetEndpoint_LoggingTransport(t *testing.T) {
	testServer := servertest.NewTestServer(server.NewMCPServer("test", "1.0.0"))
	t.Cleanup(testServer.Close)
	sse, err := transport.NewSSE(testServer.URL + "/sse")
	require.NoError(t, err)
	client := NewClient(transport.NewLogging(sse, slog.New(slog.DiscardHandler)))
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.Start(t.Context()))

	require.NotNil(t, sse.GetEndpoint())
	assert.Equal(t, sse.GetEndpoint(), GetEndpoint(client))
}

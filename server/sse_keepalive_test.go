package server

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSSEKeepAliveInterval(t *testing.T) {
	tests := []struct {
		name     string
		opts     []SSEOption
		wantPing bool
	}{
		{name: "zero", opts: []SSEOption{WithKeepAliveInterval(0)}},
		{name: "negative", opts: []SSEOption{WithKeepAliveInterval(-time.Second)}},
		{name: "zero, then turned on", opts: []SSEOption{WithKeepAliveInterval(0), WithKeepAlive(true)}},
		{name: "positive", opts: []SSEOption{WithKeepAliveInterval(10 * time.Millisecond)}, wantPing: true},
		{name: "positive, then turned off", opts: []SSEOption{WithKeepAliveInterval(10 * time.Millisecond), WithKeepAlive(false)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testServer := httptest.NewServer(NewSSEServer(NewMCPServer("test", "1.0.0"), tt.opts...))
			defer testServer.Close()

			response, err := http.Get(testServer.URL + "/sse")
			require.NoError(t, err)
			defer response.Body.Close()
			// Ending the stream ends the scan when no ping arrives.
			timeout := 200 * time.Millisecond
			if tt.wantPing {
				timeout = 5 * time.Second
			}
			timer := time.AfterFunc(timeout, func() { response.Body.Close() })
			defer timer.Stop()

			sawEndpoint, sawPing := false, false
			for lines := bufio.NewScanner(response.Body); !sawPing && lines.Scan(); {
				sawEndpoint = sawEndpoint || strings.Contains(lines.Text(), "sessionId=")
				sawPing = strings.Contains(lines.Text(), `"method":"ping"`)
			}
			assert.True(t, sawEndpoint)
			assert.Equal(t, tt.wantPing, sawPing)
		})
	}
}

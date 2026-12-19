package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStreamableHTTP_PostWithoutSessionID(t *testing.T) {
	tests := []struct {
		name string
		opts []StreamableHTTPOption
		want int
	}{
		{name: "default session manager", want: http.StatusBadRequest},
		{name: "stateful", opts: []StreamableHTTPOption{WithStateful(true)}, want: http.StatusBadRequest},
		{name: "stateless", opts: []StreamableHTTPOption{WithStateLess(true)}, want: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(NewStreamableHTTPServer(NewMCPServer("test", "1.0.0"), tt.opts...))
			defer ts.Close()

			body := []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
			req, err := http.NewRequest(http.MethodPost, ts.URL, bytes.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")

			resp, err := ts.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, tt.want, resp.StatusCode)
		})
	}
}

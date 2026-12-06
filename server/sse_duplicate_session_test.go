package server

import (
	"bufio"
	"context"
	"encoding/json"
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

func TestSSEServer_DuplicateSessionIDPreservesActiveSession(t *testing.T) {
	for _, tc := range []struct {
		name       string
		duplicates int
	}{
		{name: "single duplicate", duplicates: 1},
		{name: "concurrent duplicates", duplicates: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "fixed-session-id"
			sse := NewSSEServer(
				NewMCPServer("test", "1.0.0"),
				WithSessionIDGenerator(func(context.Context, *http.Request) (string, error) { return id, nil }),
			)
			ts := httptest.NewServer(sse)
			defer ts.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			streamReq, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/sse", nil)
			require.NoError(t, err)
			stream, err := ts.Client().Do(streamReq)
			require.NoError(t, err)
			defer stream.Body.Close()
			require.Equal(t, http.StatusOK, stream.StatusCode)
			reader := bufio.NewReader(stream.Body)
			endpoint := readSSEEndpoint(t, reader)

			var duplicates sync.WaitGroup
			for range tc.duplicates {
				duplicates.Go(func() {
					req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/sse", nil)
					if !assert.NoError(t, err) {
						return
					}
					resp, err := ts.Client().Do(req)
					if !assert.NoError(t, err) {
						return
					}
					defer resp.Body.Close()
					body, err := io.ReadAll(resp.Body)
					assert.NoError(t, err)
					assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
					assert.Contains(t, string(body), ErrSessionExists.Error())
				})
			}
			duplicates.Wait()

			ping := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+endpoint, ping)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			resp, err := ts.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, http.StatusAccepted, resp.StatusCode, "%s", body)

			var reply struct {
				ID     int             `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			readSSEData(t, reader, &reply)
			require.Equal(t, 1, reply.ID)
			require.JSONEq(t, "{}", string(reply.Result))
			require.Empty(t, reply.Error)
		})
	}
}

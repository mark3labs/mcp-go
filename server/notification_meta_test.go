package server

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestMCPServer_NotificationMeta(t *testing.T) {
	tests := []struct {
		name string
		meta any
		want string
	}{
		{
			name: "map",
			meta: map[string]any{"traceparent": "00-a-b-01"},
			want: `{"_meta":{"traceparent":"00-a-b-01"},"progress":1}`,
		},
		{
			name: "map of strings",
			meta: map[string]string{"traceparent": "00-a-b-01"},
			want: `{"_meta":{"traceparent":"00-a-b-01"},"progress":1}`,
		},
		{
			name: "Meta of a request",
			meta: &mcp.Meta{ProgressToken: "tok", AdditionalFields: map[string]any{"id": int64(9007199254740993)}},
			want: `{"_meta":{"id":9007199254740993,"progressToken":"tok"},"progress":1}`,
		},
		{
			name: "no metadata",
			meta: (*mcp.Meta)(nil),
			want: `{"progress":1}`,
		},
	}
	const method = "notifications/progress"
	senders := map[string]func(*testing.T, *MCPServer, ClientSession, map[string]any){
		"SendNotificationToClient": func(t *testing.T, s *MCPServer, session ClientSession, params map[string]any) {
			require.NoError(t, s.SendNotificationToClient(s.WithContext(t.Context(), session), method, params))
		},
		"SendNotificationToSpecificClient": func(t *testing.T, s *MCPServer, session ClientSession, params map[string]any) {
			require.NoError(t, s.SendNotificationToSpecificClient(session.SessionID(), method, params))
		},
		"SendNotificationToAllClients": func(_ *testing.T, s *MCPServer, _ ClientSession, params map[string]any) {
			s.SendNotificationToAllClients(method, params)
		},
	}
	for _, tt := range tests {
		for sender, send := range senders {
			t.Run(tt.name+"/"+sender, func(t *testing.T) {
				s := NewMCPServer("test-server", "1.0.0")
				ch := make(chan mcp.JSONRPCNotification, 1)
				session := &sessionTestClient{sessionID: "session-1", notificationChannel: ch}
				session.Initialize()
				require.NoError(t, s.RegisterSession(t.Context(), session))

				params := map[string]any{"progress": 1, "_meta": tt.meta}
				send(t, s, session, params)

				got := <-ch
				encoded, err := json.Marshal(got.Params)
				require.NoError(t, err)
				assert.Equal(t, tt.want, string(encoded))
				assert.Equal(t, map[string]any{"progress": 1, "_meta": tt.meta}, params, "params of the caller")
			})
		}
	}
}

func TestMCPServer_NotificationMetaIsCopied(t *testing.T) {
	s := NewMCPServer("test-server", "1.0.0")
	ch := make(chan mcp.JSONRPCNotification, 1)
	session := &sessionTestClient{sessionID: "session-1", notificationChannel: ch}
	session.Initialize()
	require.NoError(t, s.RegisterSession(t.Context(), session))

	// The transport encodes the notification later, so the caller may already
	// have updated the map for its next notification.
	task := mcp.RelatedTaskMeta("task-1")
	meta := map[string]any{"traceparent": "00-a-b-01", mcp.RelatedTaskMetaKey: task}
	require.NoError(t, s.SendNotificationToSpecificClient("session-1", "notifications/message", map[string]any{"_meta": meta}))
	meta["traceparent"] = "00-c-d-01"
	task["taskId"] = "task-2"

	encoded, err := json.Marshal((<-ch).Params)
	require.NoError(t, err)
	assert.Equal(t, `{"_meta":{"io.modelcontextprotocol/related-task":{"taskId":"task-1"},"traceparent":"00-a-b-01"}}`, string(encoded))
}

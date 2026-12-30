package client

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// paramsRecorder records the encoded params of every request.
type paramsRecorder struct {
	scriptedPageTransport
	params []string
}

func (t *paramsRecorder) SendRequest(
	ctx context.Context,
	request transport.JSONRPCRequest,
) (*transport.JSONRPCResponse, error) {
	encoded, err := json.Marshal(request.Params)
	if err != nil {
		return nil, err
	}
	t.params = append(t.params, string(encoded))
	return t.scriptedPageTransport.SendRequest(ctx, request)
}

// An empty string is a valid cursor: only a missing or null nextCursor ends
// the list.
func TestClient_ListFollowsEmptyCursor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		method string
		key    string
		item   string
		count  func(context.Context, *Client) (int, error)
	}{
		{"tools/list", "tools", `{"name":"a","inputSchema":{"type":"object"}}`, func(ctx context.Context, c *Client) (int, error) {
			r, err := c.ListTools(ctx, mcp.ListToolsRequest{})
			if err != nil {
				return 0, err
			}
			return len(r.Tools), nil
		}},
		{"resources/list", "resources", `{"uri":"file:///a","name":"a"}`, func(ctx context.Context, c *Client) (int, error) {
			r, err := c.ListResources(ctx, mcp.ListResourcesRequest{})
			if err != nil {
				return 0, err
			}
			return len(r.Resources), nil
		}},
		{"resources/templates/list", "resourceTemplates", `{"uriTemplate":"file:///{a}","name":"a"}`, func(ctx context.Context, c *Client) (int, error) {
			r, err := c.ListResourceTemplates(ctx, mcp.ListResourceTemplatesRequest{})
			if err != nil {
				return 0, err
			}
			return len(r.ResourceTemplates), nil
		}},
		{"prompts/list", "prompts", `{"name":"a"}`, func(ctx context.Context, c *Client) (int, error) {
			r, err := c.ListPrompts(ctx, mcp.ListPromptsRequest{})
			if err != nil {
				return 0, err
			}
			return len(r.Prompts), nil
		}},
		{"tasks/list", "tasks", `{"taskId":"a","status":"working"}`, func(ctx context.Context, c *Client) (int, error) {
			r, err := c.ListTasks(ctx, mcp.ListTasksRequest{})
			if err != nil {
				return 0, err
			}
			return len(r.Tasks), nil
		}},
		{"tools/list", "tools", `{"name":"a","inputSchema":{"type":"object"}}`, func(ctx context.Context, c *Client) (n int, err error) {
			for _, err := range c.IterTools(ctx, mcp.ListToolsRequest{}) {
				if err != nil {
					return n, err
				}
				n++
			}
			return n, nil
		}},
		{"resources/list", "resources", `{"uri":"file:///a","name":"a"}`, func(ctx context.Context, c *Client) (n int, err error) {
			for _, err := range c.IterResources(ctx, mcp.ListResourcesRequest{}) {
				if err != nil {
					return n, err
				}
				n++
			}
			return n, nil
		}},
		{"resources/templates/list", "resourceTemplates", `{"uriTemplate":"file:///{a}","name":"a"}`, func(ctx context.Context, c *Client) (n int, err error) {
			for _, err := range c.IterResourceTemplates(ctx, mcp.ListResourceTemplatesRequest{}) {
				if err != nil {
					return n, err
				}
				n++
			}
			return n, nil
		}},
		{"prompts/list", "prompts", `{"name":"a"}`, func(ctx context.Context, c *Client) (n int, err error) {
			for _, err := range c.IterPrompts(ctx, mcp.ListPromptsRequest{}) {
				if err != nil {
					return n, err
				}
				n++
			}
			return n, nil
		}},
		{"tasks/list", "tasks", `{"taskId":"a","status":"working"}`, func(ctx context.Context, c *Client) (n int, err error) {
			for _, err := range c.IterTasks(ctx, mcp.ListTasksRequest{}) {
				if err != nil {
					return n, err
				}
				n++
			}
			return n, nil
		}},
	}

	for _, tt := range tests {
		t.Run(tt.method, func(t *testing.T) {
			t.Parallel()
			page := func(next string) json.RawMessage {
				return json.RawMessage(`{"` + tt.key + `":[` + tt.item + `]` + next + `}`)
			}
			tr := &paramsRecorder{scriptedPageTransport: scriptedPageTransport{
				method: tt.method,
				pages:  []json.RawMessage{page(`,"nextCursor":""`), page(`,"nextCursor":null`)},
			}}
			c := NewClient(tr, WithSession())

			n, err := tt.count(t.Context(), c)
			require.NoError(t, err)
			assert.Equal(t, 2, n)
			require.Len(t, tr.params, 2)
			assert.NotContains(t, tr.params[0], `"cursor"`)
			assert.Contains(t, tr.params[1], `"cursor":""`)
		})
	}
}

func TestClient_ListRejectsRepeatedEmptyCursor(t *testing.T) {
	t.Parallel()

	tr := &scriptedPageTransport{
		method: "tools/list",
		pages: []json.RawMessage{
			json.RawMessage(`{"nextCursor":""}`),
			json.RawMessage(`{"nextCursor":""}`),
		},
	}
	c := NewClient(tr, WithSession())

	_, err := c.ListTools(t.Context(), mcp.ListToolsRequest{})
	require.ErrorIs(t, err, ErrRepeatedListCursor)
	assert.Equal(t, 2, tr.callCount())
}

func TestClient_ListTasksRejectsRepeatedEmptyCursor(t *testing.T) {
	t.Parallel()

	tr := &scriptedPageTransport{
		method: "tasks/list",
		pages: []json.RawMessage{
			json.RawMessage(`{"tasks":[],"nextCursor":""}`),
			json.RawMessage(`{"tasks":[],"nextCursor":""}`),
		},
	}
	c := NewClient(tr, WithSession())

	_, err := c.ListTasks(t.Context(), mcp.ListTasksRequest{})
	require.ErrorIs(t, err, ErrRepeatedTaskListCursor)
	assert.Equal(t, 2, tr.callCount())
}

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

func TestClient_TaskAndSkillEmptyCursor(t *testing.T) {
	t.Parallel()

	const tasksPage = `"tasks":[{"taskId":"a"}]`
	const skillsPage = `"skills":[{"uri":"skill://example/SKILL.md","frontmatter":{"name":"example","description":"Example skill"},"resources":"dynamic"}]`
	tests := []struct {
		name        string
		method      mcp.MCPMethod
		items       string
		repeatedErr error
		count       func(context.Context, *Client) (int, error)
	}{
		{"ListTasks", mcp.MethodTasksList, tasksPage, ErrRepeatedTaskListCursor, func(ctx context.Context, c *Client) (int, error) {
			result, err := c.ListTasks(ctx, mcp.ListTasksRequest{})
			if err != nil {
				return 0, err
			}
			return len(result.Tasks), nil
		}},
		{"IterTasks", mcp.MethodTasksList, tasksPage, ErrRepeatedTaskListCursor, func(ctx context.Context, c *Client) (int, error) {
			count := 0
			for _, err := range c.IterTasks(ctx, mcp.ListTasksRequest{}) {
				if err != nil {
					return count, err
				}
				count++
			}
			return count, nil
		}},
		{"ListSkills", mcp.MethodSkillsList, skillsPage, ErrRepeatedListCursor, func(ctx context.Context, c *Client) (int, error) {
			result, err := c.ListSkills(ctx, mcp.ListSkillsRequest{})
			if err != nil {
				return 0, err
			}
			return len(result.Skills), nil
		}},
		{"IterSkills", mcp.MethodSkillsList, skillsPage, ErrRepeatedListCursor, func(ctx context.Context, c *Client) (int, error) {
			count := 0
			for _, err := range c.IterSkills(ctx, mcp.ListSkillsRequest{}) {
				if err != nil {
					return count, err
				}
				count++
			}
			return count, nil
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			endings := []struct {
				name   string
				cursor string
				err    error
			}{
				{"absent", "", nil},
				{"null", `,"nextCursor":null`, nil},
				{"repeated", `,"nextCursor":""`, tt.repeatedErr},
			}
			for _, ending := range endings {
				t.Run(ending.name, func(t *testing.T) {
					tr := &paramsRecorder{scriptedPageTransport: scriptedPageTransport{
						method: string(tt.method),
						pages: []json.RawMessage{
							json.RawMessage(`{` + tt.items + `,"nextCursor":""}`),
							json.RawMessage(`{` + tt.items + ending.cursor + `}`),
						},
					}}
					c := NewClient(tr, WithSession())

					count, err := tt.count(t.Context(), c)
					require.ErrorIs(t, err, ending.err)
					if ending.err == nil {
						assert.Equal(t, 2, count)
					}
					require.Len(t, tr.params, 2)
					assert.NotContains(t, tr.params[0], `"cursor"`)
					assert.Contains(t, tr.params[1], `"cursor":""`)
				})
			}
		})
	}
}

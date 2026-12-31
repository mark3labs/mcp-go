package client

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClient_SkillsFollowEmptyCursor(t *testing.T) {
	t.Parallel()

	skill := `{"uri":"skill://git-workflow/SKILL.md","frontmatter":{"name":"git-workflow","description":"Git rules"},"resources":"dynamic"}`
	page := func(next string) json.RawMessage {
		return json.RawMessage(`{"skills":[` + skill + `]` + next + `}`)
	}

	lists := []struct {
		name     string
		count    func(context.Context, *Client, mcp.ListSkillsRequest) (int, error)
		iterator bool
	}{
		{
			name: "ListSkills",
			count: func(ctx context.Context, c *Client, req mcp.ListSkillsRequest) (int, error) {
				r, err := c.ListSkills(ctx, req)
				if err != nil {
					return 0, err
				}
				return len(r.Skills), nil
			},
		},
		{
			name: "IterSkills",
			count: func(ctx context.Context, c *Client, req mcp.ListSkillsRequest) (n int, err error) {
				for _, err := range c.IterSkills(ctx, req) {
					if err != nil {
						return n, err
					}
					n++
				}
				return n, nil
			},
			iterator: true,
		},
	}

	for _, list := range lists {
		t.Run(list.name, func(t *testing.T) {
			t.Parallel()
			tests := []struct {
				name       string
				first      mcp.Cursor
				pages      []json.RawMessage
				wantCount  int
				wantCursor []any
				repeated   bool
			}{
				{
					name:       "empty cursor followed by null",
					pages:      []json.RawMessage{page(`,"nextCursor":""`), page(`,"nextCursor":null`)},
					wantCount:  2,
					wantCursor: []any{nil, ""},
				},
				{
					name:       "nonempty cursor followed by empty cursor",
					first:      "start",
					pages:      []json.RawMessage{page(`,"nextCursor":"second"`), page(`,"nextCursor":""`), page("")},
					wantCount:  3,
					wantCursor: []any{"start", "second", ""},
				},
				{
					name:       "repeated empty cursor",
					pages:      []json.RawMessage{page(`,"nextCursor":""`), page(`,"nextCursor":""`)},
					wantCount:  2,
					wantCursor: []any{nil, ""},
					repeated:   true,
				},
				{
					name:       "missing next cursor ends the list",
					pages:      []json.RawMessage{page("")},
					wantCount:  1,
					wantCursor: []any{nil},
				},
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()
					tr := &paramsRecorder{scriptedPageTransport: scriptedPageTransport{
						method: "skills/list",
						pages:  tt.pages,
					}}
					c := NewClient(tr, WithSession())
					var req mcp.ListSkillsRequest
					req.Params.Cursor = tt.first
					req.Params.Meta = &mcp.Meta{ProgressToken: "progress"}

					n, err := list.count(t.Context(), c, req)
					if tt.repeated {
						require.ErrorIs(t, err, ErrRepeatedListCursor)
						if list.iterator {
							assert.Equal(t, tt.wantCount, n)
						}
					} else {
						require.NoError(t, err)
						assert.Equal(t, tt.wantCount, n)
					}
					require.Len(t, tr.params, len(tt.wantCursor))
					for i, want := range tt.wantCursor {
						var params map[string]any
						require.NoError(t, json.Unmarshal([]byte(tr.params[i]), &params))
						got, exists := params["cursor"]
						if want == nil {
							assert.False(t, exists)
						} else {
							require.True(t, exists)
							assert.Equal(t, want, got)
						}
						assert.Equal(t, map[string]any{"progressToken": "progress"}, params["_meta"])
					}
				})
			}
		})
	}
}

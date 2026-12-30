package client

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type listCacheHints struct {
	ttl    int64
	hasTTL bool
	scope  mcp.CacheScope
}

type listMethodCase struct {
	name   string
	field  string
	method string
	list   func(context.Context, *Client) (listCacheHints, error)
	byPage func(context.Context, *Client) (listCacheHints, error)
}

func cacheHintsOf(ttl int64, ok bool, scope mcp.CacheScope) listCacheHints {
	return listCacheHints{ttl: ttl, hasTTL: ok, scope: scope}
}

var listMethodCases = []listMethodCase{
	{
		name:   "tools",
		field:  "tools",
		method: "tools/list",
		list: func(ctx context.Context, c *Client) (listCacheHints, error) {
			result, err := c.ListTools(ctx, mcp.ListToolsRequest{})
			if err != nil {
				return listCacheHints{}, err
			}
			ttl, ok := result.TTL()
			return cacheHintsOf(ttl, ok, result.CacheScope), nil
		},
		byPage: func(ctx context.Context, c *Client) (listCacheHints, error) {
			result, err := c.ListToolsByPage(ctx, mcp.ListToolsRequest{})
			if err != nil {
				return listCacheHints{}, err
			}
			ttl, ok := result.TTL()
			return cacheHintsOf(ttl, ok, result.CacheScope), nil
		},
	},
	{
		name:   "prompts",
		field:  "prompts",
		method: "prompts/list",
		list: func(ctx context.Context, c *Client) (listCacheHints, error) {
			result, err := c.ListPrompts(ctx, mcp.ListPromptsRequest{})
			if err != nil {
				return listCacheHints{}, err
			}
			ttl, ok := result.TTL()
			return cacheHintsOf(ttl, ok, result.CacheScope), nil
		},
		byPage: func(ctx context.Context, c *Client) (listCacheHints, error) {
			result, err := c.ListPromptsByPage(ctx, mcp.ListPromptsRequest{})
			if err != nil {
				return listCacheHints{}, err
			}
			ttl, ok := result.TTL()
			return cacheHintsOf(ttl, ok, result.CacheScope), nil
		},
	},
	{
		name:   "resources",
		field:  "resources",
		method: "resources/list",
		list: func(ctx context.Context, c *Client) (listCacheHints, error) {
			result, err := c.ListResources(ctx, mcp.ListResourcesRequest{})
			if err != nil {
				return listCacheHints{}, err
			}
			ttl, ok := result.TTL()
			return cacheHintsOf(ttl, ok, result.CacheScope), nil
		},
		byPage: func(ctx context.Context, c *Client) (listCacheHints, error) {
			result, err := c.ListResourcesByPage(ctx, mcp.ListResourcesRequest{})
			if err != nil {
				return listCacheHints{}, err
			}
			ttl, ok := result.TTL()
			return cacheHintsOf(ttl, ok, result.CacheScope), nil
		},
	},
	{
		name:   "resource templates",
		field:  "resourceTemplates",
		method: "resources/templates/list",
		list: func(ctx context.Context, c *Client) (listCacheHints, error) {
			result, err := c.ListResourceTemplates(ctx, mcp.ListResourceTemplatesRequest{})
			if err != nil {
				return listCacheHints{}, err
			}
			ttl, ok := result.TTL()
			return cacheHintsOf(ttl, ok, result.CacheScope), nil
		},
		byPage: func(ctx context.Context, c *Client) (listCacheHints, error) {
			result, err := c.ListResourceTemplatesByPage(ctx, mcp.ListResourceTemplatesRequest{})
			if err != nil {
				return listCacheHints{}, err
			}
			ttl, ok := result.TTL()
			return cacheHintsOf(ttl, ok, result.CacheScope), nil
		},
	},
	{
		name:   "skills",
		field:  "skills",
		method: "skills/list",
		list: func(ctx context.Context, c *Client) (listCacheHints, error) {
			result, err := c.ListSkills(ctx, mcp.ListSkillsRequest{})
			if err != nil {
				return listCacheHints{}, err
			}
			ttl, ok := result.TTL()
			return cacheHintsOf(ttl, ok, result.CacheScope), nil
		},
		byPage: func(ctx context.Context, c *Client) (listCacheHints, error) {
			result, err := c.ListSkillsByPage(ctx, mcp.ListSkillsRequest{})
			if err != nil {
				return listCacheHints{}, err
			}
			ttl, ok := result.TTL()
			return cacheHintsOf(ttl, ok, result.CacheScope), nil
		},
	},
	{
		name:   "tasks",
		field:  "tasks",
		method: "tasks/list",
		list: func(ctx context.Context, c *Client) (listCacheHints, error) {
			result, err := c.ListTasks(ctx, mcp.ListTasksRequest{})
			if err != nil {
				return listCacheHints{}, err
			}
			ttl, ok := result.TTL()
			return cacheHintsOf(ttl, ok, result.CacheScope), nil
		},
		byPage: func(ctx context.Context, c *Client) (listCacheHints, error) {
			result, err := c.ListTasksByPage(ctx, mcp.ListTasksRequest{})
			if err != nil {
				return listCacheHints{}, err
			}
			ttl, ok := result.TTL()
			return cacheHintsOf(ttl, ok, result.CacheScope), nil
		},
	},
}

func buildListPages(field string, hints []string) []json.RawMessage {
	pages := make([]json.RawMessage, len(hints))
	for i, hint := range hints {
		cursor := ""
		if i < len(hints)-1 {
			cursor = fmt.Sprintf(`,"nextCursor":"next-%d"`, i+1)
		}
		pages[i] = json.RawMessage(`{"` + field + `":[]` + hint + cursor + `}`)
	}
	return pages
}

func TestClient_ListCombinesCacheHints(t *testing.T) {
	tests := []struct {
		name       string
		pageHints  []string
		wantTTL    int64
		wantHasTTL bool
		wantScope  mcp.CacheScope
	}{
		{
			name:       "later page immediately stale",
			pageHints:  []string{`,"ttlMs":60000,"cacheScope":"private"`, `,"ttlMs":0,"cacheScope":"private"`},
			wantTTL:    0,
			wantHasTTL: true,
			wantScope:  mcp.CacheScopePrivate,
		},
		{
			name:       "shortest positive lifetime wins",
			pageHints:  []string{`,"ttlMs":60000,"cacheScope":"public"`, `,"ttlMs":5000,"cacheScope":"public"`},
			wantTTL:    5000,
			wantHasTTL: true,
			wantScope:  mcp.CacheScopePublic,
		},
		{
			name:       "first page has shorter lifetime",
			pageHints:  []string{`,"ttlMs":1000,"cacheScope":"private"`, `,"ttlMs":5000,"cacheScope":"public"`},
			wantTTL:    1000,
			wantHasTTL: true,
			wantScope:  mcp.CacheScopePrivate,
		},
		{
			name:       "conflicting scopes become private",
			pageHints:  []string{`,"ttlMs":60000,"cacheScope":"public"`, `,"ttlMs":60000,"cacheScope":"private"`},
			wantTTL:    60000,
			wantHasTTL: true,
			wantScope:  mcp.CacheScopePrivate,
		},
		{
			name:       "explicit zero survives missing later ttl",
			pageHints:  []string{`,"ttlMs":0,"cacheScope":"private"`, ``},
			wantTTL:    0,
			wantHasTTL: true,
			wantScope:  mcp.CacheScopePrivate,
		},
		{
			name:       "explicit zero survives missing earlier ttl",
			pageHints:  []string{``, `,"ttlMs":0,"cacheScope":"private"`},
			wantTTL:    0,
			wantHasTTL: true,
			wantScope:  mcp.CacheScopePrivate,
		},
		{
			name:       "missing later ttl omits combined ttl",
			pageHints:  []string{`,"ttlMs":60000,"cacheScope":"public"`, ``},
			wantHasTTL: false,
			wantScope:  mcp.CacheScopePrivate,
		},
		{
			name:       "missing earlier ttl omits combined ttl",
			pageHints:  []string{``, `,"ttlMs":60000,"cacheScope":"public"`},
			wantHasTTL: false,
			wantScope:  mcp.CacheScopePrivate,
		},
		{
			name: "three pages cumulative merge",
			pageHints: []string{
				`,"ttlMs":60000,"cacheScope":"public"`,
				`,"ttlMs":5000,"cacheScope":"public"`,
				`,"ttlMs":30000,"cacheScope":"private"`,
			},
			wantTTL:    5000,
			wantHasTTL: true,
			wantScope:  mcp.CacheScopePrivate,
		},
		{
			name: "three pages explicit zero wins",
			pageHints: []string{
				`,"ttlMs":60000,"cacheScope":"public"`,
				`,"ttlMs":0,"cacheScope":"public"`,
				`,"ttlMs":30000,"cacheScope":"public"`,
			},
			wantTTL:    0,
			wantHasTTL: true,
			wantScope:  mcp.CacheScopePublic,
		},
		{
			name:       "omitted scope becomes private",
			pageHints:  []string{`,"ttlMs":60000`, `,"ttlMs":5000`},
			wantTTL:    5000,
			wantHasTTL: true,
			wantScope:  mcp.CacheScopePrivate,
		},
		{
			name:       "legacy pages without hints",
			pageHints:  []string{``, ``},
			wantHasTTL: false,
			wantScope:  mcp.CacheScopePrivate,
		},
	}

	for _, method := range listMethodCases {
		for _, tt := range tests {
			t.Run(method.name+"/"+tt.name, func(t *testing.T) {
				pages := buildListPages(method.field, tt.pageHints)
				tr := &scriptedPageTransport{method: method.method, pages: pages}
				c := NewClient(tr, WithSession())
				got, err := method.list(t.Context(), c)
				require.NoError(t, err)
				assert.Equal(t, len(pages), tr.callCount())
				assert.Equal(t, tt.wantHasTTL, got.hasTTL)
				if tt.wantHasTTL && tt.wantTTL == 0 {
					assert.Equal(t, tt.wantTTL, got.ttl)
				} else if tt.wantHasTTL {
					assert.Greater(t, got.ttl, int64(0))
					assert.LessOrEqual(t, got.ttl, tt.wantTTL)
				}
				assert.Equal(t, tt.wantScope, got.scope)
			})
		}
	}
}

func TestClient_ListSinglePagePreservesCacheHints(t *testing.T) {
	for _, method := range listMethodCases {
		for _, ttl := range []int64{60000, 9223372036855} {
			t.Run(fmt.Sprintf("%s/ttl_%d", method.name, ttl), func(t *testing.T) {
				page := json.RawMessage(fmt.Sprintf(`{"%s":[],"ttlMs":%d,"cacheScope":"public"}`, method.field, ttl))
				tr := &scriptedPageTransport{method: method.method, pages: []json.RawMessage{page}}
				c := NewClient(tr, WithSession())
				got, err := method.list(t.Context(), c)
				require.NoError(t, err)
				assert.True(t, got.hasTTL)
				assert.Equal(t, ttl, got.ttl)
				assert.Equal(t, mcp.CacheScopePublic, got.scope)
				assert.Equal(t, 1, tr.callCount())
			})
		}
	}
}

func TestClient_ListByPagePreservesCacheHints(t *testing.T) {
	for _, method := range listMethodCases {
		t.Run(method.name, func(t *testing.T) {
			page := json.RawMessage(`{"` + method.field + `":[],"ttlMs":60000,"cacheScope":"public","nextCursor":"next"}`)
			tr := &scriptedPageTransport{method: method.method, pages: []json.RawMessage{page}}
			c := NewClient(tr, WithSession())
			got, err := method.byPage(t.Context(), c)
			require.NoError(t, err)
			assert.True(t, got.hasTTL)
			assert.Equal(t, int64(60000), got.ttl)
			assert.Equal(t, mcp.CacheScopePublic, got.scope)
			assert.Equal(t, 1, tr.callCount())
		})
	}
}

type delayedPageTransport struct {
	*scriptedPageTransport
	delays []time.Duration
}

func (t *delayedPageTransport) SendRequest(
	ctx context.Context,
	request transport.JSONRPCRequest,
) (*transport.JSONRPCResponse, error) {
	call := t.callCount()
	if call < len(t.delays) {
		time.Sleep(t.delays[call])
	}
	return t.scriptedPageTransport.SendRequest(ctx, request)
}

func TestClient_ListCacheHintsAccountForPagingDelay(t *testing.T) {
	t.Run("expired first page truncates to zero", func(t *testing.T) {
		pages := []json.RawMessage{
			json.RawMessage(`{"tools":[],"ttlMs":10,"cacheScope":"private","nextCursor":"next"}`),
			json.RawMessage(`{"tools":[],"ttlMs":60000,"cacheScope":"private"}`),
		}
		tr := &delayedPageTransport{
			scriptedPageTransport: &scriptedPageTransport{method: "tools/list", pages: pages},
			delays:                []time.Duration{0, 50 * time.Millisecond},
		}
		c := NewClient(tr, WithSession())
		got, err := c.ListTools(t.Context(), mcp.ListToolsRequest{})
		require.NoError(t, err)
		ttl, ok := got.TTL()
		assert.True(t, ok)
		assert.Equal(t, int64(0), ttl)
		assert.Equal(t, 2, tr.callCount())
	})

	t.Run("remaining lifetime excludes delay", func(t *testing.T) {
		pages := []json.RawMessage{
			json.RawMessage(`{"tools":[],"ttlMs":1000,"cacheScope":"private","nextCursor":"next"}`),
			json.RawMessage(`{"tools":[],"ttlMs":60000,"cacheScope":"private"}`),
		}
		tr := &delayedPageTransport{
			scriptedPageTransport: &scriptedPageTransport{method: "tools/list", pages: pages},
			delays:                []time.Duration{0, 50 * time.Millisecond},
		}
		c := NewClient(tr, WithSession())
		got, err := c.ListTools(t.Context(), mcp.ListToolsRequest{})
		require.NoError(t, err)
		ttl, ok := got.TTL()
		assert.True(t, ok)
		assert.GreaterOrEqual(t, ttl, int64(0))
		assert.LessOrEqual(t, ttl, int64(950))
		assert.Equal(t, 2, tr.callCount())
	})
}

func TestListCacheHintMergerAccountsForElapsedTime(t *testing.T) {
	receivedAt := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	first := &mcp.PaginatedResult{}
	first.SetCacheHints(1000, mcp.CacheScopePrivate)
	second := &mcp.PaginatedResult{}
	second.SetCacheHints(60000, mcp.CacheScopePrivate)

	merger := newListCacheHintMerger(first, receivedAt)
	merger.add(second, receivedAt.Add(40*time.Millisecond))

	result := &mcp.PaginatedResult{}
	merger.apply(result, receivedAt.Add(50*time.Millisecond))
	gotTTL, ok := result.TTL()
	require.True(t, ok)
	assert.Equal(t, int64(950), gotTTL)

	merger.apply(result, receivedAt.Add(1100*time.Millisecond))
	gotTTL, ok = result.TTL()
	require.True(t, ok)
	assert.Equal(t, int64(0), gotTTL)
}

func TestListCacheHintMergerLargeTTL(t *testing.T) {
	receivedAt := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	for _, ttl := range []int64{9223372036854, 9223372036855, 1<<63 - 1} {
		t.Run(fmt.Sprintf("ttl_%d", ttl), func(t *testing.T) {
			page := &mcp.PaginatedResult{}
			page.SetCacheHints(ttl, mcp.CacheScopePrivate)
			merger := newListCacheHintMerger(page, receivedAt)

			result := &mcp.PaginatedResult{}
			merger.apply(result, receivedAt)
			gotTTL, ok := result.TTL()
			require.True(t, ok)
			assert.Equal(t, ttl, gotTTL)

			merger.apply(result, receivedAt.Add(1500*time.Microsecond))
			gotTTL, ok = result.TTL()
			require.True(t, ok)
			assert.Equal(t, ttl-1, gotTTL)
		})
	}
}

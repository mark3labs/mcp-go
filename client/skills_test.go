package client

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const skillDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func skillPage(uri, name, description, next string) string {
	skills := `[{"uri":"` + uri + `","frontmatter":{"name":"` + name + `","description":"` + description + `"},"resources":[{"uri":"` + uri + `","digest":"` + skillDigest + `","size":11}]}]`
	if next == "" {
		return `{"skills":` + skills + `}`
	}
	return `{"skills":` + skills + `,"nextCursor":"` + next + `"}`
}

func TestClient_ListSkillsPaginationAndInvalidEntries(t *testing.T) {
	t.Parallel()

	tr := &scriptedPageTransport{
		method: "skills/list",
		pages: []json.RawMessage{
			json.RawMessage(skillPage("skill://git-workflow/SKILL.md", "git-workflow", "Git rules", "page-2")),
			json.RawMessage(`{"skills":[
				{"uri":"skill://git-workflow/SKILL.md","frontmatter":{"name":"nope","description":"invalid"},"resources":"dynamic"},
				{"uri":"skill://refunds/SKILL.md","frontmatter":{"name":"refunds","description":"Refunds"},"resources":"dynamic"}
			]}`),
		},
	}
	c := NewClient(tr, WithSession())

	result, err := c.ListSkills(t.Context(), mcp.ListSkillsRequest{})
	require.NoError(t, err)
	require.Len(t, result.Skills, 2)
	assert.Equal(t, "git-workflow", result.Skills[0].Name())
	assert.Equal(t, "refunds", result.Skills[1].Name())
	assert.True(t, result.Skills[1].Resources.Dynamic)
	assert.Empty(t, result.NextCursor)
	assert.Equal(t, 2, tr.callCount())
}

func TestClient_ListSkillsRejectsRepeatedCursor(t *testing.T) {
	t.Parallel()

	tr := &scriptedPageTransport{
		method: "skills/list",
		pages: []json.RawMessage{
			json.RawMessage(skillPage("skill://git-workflow/SKILL.md", "git-workflow", "Git rules", "page-2")),
			json.RawMessage(skillPage("skill://refunds/SKILL.md", "refunds", "Refunds", "page-2")),
		},
	}
	c := NewClient(tr, WithSession())

	_, err := c.ListSkills(t.Context(), mcp.ListSkillsRequest{})
	require.ErrorIs(t, err, ErrRepeatedListCursor)
	assert.Equal(t, 2, tr.callCount())
}

func TestClient_ListSkillsContextCancelBetweenPages(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	tr := &cancelAfterFirstPage{
		scriptedPageTransport: scriptedPageTransport{
			method: "skills/list",
			pages: []json.RawMessage{
				json.RawMessage(skillPage("skill://git-workflow/SKILL.md", "git-workflow", "Git rules", "page-2")),
				json.RawMessage(skillPage("skill://refunds/SKILL.md", "refunds", "Refunds", "")),
			},
		},
		cancel: cancel,
	}
	c := NewClient(tr, WithSession())

	_, err := c.ListSkills(ctx, mcp.ListSkillsRequest{})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, tr.callCount())
}

func TestClient_SkillsJSONRPCErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		code    int
		message string
		target  error
		call    func(context.Context, *Client) error
	}{
		{
			name:    "list method not found",
			code:    mcp.METHOD_NOT_FOUND,
			message: "skills extension is not supported",
			target:  mcp.ErrMethodNotFound,
			call: func(ctx context.Context, c *Client) error {
				_, err := c.ListSkills(ctx, mcp.ListSkillsRequest{})
				return err
			},
		},
		{
			name:    "get invalid params",
			code:    mcp.INVALID_PARAMS,
			message: "unknown skill",
			target:  mcp.ErrInvalidParams,
			call: func(ctx context.Context, c *Client) error {
				_, err := c.GetSkill(ctx, mcp.GetSkillRequest{Params: mcp.GetSkillParams{URI: "skill://missing/SKILL.md"}})
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tr := &jsonRPCErrorTransport{code: tt.code, message: tt.message}
			c := NewClient(tr, WithSession())
			err := tt.call(t.Context(), c)
			require.ErrorIs(t, err, tt.target)
			assert.ErrorContains(t, err, tt.message)
		})
	}
}

func TestClient_GetSkillAndReadResource(t *testing.T) {
	t.Parallel()

	const uri = "skill://git-workflow/SKILL.md"
	tr := &skillReadTransport{uri: uri, body: "# Git workflow"}
	c := NewClient(tr, WithSession())

	got, err := c.GetSkill(t.Context(), mcp.GetSkillRequest{Params: mcp.GetSkillParams{URI: uri}})
	require.NoError(t, err)
	assert.Equal(t, uri, got.Skill.URI)
	assert.Equal(t, "git-workflow", got.Skill.Name())

	read, err := c.ReadSkillResource(t.Context(), got.Skill.URI)
	require.NoError(t, err)
	require.Len(t, read.Contents, 1)
	text, ok := read.Contents[0].(mcp.TextResourceContents)
	require.True(t, ok)
	assert.Equal(t, "# Git workflow", text.Text)
	assert.Equal(t, []string{"skills/get", "resources/read"}, tr.methods())

	_, err = c.ReadSkillResource(t.Context(), "")
	require.Error(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = c.GetSkill(ctx, mcp.GetSkillRequest{Params: mcp.GetSkillParams{URI: uri}})
	require.ErrorIs(t, err, context.Canceled)
}

func TestClient_GetSkillRejectsInvalidEntry(t *testing.T) {
	t.Parallel()

	tr := &staticResultTransport{method: "skills/get", body: `{
		"skill":{
			"uri":"skill://git-workflow/SKILL.md",
			"frontmatter":{"name":"git-workflow","description":"rules"},
			"resources":"nope"
		}
	}`}
	c := NewClient(tr, WithSession())
	_, err := c.GetSkill(t.Context(), mcp.GetSkillRequest{
		Params: mcp.GetSkillParams{URI: "skill://git-workflow/SKILL.md"},
	})
	require.ErrorIs(t, err, mcp.ErrInvalidSkill)
}

func TestClient_IterSkillsStopsOnRepeatedCursor(t *testing.T) {
	t.Parallel()

	tr := &scriptedPageTransport{
		method: "skills/list",
		pages: []json.RawMessage{
			json.RawMessage(skillPage("skill://git-workflow/SKILL.md", "git-workflow", "Git rules", "page-2")),
			json.RawMessage(skillPage("skill://refunds/SKILL.md", "refunds", "Refunds", "page-2")),
		},
	}
	c := NewClient(tr, WithSession())

	var names []string
	var iterErr error
	for skill, err := range c.IterSkills(t.Context(), mcp.ListSkillsRequest{}) {
		if err != nil {
			iterErr = err
			break
		}
		names = append(names, skill.Name())
	}
	require.ErrorIs(t, iterErr, ErrRepeatedListCursor)
	assert.Equal(t, []string{"git-workflow", "refunds"}, names)
}

type cancelAfterFirstPage struct {
	scriptedPageTransport
	cancel context.CancelFunc
}

func (t *cancelAfterFirstPage) SendRequest(ctx context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	resp, err := t.scriptedPageTransport.SendRequest(ctx, request)
	t.cancel()
	return resp, err
}

type jsonRPCErrorTransport struct {
	code    int
	message string
}

func (t *jsonRPCErrorTransport) Start(context.Context) error { return nil }
func (t *jsonRPCErrorTransport) SendNotification(context.Context, mcp.JSONRPCNotification) error {
	return nil
}
func (t *jsonRPCErrorTransport) SetNotificationHandler(func(mcp.JSONRPCNotification)) {}
func (t *jsonRPCErrorTransport) Close() error                                         { return nil }
func (t *jsonRPCErrorTransport) GetSessionId() string                                 { return "session" }

func (t *jsonRPCErrorTransport) SendRequest(_ context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	return &transport.JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      request.ID,
		Error:   &mcp.JSONRPCErrorDetails{Code: t.code, Message: t.message},
	}, nil
}

type staticResultTransport struct {
	method string
	body   string
}

func (t *staticResultTransport) Start(context.Context) error { return nil }
func (t *staticResultTransport) SendNotification(context.Context, mcp.JSONRPCNotification) error {
	return nil
}
func (t *staticResultTransport) SetNotificationHandler(func(mcp.JSONRPCNotification)) {}
func (t *staticResultTransport) Close() error                                         { return nil }
func (t *staticResultTransport) GetSessionId() string                                 { return "session" }

func (t *staticResultTransport) SendRequest(_ context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	if request.Method != t.method {
		return nil, errors.New("unexpected method " + request.Method)
	}
	return &transport.JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      request.ID,
		Result:  json.RawMessage(t.body),
	}, nil
}

type skillReadTransport struct {
	mu   sync.Mutex
	uri  string
	body string
	seen []string
}

func (t *skillReadTransport) Start(context.Context) error { return nil }
func (t *skillReadTransport) SendNotification(context.Context, mcp.JSONRPCNotification) error {
	return nil
}
func (t *skillReadTransport) SetNotificationHandler(func(mcp.JSONRPCNotification)) {}
func (t *skillReadTransport) Close() error                                         { return nil }
func (t *skillReadTransport) GetSessionId() string                                 { return "session" }

func (t *skillReadTransport) methods() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.seen...)
}

func (t *skillReadTransport) SendRequest(_ context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	t.mu.Lock()
	t.seen = append(t.seen, request.Method)
	t.mu.Unlock()

	var body string
	switch request.Method {
	case string(mcp.MethodSkillsGet):
		body = `{"skill":{"uri":"` + t.uri + `","frontmatter":{"name":"git-workflow","description":"Git rules"},"resources":[{"uri":"` + t.uri + `","digest":"` + skillDigest + `","size":11}]}}`
	case string(mcp.MethodResourcesRead):
		params, ok := request.Params.(mcp.ReadResourceParams)
		if !ok || params.URI != t.uri {
			return nil, errors.New("unexpected resources/read")
		}
		body = `{"contents":[{"uri":"` + t.uri + `","mimeType":"text/markdown","text":"` + t.body + `"}]}`
	default:
		return nil, errors.New("unexpected method " + request.Method)
	}
	return &transport.JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      request.ID,
		Result:  json.RawMessage(body),
	}, nil
}

func TestClient_GetSkillRejectsEntryTypeErrorAndResultType(t *testing.T) {
	t.Parallel()

	rejected := []struct {
		name string
		body string
	}{
		{
			name: "entry type error",
			body: `{"skill":{"uri":"skill://git-workflow/SKILL.md","frontmatter":[],"resources":"dynamic"}}`,
		},
		{
			name: "unsupported result type",
			body: `{"resultType":"unknown-kind","skill":{"uri":"skill://git-workflow/SKILL.md","frontmatter":{"name":"git-workflow","description":"rules"},"resources":"dynamic"}}`,
		},
	}
	for _, tt := range rejected {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tr := &staticResultTransport{method: "skills/get", body: tt.body}
			c := NewClient(tr, WithSession())
			_, err := c.GetSkill(t.Context(), mcp.GetSkillRequest{
				Params: mcp.GetSkillParams{URI: "skill://git-workflow/SKILL.md"},
			})
			require.ErrorIs(t, err, mcp.ErrInvalidSkill)
		})
	}

	tr := &staticResultTransport{method: "skills/get", body: `{"ttlMs":300000,"cacheScope":"public","skill":{"uri":"skill://git-workflow/SKILL.md","frontmatter":{"name":"git-workflow","description":"rules"},"resources":"dynamic"}}`}
	c := NewClient(tr, WithSession())
	got, err := c.GetSkill(t.Context(), mcp.GetSkillRequest{
		Params: mcp.GetSkillParams{URI: "skill://git-workflow/SKILL.md"},
	})
	require.NoError(t, err)
	require.NotNil(t, got.TTLMs)
	assert.Equal(t, int64(300000), *got.TTLMs)
	assert.Equal(t, mcp.CacheScopePublic, got.CacheScope)
}

func TestClient_ListSkillsRejectsUnsupportedResultType(t *testing.T) {
	t.Parallel()

	tr := &scriptedPageTransport{
		method: "skills/list",
		pages:  []json.RawMessage{json.RawMessage(`{"resultType":"unknown-kind","skills":[]}`)},
	}
	c := NewClient(tr, WithSession())

	_, err := c.ListSkills(t.Context(), mcp.ListSkillsRequest{})
	require.ErrorIs(t, err, mcp.ErrInvalidSkill)
}

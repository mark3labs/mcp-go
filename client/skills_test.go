package client

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	skillsListMethod    = string(mcp.MethodSkillsList)
	skillsGetMethod     = string(mcp.MethodSkillsGet)
	resourcesReadMethod = string(mcp.MethodResourcesRead)

	testSkillDigest = "sha256:" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testFileDigest  = "sha256:" + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func TestClient_ListSkillsFollowsPagination(t *testing.T) {
	pageOne := `{"resultType":"complete","ttlMs":1500,"cacheScope":"public","skills":[` +
		`{"uri":"skill://git-workflow/SKILL.md","frontmatter":{"name":"git-workflow","description":"Git conventions"},` +
		`"resources":[` +
		`{"uri":"skill://git-workflow/SKILL.md","digest":"` + testSkillDigest + `","size":2314},` +
		`{"uri":"skill://git-workflow/references/GUIDE.md","digest":"` + testFileDigest + `","size":42}]}],` +
		`"nextCursor":"page-2"}`
	pageTwo := `{"skills":[` +
		`{"uri":"skill://generated/SKILL.md","frontmatter":{"name":"generated","description":"Generated skill","license":"MIT"},` +
		`"resources":"dynamic"}]}`

	tr := newSkillsScriptTransport(map[string][]transport.JSONRPCResponse{
		skillsListMethod: {
			skillsTestResult(pageOne),
			skillsTestResult(pageTwo),
		},
	})
	c := NewClient(tr, WithSession())

	request := mcp.ListSkillsRequest{}
	request.Params.Cursor = "page-0"
	result, err := c.ListSkills(t.Context(), request)
	require.NoError(t, err)

	require.Len(t, result.Skills, 2)
	assert.Empty(t, result.NextCursor)
	assert.Equal(t, 2, tr.callCount(skillsListMethod))
	assert.Equal(t, []string{"page-0", "page-2"}, tr.cursors(skillsListMethod))
	require.NotNil(t, result.TTLMs)
	assert.Equal(t, int64(1500), *result.TTLMs)
	assert.Equal(t, mcp.CacheScopePublic, result.CacheScope)

	static := result.Skills[0]
	assert.Equal(t, "skill://git-workflow/SKILL.md", static.URI)
	assert.Equal(t, "git-workflow", static.Frontmatter["name"])
	assert.False(t, static.Resources.Dynamic)
	require.Len(t, static.Resources.Files, 2)
	assert.Equal(t, "skill://git-workflow/SKILL.md", static.Resources.Files[0].URI)
	assert.Equal(t, int64(2314), static.Resources.Files[0].Size)
	assert.Equal(t, "skill://git-workflow/references/GUIDE.md", static.Resources.Files[1].URI)

	dynamic := result.Skills[1]
	assert.Equal(t, "generated", dynamic.Frontmatter["name"])
	assert.Equal(t, "MIT", dynamic.Frontmatter["license"])
	assert.True(t, dynamic.Resources.Dynamic)
	assert.Nil(t, dynamic.Resources.Files)
}

func TestClient_ListSkillsByPage(t *testing.T) {
	tr := newSkillsScriptTransport(map[string][]transport.JSONRPCResponse{
		skillsListMethod: {
			skillsTestResult(`{"skills":[],"nextCursor":"page-2"}`),
		},
	})
	c := NewClient(tr, WithSession())

	result, err := c.ListSkillsByPage(t.Context(), mcp.ListSkillsRequest{})
	require.NoError(t, err)
	assert.Empty(t, result.Skills)
	assert.Equal(t, mcp.Cursor("page-2"), result.NextCursor)
	assert.Equal(t, 1, tr.callCount(skillsListMethod))
}

func TestClient_ListSkillsRejectsRepeatedCursor(t *testing.T) {
	tests := []struct {
		name      string
		pages     []string
		wantCalls int
	}{
		{
			name: "same cursor returned again",
			pages: []string{
				`{"skills":[],"nextCursor":"page-2"}`,
				`{"skills":[],"nextCursor":"page-2"}`,
			},
			wantCalls: 2,
		},
		{
			name: "cursor cycles back to an earlier page",
			pages: []string{
				`{"skills":[],"nextCursor":"page-2"}`,
				`{"skills":[],"nextCursor":"page-3"}`,
				`{"skills":[],"nextCursor":"page-2"}`,
			},
			wantCalls: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := newSkillsScriptTransport(map[string][]transport.JSONRPCResponse{
				skillsListMethod: skillsPageResponses(tt.pages...),
			})
			c := NewClient(tr, WithSession())

			_, err := c.ListSkills(t.Context(), mcp.ListSkillsRequest{})
			require.ErrorIs(t, err, ErrRepeatedListCursor)
			assert.Equal(t, tt.wantCalls, tr.callCount(skillsListMethod))
		})
	}
}

func TestClient_ListSkillsCancellation(t *testing.T) {
	t.Run("cancelled before the first page", func(t *testing.T) {
		tr := newSkillsScriptTransport(nil)
		c := NewClient(tr, WithSession())
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := c.ListSkills(ctx, mcp.ListSkillsRequest{})
		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, tr.callCount(skillsListMethod))
	})

	t.Run("cancelled between pages", func(t *testing.T) {
		tr := newSkillsScriptTransport(map[string][]transport.JSONRPCResponse{
			skillsListMethod: {
				skillsTestResult(`{"skills":[],"nextCursor":"page-2"}`),
			},
		})
		c := NewClient(tr, WithSession())
		ctx, cancel := context.WithCancel(t.Context())
		tr.afterResponse = func(transport.JSONRPCRequest) { cancel() }

		_, err := c.ListSkills(ctx, mcp.ListSkillsRequest{})
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 1, tr.callCount(skillsListMethod))
	})
}

func TestClient_ListSkillsErrors(t *testing.T) {
	tests := []struct {
		name         string
		response     transport.JSONRPCResponse
		wantErr      error
		wantContains string
	}{
		{
			name:     "method not found",
			response: skillsTestError(mcp.METHOD_NOT_FOUND, "method not found"),
			wantErr:  mcp.ErrMethodNotFound,
		},
		{
			name:     "invalid params",
			response: skillsTestError(mcp.INVALID_PARAMS, "invalid params"),
			wantErr:  mcp.ErrInvalidParams,
		},
		{
			name:         "malformed json",
			response:     skillsTestResult(`{`),
			wantContains: "failed to unmarshal response",
		},
		{
			name:         "missing skills array",
			response:     skillsTestResult(`{"resultType":"complete"}`),
			wantContains: "skills is missing",
		},
		{
			name:         "null skills array",
			response:     skillsTestResult(`{"skills":null}`),
			wantContains: "skills is missing",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := newSkillsScriptTransport(map[string][]transport.JSONRPCResponse{
				skillsListMethod: {tt.response},
			})
			c := NewClient(tr, WithSession())

			_, err := c.ListSkills(t.Context(), mcp.ListSkillsRequest{})
			require.Error(t, err)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			}
			if tt.wantContains != "" {
				assert.Contains(t, err.Error(), tt.wantContains)
			}
			assert.Equal(t, 1, tr.callCount(skillsListMethod))
		})
	}
}

func TestClient_ListSkillsSkipsInvalidEntries(t *testing.T) {
	invalid := []struct {
		name  string
		entry string
	}{
		{
			name:  "missing resources",
			entry: `{"uri":"skill://invalid/SKILL.md","frontmatter":{"name":"invalid","description":"Invalid"}}`,
		},
		{
			name: "unknown resources marker",
			entry: `{"uri":"skill://invalid/SKILL.md","frontmatter":{"name":"invalid","description":"Invalid"},` +
				`"resources":"generated"}`,
		},
		{
			name: "resource without size",
			entry: `{"uri":"skill://invalid/SKILL.md","frontmatter":{"name":"invalid","description":"Invalid"},` +
				`"resources":[{"uri":"skill://invalid/SKILL.md","digest":"sha256:aaaa"}]}`,
		},
		{
			name:  "missing frontmatter",
			entry: `{"uri":"skill://invalid/SKILL.md","resources":"dynamic"}`,
		},
		{
			name: "manifest missing skill md",
			entry: `{"uri":"skill://invalid/SKILL.md","frontmatter":{"name":"invalid","description":"Invalid"},` +
				`"resources":[{"uri":"skill://invalid/other.md","digest":"sha256:aaaa","size":1}]}`,
		},
	}
	valid := `{"uri":"skill://valid/SKILL.md","frontmatter":{"name":"valid","description":"Valid"},` +
		`"resources":"dynamic"}`

	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			tr := newSkillsScriptTransport(map[string][]transport.JSONRPCResponse{
				skillsListMethod: {skillsTestResult(`{"skills":[` + tt.entry + `,` + valid + `]}`)},
			})
			c := NewClient(tr, WithSession())

			result, err := c.ListSkills(t.Context(), mcp.ListSkillsRequest{})
			require.NoError(t, err, "one invalid entry must not discard valid siblings")
			require.Len(t, result.Skills, 1)
			assert.Equal(t, "skill://valid/SKILL.md", result.Skills[0].URI)
		})
	}
}

func TestClient_GetSkill(t *testing.T) {
	const uri = "skill://pdf-processing/SKILL.md"
	resultJSON := `{"resultType":"complete","skill":{` +
		`"uri":"skill://pdf-processing/SKILL.md",` +
		`"frontmatter":{"name":"pdf-processing","description":"Extract, fill, and assemble PDF documents","metadata":{"version":"2.1.0"}},` +
		`"resources":[` +
		`{"uri":"skill://pdf-processing/SKILL.md","digest":"` + testSkillDigest + `","size":5120},` +
		`{"uri":"skill://pdf-processing/references/FORMS.md","digest":"` + testFileDigest + `","size":18433}]}}`

	tr := newSkillsScriptTransport(map[string][]transport.JSONRPCResponse{
		skillsGetMethod: {skillsTestResult(resultJSON)},
	})
	c := NewClient(tr, WithSession())

	result, err := c.GetSkill(t.Context(), mcp.GetSkillRequest{
		Params: mcp.GetSkillParams{URI: uri},
	})
	require.NoError(t, err)
	assert.Equal(t, mcp.ResultTypeComplete, result.ResultType)
	assert.Equal(t, uri, result.Skill.URI)
	assert.Equal(t, "pdf-processing", result.Skill.Frontmatter["name"])
	assert.False(t, result.Skill.Resources.Dynamic)
	require.Len(t, result.Skill.Resources.Files, 2)
	assert.Equal(t, "skill://pdf-processing/references/FORMS.md", result.Skill.Resources.Files[1].URI)

	params := tr.params(skillsGetMethod)
	require.Len(t, params, 1)
	assert.Equal(t, uri, params[0]["uri"])
}

func TestClient_GetSkillErrors(t *testing.T) {
	const uri = "skill://demo/SKILL.md"

	tests := []struct {
		name         string
		response     transport.JSONRPCResponse
		wantErr      error
		wantContains string
	}{
		{
			name:     "method not found",
			response: skillsTestError(mcp.METHOD_NOT_FOUND, "method not found"),
			wantErr:  mcp.ErrMethodNotFound,
		},
		{
			name:     "invalid params",
			response: skillsTestError(mcp.INVALID_PARAMS, "invalid params"),
			wantErr:  mcp.ErrInvalidParams,
		},
		{
			name:         "missing skill",
			response:     skillsTestResult(`{"resultType":"complete"}`),
			wantContains: "skill is missing",
		},
		{
			name:         "null skill",
			response:     skillsTestResult(`{"resultType":"complete","skill":null}`),
			wantContains: "uri is missing",
		},
		{
			name: "uri mismatch",
			response: skillsTestResult(
				`{"resultType":"complete","skill":{"uri":"skill://other/SKILL.md",` +
					`"frontmatter":{"name":"other","description":"Other"},"resources":"dynamic"}}`),
			wantContains: "returned skill",
		},
		{
			name: "malformed resources",
			response: skillsTestResult(
				`{"resultType":"complete","skill":{"uri":"skill://demo/SKILL.md",` +
					`"frontmatter":{"name":"demo","description":"Demo"},"resources":{}}}`),
			wantContains: "must be an array",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := newSkillsScriptTransport(map[string][]transport.JSONRPCResponse{
				skillsGetMethod: {tt.response},
			})
			c := NewClient(tr, WithSession())

			_, err := c.GetSkill(t.Context(), mcp.GetSkillRequest{
				Params: mcp.GetSkillParams{URI: uri},
			})
			require.Error(t, err)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			}
			if tt.wantContains != "" {
				assert.Contains(t, err.Error(), tt.wantContains)
			}
			assert.Equal(t, 1, tr.callCount(skillsGetMethod))
		})
	}
}

func TestClient_GetSkillRequiresURI(t *testing.T) {
	tr := newSkillsScriptTransport(nil)
	c := NewClient(tr, WithSession())

	_, err := c.GetSkill(t.Context(), mcp.GetSkillRequest{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "requires a uri")
	assert.Zero(t, tr.callCount(skillsGetMethod))
}

func TestClient_GetSkillCancellation(t *testing.T) {
	tr := newSkillsScriptTransport(nil)
	c := NewClient(tr, WithSession())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := c.GetSkill(ctx, mcp.GetSkillRequest{
		Params: mcp.GetSkillParams{URI: "skill://demo/SKILL.md"},
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, tr.callCount(skillsGetMethod))
}

func TestClient_ListSkillsReadResourceIntegration(t *testing.T) {
	const (
		skillURI  = "skill://git-workflow/SKILL.md"
		guideURI  = "skill://git-workflow/references/GUIDE.md"
		skillText = "# Git Workflow\n\nUse conventional commits.\n"
		guideText = "Follow the team's branch naming convention."
	)
	skillDigest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(skillText)))
	guideDigest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(guideText)))

	listJSON := fmt.Sprintf(
		`{"skills":[{"uri":%q,"frontmatter":{"name":"git-workflow","description":"Git conventions"},`+
			`"resources":[{"uri":%q,"digest":%q,"size":%d},{"uri":%q,"digest":%q,"size":%d}]}]}`,
		skillURI, skillURI, skillDigest, len(skillText), guideURI, guideDigest, len(guideText),
	)
	readResponse := func(uri, text string) transport.JSONRPCResponse {
		return skillsTestResult(fmt.Sprintf(
			`{"contents":[{"uri":%q,"mimeType":"text/markdown","text":%q}]}`, uri, text))
	}

	tr := newSkillsScriptTransport(map[string][]transport.JSONRPCResponse{
		skillsListMethod:    {skillsTestResult(listJSON)},
		resourcesReadMethod: {readResponse(skillURI, skillText), readResponse(guideURI, guideText)},
	})
	c := NewClient(tr, WithSession())

	listed, err := c.ListSkills(t.Context(), mcp.ListSkillsRequest{})
	require.NoError(t, err)
	require.Len(t, listed.Skills, 1)
	skill := listed.Skills[0]
	require.False(t, skill.Resources.Dynamic)

	manifest := make(map[string]mcp.SkillResource, len(skill.Resources.Files))
	for _, file := range skill.Resources.Files {
		manifest[file.URI] = file
	}

	read, err := c.ReadResource(t.Context(), mcp.ReadResourceRequest{
		Params: mcp.ReadResourceParams{URI: skill.URI},
	})
	require.NoError(t, err)
	require.Len(t, read.Contents, 1)
	contents, ok := read.Contents[0].(mcp.TextResourceContents)
	require.True(t, ok)
	assert.Equal(t, skillText, contents.Text)

	entry, ok := manifest[contents.URI]
	require.True(t, ok)
	assert.Equal(t, int64(len(contents.Text)), entry.Size)
	assert.Equal(t, fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(contents.Text))), entry.Digest)

	guide, err := c.ReadResource(t.Context(), mcp.ReadResourceRequest{
		Params: mcp.ReadResourceParams{URI: guideURI},
	})
	require.NoError(t, err)
	require.Len(t, guide.Contents, 1)
	guideContents, ok := guide.Contents[0].(mcp.TextResourceContents)
	require.True(t, ok)
	assert.Equal(t, guideText, guideContents.Text)
	assert.Equal(t, 2, tr.callCount(resourcesReadMethod))
}

type skillsScriptTransport struct {
	mu            sync.Mutex
	responses     map[string][]transport.JSONRPCResponse
	requests      []transport.JSONRPCRequest
	afterResponse func(transport.JSONRPCRequest)
}

func newSkillsScriptTransport(responses map[string][]transport.JSONRPCResponse) *skillsScriptTransport {
	return &skillsScriptTransport{responses: responses}
}

func (t *skillsScriptTransport) Start(context.Context) error { return nil }

func (t *skillsScriptTransport) SendRequest(
	_ context.Context,
	request transport.JSONRPCRequest,
) (*transport.JSONRPCResponse, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.requests = append(t.requests, request)
	queue := t.responses[request.Method]
	if len(queue) == 0 {
		return nil, fmt.Errorf("no scripted %s response", request.Method)
	}
	response := queue[0]
	t.responses[request.Method] = queue[1:]
	if t.afterResponse != nil {
		t.afterResponse(request)
	}
	return &response, nil
}

func (t *skillsScriptTransport) SendNotification(context.Context, mcp.JSONRPCNotification) error {
	return nil
}

func (t *skillsScriptTransport) SetNotificationHandler(func(mcp.JSONRPCNotification)) {}

func (t *skillsScriptTransport) Close() error { return nil }

func (t *skillsScriptTransport) GetSessionId() string { return "session" }

func (t *skillsScriptTransport) callCount(method string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	var count int
	for _, request := range t.requests {
		if request.Method == method {
			count++
		}
	}
	return count
}

func (t *skillsScriptTransport) params(method string) []map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	var params []map[string]any
	for _, request := range t.requests {
		if request.Method != method {
			continue
		}
		encoded, err := json.Marshal(request.Params)
		if err != nil {
			continue
		}
		var fields map[string]any
		if err := json.Unmarshal(encoded, &fields); err != nil {
			continue
		}
		params = append(params, fields)
	}
	return params
}

func (t *skillsScriptTransport) cursors(method string) []string {
	params := t.params(method)
	cursors := make([]string, 0, len(params))
	for _, fields := range params {
		cursor, _ := fields["cursor"].(string)
		cursors = append(cursors, cursor)
	}
	return cursors
}

func skillsTestResult(raw string) transport.JSONRPCResponse {
	return transport.JSONRPCResponse{
		JSONRPC: "2.0",
		Result:  json.RawMessage(raw),
	}
}

func skillsTestError(code int, message string) transport.JSONRPCResponse {
	return transport.JSONRPCResponse{
		JSONRPC: "2.0",
		Error:   &mcp.JSONRPCErrorDetails{Code: code, Message: message},
	}
}

func skillsPageResponses(pages ...string) []transport.JSONRPCResponse {
	responses := make([]transport.JSONRPCResponse, 0, len(pages))
	for _, page := range pages {
		responses = append(responses, skillsTestResult(page))
	}
	return responses
}

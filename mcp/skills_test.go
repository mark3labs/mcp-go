package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSkillMethodConstants(t *testing.T) {
	assert.Equal(t, MCPMethod("skills/list"), MethodSkillsList)
	assert.Equal(t, MCPMethod("skills/get"), MethodSkillsGet)
	assert.Equal(t, "io.modelcontextprotocol/skills", SkillsExtensionID)
	assert.Equal(t, "dynamic", SkillResourcesDynamic)
}

func TestSkillUnmarshal(t *testing.T) {
	const (
		skillURI = "skill://demo/SKILL.md"
		fileURI  = "skill://demo/references/GUIDE.md"
	)

	tests := []struct {
		name      string
		raw       string
		wantErr   string
		wantSkill func(t *testing.T, skill Skill)
	}{
		{
			name: "static resources",
			raw: `{"uri":"skill://demo/SKILL.md",` +
				`"frontmatter":{"name":"demo","description":"Demo skill","license":"MIT","metadata":{"version":"1.0.0"}},` +
				`"resources":[` +
				`{"uri":"skill://demo/SKILL.md","digest":"sha256:aaaaaaaa","size":10},` +
				`{"uri":"skill://demo/references/GUIDE.md","digest":"sha256:bbbbbbbb","size":0}]}`,
			wantSkill: func(t *testing.T, skill Skill) {
				assert.Equal(t, skillURI, skill.URI)
				assert.Equal(t, "demo", skill.Frontmatter["name"])
				assert.Equal(t, "MIT", skill.Frontmatter["license"])
				assert.False(t, skill.Resources.Dynamic)
				require.Len(t, skill.Resources.Files, 2)
				assert.Equal(t, skillURI, skill.Resources.Files[0].URI)
				assert.Equal(t, "sha256:aaaaaaaa", skill.Resources.Files[0].Digest)
				assert.Equal(t, int64(10), skill.Resources.Files[0].Size)
				assert.Equal(t, fileURI, skill.Resources.Files[1].URI)
				assert.Equal(t, int64(0), skill.Resources.Files[1].Size)
			},
		},
		{
			name: "dynamic resources",
			raw:  `{"uri":"skill://demo/SKILL.md","frontmatter":{"name":"demo","description":"Demo skill"},"resources":"dynamic"}`,
			wantSkill: func(t *testing.T, skill Skill) {
				assert.True(t, skill.Resources.Dynamic)
				assert.Nil(t, skill.Resources.Files)
			},
		},
		{
			name:    "missing uri",
			raw:     `{"frontmatter":{"name":"demo"},"resources":"dynamic"}`,
			wantErr: "uri is missing",
		},
		{
			name:    "missing frontmatter",
			raw:     `{"uri":"skill://demo/SKILL.md","resources":"dynamic"}`,
			wantErr: "frontmatter is missing",
		},
		{
			name:    "null frontmatter",
			raw:     `{"uri":"skill://demo/SKILL.md","frontmatter":null,"resources":"dynamic"}`,
			wantErr: "frontmatter is missing",
		},
		{
			name:    "non-object frontmatter",
			raw:     `{"uri":"skill://demo/SKILL.md","frontmatter":"demo","resources":"dynamic"}`,
			wantErr: "cannot unmarshal",
		},
		{
			name:    "missing resources",
			raw:     `{"uri":"skill://demo/SKILL.md","frontmatter":{"name":"demo"}}`,
			wantErr: "resources is missing",
		},
		{
			name:    "null resources",
			raw:     `{"uri":"skill://demo/SKILL.md","frontmatter":{"name":"demo"},"resources":null}`,
			wantErr: "must be an array",
		},
		{
			name:    "unknown resources marker",
			raw:     `{"uri":"skill://demo/SKILL.md","frontmatter":{"name":"demo"},"resources":"generated"}`,
			wantErr: "must be an array",
		},
		{
			name:    "empty resource list",
			raw:     `{"uri":"skill://demo/SKILL.md","frontmatter":{"name":"demo"},"resources":[]}`,
			wantErr: "must include the skill's SKILL.md",
		},
		{
			name:    "missing resource uri",
			raw:     `{"uri":"skill://demo/SKILL.md","frontmatter":{"name":"demo"},"resources":[{"digest":"sha256:aaaa","size":1}]}`,
			wantErr: "uri is missing",
		},
		{
			name:    "missing resource digest",
			raw:     `{"uri":"skill://demo/SKILL.md","frontmatter":{"name":"demo"},"resources":[{"uri":"skill://demo/SKILL.md","size":1}]}`,
			wantErr: "digest is missing",
		},
		{
			name:    "missing resource size",
			raw:     `{"uri":"skill://demo/SKILL.md","frontmatter":{"name":"demo"},"resources":[{"uri":"skill://demo/SKILL.md","digest":"sha256:aaaa"}]}`,
			wantErr: "size is missing",
		},
		{
			name:    "negative resource size",
			raw:     `{"uri":"skill://demo/SKILL.md","frontmatter":{"name":"demo"},"resources":[{"uri":"skill://demo/SKILL.md","digest":"sha256:aaaa","size":-1}]}`,
			wantErr: "size is negative",
		},
		{
			name: "duplicate resource",
			raw: `{"uri":"skill://demo/SKILL.md","frontmatter":{"name":"demo"},"resources":[` +
				`{"uri":"skill://demo/SKILL.md","digest":"sha256:aaaa","size":1},` +
				`{"uri":"skill://demo/SKILL.md","digest":"sha256:bbbb","size":2}]}`,
			wantErr: "more than once",
		},
		{
			name: "manifest missing SKILL.md",
			raw: `{"uri":"skill://demo/SKILL.md","frontmatter":{"name":"demo"},"resources":[` +
				`{"uri":"skill://demo/references/GUIDE.md","digest":"sha256:aaaa","size":1}]}`,
			wantErr: "does not include its SKILL.md",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var skill Skill
			err := json.Unmarshal([]byte(tt.raw), &skill)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, tt.wantSkill)
			tt.wantSkill(t, skill)
		})
	}
}

func TestSkillResourcesMarshal(t *testing.T) {
	tests := []struct {
		name      string
		resources SkillResources
		want      string
		wantErr   bool
	}{
		{
			name: "static",
			resources: SkillResources{Files: []SkillResource{
				{URI: "skill://demo/SKILL.md", Digest: "sha256:aaaa", Size: 1},
			}},
			want: `[{"uri":"skill://demo/SKILL.md","digest":"sha256:aaaa","size":1}]`,
		},
		{
			name:      "dynamic",
			resources: SkillResources{Dynamic: true},
			want:      `"dynamic"`,
		},
		{
			name:    "unset",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			encoded, err := json.Marshal(tt.resources)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.JSONEq(t, tt.want, string(encoded))
		})
	}
}

func TestSkillMarshal(t *testing.T) {
	skill := Skill{
		URI:         "skill://demo/SKILL.md",
		Frontmatter: map[string]any{"name": "demo", "description": "Demo skill"},
		Resources:   SkillResources{Dynamic: true},
	}

	encoded, err := json.Marshal(skill)
	require.NoError(t, err)
	assert.JSONEq(t,
		`{"uri":"skill://demo/SKILL.md","frontmatter":{"name":"demo","description":"Demo skill"},"resources":"dynamic"}`,
		string(encoded))
}

func TestParseSkillsResults(t *testing.T) {
	t.Run("list nil response", func(t *testing.T) {
		_, err := ParseListSkillsResult(nil)
		require.Error(t, err)
	})

	t.Run("list missing skills", func(t *testing.T) {
		raw := json.RawMessage(`{"resultType":"complete"}`)
		_, err := ParseListSkillsResult(&raw)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "skills is missing")
	})

	t.Run("list accepts empty listing", func(t *testing.T) {
		raw := json.RawMessage(`{"skills":[]}`)
		result, err := ParseListSkillsResult(&raw)
		require.NoError(t, err)
		assert.Empty(t, result.Skills)
	})

	t.Run("get nil response", func(t *testing.T) {
		_, err := ParseGetSkillResult(nil)
		require.Error(t, err)
	})

	t.Run("get missing skill", func(t *testing.T) {
		raw := json.RawMessage(`{"resultType":"complete"}`)
		_, err := ParseGetSkillResult(&raw)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "skill is missing")
	})

	t.Run("get valid skill", func(t *testing.T) {
		raw := json.RawMessage(`{"resultType":"complete","skill":{"uri":"skill://demo/SKILL.md","frontmatter":{"name":"demo","description":"Demo"},"resources":"dynamic"}}`)
		result, err := ParseGetSkillResult(&raw)
		require.NoError(t, err)
		assert.Equal(t, ResultTypeComplete, result.ResultType)
		assert.Equal(t, "skill://demo/SKILL.md", result.Skill.URI)
		assert.True(t, result.Skill.Resources.Dynamic)
	})
}

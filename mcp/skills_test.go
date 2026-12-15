package mcp

import (
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testSkillDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestSkillResources_RoundTrip(t *testing.T) {
	t.Parallel()

	dynamic := SkillResources{Dynamic: true}
	encoded, err := json.Marshal(dynamic)
	require.NoError(t, err)
	assert.JSONEq(t, `"dynamic"`, string(encoded))

	var decoded SkillResources
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	assert.True(t, decoded.Dynamic)
	assert.Nil(t, decoded.Files)

	manifest := SkillResources{Files: []SkillFile{{
		URI:    "skill://git-workflow/SKILL.md",
		Digest: testSkillDigest,
		Size:   12,
	}}}
	encoded, err = json.Marshal(manifest)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	assert.False(t, decoded.Dynamic)
	require.Len(t, decoded.Files, 1)
	assert.Equal(t, int64(12), decoded.Files[0].Size)
}

func TestSkill_ValidateAndListSkipsInvalid(t *testing.T) {
	t.Parallel()

	valid := skillEntryJSON("skill://git-workflow/SKILL.md", "git-workflow", "Follow the git rules", `[
		{"uri":"skill://git-workflow/SKILL.md","digest":"`+testSkillDigest+`","size":4},
		{"uri":"skill://git-workflow/references/FORMS.md","digest":"`+testSkillDigest+`","size":8}
	]`)
	nested := skillEntryJSON("skill://acme/billing/refunds/SKILL.md", "refunds", "Process refunds", `[
		{"uri":"skill://acme/billing/refunds/SKILL.md","digest":"`+testSkillDigest+`","size":3}
	]`)
	dynamic := `{
		"uri":"skill://pdf-processing/SKILL.md",
		"frontmatter":{"name":"pdf-processing","description":"Fill PDFs","metadata":{"version":"2.1.0"}},
		"resources":"dynamic"
	}`

	page := `{
		"resultType":"complete",
		"nextCursor":"page-2",
		"ttlMs":1000,
		"skills":[
			` + valid + `,
			{"uri":"skill://git-workflow/SKILL.md","frontmatter":{"name":"git-workflow","description":"missing resources"}},
			{"uri":"skill://git-workflow/SKILL.md","frontmatter":{"name":"git-workflow","description":"bad marker"},"resources":"archive"},
			{"uri":"skill://git-workflow/SKILL.md","frontmatter":{"name":"other","description":"name mismatch"},"resources":"dynamic"},
			{"uri":"skill://git-workflow/SKILL.md","frontmatter":{"name":"git-workflow","description":"outside"},"resources":[
				{"uri":"skill://git-workflow/SKILL.md","digest":"` + testSkillDigest + `","size":1},
				{"uri":"skill://other/file.md","digest":"` + testSkillDigest + `","size":1}
			]},
			{"uri":"skill://git-workflow/SKILL.md","frontmatter":{"name":"git-workflow","description":"no size"},"resources":[
				{"uri":"skill://git-workflow/SKILL.md","digest":"` + testSkillDigest + `"}
			]},
			{"uri":"skill://git-workflow/SKILL.md","frontmatter":{"name":"git-workflow","description":"bad digest"},"resources":[
				{"uri":"skill://git-workflow/SKILL.md","digest":"md5:abc","size":1}
			]},
			{"uri":"skill://git-workflow/SKILL.md","frontmatter":{"name":"git-workflow","description":"duplicate"},"resources":[
				{"uri":"skill://git-workflow/SKILL.md","digest":"` + testSkillDigest + `","size":1},
				{"uri":"skill://git-workflow/SKILL.md","digest":"` + testSkillDigest + `","size":1}
			]},
			{"uri":"skill://git-workflow/SKILL.md","frontmatter":{"name":"git-workflow","description":"empty"},"resources":[]},
			` + nested + `,
			` + dynamic + `
		]
	}`

	var result ListSkillsResult
	require.NoError(t, json.Unmarshal([]byte(page), &result))
	assert.Equal(t, Cursor("page-2"), result.NextCursor)
	require.NotNil(t, result.TTLMs)
	assert.Equal(t, int64(1000), *result.TTLMs)
	require.Len(t, result.Skills, 3)
	assert.Equal(t, "git-workflow", result.Skills[0].Name())
	file, ok := result.Skills[0].File("skill://git-workflow/references/FORMS.md")
	require.True(t, ok)
	assert.Equal(t, int64(8), file.Size)
	assert.Equal(t, "refunds", result.Skills[1].Name())
	assert.True(t, result.Skills[2].Resources.Dynamic)
	assert.Equal(t, "2.1.0", result.Skills[2].Frontmatter["metadata"].(map[string]any)["version"])

	for _, raw := range []string{
		`{}`,
		`{"nextCursor":"page-2"}`,
		`{"skills":null}`,
		`{"skills":{}}`,
	} {
		var page ListSkillsResult
		err := json.Unmarshal([]byte(raw), &page)
		require.ErrorIs(t, err, ErrInvalidSkill)
	}
}

func TestSkill_FrontmatterConstraints(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		skillName   string
		description string
		valid       bool
	}{
		{
			name:        "simple name",
			skillName:   "pdf-processing",
			description: "Fill PDF forms",
			valid:       true,
		},
		{
			name:        "minimum lengths",
			skillName:   "a",
			description: "x",
			valid:       true,
		},
		{
			name:        "maximum name length",
			skillName:   strings.Repeat("a", 64),
			description: "Fill PDF forms",
			valid:       true,
		},
		{
			name:        "maximum hyphenated name length",
			skillName:   strings.Repeat("a-", 31) + "ab",
			description: "Fill PDF forms",
			valid:       true,
		},
		{
			name:        "maximum description length",
			skillName:   "pdf-processing",
			description: strings.Repeat("d", 1024),
			valid:       true,
		},
		{
			name:        "unicode lowercase name",
			skillName:   "café-résumé",
			description: "Fill PDF forms",
			valid:       true,
		},
		{
			name:        "unicode lowercase cyrillic name",
			skillName:   "мой-навык",
			description: "A skill with Russian name",
			valid:       true,
		},
		{
			name:        "unicode caseless name",
			skillName:   "技能",
			description: "A skill with Chinese name",
			valid:       true,
		},
		{
			name:        "unicode caseless name at 64 characters",
			skillName:   strings.Repeat("技", 64),
			description: "Fill PDF forms",
			valid:       true,
		},
		{
			name:        "unicode digit in name",
			skillName:   "skill-٣",
			description: "Fill PDF forms",
			valid:       true,
		},
		{
			name:        "unicode name at 64 characters",
			skillName:   strings.Repeat("é", 64),
			description: "Fill PDF forms",
			valid:       true,
		},
		{
			name:        "unicode description at 1024 characters",
			skillName:   "pdf-processing",
			description: strings.Repeat("é", 1024),
			valid:       true,
		},
		{
			name:        "uppercase name",
			skillName:   "PDF-Processing",
			description: "Fill PDF forms",
		},
		{
			name:        "consecutive hyphens",
			skillName:   "pdf--processing",
			description: "Fill PDF forms",
		},
		{
			name:        "name too long",
			skillName:   strings.Repeat("a", 65),
			description: "Fill PDF forms",
		},
		{
			name:        "description too long",
			skillName:   "pdf-processing",
			description: strings.Repeat("d", 1025),
		},
		{
			name:        "empty name",
			skillName:   "",
			description: "Fill PDF forms",
		},
		{
			name:        "empty description",
			skillName:   "pdf-processing",
			description: "",
		},
		{
			name:        "leading hyphen",
			skillName:   "-pdf",
			description: "Fill PDF forms",
		},
		{
			name:        "trailing hyphen",
			skillName:   "pdf-",
			description: "Fill PDF forms",
		},
		{
			name:        "only hyphen",
			skillName:   "-",
			description: "Fill PDF forms",
		},
		{
			name:        "name of 64 characters ending in hyphen",
			skillName:   strings.Repeat("a", 63) + "-",
			description: "Fill PDF forms",
		},
		{
			name:        "name of 64 characters starting with hyphen",
			skillName:   "-" + strings.Repeat("a", 63),
			description: "Fill PDF forms",
		},
		{
			name:        "underscore",
			skillName:   "pdf_processing",
			description: "Fill PDF forms",
		},
		{
			name:        "dot",
			skillName:   "pdf.processing",
			description: "Fill PDF forms",
		},
		{
			name:        "space",
			skillName:   "pdf processing",
			description: "Fill PDF forms",
		},
		{
			name:        "unicode uppercase name",
			skillName:   "CAFÉ",
			description: "Fill PDF forms",
		},
		{
			name:        "unicode uppercase cyrillic name",
			skillName:   "НАВЫК",
			description: "Fill PDF forms",
		},
		{
			name:        "unicode name at 65 characters",
			skillName:   strings.Repeat("é", 65),
			description: "Fill PDF forms",
		},
		{
			name:        "unicode caseless name at 65 characters",
			skillName:   strings.Repeat("技", 65),
			description: "Fill PDF forms",
		},
		{
			name:        "unicode description at 1025 characters",
			skillName:   "pdf-processing",
			description: strings.Repeat("é", 1025),
		},
	}

	baseline := Skill{
		URI:         "skill://skills/baseline/SKILL.md",
		Frontmatter: map[string]any{"name": "baseline", "description": "Baseline skill"},
		Resources:   SkillResources{Dynamic: true},
	}
	baselineJSON, err := json.Marshal(baseline)
	require.NoError(t, err)

	for _, tt := range tests {
		for _, dynamic := range []bool{true, false} {
			kind := "static"
			if dynamic {
				kind = "dynamic"
			}
			t.Run(tt.name+"/"+kind, func(t *testing.T) {
				t.Parallel()

				uriName := tt.skillName
				if uriName == "" {
					uriName = "missing"
				}
				uri := "skill://skills/" + url.PathEscape(uriName) + "/SKILL.md"
				resources := SkillResources{Dynamic: true}
				if !dynamic {
					resources = SkillResources{Files: []SkillFile{{URI: uri, Digest: testSkillDigest, Size: 1}}}
				}
				entry := Skill{
					URI:         uri,
					Frontmatter: map[string]any{"name": tt.skillName, "description": tt.description},
					Resources:   resources,
				}

				validateErr := entry.Validate()
				raw, marshalErr := json.Marshal(entry)
				require.NoError(t, marshalErr)

				var listed ListSkillsResult
				page := []byte(`{"skills":[` + string(baselineJSON) + `,` + string(raw) + `]}`)
				require.NoError(t, json.Unmarshal(page, &listed))

				var got GetSkillResult
				getErr := json.Unmarshal([]byte(`{"skill":`+string(raw)+`}`), &got)

				if tt.valid {
					require.NoError(t, validateErr)
					require.Len(t, listed.Skills, 2)
					assert.Equal(t, "baseline", listed.Skills[0].Name())
					assert.Equal(t, tt.skillName, listed.Skills[1].Name())
					assert.Equal(t, tt.description, listed.Skills[1].Description())
					assert.Equal(t, uri, listed.Skills[1].URI)
					require.NoError(t, getErr)
					assert.Equal(t, tt.skillName, got.Skill.Name())
					assert.Equal(t, tt.description, got.Skill.Description())
					return
				}
				require.ErrorIs(t, validateErr, ErrInvalidSkill)
				require.Len(t, listed.Skills, 1)
				assert.Equal(t, "baseline", listed.Skills[0].Name())
				require.ErrorIs(t, getErr, ErrInvalidSkill)
			})
		}
	}
}

func TestSkill_RejectsEscapingResourceURIs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		skillURI string
		skill    string
		fileURI  string
		valid    bool
	}{
		{
			name:     "parent segment",
			skillURI: "skill://git-workflow/SKILL.md",
			skill:    "git-workflow",
			fileURI:  "skill://git-workflow/../other/secret.md",
		},
		{
			name:     "nested parent segments",
			skillURI: "skill://acme/billing/refunds/SKILL.md",
			skill:    "refunds",
			fileURI:  "skill://acme/billing/refunds/../../secrets.md",
		},
		{
			name:     "encoded parent segment",
			skillURI: "skill://git-workflow/SKILL.md",
			skill:    "git-workflow",
			fileURI:  "skill://git-workflow/%2e%2e/secret.md",
		},
		{
			name:     "different skill prefix",
			skillURI: "skill://git-workflow/SKILL.md",
			skill:    "git-workflow",
			fileURI:  "skill://git-workflow-evil/file.md",
		},
		{
			name:     "nested file inside directory",
			skillURI: "skill://acme/billing/refunds/SKILL.md",
			skill:    "refunds",
			fileURI:  "skill://acme/billing/refunds/policy.md",
			valid:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			resources := `[
				{"uri":"` + tt.skillURI + `","digest":"` + testSkillDigest + `","size":1},
				{"uri":"` + tt.fileURI + `","digest":"` + testSkillDigest + `","size":1}
			]`
			entry := skillEntryJSON(tt.skillURI, tt.skill, "Skill files", resources)

			var skill Skill
			require.NoError(t, json.Unmarshal([]byte(entry), &skill))
			err := skill.Validate()

			var listed ListSkillsResult
			listErr := json.Unmarshal([]byte(`{"skills":[`+entry+`]}`), &listed)
			require.NoError(t, listErr)

			var got GetSkillResult
			getErr := json.Unmarshal([]byte(`{"skill":`+entry+`}`), &got)

			if tt.valid {
				require.NoError(t, err)
				require.Len(t, listed.Skills, 1)
				assert.Equal(t, tt.skill, listed.Skills[0].Name())
				_, ok := listed.Skills[0].File(tt.fileURI)
				assert.True(t, ok)
				require.NoError(t, getErr)
				assert.Equal(t, tt.skillURI, got.Skill.URI)
				return
			}
			require.ErrorIs(t, err, ErrInvalidSkill)
			assert.Empty(t, listed.Skills)
			require.ErrorIs(t, getErr, ErrInvalidSkill)
		})
	}
}

func TestGetSkillResult_RejectsInvalidEntry(t *testing.T) {
	t.Parallel()

	raw := `{
		"resultType":"complete",
		"skill":{
			"uri":"skill://pdf-processing/SKILL.md",
			"frontmatter":{"name":"pdf-processing","description":"Fill PDFs"},
			"resources":"dynamic"
		}
	}`
	var got GetSkillResult
	require.NoError(t, json.Unmarshal([]byte(raw), &got))
	assert.Equal(t, "pdf-processing", got.Skill.Name())
	assert.Equal(t, ResultTypeComplete, got.ResultType)

	invalid := `{
		"skill":{
			"uri":"skill://pdf-processing/SKILL.md",
			"frontmatter":{"name":"pdf-processing"},
			"resources":"dynamic"
		}
	}`
	err := json.Unmarshal([]byte(invalid), &got)
	require.ErrorIs(t, err, ErrInvalidSkill)

	err = json.Unmarshal([]byte(`{"skill":null}`), &got)
	require.ErrorIs(t, err, ErrInvalidSkill)
}

func TestSkillNameFromURI(t *testing.T) {
	t.Parallel()

	tests := []struct {
		uri  string
		name string
		ok   bool
	}{
		{uri: "skill://git-workflow/SKILL.md", name: "git-workflow", ok: true},
		{uri: "skill://acme/billing/refunds/SKILL.md", name: "refunds", ok: true},
		{uri: "github://owner/repo/skills/refunds/SKILL.md", name: "refunds", ok: true},
		{uri: "skill://git-workflow/references/FORMS.md", ok: false},
		{uri: "not a uri", ok: false},
	}
	for _, tt := range tests {
		t.Run(tt.uri, func(t *testing.T) {
			t.Parallel()
			name, ok := skillNameFromURI(tt.uri)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.name, name)
		})
	}
}

func TestNewSkillResults(t *testing.T) {
	t.Parallel()

	skill := Skill{
		URI:         "skill://git-workflow/SKILL.md",
		Frontmatter: map[string]any{"name": "git-workflow", "description": "rules"},
		Resources:   SkillResources{Dynamic: true},
	}
	require.NoError(t, skill.Validate())
	listed := NewListSkillsResult([]Skill{skill}, "next")
	assert.Equal(t, Cursor("next"), listed.NextCursor)
	require.Len(t, listed.Skills, 1)
	got := NewGetSkillResult(skill)
	assert.Equal(t, skill.URI, got.Skill.URI)
	assert.ErrorIs(t, Skill{}.Validate(), ErrInvalidSkill)
	assert.True(t, errors.Is(Skill{}.Validate(), ErrInvalidSkill))

	empty := NewListSkillsResult(nil, "")
	encoded, err := json.Marshal(empty)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"skills":[]`)
	var roundTrip ListSkillsResult
	require.NoError(t, json.Unmarshal(encoded, &roundTrip))
	assert.Empty(t, roundTrip.Skills)

	hostOnly := Skill{
		URI:         "skill://refunds/SKILL.md",
		Frontmatter: map[string]any{"name": "refunds", "description": "Process refunds"},
		Resources:   SkillResources{Dynamic: true},
	}
	require.NoError(t, hostOnly.Validate())
	queryEscape := Skill{
		URI:         "skill://acme/refunds?x=/SKILL.md",
		Frontmatter: map[string]any{"name": "refunds", "description": "Process refunds"},
		Resources:   SkillResources{Dynamic: true},
	}
	assert.ErrorIs(t, queryEscape.Validate(), ErrInvalidSkill)
}

func skillEntryJSON(uri, name, description, resources string) string {
	return `{"uri":"` + uri + `","frontmatter":{"name":"` + name + `","description":"` + description + `"},"resources":` + resources + `}`
}

package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ExtensionSkills is the SEP-2640 extension identifier. A server that
// declares it under capabilities.extensions implements skills/list and
// skills/get. Skill file bytes are still read with resources/read.
const ExtensionSkills = "io.modelcontextprotocol/skills"

// SkillResourcesDynamic is the resources value for a skill whose files are
// generated and cannot publish stable digests.
const SkillResourcesDynamic = "dynamic"

// ErrInvalidSkill is returned for a skill entry the client must not load.
// skills/list omits such entries; skills/get fails the call.
var ErrInvalidSkill = errors.New("invalid skill entry")

var skillDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

const (
	// maxSkillNameLength is the Agent Skills limit on frontmatter name
	// length, counted in Unicode characters.
	maxSkillNameLength = 64
	// maxSkillDescriptionLength is the Agent Skills limit on frontmatter
	// description length, counted in Unicode characters.
	maxSkillDescriptionLength = 1024
)

// SkillFile is one file in a skill manifest.
type SkillFile struct {
	// URI is the resource URI of the file, readable with resources/read.
	URI string `json:"uri"`
	// Digest is the SHA-256 of the file's raw bytes, formatted sha256:{hex}.
	Digest string `json:"digest"`
	// Size is the length in bytes of those raw bytes.
	Size int64 `json:"size"`
}

// UnmarshalJSON requires uri, digest, and size. A missing size is not
// treated as zero.
func (f *SkillFile) UnmarshalJSON(data []byte) error {
	var raw struct {
		URI    string `json:"uri"`
		Digest string `json:"digest"`
		Size   *int64 `json:"size"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.Size == nil {
		return fmt.Errorf("%w: file size is missing", ErrInvalidSkill)
	}
	*f = SkillFile{URI: raw.URI, Digest: raw.Digest, Size: *raw.Size}
	return nil
}

// SkillResources is either a complete file manifest or the string "dynamic".
type SkillResources struct {
	// Dynamic is true when the server sent "dynamic" instead of a manifest.
	Dynamic bool
	// Files lists every file of the skill, including SKILL.md, when Dynamic
	// is false.
	Files []SkillFile
}

// MarshalJSON encodes a dynamic skill as "dynamic" and a manifest as an array.
func (r SkillResources) MarshalJSON() ([]byte, error) {
	if r.Dynamic {
		return json.Marshal(SkillResourcesDynamic)
	}
	files := r.Files
	if files == nil {
		files = []SkillFile{}
	}
	return json.Marshal(files)
}

// UnmarshalJSON accepts a file array or the string "dynamic". Any other
// JSON value, including null, is invalid.
func (r *SkillResources) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		return fmt.Errorf("%w: resources is required", ErrInvalidSkill)
	}
	switch data[0] {
	case '"':
		var marker string
		if err := json.Unmarshal(data, &marker); err != nil {
			return err
		}
		if marker != SkillResourcesDynamic {
			return fmt.Errorf("%w: resources marker %q", ErrInvalidSkill, marker)
		}
		r.Dynamic = true
		r.Files = nil
		return nil
	case '[':
		var files []SkillFile
		if err := json.Unmarshal(data, &files); err != nil {
			return err
		}
		r.Dynamic = false
		r.Files = files
		return nil
	default:
		return fmt.Errorf("%w: resources must be an array or %q", ErrInvalidSkill, SkillResourcesDynamic)
	}
}

// Skill is one skills/list or skills/get entry: the SKILL.md URI, its
// frontmatter, and the file manifest.
type Skill struct {
	// URI is the resource URI of the skill's SKILL.md.
	URI string `json:"uri"`
	// Frontmatter is the SKILL.md YAML frontmatter rendered as JSON.
	Frontmatter map[string]any `json:"frontmatter"`
	// Resources is the file manifest, or dynamic when digests cannot be published.
	Resources SkillResources `json:"resources"`
}

// Name returns the frontmatter name, or an empty string when it is absent
// or not a string.
func (s Skill) Name() string {
	name, _ := s.Frontmatter["name"].(string)
	return name
}

// Description returns the frontmatter description, or an empty string when
// it is absent or not a string.
func (s Skill) Description() string {
	description, _ := s.Frontmatter["description"].(string)
	return description
}

// File returns the manifest entry for uri. A dynamic skill has no manifest.
func (s Skill) File(uri string) (SkillFile, bool) {
	if s.Resources.Dynamic {
		return SkillFile{}, false
	}
	for _, file := range s.Resources.Files {
		if file.URI == uri {
			return file, true
		}
	}
	return SkillFile{}, false
}

// Validate reports whether the entry can be loaded. Hosts must not load an
// entry that fails: resources is missing or neither an array nor "dynamic",
// a required field is absent, the frontmatter violates the Agent Skills
// constraints (name is 1-64 characters with no uppercase characters, limited
// to Unicode letters, numbers, and hyphens with no leading, trailing, or
// consecutive hyphens; description is 1-1024 characters), or the manifest
// disagrees with the skill URI. Each resource URI must be that skill's
// SKILL.md or a file whose decoded path stays inside the skill directory.
func (s Skill) Validate() error {
	if s.URI == "" {
		return fmt.Errorf("%w: uri is empty", ErrInvalidSkill)
	}
	nameFromURI, ok := skillNameFromURI(s.URI)
	if !ok {
		return fmt.Errorf("%w: uri %q is not a SKILL.md resource", ErrInvalidSkill, s.URI)
	}
	if s.Frontmatter == nil {
		return fmt.Errorf("%w: frontmatter is missing", ErrInvalidSkill)
	}
	name := s.Name()
	if err := validateSkillName(name); err != nil {
		return err
	}
	description, isString := s.Frontmatter["description"].(string)
	if !isString || description == "" {
		return fmt.Errorf("%w: frontmatter description is missing", ErrInvalidSkill)
	}
	if utf8.RuneCountInString(description) > maxSkillDescriptionLength {
		return fmt.Errorf("%w: frontmatter description exceeds %d characters", ErrInvalidSkill, maxSkillDescriptionLength)
	}
	if name != nameFromURI {
		return fmt.Errorf("%w: frontmatter name %q does not match uri %q", ErrInvalidSkill, name, s.URI)
	}
	if _, err := skillDirectory(s.URI); err != nil {
		return err
	}
	if s.Resources.Dynamic {
		return nil
	}
	if s.Resources.Files == nil {
		return fmt.Errorf("%w: resources is missing", ErrInvalidSkill)
	}
	if len(s.Resources.Files) == 0 {
		return fmt.Errorf("%w: resources is empty", ErrInvalidSkill)
	}
	seen := make(map[string]struct{}, len(s.Resources.Files))
	hasSkill := false
	for _, file := range s.Resources.Files {
		if file.URI == "" {
			return fmt.Errorf("%w: resource uri is empty", ErrInvalidSkill)
		}
		if _, dup := seen[file.URI]; dup {
			return fmt.Errorf("%w: duplicate resource uri %q", ErrInvalidSkill, file.URI)
		}
		seen[file.URI] = struct{}{}
		if !skillDigestPattern.MatchString(file.Digest) {
			return fmt.Errorf("%w: digest %q", ErrInvalidSkill, file.Digest)
		}
		if file.Size < 0 {
			return fmt.Errorf("%w: size of %q is negative", ErrInvalidSkill, file.URI)
		}
		if err := skillResourceInside(s.URI, file.URI); err != nil {
			return err
		}
		if file.URI == s.URI {
			hasSkill = true
		}
	}
	if !hasSkill {
		return fmt.Errorf("%w: resources does not include %q", ErrInvalidSkill, s.URI)
	}
	return nil
}

// validateSkillName enforces the Agent Skills naming rules: 1-64 Unicode
// characters using letters, numbers, or hyphens, with no uppercase
// characters and no leading, trailing, or consecutive hyphens. Letters from
// scripts without case, such as Chinese, are accepted.
func validateSkillName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: frontmatter name is missing", ErrInvalidSkill)
	}
	if utf8.RuneCountInString(name) > maxSkillNameLength {
		return fmt.Errorf("%w: frontmatter name %q exceeds %d characters", ErrInvalidSkill, name, maxSkillNameLength)
	}
	if name != strings.ToLower(name) {
		return fmt.Errorf("%w: frontmatter name %q must be lowercase", ErrInvalidSkill, name)
	}
	if strings.HasPrefix(name, "-") || strings.HasSuffix(name, "-") {
		return fmt.Errorf("%w: frontmatter name %q must not start or end with a hyphen", ErrInvalidSkill, name)
	}
	if strings.Contains(name, "--") {
		return fmt.Errorf("%w: frontmatter name %q must not contain consecutive hyphens", ErrInvalidSkill, name)
	}
	for _, r := range name {
		if r != '-' && !unicode.IsLetter(r) && !unicode.IsNumber(r) {
			return fmt.Errorf("%w: frontmatter name %q must contain only lowercase letters, numbers, and hyphens", ErrInvalidSkill, name)
		}
	}
	return nil
}

// skillNameFromURI returns the final skill-path segment of a SKILL.md URI.
func skillNameFromURI(uri string) (string, bool) {
	if !strings.HasSuffix(uri, "/SKILL.md") {
		return "", false
	}
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Scheme == "" {
		return "", false
	}
	path := strings.Trim(strings.TrimSuffix(parsed.Path, "/SKILL.md"), "/")
	if path == "" {
		if parsed.Host == "" {
			return "", false
		}
		return parsed.Host, true
	}
	parts := strings.Split(path, "/")
	name := parts[len(parts)-1]
	if name == "" {
		return "", false
	}
	return name, true
}

// skillResourceInside reports whether fileURI is the skill's SKILL.md or
// another file inside that skill directory. Path segments are checked after
// percent-decoding; an empty, ".", or ".." segment cannot leave the directory.
func skillResourceInside(skillURI, fileURI string) error {
	dir, err := skillDirectory(skillURI)
	if err != nil {
		return err
	}
	file, err := url.Parse(fileURI)
	if err != nil || file.Scheme == "" || file.Opaque != "" {
		return fmt.Errorf("%w: resource %q is outside %q", ErrInvalidSkill, fileURI, dir.prefix)
	}
	user := ""
	if file.User != nil {
		user = file.User.String()
	}
	if file.Scheme != dir.scheme || file.Host != dir.host || user != dir.user {
		return fmt.Errorf("%w: resource %q is outside %q", ErrInvalidSkill, fileURI, dir.prefix)
	}
	segments, err := skillPathSegments(file.Path)
	if err != nil || !skillSegmentsInside(dir.segments, segments) {
		return fmt.Errorf("%w: resource %q is outside %q", ErrInvalidSkill, fileURI, dir.prefix)
	}
	return nil
}

type skillDir struct {
	scheme   string
	host     string
	user     string
	prefix   string
	segments []string
}

func skillDirectory(skillURI string) (skillDir, error) {
	parsed, err := url.Parse(skillURI)
	if err != nil || parsed.Scheme == "" || parsed.Opaque != "" || !strings.HasSuffix(parsed.Path, "/SKILL.md") {
		return skillDir{}, fmt.Errorf("%w: uri %q is not a SKILL.md resource", ErrInvalidSkill, skillURI)
	}
	user := ""
	if parsed.User != nil {
		user = parsed.User.String()
	}
	dirPath := strings.TrimSuffix(parsed.Path, "/SKILL.md")
	var segments []string
	if dirPath != "" {
		segments, err = skillPathSegments(dirPath)
		if err != nil {
			return skillDir{}, fmt.Errorf("%w: uri %q is not a SKILL.md resource", ErrInvalidSkill, skillURI)
		}
	}
	return skillDir{
		scheme:   parsed.Scheme,
		host:     parsed.Host,
		user:     user,
		prefix:   strings.TrimSuffix(skillURI, "/SKILL.md"),
		segments: segments,
	}, nil
}

// skillPathSegments returns the decoded path segments of an absolute URI
// path. Empty, ".", and ".." segments are rejected.
func skillPathSegments(path string) ([]string, error) {
	if path == "" || !strings.HasPrefix(path, "/") {
		return nil, fmt.Errorf("path %q", path)
	}
	parts := strings.Split(path, "/")
	segments := make([]string, 0, len(parts)-1)
	for _, part := range parts[1:] {
		if part == "" || part == "." || part == ".." {
			return nil, fmt.Errorf("segment %q", part)
		}
		segments = append(segments, part)
	}
	if len(segments) == 0 {
		return nil, fmt.Errorf("path %q", path)
	}
	return segments, nil
}

// skillSegmentsInside reports whether file extends dir by at least one segment.
func skillSegmentsInside(dir, file []string) bool {
	if len(file) <= len(dir) {
		return false
	}
	for i, segment := range dir {
		if file[i] != segment {
			return false
		}
	}
	return true
}

// ListSkillsRequest is a skills/list request. Pagination matches the other
// list methods: an optional cursor, and nextCursor on the result.
type ListSkillsRequest struct {
	PaginatedRequest
	Header http.Header `json:"-"`
}

// ListSkillsResult is a skills/list result. UnmarshalJSON drops individual
// entries that are invalid and fails the page when skills is missing, null,
// or not an array.
type ListSkillsResult struct {
	PaginatedResult
	Skills []Skill `json:"skills"`
}

// UnmarshalJSON decodes a skills/list page. Invalid entries are omitted so
// one bad skill does not discard the rest of the page. A page whose skills
// member is missing, null, or not an array is an error.
func (r *ListSkillsResult) UnmarshalJSON(data []byte) error {
	var aux struct {
		PaginatedResult
		Skills json.RawMessage `json:"skills"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return fmt.Errorf("skills/list result: %w", err)
	}
	trimmed := bytes.TrimSpace(aux.Skills)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return fmt.Errorf("%w: skills/list result missing skills", ErrInvalidSkill)
	}
	var raws []json.RawMessage
	if err := json.Unmarshal(trimmed, &raws); err != nil {
		return fmt.Errorf("%w: skills/list skills: %w", ErrInvalidSkill, err)
	}
	skills := make([]Skill, 0, len(raws))
	for _, raw := range raws {
		var skill Skill
		if err := json.Unmarshal(raw, &skill); err != nil {
			continue
		}
		if err := skill.Validate(); err != nil {
			continue
		}
		skills = append(skills, skill)
	}
	*r = ListSkillsResult{
		PaginatedResult: aux.PaginatedResult,
		Skills:          skills,
	}
	return nil
}

// GetSkillRequest is a skills/get request.
type GetSkillRequest struct {
	Request
	Header http.Header    `json:"-"`
	Params GetSkillParams `json:"params"`
}

// GetSkillParams names the skill by its SKILL.md resource URI.
type GetSkillParams struct {
	// URI is the resource URI of the skill's SKILL.md.
	URI string `json:"uri"`
	// Meta carries protocol-level metadata.
	Meta *Meta `json:"_meta,omitempty"`
}

// GetSkillResult is a skills/get result. The skill entry matches one
// skills/list entry. UnmarshalJSON fails when that entry is invalid.
type GetSkillResult struct {
	Result
	Skill Skill `json:"skill"`
}

// UnmarshalJSON decodes a skills/get result and rejects an invalid entry.
// Unlike skills/list, a single invalid skill fails the call.
func (r *GetSkillResult) UnmarshalJSON(data []byte) error {
	var aux struct {
		Result
		Skill json.RawMessage `json:"skill"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return fmt.Errorf("skills/get result: %w", err)
	}
	trimmed := bytes.TrimSpace(aux.Skill)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return fmt.Errorf("%w: skills/get result missing skill", ErrInvalidSkill)
	}
	var skill Skill
	if err := json.Unmarshal(trimmed, &skill); err != nil {
		return fmt.Errorf("skills/get skill: %w", err)
	}
	if err := skill.Validate(); err != nil {
		return fmt.Errorf("skills/get skill: %w", err)
	}
	*r = GetSkillResult{Result: aux.Result, Skill: skill}
	return nil
}

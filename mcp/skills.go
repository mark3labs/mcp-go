package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
)

// SkillsExtensionID is the extension identifier a server advertises in its
// capabilities when it implements the Skills extension (SEP-2640).
const SkillsExtensionID = "io.modelcontextprotocol/skills"

// SkillResourcesDynamic is the marker a skill entry carries in place of a
// static resource list when the skill's content is generated dynamically and
// stable digests cannot be published.
const SkillResourcesDynamic = "dynamic"

// SkillResource identifies and fingerprints one file in a skill directory.
type SkillResource struct {
	// URI is the resource URI of the file, readable via resources/read.
	URI string `json:"uri"`
	// Digest is the server-reported SHA-256 hash of the file's raw bytes,
	// normally formatted as "sha256:" followed by 64 lowercase hexadecimal
	// digits. The client does not verify the digest format or the file bytes.
	Digest string `json:"digest"`
	// Size is the length in bytes of the file's raw content.
	Size int64 `json:"size"`
}

// UnmarshalJSON validates that the required fields are present.
func (r *SkillResource) UnmarshalJSON(data []byte) error {
	type wire SkillResource
	var decoded struct {
		wire
		Size *int64 `json:"size"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if decoded.URI == "" {
		return fmt.Errorf("skill resource uri is missing")
	}
	if decoded.Digest == "" {
		return fmt.Errorf("skill resource %q digest is missing", decoded.URI)
	}
	if decoded.Size == nil {
		return fmt.Errorf("skill resource %q size is missing", decoded.URI)
	}
	if *decoded.Size < 0 {
		return fmt.Errorf("skill resource %q size is negative", decoded.URI)
	}
	*r = SkillResource(decoded.wire)
	r.Size = *decoded.Size
	return nil
}

// SkillResources is a skill's file manifest. The manifest is either a static
// list of files, each with a digest and size, or the dynamic marker.
type SkillResources struct {
	// Files lists the skill's files when the manifest is static. It includes
	// the skill's SKILL.md. Files is nil when Dynamic is true.
	Files []SkillResource
	// Dynamic reports that the skill's content is generated dynamically and
	// no stable digests are published.
	Dynamic bool
}

// MarshalJSON renders the manifest as an array of files or the "dynamic"
// marker.
func (r SkillResources) MarshalJSON() ([]byte, error) {
	if r.Dynamic {
		return json.Marshal(SkillResourcesDynamic)
	}
	if r.Files == nil {
		return nil, fmt.Errorf("skill resources are not set")
	}
	return json.Marshal(r.Files)
}

// UnmarshalJSON accepts either an array of file entries or the "dynamic"
// marker.
func (r *SkillResources) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return fmt.Errorf("skill resources must be an array or %q", SkillResourcesDynamic)
	}
	if trimmed[0] == '"' {
		var marker string
		if err := json.Unmarshal(trimmed, &marker); err != nil {
			return fmt.Errorf("skill resources: %w", err)
		}
		if marker != SkillResourcesDynamic {
			return fmt.Errorf("skill resources must be an array or %q", SkillResourcesDynamic)
		}
		*r = SkillResources{Dynamic: true}
		return nil
	}
	if trimmed[0] != '[' {
		return fmt.Errorf("skill resources must be an array or %q", SkillResourcesDynamic)
	}
	var files []SkillResource
	if err := json.Unmarshal(trimmed, &files); err != nil {
		return fmt.Errorf("skill resources: %w", err)
	}
	if len(files) == 0 {
		return fmt.Errorf("skill resources must include the skill's SKILL.md")
	}
	*r = SkillResources{Files: files}
	return nil
}

// Skill is one entry of a skills/list result or the skill object of a
// skills/get result (SEP-2640).
type Skill struct {
	// URI is the resource URI of the skill's SKILL.md.
	URI string `json:"uri"`
	// Frontmatter is the skill's SKILL.md YAML frontmatter rendered as a JSON
	// object. It normally contains the name and description fields required by
	// SEP-2640; the client does not validate individual fields.
	Frontmatter map[string]any `json:"frontmatter"`
	// Resources is the skill's file manifest: a static list with digests and
	// sizes, or the dynamic marker.
	Resources SkillResources `json:"resources"`
}

// UnmarshalJSON validates the required fields of a skill entry.
func (s *Skill) UnmarshalJSON(data []byte) error {
	type wire Skill
	var decoded struct {
		wire
		Frontmatter map[string]any  `json:"frontmatter"`
		Resources   json.RawMessage `json:"resources"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if decoded.URI == "" {
		return fmt.Errorf("skill uri is missing")
	}
	if decoded.Frontmatter == nil {
		return fmt.Errorf("skill %q frontmatter is missing or not a JSON object", decoded.URI)
	}
	if len(decoded.Resources) == 0 {
		return fmt.Errorf("skill %q resources is missing", decoded.URI)
	}
	var resources SkillResources
	if err := resources.UnmarshalJSON(decoded.Resources); err != nil {
		return fmt.Errorf("skill %q: %w", decoded.URI, err)
	}
	if !resources.Dynamic {
		seen := make(map[string]struct{}, len(resources.Files))
		for _, file := range resources.Files {
			if _, dup := seen[file.URI]; dup {
				return fmt.Errorf("skill %q lists resource %q more than once", decoded.URI, file.URI)
			}
			seen[file.URI] = struct{}{}
		}
		if _, ok := seen[decoded.URI]; !ok {
			return fmt.Errorf("skill %q resources does not include its SKILL.md", decoded.URI)
		}
	}
	*s = Skill(decoded.wire)
	s.Frontmatter = decoded.Frontmatter
	s.Resources = resources
	return nil
}

// ListSkillsRequest is sent from the client to enumerate the skills a server
// serves (SEP-2640).
type ListSkillsRequest struct {
	PaginatedRequest
	Header http.Header `json:"-"`
}

// ListSkillsResult is the server's response to a skills/list request. Each
// skill entry is atomic: its resources are never split across pages. Malformed
// entries are omitted; the remaining entries are still returned.
type ListSkillsResult struct {
	PaginatedResult
	Skills []Skill `json:"skills"`
}

// GetSkillParams names the SKILL.md resource of the skill to retrieve.
type GetSkillParams struct {
	URI string `json:"uri"`
}

// GetSkillRequest is sent from the client to retrieve one skill entry by its
// SKILL.md URI, whether or not it appeared in a listing.
type GetSkillRequest struct {
	Request
	Header http.Header    `json:"-"`
	Params GetSkillParams `json:"params"`
}

// GetSkillResult is the server's response to a skills/get request.
type GetSkillResult struct {
	Result
	Skill Skill `json:"skill"`
}

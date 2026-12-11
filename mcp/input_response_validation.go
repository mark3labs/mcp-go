package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// validateSamplingInputContent validates wire content without normalizing it.
// arrayOnly is used for nested tool results, whose content must be an array.
func validateSamplingInputContent(raw json.RawMessage, arrayOnly bool) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return fmt.Errorf("missing content")
	}
	if raw[0] == '[' {
		var blocks []json.RawMessage
		if err := json.Unmarshal(raw, &blocks); err != nil {
			return err
		}
		for i, block := range blocks {
			if err := validateSamplingInputBlock(block); err != nil {
				return fmt.Errorf("content[%d]: %w", i, err)
			}
		}
		return nil
	}
	if arrayOnly {
		return fmt.Errorf("expected content array")
	}
	return validateSamplingInputBlock(raw)
}

func validateSamplingInputBlock(raw json.RawMessage) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return fmt.Errorf("expected content object: %w", err)
	}
	if fields == nil {
		return fmt.Errorf("expected content object")
	}
	var contentType string
	if err := samplingInputStringField(fields, "type", &contentType); err != nil {
		return err
	}
	var requiredStrings []string
	switch contentType {
	case ContentTypeText:
		requiredStrings = []string{"text"}
	case ContentTypeImage, ContentTypeAudio:
		requiredStrings = []string{"data", "mimeType"}
	case ContentTypeToolUse:
		requiredStrings = []string{"id", "name"}
		var input map[string]json.RawMessage
		if err := json.Unmarshal(fields["input"], &input); err != nil || input == nil {
			return fmt.Errorf("tool_use input must be an object")
		}
	case ContentTypeToolResult:
		requiredStrings = []string{"toolUseId"}
		if err := validateSamplingInputContent(fields["content"], true); err != nil {
			return err
		}
	case ContentTypeLink:
		requiredStrings = []string{"uri", "name"}
	case ContentTypeResource:
		if err := validateSamplingInputResource(fields["resource"]); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unsupported content type %q", contentType)
	}
	for _, name := range requiredStrings {
		if err := samplingInputStringField(fields, name, nil); err != nil {
			return err
		}
	}
	return nil
}

func validateSamplingInputResource(raw json.RawMessage) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return fmt.Errorf("embedded resource must be an object")
	}
	var uri string
	if err := samplingInputStringField(fields, "uri", &uri); err != nil {
		return fmt.Errorf("embedded resource: %w", err)
	}
	if uri == "" {
		return fmt.Errorf("embedded resource: %w", ErrEmbeddedResourceMissingURI)
	}
	if _, present := fields["mimeType"]; present {
		if err := samplingInputStringField(fields, "mimeType", nil); err != nil {
			return fmt.Errorf("embedded resource: %w", err)
		}
	}
	if rawMeta, present := fields["_meta"]; present {
		var meta map[string]json.RawMessage
		if err := json.Unmarshal(rawMeta, &meta); err != nil || meta == nil {
			return fmt.Errorf("embedded resource _meta must be an object")
		}
	}
	for _, name := range []string{"text", "blob"} {
		if samplingInputStringField(fields, name, nil) == nil {
			return nil
		}
	}
	return fmt.Errorf("embedded resource requires a string text or blob")
}

func samplingInputStringField(fields map[string]json.RawMessage, name string, out *string) error {
	var value *string
	if err := json.Unmarshal(fields[name], &value); err != nil || value == nil {
		return fmt.Errorf("content %s must be a string", name)
	}
	if out != nil {
		*out = *value
	}
	return nil
}

package mcp

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSamplingInputContentValidation(t *testing.T) {
	tests := []struct {
		name           string
		content        string
		encodedContent string
		wantError      bool
	}{
		{name: "number", content: `42`, wantError: true},
		{name: "string", content: `"answer"`, wantError: true},
		{name: "empty object", content: `{}`, wantError: true},
		{name: "null block", content: `[null]`, wantError: true},
		{name: "nested array", content: `[[]]`, wantError: true},
		{name: "unknown type", content: `{"type":"unknown"}`, wantError: true},
		{name: "missing text", content: `{"type":"text"}`, wantError: true},
		{name: "null text", content: `{"type":"text","text":null}`, wantError: true},
		{name: "numeric text", content: `{"type":"text","text":42}`, wantError: true},
		{name: "missing image data", content: `{"type":"image","mimeType":"image/png"}`, wantError: true},
		{name: "missing audio mimeType", content: `{"type":"audio","data":"AA=="}`, wantError: true},
		{name: "missing tool input", content: `{"type":"tool_use","id":"i","name":"t"}`, wantError: true},
		{name: "null tool input", content: `{"type":"tool_use","id":"i","name":"t","input":null}`, wantError: true},
		{name: "numeric tool input", content: `{"type":"tool_use","id":"i","name":"t","input":42}`, wantError: true},
		{name: "missing tool result content", content: `{"type":"tool_result","toolUseId":"i"}`, wantError: true},
		{name: "tool result object content", content: `{"type":"tool_result","toolUseId":"i","content":{"type":"text","text":"ok"}}`, wantError: true},
		{name: "invalid nested tool content", content: `{"type":"tool_result","toolUseId":"i","content":[null]}`, wantError: true},
		{name: "resource type alias bypass", content: `{"type":"resource","Type":"text","text":"valid"}`, wantError: true},
		{name: "nested resource alias bypass", content: `{"type":"tool_result","toolUseId":"i","content":[{"type":"resource","Type":"text","text":"valid"}]}`, wantError: true},
		{name: "null resource", content: `{"type":"resource","resource":null}`, wantError: true},
		{name: "numeric resource", content: `{"type":"resource","resource":42}`, wantError: true},
		{name: "missing resource uri", content: `{"type":"resource","resource":{"text":"ok"}}`, wantError: true},
		{name: "missing resource variant", content: `{"type":"resource","resource":{"uri":"file:///w"}}`, wantError: true},
		{name: "null resource text", content: `{"type":"resource","resource":{"uri":"file:///w","text":null}}`, wantError: true},
		{name: "numeric resource blob", content: `{"type":"resource","resource":{"uri":"file:///w","blob":42}}`, wantError: true},
		{name: "invalid resource mimeType", content: `{"type":"resource","resource":{"uri":"file:///w","text":"ok","mimeType":42}}`, wantError: true},
		{name: "invalid resource metadata", content: `{"type":"resource","resource":{"uri":"file:///w","text":"ok","_meta":42}}`, wantError: true},
		{name: "text", content: `{"type":"text","text":"answer","_meta":{"extra":"kept"}}`},
		{name: "empty text", content: `{"type":"text","text":""}`},
		{name: "image", content: `{"type":"image","data":"AA==","mimeType":"image/png"}`},
		{name: "audio", content: `{"type":"audio","data":"AA==","mimeType":"audio/wav"}`},
		{name: "tool use", content: `{"type":"tool_use","id":"i","name":"t","input":{"value":1}}`},
		{name: "tool result", content: `{"type":"tool_result","toolUseId":"i","content":[{"type":"text","text":"ok"}],"structuredContent":{"extra":true}}`},
		{name: "empty tool result", content: `{"type":"tool_result","toolUseId":"i","content":[]}`},
		{name: "resource link", content: `{"type":"resource_link","uri":"file:///w","name":"w"}`},
		{name: "embedded resource", content: `{"type":"resource","resource":{"uri":"file:///w","text":"ok"}}`},
		{name: "embedded blob", content: `{"type":"resource","resource":{"uri":"file:///w","blob":"AA=="}}`},
		{name: "empty resource text", content: `{"type":"resource","resource":{"uri":"file:///w","text":""}}`},
		{name: "empty resource blob", content: `{"type":"resource","resource":{"uri":"file:///w","blob":""}}`},
		{name: "resource case aliases", content: `{"type":"resource","Type":"unknown","resource":{"uri":"file:///w","URI":42,"text":"ok","Text":null,"_meta":{"kept":true}}}`, encodedContent: `{"type":"resource","resource":{"uri":"file:///w","text":"ok","_meta":{"kept":true}}}`},
		{name: "nested blob resource", content: `{"type":"tool_result","toolUseId":"i","content":[{"type":"resource","resource":{"uri":"file:///w","blob":"AA=="}}]}`},
		{name: "array", content: `[{"type":"text","text":"a"},{"type":"tool_use","id":"i","name":"t","input":{}}]`},
		{name: "empty array", content: `[]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wire := fmt.Sprintf(`{"role":"assistant","model":"m","content":%s}`, tt.content)
			var response InputResponse
			require.NoError(t, json.Unmarshal([]byte(wire), &response))
			err := response.DecodeFor(MethodSamplingCreateMessage)
			if tt.wantError {
				require.Error(t, err)
				assert.Nil(t, response.Sampling)
			} else {
				require.NoError(t, err)
				encoded, err := json.Marshal(response)
				require.NoError(t, err)
				if tt.encodedContent != "" {
					wire = fmt.Sprintf(`{"role":"assistant","model":"m","content":%s}`, tt.encodedContent)
				}
				assert.JSONEq(t, wire, string(encoded))
			}
		})
	}
}

func TestSamplingInputContentIgnoresCaseAliases(t *testing.T) {
	tests := []struct {
		name  string
		alias string
		first bool
	}{
		{name: "number after", alias: `42`},
		{name: "number before", alias: `42`, first: true},
		{name: "null", alias: `null`},
		{name: "object", alias: `{"type":"text","text":"wrong"}`},
		{name: "large number", alias: `1e400`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			canonical := `"content":{"type":"text","text":"valid","_meta":{"kept":true}}`
			alias := `"Content":` + tt.alias
			if tt.first {
				canonical, alias = alias, canonical
			}
			wire := fmt.Sprintf(`{"role":"assistant","model":"m",%s,%s}`, canonical, alias)
			var response InputResponse
			require.NoError(t, json.Unmarshal([]byte(wire), &response))
			require.NoError(t, response.DecodeFor(MethodSamplingCreateMessage))
			require.NotNil(t, response.Sampling)
			assert.Equal(t, TextContent{
				Type: ContentTypeText, Text: "valid", Meta: &Meta{AdditionalFields: map[string]any{"kept": true}},
			}, response.Sampling.Content)
		})
	}

	var response InputResponse
	require.NoError(t, json.Unmarshal([]byte(
		`{"role":"assistant","model":"m","content":42,"Content":{"type":"text","text":"valid"}}`), &response))
	require.Error(t, response.DecodeFor(MethodSamplingCreateMessage), "a valid alias must not rescue invalid canonical content")
}

func TestSamplingInputRequiredFieldsIgnoreCaseAliases(t *testing.T) {
	var response InputResponse
	require.NoError(t, json.Unmarshal([]byte(
		`{"role":"assistant","Role":42,"model":"m","Model":null,"content":{"type":"text","text":"valid"}}`), &response))
	require.NoError(t, response.DecodeFor(MethodSamplingCreateMessage))
	assert.Equal(t, RoleAssistant, response.Sampling.Role)
	assert.Equal(t, "m", response.Sampling.Model)

	require.NoError(t, json.Unmarshal([]byte(
		`{"role":"invalid","Role":"assistant","model":"m","content":{"type":"text","text":"valid"}}`), &response))
	require.Error(t, response.DecodeFor(MethodSamplingCreateMessage), "a valid alias must not rescue an invalid canonical role")
}

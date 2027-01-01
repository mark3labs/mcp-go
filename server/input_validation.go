// Package server provides MCP (Model Context Protocol) server implementations.
package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/text/language"
	"golang.org/x/text/message"

	"github.com/mark3labs/mcp-go/mcp"
)

// compiledSchemaCache compiles and caches JSON Schema validators keyed by
// tool name. Compilation is performed lazily on first use and the resulting
// schema is cached for the lifetime of the cache.
//
// The cache is two-level: tool name -> schema digest -> compiled entry. Two
// sessions can expose the same tool name with different schemas (via
// SessionWithTools) and a global tool can be re-registered with a different
// schema; each distinct schema is compiled once. Name-level invalidation
// drops every entry registered for that name in a single map delete, which
// keeps DeleteTools / SetTools cleanup cheap.
//
// The same cache type backs both input and output schema validation; each
// validator owns its own cache instance so input and output schemas with
// the same digest do not collide.
type compiledSchemaCache struct {
	mu     sync.RWMutex
	cached map[string]map[string]*cachedToolSchema
}

// cachedToolSchema records the result of compiling a single (toolName,
// schemaDigest) pair. compileErr is stored alongside the compiled schema so
// that a schema that fails to compile is not recompiled on every call.
type cachedToolSchema struct {
	compiled   *jsonschema.Schema
	compileErr error
}

// newCompiledSchemaCache returns a fresh empty schema cache.
func newCompiledSchemaCache() *compiledSchemaCache {
	return &compiledSchemaCache{
		cached: make(map[string]map[string]*cachedToolSchema),
	}
}

// invalidate drops cached compilations for the given tool names. Used when
// tools are re-registered or removed so that stale schemas are not reused.
func (c *compiledSchemaCache) invalidate(names ...string) {
	if c == nil || len(names) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, name := range names {
		delete(c.cached, name)
	}
}

// invalidateAll drops the entire cache.
func (c *compiledSchemaCache) invalidateAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cached = make(map[string]map[string]*cachedToolSchema)
}

// lookupOrCompile returns the compiled schema for the given (toolName,
// schemaJSON) pair, compiling and caching it on first access. Compilation
// errors are cached too so that a malformed schema is not recompiled on
// every call.
func (c *compiledSchemaCache) lookupOrCompile(toolName string, schemaJSON []byte) (*jsonschema.Schema, error) {
	digest := schemaDigest(schemaJSON)

	c.mu.RLock()
	if perName, ok := c.cached[toolName]; ok {
		if entry, ok := perName[digest]; ok {
			c.mu.RUnlock()
			return entry.compiled, entry.compileErr
		}
	}
	c.mu.RUnlock()

	c.mu.Lock()
	defer c.mu.Unlock()
	// Re-check under the write lock in case another goroutine compiled it.
	perName, ok := c.cached[toolName]
	if !ok {
		perName = make(map[string]*cachedToolSchema)
		c.cached[toolName] = perName
	}
	if entry, ok := perName[digest]; ok {
		return entry.compiled, entry.compileErr
	}

	compiled, compileErr := compileSchema(toolName, schemaJSON)
	perName[digest] = &cachedToolSchema{
		compiled:   compiled,
		compileErr: compileErr,
	}
	return compiled, compileErr
}

// inputSchemaValidator validates tool call arguments against the tool's
// declared input schema, reusing a compiledSchemaCache to amortize the
// cost of JSON Schema compilation across calls.
type inputSchemaValidator struct {
	*compiledSchemaCache
}

// newInputSchemaValidator returns a fresh validator with an empty cache.
func newInputSchemaValidator() *inputSchemaValidator {
	return &inputSchemaValidator{compiledSchemaCache: newCompiledSchemaCache()}
}

// invalidate drops cached compilations for the given tool names. The
// receiver-level method preserves the historical nil-safety guarantee: a
// nil *inputSchemaValidator is a valid no-op.
func (v *inputSchemaValidator) invalidate(names ...string) {
	if v == nil {
		return
	}
	v.compiledSchemaCache.invalidate(names...)
}

// invalidateAll drops the entire cache. Safe to call on a nil receiver.
func (v *inputSchemaValidator) invalidateAll() {
	if v == nil {
		return
	}
	v.compiledSchemaCache.invalidateAll()
}

// validate validates raw arguments against the tool's input schema. If the
// schema cannot be compiled, validation is treated as a no-op so that broken
// schemas never make tool calls fail unexpectedly. The boolean return reports
// whether validation actually ran; the error is set only when validation ran
// and the arguments did not satisfy the schema.
func (v *inputSchemaValidator) validate(tool mcp.Tool, rawArgs any) (bool, error) {
	schemaJSON, ok := schemaJSONFor(tool)
	if !ok {
		return false, nil
	}

	compiled, err := v.lookupOrCompile(tool.Name, schemaJSON)
	if err != nil {
		return false, nil
	}

	// The validator keeps the last of repeated members, but encoding/json
	// binds all of them in turn, so an earlier one would skip validation.
	if raw, ok := rawArgs.(json.RawMessage); ok {
		if path, err := duplicateMember(raw); err != nil {
			return true, fmt.Errorf("invalid arguments: %w", err)
		} else if path != nil {
			return true, fmt.Errorf("input schema validation failed: %s: duplicate key", jsonPointer(path))
		}
	}

	value, err := normalizeArgumentsForValidation(rawArgs)
	if err != nil {
		return true, fmt.Errorf("invalid arguments: %w", err)
	}

	if err := compiled.Validate(value); err != nil {
		return true, formatValidationError(err)
	}
	// encoding/json binds struct fields case-insensitively, so a key the
	// schema treats as an extra property can still land in a declared field.
	w := foldWalker{root: compiled}
	if path := w.walk([]*jsonschema.Schema{compiled}, value, nil); path != nil {
		return true, fmt.Errorf("input schema validation failed: %s: key differs from a declared property only by case", jsonPointer(path))
	}
	return true, nil
}

// foldWalker finds the first argument key that is not a declared property but
// case-folds to one. Every subschema that may apply to a value is followed
// without evaluating whether it is active; a key that differs from a declared
// one only by case is never needed. The schemas for a child value are collected
// into one set so each value is walked once.
type foldWalker struct {
	root      *jsonschema.Schema
	dynamic   map[string][]*jsonschema.Schema
	recursive []*jsonschema.Schema
	indexed   bool
}

// walk returns the path of the offending key, or nil.
func (w *foldWalker) walk(roots []*jsonschema.Schema, value any, path []string) []string {
	seen := map[*jsonschema.Schema]bool{}
	var schemas []*jsonschema.Schema
	for _, root := range roots {
		schemas = w.applicable(root, schemas, seen)
	}
	if len(schemas) == 0 {
		return nil
	}
	switch v := value.(type) {
	case map[string]any:
		for key, val := range v {
			var subs []*jsonschema.Schema
			for _, s := range schemas {
				sub, declared := s.Properties[key]
				if declared {
					subs = append(subs, sub)
				} else {
					for name := range s.Properties {
						if strings.EqualFold(name, key) {
							return append(path, key)
						}
					}
				}
				matched := false
				for re, sub := range s.PatternProperties {
					if re.MatchString(key) {
						matched = true
						subs = append(subs, sub)
					}
				}
				if declared {
					continue
				}
				if sub, ok := s.AdditionalProperties.(*jsonschema.Schema); ok && !matched {
					subs = append(subs, sub)
				}
				subs = append(subs, s.UnevaluatedProperties)
			}
			if bad := w.walk(subs, val, append(path, key)); bad != nil {
				return bad
			}
		}
	case []any:
		for i, val := range v {
			var subs []*jsonschema.Schema
			for _, s := range schemas {
				subs = append(subs, itemSchema(s, i), s.Contains, s.UnevaluatedItems)
			}
			if bad := w.walk(subs, val, append(path, strconv.Itoa(i))); bad != nil {
				return bad
			}
		}
	}
	return nil
}

// applicable flattens schema with the subschemas that apply to the same value:
// references, combinators, negation, conditionals and dependent schemas.
func (w *foldWalker) applicable(schema *jsonschema.Schema, out []*jsonschema.Schema, seen map[*jsonschema.Schema]bool) []*jsonschema.Schema {
	if schema == nil || seen[schema] {
		return out
	}
	seen[schema] = true
	out = append(out, schema)
	next := []*jsonschema.Schema{schema.Ref, schema.RecursiveRef, schema.If, schema.Then, schema.Else, schema.Not}
	if schema.DynamicRef != nil {
		next = append(next, schema.DynamicRef.Ref)
	}
	// The target is picked from the dynamic scope at evaluation time; take
	// every schema with the same anchor.
	if schema.RecursiveRef != nil && schema.RecursiveRef.RecursiveAnchor {
		w.index()
		next = append(next, w.recursive...)
	}
	if schema.DynamicRef != nil && schema.DynamicRef.Anchor != "" {
		w.index()
		next = append(next, w.dynamic[schema.DynamicRef.Anchor]...)
	}
	next = append(next, schema.AllOf...)
	next = append(next, schema.AnyOf...)
	next = append(next, schema.OneOf...)
	for _, sub := range schema.DependentSchemas {
		next = append(next, sub)
	}
	for _, dep := range schema.Dependencies {
		if sub, ok := dep.(*jsonschema.Schema); ok {
			next = append(next, sub)
		}
	}
	for _, sub := range next {
		out = w.applicable(sub, out, seen)
	}
	return out
}

// index records every schema reachable from the root that declares
// $dynamicAnchor or $recursiveAnchor.
func (w *foldWalker) index() {
	if w.indexed {
		return
	}
	w.indexed = true
	w.dynamic = map[string][]*jsonschema.Schema{}
	seen := map[*jsonschema.Schema]bool{}
	stack := []*jsonschema.Schema{w.root}
	for len(stack) > 0 {
		s := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if s == nil || seen[s] {
			continue
		}
		seen[s] = true
		if s.DynamicAnchor != "" {
			w.dynamic[s.DynamicAnchor] = append(w.dynamic[s.DynamicAnchor], s)
		}
		if s.RecursiveAnchor {
			w.recursive = append(w.recursive, s)
		}
		stack = append(stack, s.Ref, s.RecursiveRef, s.Not, s.If, s.Then, s.Else, s.PropertyNames,
			s.UnevaluatedProperties, s.Contains, s.Items2020, s.UnevaluatedItems, s.ContentSchema)
		if s.DynamicRef != nil {
			stack = append(stack, s.DynamicRef.Ref)
		}
		stack = append(stack, s.AllOf...)
		stack = append(stack, s.AnyOf...)
		stack = append(stack, s.OneOf...)
		stack = append(stack, s.PrefixItems...)
		for _, sub := range s.Properties {
			stack = append(stack, sub)
		}
		for _, sub := range s.PatternProperties {
			stack = append(stack, sub)
		}
		for _, sub := range s.DependentSchemas {
			stack = append(stack, sub)
		}
		for _, dep := range s.Dependencies {
			if sub, ok := dep.(*jsonschema.Schema); ok {
				stack = append(stack, sub)
			}
		}
		for _, v := range []any{s.AdditionalProperties, s.Items, s.AdditionalItems} {
			switch v := v.(type) {
			case *jsonschema.Schema:
				stack = append(stack, v)
			case []*jsonschema.Schema:
				stack = append(stack, v...)
			}
		}
	}
}

// duplicateMember returns the path of the first object member whose name
// repeats an earlier one in the same object, or nil.
func duplicateMember(raw json.RawMessage) ([]string, error) {
	return scanMembers(json.NewDecoder(bytes.NewReader(raw)), nil)
}

func scanMembers(dec *json.Decoder, path []string) ([]string, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch tok {
	case json.Delim('{'):
		names := map[string]bool{}
		for dec.More() {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			name, _ := tok.(string)
			if names[name] {
				return append(path, name), nil
			}
			names[name] = true
			if dup, err := scanMembers(dec, append(path, name)); dup != nil || err != nil {
				return dup, err
			}
		}
	case json.Delim('['):
		for i := 0; dec.More(); i++ {
			if dup, err := scanMembers(dec, append(path, strconv.Itoa(i))); dup != nil || err != nil {
				return dup, err
			}
		}
	default:
		return nil, nil
	}
	_, err = dec.Token()
	return nil, err
}

// itemSchema returns the schema that applies to array element i, or nil.
func itemSchema(s *jsonschema.Schema, i int) *jsonschema.Schema {
	if i < len(s.PrefixItems) {
		return s.PrefixItems[i]
	}
	if s.Items2020 != nil {
		return s.Items2020
	}
	switch items := s.Items.(type) {
	case *jsonschema.Schema:
		return items
	case []*jsonschema.Schema:
		if i < len(items) {
			return items[i]
		}
		sub, _ := s.AdditionalItems.(*jsonschema.Schema)
		return sub
	}
	return nil
}

// schemaDigest returns a stable hex-encoded SHA-256 of the canonical schema
// bytes. We use a digest rather than the raw bytes as a map key so the cache
// stays cheap to look up even for large schemas; collisions are not a
// security concern because both sides of the comparison are produced by the
// same mcp-go server process.
func schemaDigest(schemaJSON []byte) string {
	sum := sha256.Sum256(schemaJSON)
	return hex.EncodeToString(sum[:])
}

// hasStructuredToolSchema reports whether a structured tool schema declares
// keywords that should be treated as present. Typeless schemas that only use
// $ref, allOf, $defs, or similar still count.
func hasStructuredToolSchema(schema mcp.ToolArgumentsSchema) bool {
	return schema.Type != "" || schema.Types != nil || len(schema.Properties) > 0 || len(schema.Required) > 0 ||
		len(schema.Defs) > 0 || schema.AdditionalProperties != nil || len(schema.AdditionalFields) > 0
}

// schemaJSONFor returns the JSON representation of the tool's input schema.
// It prefers RawInputSchema when set, otherwise marshals the structured
// InputSchema. The boolean return is false when the tool has no usable input
// schema (e.g. an empty structured schema with no properties).
func schemaJSONFor(tool mcp.Tool) ([]byte, bool) {
	if len(tool.RawInputSchema) > 0 {
		return tool.RawInputSchema, true
	}
	if !hasStructuredToolSchema(mcp.ToolArgumentsSchema(tool.InputSchema)) {
		return nil, false
	}
	// MarshalJSON already returns compact, HTML-escaped JSON. Check validity
	// (including nesting depth) without copying the encoded schema again.
	data, err := tool.InputSchema.MarshalJSON()
	if err != nil || !json.Valid(data) {
		return nil, false
	}
	return data, true
}

// compileSchema parses a JSON Schema document and compiles it for the given
// tool. The schema is registered against an opaque virtual URL so that
// "$ref" resolution works without touching the filesystem or network.
func compileSchema(toolName string, schemaJSON []byte) (*jsonschema.Schema, error) {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaJSON))
	if err != nil {
		return nil, fmt.Errorf("decode tool %q input schema: %w", toolName, err)
	}
	// The name is escaped so that characters such as '#' and '%' cannot change
	// how the URL is parsed.
	resourceURL := fmt.Sprintf("mem:///mcp-go/tools/%s/input-schema.json", url.PathEscape(toolName))
	c := jsonschema.NewCompiler()
	if err := c.AddResource(resourceURL, doc); err != nil {
		return nil, fmt.Errorf("register tool %q input schema: %w", toolName, err)
	}
	compiled, err := c.Compile(resourceURL)
	if err != nil {
		return nil, fmt.Errorf("compile tool %q input schema: %w", toolName, err)
	}
	return compiled, nil
}

// normalizeArgumentsForValidation converts the raw arguments value (which may
// be a json.RawMessage, a map, or already-decoded slice/scalars) into the
// loosely-typed representation that the JSON Schema validator expects. Missing
// arguments are normalised to an empty object so that schemas can still
// validate `required` constraints sensibly.
func normalizeArgumentsForValidation(rawArgs any) (any, error) {
	if rawArgs == nil {
		return map[string]any{}, nil
	}
	if raw, ok := rawArgs.(json.RawMessage); ok {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			return map[string]any{}, nil
		}
		return jsonschema.UnmarshalJSON(bytes.NewReader(trimmed))
	}
	encoded, err := json.Marshal(rawArgs)
	if err != nil {
		return nil, err
	}
	return jsonschema.UnmarshalJSON(bytes.NewReader(encoded))
}

// formatValidationError turns the validator's structured error into a single
// flat message that's friendly for an LLM to read. Each individual constraint
// violation is rendered as `<path>: <message>` and joined with semicolons.
func formatValidationError(err error) error {
	var verr *jsonschema.ValidationError
	if !errors.As(err, &verr) {
		return fmt.Errorf("input schema validation failed: %w", err)
	}
	parts := collectValidationMessages(verr)
	if len(parts) == 0 {
		return fmt.Errorf("input schema validation failed: %s", verr.Error())
	}
	return fmt.Errorf("input schema validation failed: %s", strings.Join(parts, "; "))
}

// collectValidationMessages walks the leaf causes of a validation error tree
// and produces one message per leaf. Non-leaf nodes don't carry useful
// information for the model (they're aggregator nodes like "anyOf failed").
func collectValidationMessages(verr *jsonschema.ValidationError) []string {
	if verr == nil {
		return nil
	}
	var out []string
	if len(verr.Causes) == 0 {
		out = append(out, formatLeafMessage(verr))
		return out
	}
	for _, cause := range verr.Causes {
		out = append(out, collectValidationMessages(cause)...)
	}
	return out
}

func formatLeafMessage(verr *jsonschema.ValidationError) string {
	location := jsonPointer(verr.InstanceLocation)
	if location == "" {
		location = "<root>"
	}
	return fmt.Sprintf("%s: %s", location, verr.ErrorKind.LocalizedString(message.NewPrinter(language.English)))
}

// jsonPointer renders a list of path segments as a RFC 6901 JSON Pointer.
// Empty paths render as the empty string (the validator's convention for the
// root document) which the caller substitutes for "<root>".
func jsonPointer(segments []string) string {
	if len(segments) == 0 {
		return ""
	}
	var b strings.Builder
	for _, seg := range segments {
		b.WriteByte('/')
		b.WriteString(escapeJSONPointer(seg))
	}
	return b.String()
}

func escapeJSONPointer(seg string) string {
	seg = strings.ReplaceAll(seg, "~", "~0")
	seg = strings.ReplaceAll(seg, "/", "~1")
	return seg
}

// validationToolResult builds the SEP-1303 compliant tool execution error
// surfaced when input schema validation fails. It uses the standard
// NewToolResultError helper so validation failures are shaped identically
// to errors produced by tool handlers themselves.
func validationToolResult(err error) *mcp.CallToolResult {
	return mcp.NewToolResultError(err.Error())
}

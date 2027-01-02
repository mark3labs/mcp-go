package mcp

import (
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/google/jsonschema-go/jsonschema"
)

// schemaFor generates a JSON schema for T, applying mcp-go struct field tag
// conventions on top of github.com/google/jsonschema-go/jsonschema.
//
// Supported field tags:
//   - jsonschema_description: property description
//   - jsonschema: plain text description, or comma-separated options such as enum=value
func schemaFor[T any]() (*jsonschema.Schema, error) {
	opts := &jsonschema.ForOptions{IgnoreInvalidTypes: true}
	state := schemaFallbackState{active: make(map[reflect.Type]bool)}

	schema, err := jsonschema.For[T](opts)
	if err != nil {
		if !isJSONSchemaTagOptionError(err) || !supportsSchemaTagFallback(reflect.TypeFor[T]()) {
			return nil, err
		}
		schema, err = state.schemaForFieldType(reflect.TypeFor[T](), opts, false)
	} else if schema == nil { // native inference does not support T
		if !hasCustomJSONEncoding(reflect.TypeFor[T](), false) {
			schema, err = state.schemaForFieldType(reflect.TypeFor[T](), opts, false)
		}
		if schema != nil && reflect.TypeFor[T]().Kind() == reflect.Map {
			schema.Type, schema.Types = "object", nil
		}
	} else {
		rootType := schema.Type
		schema, err = state.reconcileNativeSchema(reflect.TypeFor[T](), schema, opts, false)
		if err == nil && rootType == "object" {
			// Only nested maps may be null: a tool schema's root is an object.
			schema.Type, schema.Types = rootType, nil
		}
	}
	if err != nil {
		return nil, err
	}

	applyStructFieldTagsToType(reflect.TypeFor[T](), schema, applyStructFieldTags)
	applyQuotedFieldTags(reflect.TypeFor[T](), schema, false)
	return schema, nil
}

func isJSONSchemaTagOptionError(err error) bool {
	return strings.Contains(err.Error(), "tag must not begin with 'WORD='")
}

func supportsSchemaTagFallback(t reflect.Type) bool {
	return supportsSchemaTagFallbackType(t, make(map[reflect.Type]bool))
}

func supportsSchemaTagFallbackType(t reflect.Type, seen map[reflect.Type]bool) bool {
	if seen[t] {
		return true
	}
	seen[t] = true
	switch t.Kind() {
	case reflect.Pointer, reflect.Array, reflect.Slice:
		return supportsSchemaTagFallbackType(t.Elem(), seen)
	case reflect.Map:
		return supportsSchemaTagFallbackType(t.Elem(), seen)
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			fieldType := field.Type
			if fieldType.Kind() == reflect.Pointer {
				fieldType = fieldType.Elem()
			}
			if !field.IsExported() && (!field.Anonymous || fieldType.Kind() != reflect.Struct) {
				continue
			}
			if fieldJSONTagInfo(field).omit {
				continue
			}
			if tag, ok := field.Tag.Lookup("jsonschema"); ok {
				for option := range strings.SplitSeq(tag, ",") {
					option = strings.TrimSpace(option)
					if strings.Contains(option, "=") && !strings.HasPrefix(option, "enum=") {
						return false
					}
				}
			}
			if !supportsSchemaTagFallbackType(field.Type, seen) {
				return false
			}
		}
	}
	return true
}

var errRecursiveSchemaFallback = errors.New("recursive type cannot use schema tag fallback")

type schemaFallbackState struct {
	active map[reflect.Type]bool
}

func (s *schemaFallbackState) schemaForStructFields(
	t reflect.Type,
	opts *jsonschema.ForOptions,
	addressable bool,
) (*jsonschema.Schema, error) {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
		addressable = true
	}
	if t.Kind() != reflect.Struct {
		return jsonschema.ForType(t, opts)
	}
	fields, err := selectedJSONFields(t)
	if err != nil {
		return nil, err
	}
	return s.schemaForSelectedFields(t, fields, nil, opts, addressable)
}

func (s *schemaFallbackState) schemaForSelectedFields(
	t reflect.Type,
	fields []jsonSchemaField,
	nativeProperties map[string]*jsonschema.Schema,
	opts *jsonschema.ForOptions,
	addressable bool,
) (*jsonschema.Schema, error) {
	if s.active[t] {
		return nil, fmt.Errorf("%w: %s", errRecursiveSchemaFallback, t)
	}
	s.active[t] = true
	defer delete(s.active, t)

	schema := &jsonschema.Schema{
		Type:                 "object",
		Properties:           map[string]*jsonschema.Schema{},
		AdditionalProperties: &jsonschema.Schema{Not: &jsonschema.Schema{}},
	}

	for _, field := range fields {
		var fieldSchema *jsonschema.Schema
		var err error
		if native := nativeProperties[field.info.name]; native != nil {
			fieldSchema, err = s.reconcileNativeSchema(field.field.Type, native, opts, addressable || field.throughPointer)
		} else {
			fieldSchema, err = s.schemaForFieldType(field.field.Type, opts, addressable || field.throughPointer)
		}
		if err != nil {
			if errors.Is(err, errRecursiveSchemaFallback) {
				return nil, err
			}
			if opts.IgnoreInvalidTypes {
				continue
			}
			return nil, err
		}
		if fieldSchema == nil {
			continue
		}

		schema.Properties[field.info.name] = fieldSchema
		schema.PropertyOrder = append(schema.PropertyOrder, field.info.name)
		if !field.info.settings["omitempty"] && !field.info.settings["omitzero"] {
			schema.Required = append(schema.Required, field.info.name)
		}
	}

	return schema, nil
}

func (s *schemaFallbackState) schemaForFieldType(
	t reflect.Type,
	opts *jsonschema.ForOptions,
	addressable bool,
) (*jsonschema.Schema, error) {
	schema, err := jsonschema.ForType(t, opts)
	switch {
	case err == nil && schema != nil:
		return s.reconcileNativeSchema(t, schema, opts, addressable)
	case err == nil:
		// Native inference leaves out maps without string keys and every type
		// built from them. The cases below describe those; the rest stay out,
		// unless they write their own JSON, which can be any value.
		if hasCustomJSONEncoding(t, addressable) {
			return &jsonschema.Schema{}, nil
		}
	case !isJSONSchemaTagOptionError(err) || !supportsSchemaTagFallback(t):
		return schema, err
	}

	switch t.Kind() {
	case reflect.Pointer:
		schema, err := s.schemaForFieldType(t.Elem(), opts, true)
		if err == nil && schema != nil && schema.Type != "" {
			schema.Types = []string{"null", schema.Type}
			schema.Type = ""
		}
		return schema, err
	case reflect.Struct:
		return s.schemaForStructFields(t, opts, addressable)
	case reflect.Array, reflect.Slice:
		items, itemErr := s.schemaForFieldType(t.Elem(), opts, addressable || t.Kind() == reflect.Slice)
		if itemErr != nil || items == nil {
			return nil, itemErr
		}
		schema := &jsonschema.Schema{Type: "array", Items: items}
		if t.Kind() == reflect.Slice {
			schema.Type = ""
			schema.Types = []string{"null", "array"}
		}
		if t.Kind() == reflect.Array {
			schema.MinItems = jsonschema.Ptr(t.Len())
			schema.MaxItems = jsonschema.Ptr(t.Len())
		}
		return schema, nil
	case reflect.Map:
		if !isJSONObjectKey(t.Key()) {
			return nil, err
		}
		values, valueErr := s.schemaForMapValues(t, opts)
		if valueErr != nil || values == nil {
			return nil, valueErr
		}
		return &jsonschema.Schema{Types: []string{"null", "object"}, AdditionalProperties: values}, nil
	default:
		return nil, err
	}
}

// schemaForMapValues describes the values of map type t. Native inference does
// not look inside maps without string keys, so it never reports a value type it
// cannot describe there, such as a recursive one. Those maps allow any value
// instead of being left out of the schema. They do stay out if native inference
// would never return for the value type.
func (s *schemaFallbackState) schemaForMapValues(t reflect.Type, opts *jsonschema.ForOptions) (*jsonschema.Schema, error) {
	if t.Key().Kind() == reflect.String {
		return s.schemaForFieldType(t.Elem(), opts, false)
	}
	if s.active[t] {
		return &jsonschema.Schema{}, nil
	}
	if !nativeInferenceReportsCycle(t.Elem()) && !nativeInferenceReturns(t.Elem()) {
		return nil, nil
	}
	s.active[t] = true
	defer delete(s.active, t)

	values, err := s.schemaForFieldType(t.Elem(), opts, false)
	if err != nil {
		return &jsonschema.Schema{}, nil
	}
	return values, nil
}

// nativeInferenceReportsCycle reports whether jsonschema.ForType stops at a
// cycle error for t. It never reaches the types after that cycle, so they do
// not matter. A rejected tag ends the search: the tag fallback that follows
// goes on to the remaining fields.
func nativeInferenceReportsCycle(t reflect.Type) bool {
	reported := false
	done := make(map[reflect.Type]bool)
	var path []reflect.Type
	// walk returns false where native inference stops or never returns.
	var walk func(reflect.Type) bool
	walk = func(t reflect.Type) bool {
		if done[t] {
			return true
		}
		if i := slices.Index(path, t); i >= 0 {
			reported = slices.ContainsFunc(path[i:], hasNativeCycleCheck)
			return false
		}
		path = append(path, t)
		if t.Kind() == reflect.Struct {
			for _, field := range nativeInferenceFields(t) {
				if !walk(field.Type) || rejectsSchemaTag(field) {
					return false
				}
			}
		} else {
			for _, next := range nativeInferenceTypes(t) {
				if !walk(next) {
					return false
				}
			}
		}
		path = path[:len(path)-1]
		done[t] = true
		return true
	}
	walk(t)
	return reported
}

// hasNativeCycleCheck reports whether native inference notices that it visits t
// again. It checks only named types that are not pointers, so it never returns
// for a cycle without one, as in type P *P.
func hasNativeCycleCheck(t reflect.Type) bool {
	return t.Name() != "" && t.Kind() != reflect.Pointer
}

// rejectsSchemaTag reports whether native inference returns an error for the
// jsonschema tag of field: an empty tag, or one that begins with "WORD=".
func rejectsSchemaTag(field reflect.StructField) bool {
	tag, ok := field.Tag.Lookup("jsonschema")
	word, _, option := strings.Cut(tag, "=")
	return ok && (tag == "" || option && !strings.ContainsAny(word, " \t\n"))
}

// nativeInferenceReturns reports whether jsonschema.ForType returns for t and
// for every type inside it, in any order.
func nativeInferenceReturns(t reflect.Type) bool {
	const active, done = 1, 2
	state := make(map[reflect.Type]int)
	// A cycle through one of these types is safe, so each starts a new walk.
	starts := []reflect.Type{t}
	var walk func(reflect.Type) bool
	walk = func(t reflect.Type) bool {
		if state[t] != 0 {
			return state[t] == done
		}
		state[t] = active
		for _, next := range nativeInferenceTypes(t) {
			if hasNativeCycleCheck(next) {
				starts = append(starts, next)
			} else if !walk(next) {
				return false
			}
		}
		state[t] = done
		return true
	}
	for len(starts) > 0 {
		next := starts[0]
		starts = starts[1:]
		if !walk(next) {
			return false
		}
	}
	return true
}

// nativeInferenceTypes returns the types inside t that native inference visits,
// either for t itself or for a field that is rebuilt because JSON selects it.
func nativeInferenceTypes(t reflect.Type) []reflect.Type {
	switch t.Kind() {
	case reflect.Pointer, reflect.Array, reflect.Slice:
		return []reflect.Type{t.Elem()}
	case reflect.Map:
		if t.Key().Kind() == reflect.String {
			return []reflect.Type{t.Elem()}
		}
	case reflect.Struct:
		var types []reflect.Type
		for _, field := range nativeInferenceFields(t) {
			types = append(types, field.Type)
		}
		// A recursive embedding still returns the selected fields.
		selected, _ := selectedJSONFields(t)
		for _, field := range selected {
			types = append(types, field.field.Type)
		}
		return types
	}
	return nil
}

// nativeInferenceFields returns the fields of struct type t in the order native
// inference visits them. It skips embedded fields but not their promoted fields.
func nativeInferenceFields(t reflect.Type) []reflect.StructField {
	return slices.DeleteFunc(reflect.VisibleFields(t), func(field reflect.StructField) bool {
		return field.Anonymous || fieldJSONInfo(field).omit
	})
}

// isJSONObjectKey reports whether encoding/json can write t as an object key.
func isJSONObjectKey(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return true
	default:
		return t.Implements(reflect.TypeFor[encoding.TextMarshaler]())
	}
}

// reconcileNativeSchema preserves native leaf schemas and rebuilds struct
// properties only when Go-name visibility disagrees with JSON field selection
// or native inference left a field out.
// It also lets maps be null: encoding/json encodes a nil map as null, like a
// nil slice, but native inference allows null only for slices and pointers.
func (s *schemaFallbackState) reconcileNativeSchema(
	t reflect.Type,
	schema *jsonschema.Schema,
	opts *jsonschema.ForOptions,
	addressable bool,
) (*jsonschema.Schema, error) {
	if schema == nil || hasCustomJSONEncoding(t, addressable) {
		return schema, nil
	}
	var err error
	switch t.Kind() {
	case reflect.Pointer:
		return s.reconcileNativeSchema(t.Elem(), schema, opts, true)
	case reflect.Struct:
		if schema.Properties == nil {
			return schema, nil
		}
		// Native inference already accepted this type; recursive embeddings
		// add no new visible fields and need not use tag-fallback restrictions.
		fields, _ := selectedJSONFields(t)
		native, matches, selectionErr := nativeJSONFieldSelection(t, fields, schema.Properties, opts)
		if selectionErr != nil {
			return nil, selectionErr
		}
		omitted := slices.ContainsFunc(fields, func(field jsonSchemaField) bool {
			return schema.Properties[field.info.name] == nil
		})
		if !matches || omitted {
			preserved := make(map[string]*jsonschema.Schema, len(fields))
			for _, field := range fields {
				source, ok := native[field.info.name]
				if ok && sameJSONField(source, field.field) {
					preserved[field.info.name] = schema.Properties[field.info.name]
				}
			}
			rebuilt, buildErr := s.schemaForSelectedFields(t, fields, preserved, opts, addressable)
			if buildErr != nil {
				return nil, buildErr
			}
			rebuilt.Type, rebuilt.Types = schema.Type, schema.Types
			rebuilt.Description = schema.Description
			return rebuilt, nil
		}
		for _, field := range fields {
			prop, propErr := s.reconcileNativeSchema(field.field.Type, schema.Properties[field.info.name], opts, addressable || field.throughPointer)
			if propErr != nil {
				return nil, propErr
			}
			if prop != nil {
				schema.Properties[field.info.name] = prop
			}
		}
	case reflect.Array, reflect.Slice:
		schema.Items, err = s.reconcileNativeSchema(t.Elem(), schema.Items, opts, addressable || t.Kind() == reflect.Slice)
	case reflect.Map:
		if schema.Type == "object" {
			schema.Type, schema.Types = "", []string{"null", "object"}
		}
		if isJSONObjectKey(t.Key()) {
			schema.AdditionalProperties, err = s.reconcileNativeSchema(t.Elem(), schema.AdditionalProperties, opts, false)
		}
	}
	return schema, err
}

func nativeJSONFieldSelection(
	t reflect.Type,
	fields []jsonSchemaField,
	properties map[string]*jsonschema.Schema,
	opts *jsonschema.ForOptions,
) (map[string]reflect.StructField, bool, error) {
	native := make(map[string]reflect.StructField, len(fields))
	matches := true
	for _, field := range reflect.VisibleFields(t) {
		info := fieldJSONInfo(field)
		if field.Anonymous || info.omit {
			continue
		}
		// Native inference uses even tag names that encoding/json ignores.
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "" {
			name = field.Name
		}
		if _, duplicate := native[name]; duplicate {
			matches = false
			if opts.IgnoreInvalidTypes && properties[name] != nil {
				// Ignored fields do not overwrite earlier native properties.
				candidate, err := jsonschema.ForType(field.Type, opts)
				if err != nil {
					return nil, false, err
				}
				if candidate == nil {
					continue
				}
			}
		}
		native[name] = field
	}
	if len(native) != len(fields) {
		matches = false
	}
	for _, field := range fields {
		got, ok := native[field.info.name]
		if !ok || !sameJSONField(got, field.field) {
			matches = false
		}
	}
	return native, matches, nil
}

func sameJSONField(a, b reflect.StructField) bool {
	return a.Name == b.Name && a.Type == b.Type && a.Tag == b.Tag
}

func applyStructFieldTags(t reflect.Type, schema *jsonschema.Schema) {
	if schema == nil || schema.Properties == nil {
		return
	}
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return
	}

	// Native inference can accept recursive embeddings and selection still returns their visible fields.
	fields, _ := selectedJSONFields(t)
	for _, field := range fields {
		prop := schema.Properties[field.info.name]
		if prop == nil {
			continue
		}

		description, enums := fieldSchemaAnnotations(field.field)
		if description != "" {
			prop.Description = description
		}
		if len(enums) > 0 {
			// On a slice or array the tag lists the values of its elements.
			values := prop
			for values.Items != nil {
				values = values.Items
			}
			values.Enum = enums
		}
		applyStructFieldTagsToType(field.field.Type, prop, applyStructFieldTags)
	}
}

type jsonSchemaField struct {
	field          reflect.StructField
	info           jsonFieldInfo
	depth          int
	ambiguous      bool
	throughPointer bool
}

// selectedJSONFields resolves JSON field visibility before constructing
// fallback properties or applying schema annotations.
func selectedJSONFields(t reflect.Type) ([]jsonSchemaField, error) {
	fields := make(map[string]jsonSchemaField)
	var names []string
	var cycleErr error
	active := make(map[reflect.Type]bool)
	var walk func(reflect.Type, int, bool)
	walk = func(t reflect.Type, depth int, throughPointer bool) {
		if active[t] {
			cycleErr = fmt.Errorf("%w: %s", errRecursiveSchemaFallback, t)
			return
		}
		active[t] = true
		defer delete(active, t)
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			info := fieldJSONTagInfo(field)
			if info.omit {
				continue
			}
			fieldType := field.Type
			if fieldType.Kind() == reflect.Pointer {
				fieldType = fieldType.Elem()
			}
			if field.Anonymous && !info.explicitName && fieldType.Kind() == reflect.Struct {
				walk(fieldType, depth+1, throughPointer || field.Type.Kind() == reflect.Pointer)
				continue
			}
			if !field.IsExported() && (!field.Anonymous || fieldType.Kind() != reflect.Struct) {
				continue
			}
			previous, exists := fields[info.name]
			if !exists {
				names = append(names, info.name)
			}
			if exists {
				if previous.depth < depth {
					continue
				}
				if previous.depth == depth {
					if previous.info.explicitName && !info.explicitName {
						continue
					}
					if previous.info.explicitName == info.explicitName {
						previous.ambiguous = true
						fields[info.name] = previous
						continue
					}
				}
			}
			fields[info.name] = jsonSchemaField{field: field, info: info, depth: depth, throughPointer: throughPointer}
		}
	}
	walk(t, 0, false)

	var selected []jsonSchemaField
	for _, name := range names {
		if field := fields[name]; !field.ambiguous {
			selected = append(selected, field)
		}
	}
	return selected, cycleErr
}

// Skip JSON field selection on cache hits for types without embedded pointers.
func hasEmbeddedPointer(t reflect.Type, seen map[reflect.Type]bool) bool {
	if seen[t] {
		return false
	}
	seen[t] = true
	switch t.Kind() {
	case reflect.Pointer, reflect.Array, reflect.Slice, reflect.Map:
		return hasEmbeddedPointer(t.Elem(), seen)
	case reflect.Struct:
		for i := range t.NumField() {
			f := t.Field(i)
			if !f.IsExported() && !f.Anonymous {
				continue
			}
			if f.Anonymous && f.Type.Kind() == reflect.Pointer || hasEmbeddedPointer(f.Type, seen) {
				return true
			}
		}
	}
	return false
}

// optionalOutputFields returns the promoted fields that encoding/json can omit
// and applies the same rule to nested output properties.
func optionalOutputFields(t reflect.Type, properties map[string]any, additional any, addressable bool) map[string]bool {
	for t.Kind() == reflect.Pointer {
		t, addressable = t.Elem(), true
	}
	if hasCustomJSONEncoding(t, addressable) {
		return nil
	}
	if t.Kind() == reflect.Map && isJSONObjectKey(t.Key()) {
		adjustOutputProperty(t.Elem(), additional, false)
	}
	if t.Kind() != reflect.Struct || len(properties) == 0 {
		return nil
	}
	fields, _ := selectedJSONFields(t)
	optional := make(map[string]bool)
	for _, field := range fields {
		name := field.info.name
		if field.throughPointer {
			optional[name] = true
		}
		adjustOutputProperty(field.field.Type, properties[name], addressable || field.throughPointer)
	}
	return optional
}

func adjustOutputProperty(t reflect.Type, property any, addressable bool) {
	schema, ok := property.(map[string]any)
	if !ok {
		return
	}
	switch t.Kind() {
	case reflect.Pointer:
		adjustOutputProperty(t.Elem(), schema, true)
	case reflect.Slice, reflect.Array:
		if !hasCustomJSONEncoding(t, addressable) {
			adjustOutputProperty(t.Elem(), schema["items"], addressable || t.Kind() == reflect.Slice)
		}
	case reflect.Struct, reflect.Map:
		props, _ := schema["properties"].(map[string]any)
		optional := optionalOutputFields(t, props, schema["additionalProperties"], addressable)
		if required, ok := schema["required"].([]any); ok && len(optional) > 0 {
			schema["required"] = slices.DeleteFunc(required, func(value any) bool {
				name, ok := value.(string)
				return ok && optional[name]
			})
		}
	}
}

func applyQuotedFieldTags(t reflect.Type, schema *jsonschema.Schema, addressable bool) {
	if schema == nil || hasCustomJSONEncoding(t, addressable) {
		return
	}
	switch t.Kind() {
	case reflect.Pointer:
		applyQuotedFieldTags(t.Elem(), schema, true)
	case reflect.Slice:
		applyQuotedFieldTags(t.Elem(), schema.Items, true)
	case reflect.Array:
		applyQuotedFieldTags(t.Elem(), schema.Items, addressable)
	case reflect.Map:
		if isJSONObjectKey(t.Key()) {
			applyQuotedFieldTags(t.Elem(), schema.AdditionalProperties, false)
		}
	case reflect.Struct:
		if schema.Properties == nil {
			return
		}
		// Native inference can accept recursive embeddings; selection still returns their visible fields.
		fields, _ := selectedJSONFields(t)
		for _, field := range fields {
			prop := schema.Properties[field.info.name]
			if prop == nil {
				continue
			}
			fieldAddressable := addressable || field.throughPointer
			applyQuotedFieldTags(field.field.Type, prop, fieldAddressable)
			if field.info.settings["string"] {
				schema.Properties[field.info.name] = quotedFieldSchema(field.field, prop, fieldAddressable)
			}
		}
	}
}

// hasCustomJSONEncoding checks methods encoding/json can call for this value.
func hasCustomJSONEncoding(t reflect.Type, addressable bool) bool {
	for _, iface := range []reflect.Type{reflect.TypeFor[json.Marshaler](), reflect.TypeFor[encoding.TextMarshaler]()} {
		if t.Implements(iface) || (addressable && reflect.PointerTo(t).Implements(iface)) {
			return true
		}
	}
	return false
}

func quotedFieldSchema(field reflect.StructField, schema *jsonschema.Schema, addressable bool) *jsonschema.Schema {
	fieldType := field.Type
	t := fieldType
	if t.Name() == "" && t.Kind() == reflect.Pointer {
		t = t.Elem()
		addressable = true
	}
	if hasCustomJSONEncoding(t, addressable) {
		return schema
	}
	switch t.Kind() {
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.String:
		// Quoted constraints belong to the selected JSON field.
		description, enums := fieldSchemaAnnotations(field)
		quoted := &jsonschema.Schema{Type: "string", Description: description, Enum: enums}
		if t.Kind() == reflect.String && t != reflect.TypeFor[json.Number]() && len(enums) > 0 {
			quoted.Enum = make([]any, len(enums))
			for i, value := range enums {
				quoted.Enum[i] = value
				if text, ok := value.(string); ok {
					encoded, _ := json.Marshal(text) // Marshaling a string cannot fail.
					quoted.Enum[i] = string(encoded)
				}
			}
		}
		if fieldType.Kind() == reflect.Pointer {
			quoted.Type = ""
			quoted.Types = []string{"null", "string"}
			if len(quoted.Enum) > 0 {
				quoted.Enum = append(quoted.Enum[:len(quoted.Enum):len(quoted.Enum)], nil)
			}
		}
		return quoted
	default:
		return schema
	}
}

func applyStructFieldTagsToType(t reflect.Type, schema *jsonschema.Schema, applyTags func(reflect.Type, *jsonschema.Schema)) {
	if schema == nil {
		return
	}

	switch t.Kind() {
	case reflect.Pointer:
		applyStructFieldTagsToType(t.Elem(), schema, applyTags)
	case reflect.Struct:
		applyTags(t, schema)
	case reflect.Array, reflect.Slice:
		applyStructFieldTagsToType(t.Elem(), schema.Items, applyTags)
	case reflect.Map:
		if isJSONObjectKey(t.Key()) {
			applyStructFieldTagsToType(t.Elem(), schema.AdditionalProperties, applyTags)
		}
	}
}

func fieldSchemaAnnotations(field reflect.StructField) (string, []any) {
	description := ""
	var enums []any

	if tag, ok := field.Tag.Lookup("jsonschema_description"); ok {
		description = strings.TrimSpace(tag)
	}

	if tag, ok := field.Tag.Lookup("jsonschema"); ok {
		tag = strings.TrimSpace(tag)
		if tag == "" {
			return description, enums
		}

		parsedDescription, parsedEnums := parseJSONSchemaTag(tag)
		if len(parsedEnums) > 0 {
			enums = parsedEnums
		}
		if description == "" && parsedDescription != "" {
			description = parsedDescription
		}
	}

	return description, enums
}

func parseJSONSchemaTag(tag string) (string, []any) {
	parts := strings.Split(tag, ",")
	var textParts []string
	var enums []any

	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		if enumValue, ok := strings.CutPrefix(part, "enum="); ok {
			enums = append(enums, enumValue)
			continue
		}

		textParts = append(textParts, part)
	}

	return strings.Join(textParts, ", "), enums
}

type jsonFieldInfo struct {
	omit         bool
	explicitName bool
	name         string
	settings     map[string]bool
}

func fieldJSONInfo(field reflect.StructField) jsonFieldInfo {
	if !field.IsExported() {
		return jsonFieldInfo{omit: true}
	}
	return fieldJSONTagInfo(field)
}

func fieldJSONTagInfo(field reflect.StructField) jsonFieldInfo {
	info := jsonFieldInfo{name: field.Name}
	tag, ok := field.Tag.Lookup("json")
	if !ok {
		return info
	}

	name, rest, found := strings.Cut(tag, ",")
	if name == "-" && !found {
		return jsonFieldInfo{omit: true}
	}
	if name != "" {
		if !validJSONTagName(name) {
			name = runtimeJSONTagName(name)
		}
		if name != "" {
			info.name = name
			info.explicitName = true
		}
	}
	if rest != "" {
		info.settings = map[string]bool{}
		for setting := range strings.SplitSeq(rest, ",") {
			info.settings[setting] = true
		}
	}
	return info
}

// runtimeJSONTagName asks encoding/json how it interprets a name outside the
// original tag grammar. The answer also depends on the active JSON experiment.
func runtimeJSONTagName(name string) string {
	tag := reflect.StructTag("json:" + strconv.Quote(name))
	keyFor := func(fieldName string) string {
		t := reflect.StructOf([]reflect.StructField{
			{Name: fieldName, Type: reflect.TypeFor[bool](), Tag: tag},
		})
		raw, err := json.Marshal(reflect.Zero(t).Interface())
		if err != nil {
			return fieldName
		}
		var object map[string]bool
		if err := json.Unmarshal(raw, &object); err != nil {
			return fieldName
		}
		for key := range object {
			return key
		}
		return fieldName
	}

	const first = "Field"
	if key := keyFor(first); key != first {
		return key
	}
	// If the tag really resolves to "Field", renaming the probe leaves the key
	// unchanged. A rejected tag follows the renamed Go field.
	if keyFor("Alternate") == first {
		return first
	}
	return ""
}

func validJSONTagName(name string) bool {
	if name == "" {
		return false
	}
	for _, c := range name {
		switch {
		case strings.ContainsRune("!#$%&()*+-./:;<=>?@[]^_{|}~ ", c):
		case !unicode.IsLetter(c) && !unicode.IsDigit(c):
			return false
		}
	}
	return true
}

func schemaForRawMessage[T any]() ([]byte, error) {
	schema, err := schemaFor[T]()
	if err != nil {
		return nil, fmt.Errorf("generate schema: %w", err)
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil, fmt.Errorf("marshal schema: %w", err)
	}
	return raw, nil
}

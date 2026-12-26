package mcp

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func localTypeToolCity(cache *SchemaCache) Tool {
	type Args struct {
		City string `json:"city"`
	}
	return NewTool("city", WithCachedInputSchema[Args](cache))
}

func localTypeToolCount(cache *SchemaCache) Tool {
	type Args struct {
		Count int `json:"count"`
	}
	return NewTool("count", WithCachedInputSchema[Args](cache))
}

// Function-local types with the same name share a package path and name, so
// they need distinct cache keys or one tool is served the other's schema.
func TestSchemaCacheKeepsSameNamedLocalTypesApart(t *testing.T) {
	cache := NewSchemaCache()
	city := localTypeToolCity(cache)
	count := localTypeToolCount(cache)

	properties := func(tool Tool) map[string]any {
		var schema struct {
			Properties map[string]any `json:"properties"`
		}
		require.NoError(t, json.Unmarshal(tool.RawInputSchema, &schema))
		return schema.Properties
	}
	assert.Contains(t, properties(city), "city")
	assert.NotContains(t, properties(city), "count")
	assert.Contains(t, properties(count), "count")
	assert.NotContains(t, properties(count), "city")
}

func localNestedA() reflect.Type {
	type Inner struct {
		City string `json:"city"`
	}
	type Args struct {
		In Inner `json:"in"`
	}
	return reflect.TypeFor[Args]()
}

func localNestedB() reflect.Type {
	type Inner struct {
		Count int `json:"count"`
	}
	type Args struct {
		In Inner `json:"in"`
	}
	return reflect.TypeFor[Args]()
}

func localModeA() reflect.Type {
	type Mode int
	type Args struct {
		Mode Mode `json:"mode"`
	}
	return reflect.TypeFor[Args]()
}

func localModeB() reflect.Type {
	type Mode string
	type Args struct {
		Mode Mode `json:"mode"`
	}
	return reflect.TypeFor[Args]()
}

type schemaKeyNode struct {
	Next     *schemaKeyNode  `json:"next"`
	Children []schemaKeyNode `json:"children"`
	Peer     *schemaKeyNodeB `json:"peer"`
}

type schemaKeyNodeB struct {
	Back *schemaKeyNode `json:"back"`
}

func TestSchemaTypeKeyDistinguishesLocalTypesAtAnyDepth(t *testing.T) {
	tests := []struct {
		name string
		a, b reflect.Type
	}{
		{name: "nested local struct fields", a: localNestedA(), b: localNestedB()},
		{name: "local non-struct field types", a: localModeA(), b: localModeB()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.NotEqual(t, schemaTypeKey(tt.a), schemaTypeKey(tt.b))
		})
	}
}

func TestSchemaTypeKeyStopsAtRecursiveTypes(t *testing.T) {
	key := schemaTypeKey(reflect.TypeFor[schemaKeyNode]())
	assert.Contains(t, key, "Next *github.com/mark3labs/mcp-go/mcp.schemaKeyNode")
	assert.Contains(t, key, "Back *github.com/mark3labs/mcp-go/mcp.schemaKeyNode")
	assert.Equal(t, "int", schemaTypeKey(reflect.TypeFor[int]()))
}

type schemaKeyLevel3 struct {
	A string `json:"a"`
}

type schemaKeyLevel2 struct {
	A, B, C schemaKeyLevel3
}

type schemaKeyLevel1 struct {
	A, B, C schemaKeyLevel2
}

type schemaKeyLevel0 struct {
	A, B, C schemaKeyLevel1
}

func TestSchemaTypeKeyWritesRepeatedTypesOnce(t *testing.T) {
	key := schemaTypeKey(reflect.TypeFor[schemaKeyLevel0]())
	for _, name := range []string{"schemaKeyLevel1 struct", "schemaKeyLevel2 struct", "schemaKeyLevel3 struct"} {
		assert.Equal(t, 1, strings.Count(key, name), "%s should be written out once in %q", name, key)
	}
	assert.Equal(t, 2, strings.Count(key, "schemaKeyLevel1@"))
}

type schemaKeyEmbeddedInner struct {
	Count int `json:"count"`
}

// The outer types are unnamed, so only the embedded-or-not difference can
// tell their keys apart.
type (
	schemaKeyEmbedsInner = struct {
		schemaKeyEmbeddedInner
	}
	schemaKeyFieldNamedLikeInner = struct {
		schemaKeyEmbeddedInner struct {
			Count int `json:"count"`
		}
	}
)

func TestSchemaTypeKeyTellsEmbeddedFromNamedField(t *testing.T) {
	_ = schemaKeyFieldNamedLikeInner{}.schemaKeyEmbeddedInner
	embedded := TypeKey[schemaKeyEmbedsInner]()
	named := TypeKey[schemaKeyFieldNamedLikeInner]()
	assert.NotEqual(t, embedded, named)

	fresh := func(opt ToolOption) json.RawMessage {
		return NewTool("fresh", opt).RawInputSchema
	}
	wantEmbedded := fresh(WithCachedInputSchema[schemaKeyEmbedsInner](NewSchemaCache()))
	wantNamed := fresh(WithCachedInputSchema[schemaKeyFieldNamedLikeInner](NewSchemaCache()))
	require.NotEqual(t, string(wantEmbedded), string(wantNamed),
		"the embedded field is promoted into the schema; the unexported named field is not")

	t.Run("embedded first", func(t *testing.T) {
		cache := NewSchemaCache()
		gotEmbedded := NewTool("a", WithCachedInputSchema[schemaKeyEmbedsInner](cache)).RawInputSchema
		gotNamed := NewTool("b", WithCachedInputSchema[schemaKeyFieldNamedLikeInner](cache)).RawInputSchema
		assert.JSONEq(t, string(wantEmbedded), string(gotEmbedded))
		assert.JSONEq(t, string(wantNamed), string(gotNamed))
	})
	t.Run("named field first", func(t *testing.T) {
		cache := NewSchemaCache()
		gotNamed := NewTool("b", WithCachedInputSchema[schemaKeyFieldNamedLikeInner](cache)).RawInputSchema
		gotEmbedded := NewTool("a", WithCachedInputSchema[schemaKeyEmbedsInner](cache)).RawInputSchema
		assert.JSONEq(t, string(wantEmbedded), string(gotEmbedded))
		assert.JSONEq(t, string(wantNamed), string(gotNamed))
	})
}

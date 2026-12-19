package mcp

import (
	"encoding/json"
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

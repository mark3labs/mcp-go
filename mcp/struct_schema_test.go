package mcp

import (
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInputSchema_NullableObjectRoot(t *testing.T) {
	type Options struct {
		Labels map[string]string `json:"labels"`
	}

	cache := NewSchemaCache()
	cached := WithCachedInputSchema[*Options](cache)
	require.NoError(t, WarmFor[*Options](cache, "options"))
	cache.Warm("precomputed", SchemaFor[*Options]())
	tests := []struct {
		name   string
		option ToolOption
	}{
		{"value", WithInputSchema[Options]()},
		{"pointer", WithInputSchema[*Options]()},
		{"cold cache", cached},
		{"warm cache", cached},
		{"value with pointer cache entry", WithCachedInputSchemaKey[Options](cache, "options")},
		{"precomputed schema", WithCachedInputSchemaKey[Options](cache, "precomputed")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			raw, err := NewTool("run", test.option).InputSchemaJSON()
			require.NoError(t, err)
			var schema ToolInputSchema
			require.NoError(t, json.Unmarshal(raw, &schema))
			assert.Equal(t, "object", schema.Type)
			assert.ElementsMatch(t, []any{"null", "object"}, schema.Properties["labels"].(map[string]any)["type"])
		})
	}

	raw, ok := cache.GetRaw(TypeKey[*Options]())
	require.True(t, ok)
	want, err := SchemaForRaw[*Options]()
	require.NoError(t, err)
	assert.Equal(t, want, raw)
	warmed, ok := cache.GetRaw("options")
	require.True(t, ok)
	assert.Equal(t, want, warmed)
}

func TestInputSchema_MapWithEnumTag(t *testing.T) {
	type Rule struct {
		Mode string `json:"mode" jsonschema:"enum=fast,enum=safe"`
	}
	type Rules map[string]Rule

	cache := NewSchemaCache()
	require.NoError(t, WarmFor[Rules](cache, "rules"))
	for _, option := range []ToolOption{WithInputSchema[Rules](), WithCachedInputSchemaKey[Rules](cache, "rules")} {
		wire, err := json.Marshal(NewTool("run", option))
		require.NoError(t, err)
		var tool Tool
		require.NoError(t, json.Unmarshal(wire, &tool))
		assert.Equal(t, "object", tool.InputSchema.Type)
		value := tool.InputSchema.AdditionalProperties.(map[string]any)
		mode := value["properties"].(map[string]any)["mode"].(map[string]any)
		assert.Equal(t, []any{"fast", "safe"}, mode["enum"])
	}
}

func TestOutputSchema_EmbeddedPointer(t *testing.T) {
	type Details struct {
		Summary string `json:"summary" jsonschema:"enum=ok,enum=done"`
		ID      string `json:"id"`
	}
	type Report struct {
		*Details
		ID string `json:"id"`
	}
	type Batch struct {
		Reports []Report `json:"reports"`
	}

	cache := NewSchemaCache()
	wantInput, err := SchemaForRaw[Report]()
	require.NoError(t, err)
	var input ToolInputSchema
	require.NoError(t, json.Unmarshal(wantInput, &input))
	assert.ElementsMatch(t, []string{"summary", "id"}, input.Required)

	output := NewTool("report", WithOutputSchema[Report]()).OutputSchema
	assert.Equal(t, []string{"id"}, output.Required)
	assert.Equal(t, []any{"ok", "done"}, output.Properties["summary"].(map[string]any)["enum"])

	cached := WithCachedOutputSchema[Report](cache)
	assert.Equal(t, output, NewTool("cold", cached).OutputSchema)
	assert.Equal(t, output, NewTool("warm", cached).OutputSchema)
	assert.JSONEq(t, string(wantInput), string(NewTool("report", WithCachedInputSchema[Report](cache)).RawInputSchema))

	batch := NewTool("batch", WithOutputSchema[Batch]()).OutputSchema
	reports := batch.Properties["reports"].(map[string]any)
	assert.Equal(t, []any{"id"}, reports["items"].(map[string]any)["required"])

	index := NewTool("index", WithOutputSchema[map[string]Report]()).OutputSchema
	assert.Equal(t, []any{"id"}, index.AdditionalProperties.(map[string]any)["required"])
}

func TestSchemaFor_JSONSchemaEnumTagSpacing(t *testing.T) {
	type withLeadingSpace struct {
		Name string `json:"name" jsonschema_description:"User name to query" jsonschema:" enum=Alice,enum=Bob"`
	}
	type withoutLeadingSpace struct {
		Name string `json:"name" jsonschema_description:"User name to query" jsonschema:"enum=Alice,enum=Bob"`
	}

	tests := []struct {
		name   string
		schema func() json.RawMessage
	}{
		{
			name: "leading space",
			schema: func() json.RawMessage {
				return NewTool("get_user_info", WithInputSchema[withLeadingSpace]()).RawInputSchema
			},
		},
		{
			name: "no leading space",
			schema: func() json.RawMessage {
				return NewTool("get_user_info", WithInputSchema[withoutLeadingSpace]()).RawInputSchema
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			raw := test.schema()
			require.NotNil(t, raw)

			var schema map[string]any
			require.NoError(t, json.Unmarshal(raw, &schema))

			properties := schema["properties"].(map[string]any)
			nameProp := properties["name"].(map[string]any)
			assert.Equal(t, "User name to query", nameProp["description"])
			assert.ElementsMatch(t, []any{"Alice", "Bob"}, nameProp["enum"])
		})
	}
}

func TestSchemaFor_UnsupportedJSONSchemaOptionReturnsError(t *testing.T) {
	type request struct {
		Name string `json:"name" jsonschema:"description=User name"`
	}

	_, err := SchemaForRaw[request]()
	require.ErrorContains(t, err, "tag must not begin with 'WORD='")

	type private struct {
		Count int `json:"count,string" jsonschema:"description=Count"`
	}
	type promoted struct {
		private
		Mode string `json:"mode" jsonschema:"enum=fast,enum=safe"`
	}
	_, err = SchemaForRaw[promoted]()
	require.ErrorContains(t, err, "tag must not begin with 'WORD='")
}

func TestSchemaFor_NamedAnonymousStructTags(t *testing.T) {
	type Embedded struct {
		Mode string `json:"mode" jsonschema_description:"Run mode" jsonschema:"enum=fast,enum=safe"`
	}
	type request struct {
		Embedded `json:"embedded"`
	}

	raw, err := SchemaForRaw[request]()
	require.NoError(t, err)

	var schema map[string]any
	require.NoError(t, json.Unmarshal(raw, &schema))

	properties := schema["properties"].(map[string]any)
	assert.NotContains(t, properties, "mode")
	embedded := properties["embedded"].(map[string]any)
	embeddedProperties := embedded["properties"].(map[string]any)
	mode := embeddedProperties["mode"].(map[string]any)
	assert.Equal(t, "Run mode", mode["description"])
	assert.ElementsMatch(t, []any{"fast", "safe"}, mode["enum"])
}

func TestSchemaFor_RecursiveTaggedStructReturnsError(t *testing.T) {
	type node struct {
		Kind string `json:"kind" jsonschema:"enum=branch,enum=leaf"`
		Next *node  `json:"next,omitempty"`
	}

	_, err := SchemaForRaw[node]()
	require.ErrorIs(t, err, errRecursiveSchemaFallback)

	type EmbeddedNode struct {
		Kind string `json:"kind" jsonschema:"enum=branch,enum=leaf"`
		*EmbeddedNode
	}

	_, err = SchemaForRaw[EmbeddedNode]()
	require.ErrorIs(t, err, errRecursiveSchemaFallback)
}

func TestSchemaFor_NestedStructTags(t *testing.T) {
	type mode struct {
		Name string `json:"name" jsonschema_description:"Run mode" jsonschema:"enum=fast,enum=safe"`
	}
	type request struct {
		Primary   mode            `json:"primary"`
		Secondary mode            `json:"secondary"`
		Optional  *mode           `json:"optional"`
		Modes     []mode          `json:"modes"`
		ByName    map[string]mode `json:"byName"`
	}

	raw, err := SchemaForRaw[request]()
	require.NoError(t, err)

	var schema map[string]any
	require.NoError(t, json.Unmarshal(raw, &schema))

	properties, ok := schema["properties"].(map[string]any)
	require.True(t, ok)

	assertModeSchema := func(t *testing.T, nested any) {
		t.Helper()
		nestedSchema, ok := nested.(map[string]any)
		require.True(t, ok)
		nestedProperties, ok := nestedSchema["properties"].(map[string]any)
		require.True(t, ok)
		modeName, ok := nestedProperties["name"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "Run mode", modeName["description"])
		assert.ElementsMatch(t, []any{"fast", "safe"}, modeName["enum"])
	}

	for _, name := range []string{"primary", "secondary", "optional"} {
		assertModeSchema(t, properties[name])
	}

	modes, ok := properties["modes"].(map[string]any)
	require.True(t, ok)
	assertModeSchema(t, modes["items"])

	byName, ok := properties["byName"].(map[string]any)
	require.True(t, ok)
	assertModeSchema(t, byName["additionalProperties"])
}

func TestSchemaFor_StructuredInputOutputExampleTags(t *testing.T) {
	type WeatherRequest struct {
		Location string `json:"location,required" jsonschema_description:"City or location"` //nolint:staticcheck // required is interpreted by schemaFor, not encoding/json
		Units    string `json:"units,omitempty" jsonschema_description:"celsius or fahrenheit" jsonschema:"enum=celsius,enum=fahrenheit"`
	}

	tool := NewTool("get_weather",
		WithInputSchema[WeatherRequest](),
	)
	require.NotNil(t, tool.RawInputSchema)

	var schema map[string]any
	require.NoError(t, json.Unmarshal(tool.RawInputSchema, &schema))

	properties := schema["properties"].(map[string]any)

	location := properties["location"].(map[string]any)
	assert.Equal(t, "City or location", location["description"])

	units := properties["units"].(map[string]any)
	assert.Equal(t, "celsius or fahrenheit", units["description"])
	assert.ElementsMatch(t, []any{"celsius", "fahrenheit"}, units["enum"])

	required := schema["required"].([]any)
	assert.Contains(t, required, "location")
	assert.NotContains(t, required, "units")
}

func TestSchemaFor_QuotedInt(t *testing.T) {
	type request struct {
		Count int    `json:"count,string" jsonschema_description:"Number of results"`
		Mode  string `json:"mode" jsonschema:"enum=fast,enum=safe"`
	}
	raw, err := SchemaForRaw[request]()
	require.NoError(t, err)
	var schema map[string]any
	require.NoError(t, json.Unmarshal(raw, &schema))
	properties := schema["properties"].(map[string]any)
	count := properties["count"].(map[string]any)
	payload, err := json.Marshal(request{Count: 42, Mode: "fast"})
	require.NoError(t, err)
	require.JSONEq(t, `{"count":"42","mode":"fast"}`, string(payload))
	assert.Equal(t, "string", count["type"])
	assert.Equal(t, "Number of results", count["description"])
}

func TestSchemaFor_SliceEnumTag(t *testing.T) {
	type request struct {
		Tags    []string   `json:"tags" jsonschema:"Tags to apply,enum=red,enum=green"`
		Pointer *[]string  `json:"pointer" jsonschema:"enum=red,enum=green"`
		Pair    [2]string  `json:"pair" jsonschema:"enum=red,enum=green"`
		Matrix  [][]string `json:"matrix" jsonschema:"enum=red,enum=green"`
		Free    []string   `json:"free"`
		Mode    string     `json:"mode" jsonschema:"enum=red,enum=green"`
	}

	raw, err := SchemaForRaw[request]()
	require.NoError(t, err)

	var schema struct {
		Properties map[string]map[string]any `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(raw, &schema))

	want := []any{"red", "green"}
	for _, name := range []string{"tags", "pointer", "pair", "matrix"} {
		t.Run(name, func(t *testing.T) {
			prop := schema.Properties[name]
			for prop["items"] != nil {
				assert.NotContains(t, prop, "enum", "no array equals one of the strings")
				prop = prop["items"].(map[string]any)
			}
			assert.Equal(t, want, prop["enum"])
		})
	}
	assert.Equal(t, "Tags to apply", schema.Properties["tags"]["description"])
	assert.NotContains(t, schema.Properties["free"]["items"], "enum")
	assert.Equal(t, want, schema.Properties["mode"]["enum"])
}

func TestSchemaFor_NilMaps(t *testing.T) {
	type embedded struct {
		Promoted map[string]int `json:"promoted"`
	}
	type item struct {
		Labels map[string]string `json:"labels"`
	}
	type result struct {
		embedded
		Labels  map[string]string         `json:"labels" jsonschema:"Labels by name"`
		Any     map[string]any            `json:"any"`
		Nested  map[string]map[string]int `json:"nested"`
		Items   []item                    `json:"items"`
		Pointer *map[string]string        `json:"pointer"`
	}

	raw, err := SchemaForRaw[result]()
	require.NoError(t, err)
	compiled := compileRoundTripSchema(t, raw)

	for name, value := range map[string]result{
		"nil maps": {},
		"nested nil maps": {
			Nested:  map[string]map[string]int{"a": nil},
			Items:   []item{{}},
			Pointer: new(map[string]string),
		},
		"filled maps": {
			embedded: embedded{Promoted: map[string]int{"a": 1}},
			Labels:   map[string]string{"a": "b"},
			Any:      map[string]any{"a": nil},
			Nested:   map[string]map[string]int{"a": {"b": 1}},
			Items:    []item{{Labels: map[string]string{"a": "b"}}},
			Pointer:  &map[string]string{"a": "b"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			encoded, err := json.Marshal(value)
			require.NoError(t, err)
			assert.NoError(t, compiled.Validate(decodeRoundTripJSON(t, string(encoded))))
		})
	}

	t.Run("still checks values and descriptions", func(t *testing.T) {
		var schema struct {
			Properties map[string]map[string]any `json:"properties"`
		}
		require.NoError(t, json.Unmarshal(raw, &schema))
		assert.Equal(t, map[string]any{
			"type":                 []any{"null", "object"},
			"description":          "Labels by name",
			"additionalProperties": map[string]any{"type": "string"},
		}, schema.Properties["labels"])
	})

	t.Run("a root map stays an object", func(t *testing.T) {
		root, err := SchemaForRaw[map[string]map[string]int]()
		require.NoError(t, err)
		assert.JSONEq(t, `{
			"type": "object",
			"additionalProperties": {"type": ["null", "object"], "additionalProperties": {"type": "integer"}}
		}`, string(root))
	})
}

func TestSchemaFor_UnsupportedRoot(t *testing.T) {
	for name, schemaForRaw := range map[string]func() (json.RawMessage, error){
		"map with struct keys": SchemaForRaw[map[struct{}]int],
		"custom encoded map":   SchemaForRaw[seatSet],
		"func":                 SchemaForRaw[func()],
	} {
		t.Run(name, func(t *testing.T) {
			raw, err := schemaForRaw()
			require.NoError(t, err)
			assert.JSONEq(t, "null", string(raw))
		})
	}
}

type textKey struct{ id int }

func (k textKey) MarshalText() ([]byte, error) { return []byte(strconv.Itoa(k.id)), nil }

func (k *textKey) UnmarshalText(text []byte) (err error) {
	k.id, err = strconv.Atoi(string(text))
	return err
}

type floorPlan struct {
	Name   string             `json:"name"`
	Floors map[int]*floorPlan `json:"floors"`
}

type seatTree map[int]seatTree

type seatSet map[int]bool

func (s seatSet) MarshalJSON() ([]byte, error) {
	return json.Marshal(slices.Sorted(maps.Keys(s)))
}

func (s *seatSet) UnmarshalJSON(data []byte) error {
	var seats []int
	if err := json.Unmarshal(data, &seats); err != nil || seats == nil {
		return err
	}
	*s = make(seatSet, len(seats))
	for _, seat := range seats {
		(*s)[seat] = true
	}
	return nil
}

type queueEntry struct {
	Name string      `json:"name"`
	Next *queueEntry `json:"next,omitempty"`
}

func TestSchemaFor_NonStringMapKeys(t *testing.T) {
	type guest struct {
		Name string `json:"name" jsonschema_description:"Guest name"`
		Age  int    `json:"age,string"`
	}
	type request struct {
		First    string                    `json:"first"`
		Seats    map[int]string            `json:"seats" jsonschema:"Guest by seat number"`
		Unsigned map[uint8]bool            `json:"unsigned,omitempty"`
		Text     map[textKey]float64       `json:"text"`
		Pointer  *map[int64]string         `json:"pointer"`
		Slice    []map[int]string          `json:"slice"`
		Array    [1]map[int]string         `json:"array"`
		Nested   map[string]map[int][]bool `json:"nested"`
		Guests   map[int]guest             `json:"guests"`
		Tree     seatTree                  `json:"tree"`
		Plan     floorPlan                 `json:"plan"`
		Queues   map[int][]queueEntry      `json:"queues"`
		Set      seatSet                   `json:"set" jsonschema:"Free seats"`
		Sets     map[int]seatSet           `json:"sets"`
		Last     string                    `json:"last"`
	}

	raw, err := SchemaForRaw[request]()
	require.NoError(t, err)
	compiled := compileRoundTripSchema(t, raw)

	for name, value := range map[string]request{
		"nil maps": {},
		"filled maps": {
			Seats:    map[int]string{-1: "a", 12: "b"},
			Unsigned: map[uint8]bool{255: true},
			Text:     map[textKey]float64{{id: 7}: 0.5},
			Pointer:  &map[int64]string{1: "a"},
			Slice:    []map[int]string{{1: "a"}, nil},
			Array:    [1]map[int]string{{1: "a"}},
			Nested:   map[string]map[int][]bool{"a": {1: {true}, 2: nil}},
			Guests:   map[int]guest{1: {Name: "Ana", Age: 30}},
			Tree:     seatTree{1: {2: nil}},
			Plan:     floorPlan{Floors: map[int]*floorPlan{1: {Name: "a"}, 2: nil}},
			Queues:   map[int][]queueEntry{1: {{Name: "a", Next: &queueEntry{Name: "b"}}}},
			Set:      seatSet{2: true, 1: true},
			Sets:     map[int]seatSet{1: {3: true}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			encoded, err := json.Marshal(value)
			require.NoError(t, err)
			assert.NoError(t, compiled.Validate(decodeRoundTripJSON(t, string(encoded))))

			var decoded request
			require.NoError(t, json.Unmarshal(encoded, &decoded))
			assert.Equal(t, value, decoded)
		})
	}

	var schema struct {
		Properties map[string]map[string]any `json:"properties"`
		Required   []string                  `json:"required"`
	}
	require.NoError(t, json.Unmarshal(raw, &schema))

	t.Run("checks values and keeps field tags", func(t *testing.T) {
		assert.Equal(t, map[string]any{
			"type":                 []any{"null", "object"},
			"description":          "Guest by seat number",
			"additionalProperties": map[string]any{"type": "string"},
		}, schema.Properties["seats"])
		assert.Equal(t, map[string]any{
			"name": map[string]any{"type": "string", "description": "Guest name"},
			"age":  map[string]any{"type": "string"},
		}, schema.Properties["guests"]["additionalProperties"].(map[string]any)["properties"])
		assert.Equal(t, map[string]any{"description": "Free seats"}, schema.Properties["set"])
	})

	t.Run("keeps field order and omitempty", func(t *testing.T) {
		assert.Equal(t, []string{
			"first", "seats", "text", "pointer", "slice", "array", "nested", "guests", "tree", "plan", "queues", "set", "sets", "last",
		}, schema.Required)
	})

	t.Run("a root map is an object", func(t *testing.T) {
		root, err := SchemaForRaw[map[int]string]()
		require.NoError(t, err)
		assert.JSONEq(t, `{"type": "object", "additionalProperties": {"type": "string"}}`, string(root))

		root, err = SchemaForRaw[map[int]queueEntry]()
		require.NoError(t, err)
		assert.JSONEq(t, `{"type": "object", "additionalProperties": true}`, string(root))
	})

	t.Run("types encoding/json cannot write stay out", func(t *testing.T) {
		type unsupported struct {
			Name      string           `json:"name"`
			StructKey map[struct{}]int `json:"struct_key"`
			FloatKey  map[float64]int  `json:"float_key"`
			Func      func()           `json:"func"`
			Funcs     map[int]func()   `json:"funcs"`
			Pointer   *func()          `json:"pointer"`
			Slice     []chan int       `json:"slice"`
		}
		raw, err := SchemaForRaw[unsupported]()
		require.NoError(t, err)
		assert.JSONEq(t, `{
			"type": "object",
			"properties": {"name": {"type": "string"}},
			"required": ["name"],
			"additionalProperties": false
		}`, string(raw))
	})
}

type (
	selfPointer   *selfPointer
	firstPointer  *secondPointer
	secondPointer *firstPointer
	pointerSlice  *[]pointerSlice
	pointerStruct *struct{ Next pointerStruct }
	selfSlice     []selfSlice
)

func TestSchemaFor_NonStringMapKeysEndlessValues(t *testing.T) {
	type holder struct {
		Nested map[string][]selfPointer `json:"nested"`
	}
	type taggedPointer struct {
		Kind string      `json:"kind" jsonschema:"enum=a"`
		Self selfPointer `json:"self"`
	}
	type taggedSlice struct {
		Kind string    `json:"kind" jsonschema:"enum=a"`
		Self selfSlice `json:"self"`
	}
	type taggedCycle struct {
		Kind  string      `json:"kind" jsonschema:"enum=a"`
		Queue queueEntry  `json:"queue"`
		Self  selfPointer `json:"self"`
	}
	type cycleFirst struct {
		Next *cycleFirst `json:"next,omitempty"`
		Self selfPointer `json:"self,omitempty"`
	}
	type cycleLast struct {
		Self selfPointer `json:"self,omitempty"`
		Next *cycleLast  `json:"next,omitempty"`
	}
	type Embedded struct{ Self selfPointer }
	type shadowed struct {
		Embedded
		Self string
	}
	type named struct {
		Embedded `json:"embedded"`
		Self     string
	}
	type Lower struct {
		Self selfPointer `json:"self"`
	}
	type Upper struct{ Self string }
	// Go promotes neither Self field, but JSON selects both.
	type ambiguous struct {
		Lower
		Upper
	}

	const leftOut = `{"type": "object", "properties": {}, "additionalProperties": false}`
	for name, tc := range map[string]struct {
		schema func() (json.RawMessage, error)
		want   string
	}{
		"pointer to itself":      {SchemaForRaw[struct{ V map[int]selfPointer }], leftOut},
		"pointers to each other": {SchemaForRaw[struct{ V map[int]firstPointer }], leftOut},
		"pointer to its slice":   {SchemaForRaw[struct{ V map[int]pointerSlice }], leftOut},
		"pointer to its struct":  {SchemaForRaw[struct{ V map[int]pointerStruct }], leftOut},
		"inside a struct value":  {SchemaForRaw[struct{ V map[int]holder }], leftOut},
		"inside a tagged struct": {SchemaForRaw[struct{ V map[int]taggedPointer }], leftOut},
		"inside a nested map": {SchemaForRaw[struct {
			V map[string]map[int]selfPointer
		}], leftOut},
		"root map":                     {SchemaForRaw[map[int]selfPointer], `null`},
		"before a reported cycle":      {SchemaForRaw[struct{ V map[int]cycleLast }], leftOut},
		"after a cycle behind a tag":   {SchemaForRaw[struct{ V map[int]taggedCycle }], leftOut},
		"in a named embedded struct":   {SchemaForRaw[struct{ V map[int]named }], leftOut},
		"in a field only JSON selects": {SchemaForRaw[struct{ V map[int]ambiguous }], leftOut},
		"after a reported cycle": {SchemaForRaw[struct{ V map[int]cycleFirst }], `{
			"type": "object",
			"properties": {"V": {"type": ["null", "object"], "additionalProperties": true}},
			"required": ["V"],
			"additionalProperties": false
		}`},
		"in a shadowed field": {SchemaForRaw[struct{ V map[int]shadowed }], `{
			"type": "object",
			"properties": {"V": {
				"type": ["null", "object"],
				"additionalProperties": {
					"type": "object",
					"properties": {"Self": {"type": "string"}},
					"required": ["Self"],
					"additionalProperties": false
				}
			}},
			"required": ["V"],
			"additionalProperties": false
		}`},
		"slice in a tagged struct": {SchemaForRaw[struct{ V map[int]taggedSlice }], `{
			"type": "object",
			"properties": {"V": {
				"type": ["null", "object"],
				"additionalProperties": {
					"type": "object",
					"properties": {"kind": {"type": "string", "enum": ["a"]}},
					"required": ["kind"],
					"additionalProperties": false
				}
			}},
			"required": ["V"],
			"additionalProperties": false
		}`},
	} {
		t.Run(name, func(t *testing.T) {
			type result struct {
				raw json.RawMessage
				err error
			}
			done := make(chan result, 1)
			go func() {
				raw, err := tc.schema()
				done <- result{raw, err}
			}()
			select {
			case got := <-done:
				require.NoError(t, got.err)
				assert.JSONEq(t, tc.want, string(got.raw))
			case <-time.After(10 * time.Second):
				t.Fatal("schema generation did not return")
			}
		})
	}
}

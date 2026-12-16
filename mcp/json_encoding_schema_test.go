package mcp

import (
	"encoding/json"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type jsonEncodingBlob []byte

type jsonEncodingShapes struct {
	Data    []byte            `json:"data"`
	Blob    jsonEncodingBlob  `json:"blob"`
	IP      net.IP            `json:"ip"`
	IPPtr   *net.IP           `json:"ip_ptr"`
	Num     json.Number       `json:"num"`
	NumPtr  *json.Number      `json:"num_ptr"`
	Raw     json.RawMessage   `json:"raw"`
	RawList []json.RawMessage `json:"raw_list"`
	Bytes   map[string][]byte `json:"bytes"`
	When    time.Time         `json:"when"`
	URL     url.URL           `json:"url"`
	URLPtr  *url.URL          `json:"url_ptr"`
}

func TestSchemaForMatchesEncodingJSONShapes(t *testing.T) {
	ip := net.IP{127, 0, 0, 1}
	num := json.Number("7.5")
	shape := jsonEncodingShapes{
		Data:    []byte("hello"),
		Blob:    jsonEncodingBlob("hello"),
		IP:      ip,
		IPPtr:   &ip,
		Num:     json.Number("42"),
		NumPtr:  &num,
		Raw:     json.RawMessage(`{"nested":true}`),
		RawList: []json.RawMessage{json.RawMessage(`[1,2]`)},
		Bytes:   map[string][]byte{"a": []byte("hi")},
		When:    time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC),
		URL:     url.URL{Scheme: "https", Host: "example.com"},
		URLPtr:  &url.URL{Scheme: "https", Host: "example.com"},
	}

	encoded, err := json.Marshal(shape)
	require.NoError(t, err)

	raw, err := SchemaForRaw[jsonEncodingShapes]()
	require.NoError(t, err)
	schema := compileRoundTripSchema(t, raw)
	require.NoError(t, schema.Validate(decodeRoundTripJSON(t, string(encoded))))

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	props := decoded["properties"].(map[string]any)

	require.Equal(t, map[string]any{"type": []any{"null", "string"}, "contentEncoding": "base64"}, props["data"])
	require.Equal(t, map[string]any{"type": []any{"null", "string"}, "contentEncoding": "base64"}, props["blob"])
	require.Equal(t, map[string]any{"type": "string"}, props["ip"])
	require.Equal(t, map[string]any{"type": "number"}, props["num"])
	require.Equal(t, map[string]any{"type": []any{"null", "number"}}, props["num_ptr"])
	require.Equal(t, true, props["raw"])
	require.Equal(t, map[string]any{"type": []any{"null", "string"}}, props["ip_ptr"])
	require.Equal(t, map[string]any{
		"type":  []any{"null", "array"},
		"items": true,
	}, props["raw_list"])
	require.Equal(t, map[string]any{
		"type":                 "object",
		"additionalProperties": map[string]any{"type": []any{"null", "string"}, "contentEncoding": "base64"},
	}, props["bytes"])

	// url.URL does not implement encoding.TextMarshaler, so both its value and
	// pointer forms stay objects with their exported fields.
	require.Equal(t, "object", props["url"].(map[string]any)["type"])
	require.Equal(t, []any{"null", "object"}, props["url_ptr"].(map[string]any)["type"])
}

func checkJSONEncoding[T any](t *testing.T, value T, want string) {
	t.Helper()
	encoded, err := json.Marshal(&value)
	require.NoError(t, err)
	require.JSONEq(t, want, string(encoded))

	var req CallToolRequest
	req.Params.Arguments = json.RawMessage(encoded)
	var decoded T
	require.NoError(t, req.BindArguments(&decoded))
	require.Equal(t, value, decoded)

	tool := NewTool("decode", WithInputSchema[T]())
	raw, err := json.Marshal(SchemaFor[T]())
	require.NoError(t, err)
	require.JSONEq(t, string(raw), string(tool.RawInputSchema))
	schema := compileRoundTripSchema(t, tool.RawInputSchema)
	require.NoError(t, schema.Validate(decodeRoundTripJSON(t, string(encoded))))
}

type jsonEncodingField[T any] struct{ V T }

func TestSchemaForJSONPointers(t *testing.T) {
	n, data, ip := json.Number("7.5"), []byte("hi"), net.ParseIP("127.0.0.1")
	raw := json.RawMessage(`{"a":1}`)
	t.Run("number", func(t *testing.T) {
		checkJSONEncoding(t, jsonEncodingField[*json.Number]{&n}, `{"V":7.5}`)
	})
	t.Run("bytes", func(t *testing.T) {
		checkJSONEncoding(t, jsonEncodingField[*[]byte]{&data}, `{"V":"aGk="}`)
	})
	t.Run("IP", func(t *testing.T) {
		checkJSONEncoding(t, jsonEncodingField[*net.IP]{&ip}, `{"V":"127.0.0.1"}`)
	})
	t.Run("raw", func(t *testing.T) {
		checkJSONEncoding(t, jsonEncodingField[*json.RawMessage]{&raw}, `{"V":{"a":1}}`)
	})
	t.Run("mixed raw", func(t *testing.T) {
		type mixed struct {
			Raw json.RawMessage
			Ptr *json.RawMessage
		}
		array := json.RawMessage(`[1]`)
		checkJSONEncoding(t, mixed{raw, &array}, `{"Raw":{"a":1},"Ptr":[1]}`)
		checkJSONEncoding(t, mixed{raw, nil}, `{"Raw":{"a":1},"Ptr":null}`)
	})
}

type jsonEncodingByte uint8

func (b jsonEncodingByte) MarshalJSON() ([]byte, error) { return json.Marshal(uint8(b)) }

type jsonEncodingTextByte uint8

func (b *jsonEncodingTextByte) MarshalText() ([]byte, error) { return json.Marshal(uint8(*b)) }
func (b *jsonEncodingTextByte) UnmarshalText(data []byte) error {
	return json.Unmarshal(data, (*uint8)(b))
}

type jsonEncodingArray []byte

func (*jsonEncodingArray) MarshalJSON() ([]byte, error) { return []byte("[1,2]"), nil }

type jsonEncodingTextSlice []jsonEncodingByte

func (*jsonEncodingTextSlice) MarshalText() ([]byte, error) {
	return []byte("slice"), nil
}

type jsonEncodingPlainTextSlice []byte

func (*jsonEncodingPlainTextSlice) MarshalText() ([]byte, error) {
	return []byte("plain"), nil
}

func TestSchemaForCustomByteEncoders(t *testing.T) {
	t.Run("JSON element", func(t *testing.T) {
		checkJSONEncoding(t, jsonEncodingField[[]jsonEncodingByte]{[]jsonEncodingByte{1}}, `{"V":[1]}`)
	})
	t.Run("text element", func(t *testing.T) {
		checkJSONEncoding(t, jsonEncodingField[[]jsonEncodingTextByte]{[]jsonEncodingTextByte{2}}, `{"V":["2"]}`)
	})
	t.Run("addressable slice", func(t *testing.T) {
		checkJSONEncoding(t, jsonEncodingField[jsonEncodingArray]{jsonEncodingArray{1, 2}}, `{"V":[1,2]}`)
	})
	t.Run("non-addressable slice", func(t *testing.T) {
		value := jsonEncodingField[jsonEncodingArray]{jsonEncodingArray{1, 2}}
		encoded, err := json.Marshal(value)
		require.NoError(t, err)
		require.JSONEq(t, `{"V":"AQI="}`, string(encoded))

		raw, err := SchemaForRaw[jsonEncodingField[jsonEncodingArray]]()
		require.NoError(t, err)
		schema := compileRoundTripSchema(t, raw)
		require.NoError(t, schema.Validate(decodeRoundTripJSON(t, string(encoded))))
	})
}

func TestSchemaForPointerTextByteSlices(t *testing.T) {
	type input struct {
		Custom jsonEncodingTextSlice
		Plain  jsonEncodingPlainTextSlice
	}
	value := input{Custom: jsonEncodingTextSlice{2}, Plain: jsonEncodingPlainTextSlice{2}}

	t.Run("value", func(t *testing.T) {
		encoded, err := json.Marshal(value)
		require.NoError(t, err)
		require.JSONEq(t, `{"Custom":[2],"Plain":"Ag=="}`, string(encoded))

		raw, err := SchemaForRaw[input]()
		require.NoError(t, err)
		schema := compileRoundTripSchema(t, raw)
		require.NoError(t, schema.Validate(decodeRoundTripJSON(t, string(encoded))))
	})

	t.Run("pointer", func(t *testing.T) {
		encoded, err := json.Marshal(&value)
		require.NoError(t, err)
		require.JSONEq(t, `{"Custom":"slice","Plain":"plain"}`, string(encoded))

		raw, err := SchemaForRaw[*input]()
		require.NoError(t, err)
		schema := compileRoundTripSchema(t, raw)
		require.NoError(t, schema.Validate(decodeRoundTripJSON(t, string(encoded))))
	})
}

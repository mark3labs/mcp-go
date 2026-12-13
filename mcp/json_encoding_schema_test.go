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

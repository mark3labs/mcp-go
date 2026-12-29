package mcp

import (
	"encoding/json"
	"testing"
)

func TestElicitationResultWideIntegers(t *testing.T) {
	for _, input := range []string{
		`{"action":"accept","content":{"id":9007199254740993,"nested":[-9007199254740993],"small":42,"ratio":2.75}}`,
	} {
		var result ElicitationResult
		if err := json.Unmarshal([]byte(input), &result); err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		var fields struct {
			Content map[string]json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(encoded, &fields); err != nil {
			t.Fatal(err)
		}
		if string(fields.Content["id"]) != "9007199254740993" || string(fields.Content["nested"]) != "[-9007199254740993]" {
			t.Fatalf("precision lost: %s", encoded)
		}
	}
}

func TestElicitationResultMetadataAndNumbers(t *testing.T) {
	var result ElicitationResult
	data := []byte(`{"_meta":{"trace":"abc"},"resultType":"complete","action":"accept","content":{"small":42,"ratio":2.75,"wide":9007199254740993}}`)
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	if result.Meta == nil || result.ResultType != ResultTypeComplete || result.Action != ElicitationResponseActionAccept {
		t.Fatalf("lost result fields: %+v", result)
	}
	content := result.Content.(map[string]any)
	if content["small"] != float64(42) || content["ratio"] != float64(2.75) || content["wide"] != json.Number("9007199254740993") {
		t.Fatalf("unexpected content: %#v", content)
	}
}

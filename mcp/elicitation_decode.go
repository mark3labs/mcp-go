package mcp

import (
	"bytes"
	"encoding/json"
)

// UnmarshalJSON preserves integer values outside the interoperable float64 range.
func (r *ElicitationResult) UnmarshalJSON(data []byte) error {
	var value struct {
		Result
		Action  ElicitationResponseAction `json:"action"`
		Content any                       `json:"content"`
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	content, err := decodeElicitationContent(data)
	if err != nil {
		return err
	}
	value.Content = content
	*r = ElicitationResult{Result: value.Result, ElicitationResponse: ElicitationResponse{Action: value.Action, Content: value.Content}}
	return nil
}

// UnmarshalJSON preserves integer values in elicitation responses.
func (r *ElicitationResponse) UnmarshalJSON(data []byte) error {
	type plain ElicitationResponse
	var value plain
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	content, err := decodeElicitationContent(data)
	if err != nil {
		return err
	}
	value.Content = content
	*r = ElicitationResponse(value)
	return nil
}

func decodeElicitationContent(data []byte) (any, error) {
	var envelope struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, err
	}
	if len(envelope.Content) == 0 {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(envelope.Content))
	decoder.UseNumber()
	var content any
	if err := decoder.Decode(&content); err != nil {
		return nil, err
	}
	return preserveElicitationNumbers(content), nil
}

func preserveElicitationNumbers(value any) any {
	switch v := value.(type) {
	case json.Number:
		if integer, ok := integerRequestNumber(v); ok {
			if i, ok := integer.(int64); ok && i >= -9007199254740991 && i <= 9007199254740991 {
				f, _ := v.Float64()
				return f
			}
			return v
		}
		f, err := v.Float64()
		if err == nil {
			return f
		}
		return v
	case map[string]any:
		for key, item := range v {
			v[key] = preserveElicitationNumbers(item)
		}
	case []any:
		for i, item := range v {
			v[i] = preserveElicitationNumbers(item)
		}
	}
	return value
}

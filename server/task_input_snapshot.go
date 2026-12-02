package server

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
)

type taskSnapshotSchemaFormat struct {
	rawInput  bool
	rawOutput bool
}

// copyTaskInputRequests copies inputs for hooks without losing numeric precision.
// Call without tasksMu held, copying may invoke custom JSON marshalers.
// Record schema formats before serialization to preserve raw schemas.
func copyTaskInputRequests(requests mcp.InputRequests) (mcp.InputRequests, error) {
	formats := make(map[string][]taskSnapshotSchemaFormat)
	for key, request := range requests {
		if request.Method != mcp.MethodSamplingCreateMessage || request.Sampling == nil {
			continue
		}
		formats[key] = make([]taskSnapshotSchemaFormat, len(request.Sampling.Tools))
		for i, tool := range request.Sampling.Tools {
			formats[key][i] = taskSnapshotSchemaFormat{
				rawInput: tool.RawInputSchema != nil, rawOutput: tool.RawOutputSchema != nil,
			}
		}
	}
	raw, err := json.Marshal(requests)
	if err != nil {
		return nil, err
	}
	var encoded map[string]json.RawMessage
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return nil, err
	}
	if encoded == nil {
		return nil, nil
	}
	result := make(mcp.InputRequests, len(encoded))
	for key, rawRequest := range encoded {
		var request struct {
			Method mcp.MCPMethod   `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(rawRequest, &request); err != nil {
			return nil, err
		}
		var copy mcp.InputRequest
		switch request.Method {
		case mcp.MethodElicitationCreate:
			params, err := copyTaskElicitationParams(request.Params)
			if err != nil {
				return nil, fmt.Errorf("input request %q: %w", key, err)
			}
			copy = mcp.NewElicitationInputRequest(params)
		case mcp.MethodSamplingCreateMessage:
			params, err := copyTaskSamplingParams(request.Params, formats[key])
			if err != nil {
				return nil, fmt.Errorf("input request %q: %w", key, err)
			}
			copy = mcp.NewSamplingInputRequest(params)
		case mcp.MethodListRoots:
			copy = mcp.NewRootsInputRequest()
		default:
			return nil, fmt.Errorf("unsupported input request method %q", request.Method)
		}
		result[key] = copy
	}
	return result, nil
}

func decodeTaskSnapshot(raw []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return decoder.Decode(target)
}

func copyTaskElicitationParams(raw []byte) (mcp.ElicitationParams, error) {
	type plain mcp.ElicitationParams
	var params mcp.ElicitationParams
	decoded := struct {
		*plain
		Meta json.RawMessage `json:"_meta"`
	}{plain: (*plain)(&params)}
	if err := decodeTaskSnapshot(raw, &decoded); err != nil {
		return params, err
	}
	var err error
	params.Meta, err = copyTaskSnapshotMeta(decoded.Meta)
	return params, err
}

func copyTaskSamplingParams(raw []byte, formats []taskSnapshotSchemaFormat) (mcp.CreateMessageParams, error) {
	type plain mcp.CreateMessageParams
	var params mcp.CreateMessageParams
	decoded := struct {
		*plain
		Tools []json.RawMessage `json:"tools"`
	}{plain: (*plain)(&params)}
	if err := decodeTaskSnapshot(raw, &decoded); err != nil {
		return params, err
	}
	if len(decoded.Tools) != len(formats) {
		return params, fmt.Errorf("sampling tool count changed while copying")
	}
	if decoded.Tools != nil {
		params.Tools = make([]mcp.Tool, len(decoded.Tools))
		for i, rawTool := range decoded.Tools {
			tool, err := copyTaskSnapshotTool(rawTool, formats[i])
			if err != nil {
				return params, err
			}
			params.Tools[i] = tool
		}
	}
	return params, nil
}

func copyTaskSnapshotMeta(raw []byte) (*mcp.Meta, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var fields map[string]any
	if err := decodeTaskSnapshot(raw, &fields); err != nil {
		return nil, err
	}
	meta := &mcp.Meta{ProgressToken: fields["progressToken"]}
	delete(fields, "progressToken")
	meta.AdditionalFields = fields
	return meta, nil
}

func copyTaskSnapshotTool(raw []byte, format taskSnapshotSchemaFormat) (mcp.Tool, error) {
	type plain mcp.Tool
	var tool mcp.Tool
	decoded := struct {
		*plain
		Meta         json.RawMessage `json:"_meta"`
		InputSchema  json.RawMessage `json:"inputSchema"`
		OutputSchema json.RawMessage `json:"outputSchema"`
	}{plain: (*plain)(&tool)}
	if err := decodeTaskSnapshot(raw, &decoded); err != nil {
		return tool, err
	}
	var err error
	tool.Meta, err = copyTaskSnapshotMeta(decoded.Meta)
	if err != nil {
		return tool, err
	}
	// Raw schema bytes belong to this decoder. Keep their original dialect and
	// keyword syntax instead of interpreting them through the structured type.
	if format.rawInput {
		tool.RawInputSchema = decoded.InputSchema
	} else {
		input, err := copyTaskSnapshotSchema(decoded.InputSchema)
		if err != nil {
			return tool, err
		}
		tool.InputSchema = mcp.ToolInputSchema(input)
	}
	if len(decoded.OutputSchema) != 0 {
		if format.rawOutput {
			tool.RawOutputSchema = decoded.OutputSchema
		} else {
			output, err := copyTaskSnapshotSchema(decoded.OutputSchema)
			if err != nil {
				return tool, err
			}
			tool.OutputSchema = mcp.ToolOutputSchema(output)
		}
	}
	return tool, nil
}

func copyTaskSnapshotSchema(raw []byte) (mcp.ToolArgumentsSchema, error) {
	var schema mcp.ToolArgumentsSchema
	// Use exact keys so unknown keywords cannot become schema constraints.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return schema, err
	}
	if typeValue := fields["type"]; len(typeValue) > 0 {
		if bytes.TrimSpace(typeValue)[0] == '[' {
			if err := json.Unmarshal(typeValue, &schema.Types); err != nil {
				return schema, err
			}
		} else if err := json.Unmarshal(typeValue, &schema.Type); err != nil {
			return schema, err
		}
	}
	if properties := fields["properties"]; len(properties) > 0 {
		if err := decodeTaskSnapshot(properties, &schema.Properties); err != nil {
			return schema, err
		}
		decoder := json.NewDecoder(bytes.NewReader(properties))
		if token, err := decoder.Token(); err == nil && token == json.Delim('{') {
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil {
					return schema, err
				}
				schema.PropertyOrder = append(schema.PropertyOrder, key.(string))
				var value json.RawMessage
				if err := decoder.Decode(&value); err != nil {
					return schema, err
				}
			}
		}
	}
	if required := fields["required"]; len(required) > 0 {
		if err := json.Unmarshal(required, &schema.Required); err != nil {
			return schema, err
		}
	}
	if defs := fields["$defs"]; len(defs) > 0 {
		if err := decodeTaskSnapshot(defs, &schema.Defs); err != nil {
			return schema, err
		}
	}
	if additional := fields["additionalProperties"]; len(additional) > 0 {
		if err := decodeTaskSnapshot(additional, &schema.AdditionalProperties); err != nil {
			return schema, err
		}
	}
	for _, key := range []string{"type", "properties", "required", "$defs", "additionalProperties"} {
		delete(fields, key)
	}
	if len(fields) > 0 {
		schema.AdditionalFields = make(map[string]any, len(fields))
		for key, value := range fields {
			var decoded any
			if err := decodeTaskSnapshot(value, &decoded); err != nil {
				return schema, err
			}
			schema.AdditionalFields[key] = decoded
		}
	}
	return schema, nil
}

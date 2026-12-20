package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Sentinel errors for common JSON-RPC error codes.
var (
	// ErrParseError indicates a JSON parsing error (code: PARSE_ERROR).
	ErrParseError = errors.New("parse error")

	// ErrInvalidRequest indicates an invalid JSON-RPC request (code: INVALID_REQUEST).
	ErrInvalidRequest = errors.New("invalid request")

	// ErrMethodNotFound indicates the requested method does not exist (code: METHOD_NOT_FOUND).
	ErrMethodNotFound = errors.New("method not found")

	// ErrInvalidParams indicates invalid method parameters (code: INVALID_PARAMS).
	ErrInvalidParams = errors.New("invalid params")

	// ErrInternalError indicates an internal JSON-RPC error (code: INTERNAL_ERROR).
	ErrInternalError = errors.New("internal error")

	// ErrRequestInterrupted indicates a request was cancelled or timed out (code: REQUEST_INTERRUPTED).
	ErrRequestInterrupted = errors.New("request interrupted")

	// ErrResourceNotFound indicates a requested resource was not found (code: RESOURCE_NOT_FOUND).
	ErrResourceNotFound = errors.New("resource not found")

	// ErrEmbeddedResourceMissingVariant indicates an embedded resource has neither text nor blob content.
	ErrEmbeddedResourceMissingVariant = errors.New("missing text or blob field")

	// ErrEmbeddedResourceMissingURI indicates an embedded resource content variant has no URI.
	ErrEmbeddedResourceMissingURI = errors.New("resource uri is missing")
)

// URLElicitationRequiredError is returned when the server requires URL elicitation to proceed.
type URLElicitationRequiredError struct {
	Elicitations []ElicitationParams `json:"elicitations"`
}

func (e URLElicitationRequiredError) Error() string {
	return fmt.Sprintf("URL elicitation required: %d elicitation(s) needed", len(e.Elicitations))
}

func (e URLElicitationRequiredError) JSONRPCError() JSONRPCError {
	return JSONRPCError{
		JSONRPC: JSONRPC_VERSION,
		Error: JSONRPCErrorDetails{
			Code:    URL_ELICITATION_REQUIRED,
			Message: e.Error(),
			Data: map[string]any{
				"elicitations": e.Elicitations,
			},
		},
	}
}

// UnsupportedProtocolVersionError is returned when a peer responds with, or
// rejects, a protocol version that this side does not support.
type UnsupportedProtocolVersionError struct {
	// Version is the protocol version that was rejected.
	Version string
	// Supported lists the versions the peer does support, when it told us.
	Supported []string
}

func (e UnsupportedProtocolVersionError) Error() string {
	if len(e.Supported) > 0 {
		return fmt.Sprintf("unsupported protocol version: %q (supported: %v)", e.Version, e.Supported)
	}
	return fmt.Sprintf("unsupported protocol version: %q", e.Version)
}

// UnsupportedProtocolVersionData is the JSON payload carried in the data field
// of an [UNSUPPORTED_PROTOCOL_VERSION] error.
type UnsupportedProtocolVersionData struct {
	// Supported lists the protocol versions the server implements.
	Supported []string `json:"supported"`
	// Requested is the version the rejected request declared.
	Requested string `json:"requested"`
}

// JSONRPCError renders the error as a JSON-RPC error response body.
func (e UnsupportedProtocolVersionError) JSONRPCError() JSONRPCError {
	return JSONRPCError{
		JSONRPC: JSONRPC_VERSION,
		Error: JSONRPCErrorDetails{
			Code:    UNSUPPORTED_PROTOCOL_VERSION,
			Message: e.Error(),
			Data: UnsupportedProtocolVersionData{
				Supported: e.Supported,
				Requested: e.Version,
			},
		},
	}
}

// HeaderMismatchError is returned when a standard MCP HTTP header is missing,
// malformed, or disagrees with the corresponding value in the request body
// (SEP-2243).
type HeaderMismatchError struct {
	// Header is the offending header name.
	Header string
	// Reason describes the mismatch.
	Reason string
}

func (e HeaderMismatchError) Error() string {
	if e.Header == "" {
		return fmt.Sprintf("header mismatch: %s", e.Reason)
	}
	return fmt.Sprintf("header mismatch: %s: %s", e.Header, e.Reason)
}

// Is implements the errors.Is interface for better error handling.
func (e HeaderMismatchError) Is(target error) bool {
	_, ok := target.(HeaderMismatchError)
	return ok
}

// MissingRequiredClientCapabilityError is returned when a request omits a
// client capability the server requires to serve it (SEP-2575).
type MissingRequiredClientCapabilityError struct {
	// Capability names the missing capability, e.g. "elicitation".
	Capability string
}

func (e MissingRequiredClientCapabilityError) Error() string {
	return fmt.Sprintf("missing required client capability: %q", e.Capability)
}

// Is implements the errors.Is interface for better error handling.
func (e MissingRequiredClientCapabilityError) Is(target error) bool {
	_, ok := target.(MissingRequiredClientCapabilityError)
	return ok
}

// Is implements the errors.Is interface for better error handling
func (e URLElicitationRequiredError) Is(target error) bool {
	_, ok := target.(URLElicitationRequiredError)
	return ok
}

// Is implements the errors.Is interface for better error handling
func (e UnsupportedProtocolVersionError) Is(target error) bool {
	_, ok := target.(UnsupportedProtocolVersionError)
	return ok
}

// IsUnsupportedProtocolVersion checks if an error is an UnsupportedProtocolVersionError
func IsUnsupportedProtocolVersion(err error) bool {
	var target UnsupportedProtocolVersionError
	var pointer *UnsupportedProtocolVersionError
	return errors.As(err, &target) || errors.As(err, &pointer)
}

// IsHeaderMismatch checks if an error is a [HeaderMismatchError].
func IsHeaderMismatch(err error) bool {
	var target HeaderMismatchError
	var pointer *HeaderMismatchError
	return errors.As(err, &target) || errors.As(err, &pointer)
}

// IsMissingRequiredClientCapability checks if an error is a
// [MissingRequiredClientCapabilityError].
func IsMissingRequiredClientCapability(err error) bool {
	var target MissingRequiredClientCapabilityError
	var pointer *MissingRequiredClientCapabilityError
	return errors.As(err, &target) || errors.As(err, &pointer)
}

// AsError maps JSONRPCErrorDetails to a Go error.
// Returns sentinel errors wrapped with custom messages for known codes.
// Defaults to a generic error with the original message when the code is not mapped.
func (e *JSONRPCErrorDetails) AsError() error {
	var err error

	switch e.Code {
	case PARSE_ERROR:
		err = ErrParseError
	case INVALID_REQUEST:
		err = ErrInvalidRequest
	case METHOD_NOT_FOUND:
		err = ErrMethodNotFound
	case INVALID_PARAMS:
		err = ErrInvalidParams
	case INTERNAL_ERROR:
		err = ErrInternalError
	case REQUEST_INTERRUPTED:
		err = ErrRequestInterrupted
	case RESOURCE_NOT_FOUND:
		err = ErrResourceNotFound
	case HEADER_MISMATCH:
		return HeaderMismatchError{Reason: e.Message}
	case MISSING_REQUIRED_CLIENT_CAPABILITY:
		capability := ""
		if e.Data != nil {
			if dataBytes, marshalErr := json.Marshal(e.Data); marshalErr == nil {
				var data struct {
					Capability string `json:"capability"`
				}
				if json.Unmarshal(dataBytes, &data) == nil {
					capability = data.Capability
				}
			}
		}
		return MissingRequiredClientCapabilityError{Capability: capability}
	case UNSUPPORTED_PROTOCOL_VERSION:
		var data UnsupportedProtocolVersionData
		if e.Data != nil {
			if dataBytes, marshalErr := json.Marshal(e.Data); marshalErr == nil {
				_ = json.Unmarshal(dataBytes, &data)
			}
		}
		return UnsupportedProtocolVersionError{
			Version:   data.Requested,
			Supported: data.Supported,
		}
	case NOT_FOUND:
		var data notFoundData
		decodeErrorData(e.Data, &data)
		return NotFoundError{Message: e.Message, Kind: data.Kind}
	case FORBIDDEN:
		var data forbiddenData
		decodeErrorData(e.Data, &data)
		return ForbiddenError{Message: e.Message, Reason: data.Reason}
	case RESOURCE_EXHAUSTED:
		var data resourceExhaustedData
		decodeErrorData(e.Data, &data)
		return ResourceExhaustedError{Message: e.Message, Limit: data.Limit, Max: data.Max}
	case UNSUPPORTED:
		var data unsupportedData
		decodeErrorData(e.Data, &data)
		return UnsupportedError{Message: e.Message, Feature: data.Feature, Value: data.Value, Reason: data.Reason}
	case CALLBACK_ENDPOINT_ERROR:
		var data callbackEndpointData
		decodeErrorData(e.Data, &data)
		return CallbackEndpointError{Message: e.Message, Reason: data.Reason}
	case URL_ELICITATION_REQUIRED:
		// Attempt to reconstruct URLElicitationRequiredError from Data
		if e.Data != nil {
			// Round-trip through JSON to parse into struct
			// This handles both map[string]any (from unmarshal) and other forms
			if dataBytes, marshalErr := json.Marshal(e.Data); marshalErr == nil {
				var data struct {
					Elicitations []ElicitationParams `json:"elicitations"`
				}
				if unmarshalErr := json.Unmarshal(dataBytes, &data); unmarshalErr == nil {
					return URLElicitationRequiredError{
						Elicitations: data.Elicitations,
					}
				}
			}
		}
		// Fallback if data is missing or invalid
		return URLElicitationRequiredError{}
	default:
		return errors.New(e.Message)
	}

	// Wrap the sentinel error with the custom message if it differs from the sentinel.
	if e.Message != "" && e.Message != err.Error() {
		return fmt.Errorf("%w: %s", err, e.Message)
	}

	return err
}

// The errors below carry the general-purpose codes SEP-3415 allocated. Any
// method may return them: each names its condition in the error's data.

// NotFoundError reports that a referenced entity does not exist ([NOT_FOUND]).
type NotFoundError struct {
	// Message is a short description of the error.
	Message string
	// Kind names what was not found, such as "event" or "subscription"
	// (data.kind).
	Kind string
}

type notFoundData struct {
	Kind string `json:"kind,omitempty"`
}

func (e NotFoundError) Error() string {
	return errorMessage(e.Message, "NotFound")
}

// JSONRPCError renders the error as a JSON-RPC error response body.
func (e NotFoundError) JSONRPCError() JSONRPCError {
	var data any
	if e.Kind != "" {
		data = notFoundData{Kind: e.Kind}
	}
	return errorResponse(NOT_FOUND, e.Error(), data)
}

// ForbiddenError reports that the principal is not permitted for the request,
// or that its access was revoked ([FORBIDDEN]).
type ForbiddenError struct {
	// Message is a short description of the error.
	Message string
	// Reason says why access was refused (data.reason), when given.
	Reason string
}

type forbiddenData struct {
	Reason string `json:"reason,omitempty"`
}

func (e ForbiddenError) Error() string {
	return errorMessage(e.Message, "Forbidden")
}

// JSONRPCError renders the error as a JSON-RPC error response body.
func (e ForbiddenError) JSONRPCError() JSONRPCError {
	var data any
	if e.Reason != "" {
		data = forbiddenData{Reason: e.Reason}
	}
	return errorResponse(FORBIDDEN, e.Error(), data)
}

// ResourceExhaustedError reports that a server limit or quota was reached
// ([RESOURCE_EXHAUSTED]).
type ResourceExhaustedError struct {
	// Message is a short description of the error.
	Message string
	// Limit names the limit that was reached, such as "subscriptions"
	// (data.limit).
	Limit string
	// Max is the limit's ceiling (data.max), or zero when not given.
	Max int
}

type resourceExhaustedData struct {
	Limit string `json:"limit"`
	Max   int    `json:"max,omitempty"`
}

func (e ResourceExhaustedError) Error() string {
	return errorMessage(e.Message, "ResourceExhausted")
}

// JSONRPCError renders the error as a JSON-RPC error response body.
func (e ResourceExhaustedError) JSONRPCError() JSONRPCError {
	return errorResponse(RESOURCE_EXHAUSTED, e.Error(), resourceExhaustedData{Limit: e.Limit, Max: e.Max})
}

// UnsupportedError reports a well-formed request for a capability or option
// the server does not offer ([UNSUPPORTED]).
type UnsupportedError struct {
	// Message is a short description of the error.
	Message string
	// Feature names the unsupported capability or option (data.feature),
	// such as "deliveryMode" or "inputSchema".
	Feature string
	// Value is the requested value of Feature (data.value), when given.
	Value any
	// Reason qualifies the error (data.reason), such as "schema_changed".
	Reason string
}

type unsupportedData struct {
	Feature string `json:"feature"`
	Value   any    `json:"value,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

func (e UnsupportedError) Error() string {
	return errorMessage(e.Message, "Unsupported")
}

// JSONRPCError renders the error as a JSON-RPC error response body.
func (e UnsupportedError) JSONRPCError() JSONRPCError {
	return errorResponse(UNSUPPORTED, e.Error(), unsupportedData{Feature: e.Feature, Value: e.Value, Reason: e.Reason})
}

// CallbackEndpointError reports a callback endpoint that failed verification
// or could not be reached ([CALLBACK_ENDPOINT_ERROR]).
type CallbackEndpointError struct {
	// Message is a short description of the error.
	Message string
	// Reason is the failure category (data.reason), such as "timeout" or
	// "challenge_failed".
	Reason string
}

type callbackEndpointData struct {
	Reason string `json:"reason"`
}

func (e CallbackEndpointError) Error() string {
	return errorMessage(e.Message, "CallbackEndpointError")
}

// JSONRPCError renders the error as a JSON-RPC error response body.
func (e CallbackEndpointError) JSONRPCError() JSONRPCError {
	return errorResponse(CALLBACK_ENDPOINT_ERROR, e.Error(), callbackEndpointData{Reason: e.Reason})
}

func errorMessage(message, fallback string) string {
	if message == "" {
		return fallback
	}
	return message
}

func errorResponse(code int, message string, data any) JSONRPCError {
	return JSONRPCError{JSONRPC: JSONRPC_VERSION, Error: JSONRPCErrorDetails{Code: code, Message: message, Data: data}}
}

// decodeErrorData reads a JSON-RPC error's data, decoded as any form, into
// out. Data of another shape leaves out unchanged.
func decodeErrorData(data, out any) {
	if data == nil {
		return
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return
	}
	_ = json.Unmarshal(encoded, out)
}

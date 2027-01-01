package mcp

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestJSONRPCErrorDetails_AsError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		details         JSONRPCErrorDetails
		expectedType    error
		expectedMessage string
	}{
		{
			name: "parse error with custom message",
			details: JSONRPCErrorDetails{
				Code:    PARSE_ERROR,
				Message: "Custom parse error message",
			},
			expectedType:    ErrParseError,
			expectedMessage: "parse error: Custom parse error message",
		},
		{
			name: "parse error with standard message",
			details: JSONRPCErrorDetails{
				Code:    PARSE_ERROR,
				Message: "parse error",
			},
			expectedType:    ErrParseError,
			expectedMessage: "parse error",
		},
		{
			name: "method not found with custom message",
			details: JSONRPCErrorDetails{
				Code:    METHOD_NOT_FOUND,
				Message: "Custom method not found message",
			},
			expectedType:    ErrMethodNotFound,
			expectedMessage: "method not found: Custom method not found message",
		},
		{
			name: "method not found with standard message",
			details: JSONRPCErrorDetails{
				Code:    METHOD_NOT_FOUND,
				Message: "method not found",
			},
			expectedType:    ErrMethodNotFound,
			expectedMessage: "method not found",
		},
		{
			name: "request interrupted with custom message",
			details: JSONRPCErrorDetails{
				Code:    REQUEST_INTERRUPTED,
				Message: "request was cancelled",
			},
			expectedType:    ErrRequestInterrupted,
			expectedMessage: "request interrupted: request was cancelled",
		},
		{
			name: "resource not found with custom message",
			details: JSONRPCErrorDetails{
				Code:    RESOURCE_NOT_FOUND,
				Message: "resource 'foo' not found",
			},
			expectedType:    ErrResourceNotFound,
			expectedMessage: "resource not found: resource 'foo' not found",
		},
		{
			name: "unknown error code",
			details: JSONRPCErrorDetails{
				Code:    -99999,
				Message: "Unknown error occurred",
			},
			expectedType:    nil, // No sentinel error for unknown codes
			expectedMessage: "Unknown error occurred",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			result := tc.details.AsError()

			// Check the full error message
			require.EqualError(t, result, tc.expectedMessage)

			// Check the error type (if expected)
			if tc.expectedType != nil {
				require.True(t, errors.Is(result, tc.expectedType),
					"Expected error to be of type %v", tc.expectedType)
			}
		})
	}
}

// Since protocol version 2026-07-28 a missing resource has the code of every
// other invalid parameter. Its data tells them apart.
func TestJSONRPCErrorDetails_AsError_InvalidParamsForMissingResource(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		data     any
		notFound bool
	}{
		{name: "only the URI", data: map[string]any{"uri": "file:///nonexistent.txt"}, notFound: true},
		{name: "only the URI in another type", data: map[string]string{"uri": "file:///nonexistent.txt"}, notFound: true},
		{name: "URI with other details", data: map[string]any{"uri": "file:///a b.txt", "reason": "malformed"}},
		{name: "URI is not a string", data: map[string]any{"uri": nil}},
		{name: "other details", data: map[string]any{"param": "name"}},
		{name: "not an object", data: "file:///nonexistent.txt"},
		{name: "no data"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			details := NewJSONRPCErrorDetails(INVALID_PARAMS, "No such file", tc.data)

			err := details.AsError()

			require.ErrorIs(t, err, ErrInvalidParams)
			require.Equal(t, tc.notFound, errors.Is(err, ErrResourceNotFound))
			require.ErrorContains(t, err, "No such file")
		})
	}
}

func TestJSONRPCErrorDetails_AsError_WithPointer(t *testing.T) {
	t.Parallel()

	details := &JSONRPCErrorDetails{
		Code:    METHOD_NOT_FOUND,
		Message: "Method not found",
		Data:    map[string]string{"extra": "info"},
	}

	result := details.AsError()
	require.True(t, errors.Is(result, ErrMethodNotFound))
}

func TestSentinelErrors(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		err error
		msg string
	}{
		"ErrParseError": {
			err: ErrParseError,
			msg: "parse error",
		},
		"ErrInvalidRequest": {
			err: ErrInvalidRequest,
			msg: "invalid request",
		},
		"ErrMethodNotFound": {
			err: ErrMethodNotFound,
			msg: "method not found",
		},
		"ErrInvalidParams": {
			err: ErrInvalidParams,
			msg: "invalid params",
		},
		"ErrInternalError": {
			err: ErrInternalError,
			msg: "internal error",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tc.msg, tc.err.Error())
		})
	}
}

func TestErrorChaining(t *testing.T) {
	t.Parallel()

	// Test that errors.Is works correctly with wrapped errors
	details := &JSONRPCErrorDetails{
		Code:    METHOD_NOT_FOUND,
		Message: "Method 'foo' not found",
	}

	err := details.AsError()
	wrappedErr := errors.New("failed to call method: " + err.Error())

	// The wrapped error should not match our sentinel error
	require.False(t, errors.Is(wrappedErr, ErrMethodNotFound))

	// But the original error should
	require.True(t, errors.Is(err, ErrMethodNotFound))
}

func TestURLElicitationRequiredError(t *testing.T) {
	t.Parallel()

	err := URLElicitationRequiredError{
		Elicitations: []ElicitationParams{
			{
				Mode:          ElicitationModeURL,
				ElicitationID: "123",
				URL:           "https://example.com/auth",
				Message:       "Auth required",
			},
		},
	}

	// Test Error() string
	expectedMsg := "URL elicitation required: 1 elicitation(s) needed"
	require.Equal(t, expectedMsg, err.Error())

	// Test JSONRPCError conversion
	jsonRPCError := err.JSONRPCError()
	require.Equal(t, URL_ELICITATION_REQUIRED, jsonRPCError.Error.Code)
	require.Equal(t, expectedMsg, jsonRPCError.Error.Message)

	dataMap, ok := jsonRPCError.Error.Data.(map[string]any)
	require.True(t, ok, "Expected Data to be map[string]any")

	elicitations, ok := dataMap["elicitations"].([]ElicitationParams)
	require.True(t, ok, "Expected elicitations in Data")

	require.Equal(t, 1, len(elicitations))
	require.Equal(t, "123", elicitations[0].ElicitationID)
}

func TestJSONRPCErrorDetails_AsError_URLElicitationRequired(t *testing.T) {
	t.Parallel()

	elicitations := []ElicitationParams{
		{
			Mode:          ElicitationModeURL,
			ElicitationID: "123",
			URL:           "https://example.com/auth",
		},
	}

	details := &JSONRPCErrorDetails{
		Code:    URL_ELICITATION_REQUIRED,
		Message: "URL elicitation required...",
		Data: map[string]any{
			"elicitations": elicitations,
		},
	}

	err := details.AsError()
	require.Error(t, err)

	var urlErr URLElicitationRequiredError
	require.True(t, errors.As(err, &urlErr), "Expected error to be URLElicitationRequiredError")
	require.Equal(t, 1, len(urlErr.Elicitations))
	require.Equal(t, "123", urlErr.Elicitations[0].ElicitationID)
	require.Equal(t, "https://example.com/auth", urlErr.Elicitations[0].URL)
}

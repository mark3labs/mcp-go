// Package handlererr lets package mcp recognize the errors that
// server.NewHandlerError returns without importing package server.
package handlererr

// Marker is the result of the ProtocolHandlerError method that identifies
// those errors. Other modules cannot name this type, so their errors cannot
// implement the method by accident.
type Marker struct{}

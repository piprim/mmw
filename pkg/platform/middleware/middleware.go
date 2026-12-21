package middleware

import (
	"context"
	"net/http"

	"github.com/google/uuid"
)

const maxAge = 7200 // Unit is second

// Middleware defines a standard HTTP middleware constructor
type Middleware func(http.Handler) http.Handler

type contextKey int

const (
	// requestIDKey is the unique key for the request ID in the context.
	// We use an unexported type to avoid collisions with other packages.
	requestIDKey contextKey = iota
)

func GetRequestID(ctx context.Context) string {
	id, ok := ctx.Value(requestIDKey).(string)
	if !ok {
		return ""
	}

	return id
}

// RequestIDOrNew returns the request ID of ctx, or a fresh UUID when it has
// none (unit tests, in-process calls, a handler mounted outside pfserver), so
// that a reference shown to a client is never empty.
func RequestIDOrNew(ctx context.Context) string {
	if id := GetRequestID(ctx); id != "" {
		return id
	}

	return uuid.NewString()
}

// InternalErrorMessage is the only text a client receives for an internal
// error: requestID is what links it to the cause in the logs.
func InternalErrorMessage(requestID string) string {
	return "internal error (ref " + requestID + ")"
}

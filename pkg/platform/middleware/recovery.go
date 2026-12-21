package middleware

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/rotisserie/eris"
)

// connectErrorBody is the JSON body of a Connect unary error.
type connectErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// RecoveryMiddleware catches panics, logs the stack trace with the request ID,
// and answers 500 with a Connect-shaped internal error carrying that ID.
func RecoveryMiddleware(logger *slog.Logger) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Defer the recovery function to run when the handler finishes (or panics)
			defer func() {
				rec := recover()
				if rec == nil {
					return
				}

				// The request ID correlates this crash with the request's log
				// line and is the reference the client receives. Never empty:
				// one is generated when the context has none.
				reqID := RequestIDOrNew(r.Context())

				// Convert the panic to an eris error to capture the stack trace
				var err error
				switch v := rec.(type) {
				case error:
					err = eris.Wrap(v, "unhandled panic in http handler")
				default:
					err = eris.Errorf("unhandled panic in http handler: %v", v)
				}

				// Log it!
				logger.Error("server panic recovered",
					"request_id", reqID,
					"method", r.Method,
					"path", r.URL.Path,
					"error", err,
				)

				// Answer in the shape a Connect client reads as an internal
				// error, with the reference and nothing of the panic. The
				// Content-Type must stay: without it connect-web ignores the
				// body and reports Code.Unknown, and the reference is lost.
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(connectErrorBody{
					Code:    "internal",
					Message: InternalErrorMessage(reqID),
				})
			}()

			// Execute the actual request
			next.ServeHTTP(w, r)
		})
	}
}

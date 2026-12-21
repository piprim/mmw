package middleware

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	maxBodyLen = 10000
)

// responseWriter is a minimal wrapper to capture the HTTP status code
type responseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (rw *responseWriter) WriteHeader(code int) {
	if rw.wroteHeader {
		return
	}

	rw.status = code
	rw.wroteHeader = true
	rw.ResponseWriter.WriteHeader(code)
}

// Flush delegates to the underlying ResponseWriter's Flush if it implements
// http.Flusher. Required by gRPC/Connect streaming handlers.
func (rw *responseWriter) Flush() {
	if f, ok := rw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Catch implicit 200 OK responses!
func (rw *responseWriter) Write(b []byte) (int, error) {
	if !rw.wroteHeader {
		rw.WriteHeader(http.StatusOK)
	}

	i, err := rw.ResponseWriter.Write(b)
	if err != nil {
		return 0, fmt.Errorf("http response writer error: %w", err)
	}

	return i, nil
}

func httpLogLevel(status int) slog.Level {
	if status >= http.StatusInternalServerError {
		return slog.LevelError
	}
	if status >= http.StatusNotFound {
		return slog.LevelWarn
	}

	return slog.LevelInfo
}

// LoggingMiddleware returns a runner.Middleware that logs every request.
func LoggingMiddleware(logger *slog.Logger, logPayloads bool) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body []byte
			var err error
			var fields []any

			// Only log the body for POST, PUT, PATCH (where a body is expected).
			// Skip gRPC/Connect streams: their bodies are open for the duration of
			// the call and io.ReadAll would block until the stream closes.
			isGRPC := strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") ||
				strings.HasPrefix(r.Header.Get("Content-Type"), "application/connect")
			if logPayloads && !isGRPC &&
				(r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch) {
				body, err = io.ReadAll(r.Body)
				if err != nil {
					logger.Error("failed to read request body for logging", "error", err)
				} else {
					// IMPORTANT: Restore the body so the next handler can read it!
					r.Body = io.NopCloser(bytes.NewBuffer(body))
				}
			}

			start := time.Now()

			// The client's X-Request-ID is kept only as a non-nil UUID, in
			// canonical form: it ends up in the logs, the response header and
			// the reference shown for an internal error, so free text from a
			// client must never get there.
			requestID := uuid.NewString()
			if u, err := uuid.Parse(r.Header.Get("X-Request-ID")); err == nil && u != uuid.Nil {
				requestID = u.String()
			}

			w.Header().Set("X-Request-ID", requestID)
			wrapped := &responseWriter{ResponseWriter: w, status: http.StatusOK}
			ctx := context.WithValue(r.Context(), requestIDKey, requestID)
			next.ServeHTTP(wrapped, r.WithContext(ctx))
			duration := time.Since(start)

			lvl := httpLogLevel(wrapped.status)

			fields = []any{
				"request_id", requestID,
				"method", r.Method,
				"path", r.URL.Path,
				"status", wrapped.status,
				"duration", duration,
				"ip", r.RemoteAddr,
			}

			if len(body) > 0 {
				// Limit size to avoid log flooding
				l := min(len(body), maxBodyLen)
				fields = append(fields, slog.String("payload", string(body[:l])))
			}

			logger.Log(r.Context(), lvl, "http request handled", fields...)
		})
	}
}

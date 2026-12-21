package middleware

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecoveryMiddleware(t *testing.T) {
	t.Run("passes through successful response unchanged", func(t *testing.T) {
		logger := slog.New(slog.NewTextHandler(nil, nil))
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		})

		mw := RecoveryMiddleware(logger)
		rec := httptest.NewRecorder()
		mw(next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "ok", rec.Body.String())
	})

	t.Run("recovers from error panic and returns 500", func(t *testing.T) {
		var buf nopWriter
		logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError}))
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			panic(http.ErrAbortHandler)
		})

		mw := RecoveryMiddleware(logger)
		rec := httptest.NewRecorder()

		require.NotPanics(t, func() {
			mw(next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/crash", nil))
		})

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Equal(t, "internal", decodePanicBody(t, rec).Code)
	})

	t.Run("a panic answers the Connect internal-error shape with the request ID", func(t *testing.T) {
		rec, _ := servePanic(t, "oops", panicRequestID)

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Contains(t, rec.Header().Get("Content-Type"), "application/json")

		var keys map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &keys))
		assert.Len(t, keys, 2)
		assert.Contains(t, keys, "code")
		assert.Contains(t, keys, "message")

		body := decodePanicBody(t, rec)
		assert.Equal(t, "internal", body.Code)
		assert.Equal(t, "internal error (ref "+panicRequestID+")", body.Message)
	})

	t.Run("the panic value never reaches the client", func(t *testing.T) {
		rec, logs := servePanic(t, "secret dsn postgres://u:p@db", panicRequestID)

		assert.NotContains(t, rec.Body.String(), "secret dsn")
		assert.Contains(t, logs.String(), "secret dsn")
	})

	t.Run("without a request ID the same generated one is in the log and the body", func(t *testing.T) {
		rec, logs := servePanic(t, "oops", "")

		m := regexp.MustCompile(`^internal error \(ref ([0-9a-f-]{36})\)$`).FindStringSubmatch(decodePanicBody(t, rec).Message)
		require.Len(t, m, 2)
		u, err := uuid.Parse(m[1])
		require.NoError(t, err)
		assert.NotEqual(t, uuid.Nil, u)
		assert.Contains(t, logs.String(), "request_id="+m[1])
	})

	t.Run("a panic after the response started does not panic again and is logged with the request ID", func(t *testing.T) {
		var logs safeBuffer
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("partial"))
			panic("too late")
		})

		req := httptest.NewRequest(http.MethodGet, "/panic", nil)
		req = req.WithContext(context.WithValue(req.Context(), requestIDKey, panicRequestID))
		rec := httptest.NewRecorder()

		require.NotPanics(t, func() {
			RecoveryMiddleware(logger)(next).ServeHTTP(rec, req)
		})

		assert.Contains(t, logs.String(), "server panic recovered")
		assert.Contains(t, logs.String(), "request_id="+panicRequestID)
	})

	t.Run("recovers from non-error panic and returns 500 JSON", func(t *testing.T) {
		var buf nopWriter
		logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError}))
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			panic("something went very wrong")
		})

		mw := RecoveryMiddleware(logger)
		rec := httptest.NewRecorder()

		require.NotPanics(t, func() {
			mw(next).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/bad", nil))
		})

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	})

	t.Run("logs request ID from context on panic", func(t *testing.T) {
		var buf safeBuffer
		logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError}))
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			panic("oops")
		})

		mw := RecoveryMiddleware(logger)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/panic", nil)
		req = req.WithContext(context.WithValue(req.Context(), requestIDKey, "req-abc-123"))

		require.NotPanics(t, func() {
			mw(next).ServeHTTP(rec, req)
		})

		assert.Contains(t, buf.String(), "req-abc-123")
	})
}

func TestGetRequestID(t *testing.T) {
	t.Run("returns empty string when not set", func(t *testing.T) {
		assert.Equal(t, "", GetRequestID(context.Background()))
	})

	t.Run("returns ID when set in context", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), requestIDKey, "test-id-42")
		assert.Equal(t, "test-id-42", GetRequestID(ctx))
	})

	t.Run("returns empty string when wrong type in context", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), requestIDKey, 999)
		assert.Equal(t, "", GetRequestID(ctx))
	})
}

func TestResponseWriter(t *testing.T) {
	t.Run("WriteHeader only applies the first call", func(t *testing.T) {
		rec := httptest.NewRecorder()
		rw := &responseWriter{ResponseWriter: rec, status: http.StatusOK}

		rw.WriteHeader(http.StatusCreated)
		rw.WriteHeader(http.StatusAccepted) // should be ignored

		assert.Equal(t, http.StatusCreated, rw.status)
		assert.Equal(t, http.StatusCreated, rec.Code)
	})

	t.Run("Write sets wroteHeader flag", func(t *testing.T) {
		rec := httptest.NewRecorder()
		rw := &responseWriter{ResponseWriter: rec, status: http.StatusOK}

		n, err := rw.Write([]byte("hello"))
		assert.NoError(t, err)
		assert.Equal(t, 5, n)
		assert.True(t, rw.wroteHeader)
		assert.Equal(t, http.StatusOK, rw.status)
	})
}

// helpers

const panicRequestID = "6ba7b810-9dad-11d1-80b4-00c04fd430c8"

type panicBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// decodePanicBody unmarshals the response body: the encoder appends a
// newline, so the raw string is never compared.
func decodePanicBody(t *testing.T, rec *httptest.ResponseRecorder) panicBody {
	t.Helper()

	var body panicBody
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))

	return body
}

// servePanic runs a handler panicking with value through RecoveryMiddleware,
// with requestID in the context unless it is empty.
func servePanic(t *testing.T, value any, requestID string) (*httptest.ResponseRecorder, *safeBuffer) {
	t.Helper()

	var logs safeBuffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(value) })

	req := httptest.NewRequest(http.MethodGet, "/panic", nil)
	if requestID != "" {
		req = req.WithContext(context.WithValue(req.Context(), requestIDKey, requestID))
	}
	rec := httptest.NewRecorder()

	require.NotPanics(t, func() {
		RecoveryMiddleware(logger)(next).ServeHTTP(rec, req)
	})

	return rec, &logs
}

type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }

type safeBuffer struct {
	data []byte
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.data = append(b.data, p...)

	return len(p), nil
}

func (b *safeBuffer) String() string { return string(b.data) }

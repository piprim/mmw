package middleware

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	pfconfig "github.com/piprim/mmw/pkg/platform/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoggingMiddleware(t *testing.T) {
	t.Run("logs request details and sets X-Request-ID header", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, nil))

		nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("OK"))
		})

		mw := LoggingMiddleware(logger, true)
		req := httptest.NewRequest(http.MethodPost, "/test", bytes.NewBufferString("request body"))
		rec := httptest.NewRecorder()
		mw(nextHandler).ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "OK", rec.Body.String())
		assert.NotEmpty(t, rec.Header().Get("X-Request-ID"))

		logOutput := buf.String()
		assert.Contains(t, logOutput, "level=INFO")
		assert.Contains(t, logOutput, "msg=\"http request handled\"")
		assert.Contains(t, logOutput, "method=POST")
		assert.Contains(t, logOutput, "path=/test")
		assert.Contains(t, logOutput, "status=200")
		assert.Contains(t, logOutput, "payload=\"request body\"")
	})
}

func TestRequestIDOrNew(t *testing.T) {
	t.Run("returns the ID of the context", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), requestIDKey, "test-id-42")
		assert.Equal(t, "test-id-42", RequestIDOrNew(ctx))
	})

	t.Run("generates a UUID when the context has none", func(t *testing.T) {
		u, err := uuid.Parse(RequestIDOrNew(context.Background()))
		require.NoError(t, err)
		assert.NotEqual(t, uuid.Nil, u)
	})

	t.Run("two calls without an ID differ", func(t *testing.T) {
		assert.NotEqual(t, RequestIDOrNew(context.Background()), RequestIDOrNew(context.Background()))
	})
}

func TestInternalErrorMessage(t *testing.T) {
	t.Run("wraps the request ID in the neutral message", func(t *testing.T) {
		assert.Equal(t, "internal error (ref abc)", InternalErrorMessage("abc"))
	})
}

func TestLoggingMiddleware_requestID(t *testing.T) {
	const canon = "6ba7b810-9dad-11d1-80b4-00c04fd430c8"

	tests := []struct {
		name string
		// header is the incoming X-Request-ID; nil means the header is absent.
		header *string
		// want is the expected ID; empty means a freshly generated one.
		want string
		// absent must appear neither in the response header nor in the log.
		absent string
	}{
		{name: "a canonical UUID is kept", header: new(canon), want: canon},
		{name: "an uppercase UUID comes out canonical", header: new(strings.ToUpper(canon)), want: canon},
		{name: "a braced UUID comes out canonical", header: new("{" + canon + "}"), want: canon},
		{name: "a urn:uuid: form comes out canonical", header: new("urn:uuid:" + canon), want: canon},
		{name: "an absent header gets a fresh UUID"},
		{name: "a malformed value is replaced", header: new("not-a-uuid"), absent: "not-a-uuid"},
		{name: "the nil UUID is replaced", header: new(uuid.Nil.String()), absent: uuid.Nil.String()},
		{name: "a log-forging value is replaced", header: new("x\nlevel=ERROR msg=forged"), absent: "forged"},
		{name: "an oversized value is replaced", header: new(strings.Repeat("a", 10_000)), absent: "aaaaaaaa"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&buf, nil))

			var inContext string
			next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				inContext = GetRequestID(r.Context())
			})

			req := httptest.NewRequest(http.MethodGet, "/test", nil)
			if tt.header != nil {
				req.Header["X-Request-Id"] = []string{*tt.header}
			}
			rec := httptest.NewRecorder()
			LoggingMiddleware(logger, false)(next).ServeHTTP(rec, req)

			want := tt.want
			if want == "" {
				u, err := uuid.Parse(inContext)
				require.NoError(t, err, "the generated ID is a UUID")
				require.NotEqual(t, uuid.Nil, u)
				// Canonical form, not merely parseable.
				want = u.String()
			}

			t.Run("context value", func(t *testing.T) {
				assert.Equal(t, want, inContext)
			})

			t.Run("X-Request-ID response header", func(t *testing.T) {
				assert.Equal(t, want, rec.Header().Get("X-Request-ID"))
			})

			t.Run("request_id in the log line", func(t *testing.T) {
				assert.Contains(t, buf.String(), "request_id="+want+" ")
			})

			if tt.absent != "" {
				t.Run("the incoming value appears nowhere", func(t *testing.T) {
					assert.NotContains(t, rec.Header().Get("X-Request-ID"), tt.absent)
					assert.NotContains(t, buf.String(), tt.absent)
				})
			}
		})
	}
}

func TestCORSMiddleware(t *testing.T) {
	t.Run("development: no Access-Control-Allow-Origin for arbitrary origin", func(t *testing.T) {
		cfg := &pfconfig.Server{}
		nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})

		mw := CORSMiddleware(cfg)
		req := httptest.NewRequest(http.MethodOptions, "/test", nil)
		req.Header.Set("Origin", "http://any-origin.com")
		req.Header.Set("Access-Control-Request-Method", "POST")
		rec := httptest.NewRecorder()
		mw(nextHandler).ServeHTTP(rec, req)

		assert.Equal(t, "", rec.Header().Get("Access-Control-Allow-Origin"))
	})

	t.Run("production: allows configured origin and blocks others", func(t *testing.T) {
		cfg := &pfconfig.Server{Scheme: "https", Host: "api.example.com", Port: 443}
		nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})

		mw := CORSMiddleware(cfg)

		req := httptest.NewRequest(http.MethodOptions, "/test", nil)
		req.Header.Set("Origin", "https://api.example.com")
		req.Header.Set("Access-Control-Request-Method", "POST")
		rec := httptest.NewRecorder()
		mw(nextHandler).ServeHTTP(rec, req)
		assert.Equal(t, "https://api.example.com", rec.Header().Get("Access-Control-Allow-Origin"))

		reqBad := httptest.NewRequest(http.MethodOptions, "/test", nil)
		reqBad.Header.Set("Origin", "https://evil.com")
		reqBad.Header.Set("Access-Control-Request-Method", "POST")
		recBad := httptest.NewRecorder()
		mw(nextHandler).ServeHTTP(recBad, reqBad)
		assert.Empty(t, recBad.Header().Get("Access-Control-Allow-Origin"))
	})

	t.Run("exposes the renewed token header to cross-origin Bearer clients", func(t *testing.T) {
		cfg := &pfconfig.Server{Scheme: "https", Host: "api.example.com", Port: 443}
		nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(RenewedTokenHeader, "new-token")
			w.WriteHeader(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodPost, "/test", nil)
		req.Header.Set("Origin", "https://api.example.com")
		rec := httptest.NewRecorder()
		CORSMiddleware(cfg)(nextHandler).ServeHTTP(rec, req)

		assert.Contains(t, rec.Header().Get("Access-Control-Expose-Headers"), RenewedTokenHeader)
	})

	t.Run("exposes Retry-After to cross-origin clients", func(t *testing.T) {
		cfg := &pfconfig.Server{AllowedOrigins: []string{"https://app.example.com"}}
		nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		})

		req := httptest.NewRequest(http.MethodPost, "/test", nil)
		req.Header.Set("Origin", "https://app.example.com")
		rec := httptest.NewRecorder()
		CORSMiddleware(cfg)(nextHandler).ServeHTTP(rec, req)

		assert.Contains(t, rec.Header().Get("Access-Control-Expose-Headers"), "Retry-After")
	})

	t.Run("lets the browser send credentials to an allowed origin", func(t *testing.T) {
		cfg := &pfconfig.Server{AllowedOrigins: []string{"https://app.example.com"}}
		nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })

		req := httptest.NewRequest(http.MethodOptions, "/test", nil)
		req.Header.Set("Origin", "https://app.example.com")
		req.Header.Set("Access-Control-Request-Method", "POST")
		rec := httptest.NewRecorder()
		CORSMiddleware(cfg)(nextHandler).ServeHTTP(rec, req)

		assert.Equal(t, "https://app.example.com", rec.Header().Get("Access-Control-Allow-Origin"))
		assert.Equal(t, "true", rec.Header().Get("Access-Control-Allow-Credentials"))
	})
}

package connect_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	pfconnect "github.com/piprim/mmw/pkg/platform/connect"
	pfmiddleware "github.com/piprim/mmw/pkg/platform/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

const requestID = "6ba7b810-9dad-11d1-80b4-00c04fd430c8"

var (
	errCause   = errors.New("pq: connection refused to db-internal:5432")
	generatedR = regexp.MustCompile(`^internal error \(ref ([0-9a-f-]{36})\)$`)
)

// ctxWithID returns a context carrying id as its request ID. The context key
// is unexported, so the ID is set the way production sets it: by the logging
// middleware, from the X-Request-ID header.
func ctxWithID(t *testing.T, id string) context.Context {
	t.Helper()

	var ctx context.Context
	next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { ctx = r.Context() })
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.Header.Set("X-Request-ID", id)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pfmiddleware.LoggingMiddleware(logger, false)(next).ServeHTTP(httptest.NewRecorder(), req)
	require.Equal(t, id, pfmiddleware.GetRequestID(ctx))

	return ctx
}

// run sends one request through the interceptor to a handler that answers a
// non-nil response and handlerErr, and returns what the client side receives
// with the log output.
func run(
	t *testing.T, ctx context.Context, opts []pfconnect.InterceptorOption, handlerErr error,
) (connect.AnyResponse, error, string) {
	t.Helper()

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	next := connect.UnaryFunc(func(context.Context, connect.AnyRequest) (connect.AnyResponse, error) {
		return connect.NewResponse(&struct{}{}), handlerErr
	})

	var (
		resp connect.AnyResponse
		err  error
	)
	require.NotPanics(t, func() {
		resp, err = pfconnect.NewErrorLoggingInterceptor(logger, opts...)(next)(ctx, connect.NewRequest(&struct{}{}))
	})

	return resp, err, buf.String()
}

// handlerErrorLine returns the "handler error" log line.
func handlerErrorLine(t *testing.T, logs string) string {
	t.Helper()

	for line := range strings.SplitSeq(logs, "\n") {
		if strings.Contains(line, "handler error") {
			return line
		}
	}

	t.Fatalf("no \"handler error\" line in:\n%s", logs)

	return ""
}

// requireRedacted checks err is the neutral internal error carrying id, and
// returns it.
func requireRedacted(t *testing.T, resp connect.AnyResponse, err error, id string) *connect.Error {
	t.Helper()

	var cerr *connect.Error
	require.ErrorAs(t, err, &cerr)
	assert.Equal(t, connect.CodeInternal, cerr.Code())
	assert.Equal(t, "internal error (ref "+id+")", cerr.Message())
	assert.NotContains(t, err.Error(), "connection refused")
	assert.Nil(t, resp)

	return cerr
}

func TestNewErrorLoggingInterceptor(t *testing.T) {
	t.Run("emits no log on success", func(t *testing.T) {
		_, err, logs := run(t, context.Background(), nil, nil)

		require.NoError(t, err)
		assert.Empty(t, logs)
	})

	t.Run("passes through successful response unchanged", func(t *testing.T) {
		resp, err, _ := run(t, context.Background(), nil, nil)

		require.NoError(t, err)
		assert.NotNil(t, resp)
	})

	t.Run("a CodeInternal is replaced and carries the request ID", func(t *testing.T) {
		resp, err, _ := run(t, ctxWithID(t, requestID), nil, connect.NewError(connect.CodeInternal, errCause))

		requireRedacted(t, resp, err, requestID)
	})

	t.Run("a CodeUnknown is replaced", func(t *testing.T) {
		resp, err, _ := run(t, ctxWithID(t, requestID), nil, connect.NewError(connect.CodeUnknown, errCause))

		requireRedacted(t, resp, err, requestID)
	})

	t.Run("a non-connect error is replaced", func(t *testing.T) {
		resp, err, _ := run(t, ctxWithID(t, requestID), nil, errCause)

		requireRedacted(t, resp, err, requestID)
	})

	t.Run("details and metadata of a CodeInternal are stripped", func(t *testing.T) {
		handlerErr := connect.NewError(connect.CodeInternal, errCause)
		detail, derr := connect.NewErrorDetail(wrapperspb.String("leak"))
		require.NoError(t, derr)
		handlerErr.AddDetail(detail)
		handlerErr.Meta().Set("X-Leak", "1")

		resp, err, _ := run(t, ctxWithID(t, requestID), nil, handlerErr)

		cerr := requireRedacted(t, resp, err, requestID)
		assert.Empty(t, cerr.Details())
		assert.Empty(t, cerr.Meta())
	})

	t.Run("without a request ID a generated one is in the log and the message", func(t *testing.T) {
		_, err, logs := run(t, context.Background(), nil, connect.NewError(connect.CodeInternal, errCause))

		var cerr *connect.Error
		require.ErrorAs(t, err, &cerr)
		m := generatedR.FindStringSubmatch(cerr.Message())
		require.Len(t, m, 2)
		u, perr := uuid.Parse(m[1])
		require.NoError(t, perr)
		assert.NotEqual(t, uuid.Nil, u)
		assert.Contains(t, handlerErrorLine(t, logs), "request_id="+m[1])
	})

	t.Run("the cause is logged on the line that carries request_id", func(t *testing.T) {
		_, _, logs := run(t, ctxWithID(t, requestID), nil, connect.NewError(connect.CodeInternal, errCause))

		line := handlerErrorLine(t, logs)
		assert.Contains(t, line, "request_id="+requestID)
		assert.Contains(t, line, "connection refused")
	})

	t.Run("a domain-coded error with metadata passes untouched", func(t *testing.T) {
		handlerErr := connect.NewError(connect.CodeResourceExhausted, errors.New("too many attempts"))
		detail, derr := connect.NewErrorDetail(wrapperspb.String("domain detail"))
		require.NoError(t, derr)
		handlerErr.AddDetail(detail)
		handlerErr.Meta().Set("Retry-After", "90")

		resp, err, logs := run(t, ctxWithID(t, requestID), nil, handlerErr)

		assert.Same(t, handlerErr, err)
		assert.NotNil(t, resp)
		assert.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
		assert.Equal(t, "90", handlerErr.Meta().Get("Retry-After"))
		assert.Len(t, handlerErr.Details(), 1)
		assert.Contains(t, handlerErrorLine(t, logs), "request_id="+requestID)
	})

	t.Run("a wrapped domain-coded connect error is not redacted", func(t *testing.T) {
		handlerErr := fmt.Errorf("ctx: %w", connect.NewError(connect.CodeNotFound, errors.New("no such todo")))

		_, err, _ := run(t, ctxWithID(t, requestID), nil, handlerErr)

		assert.Same(t, handlerErr, err)
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	})

	t.Run("a wrapped CodeInternal connect error is redacted", func(t *testing.T) {
		handlerErr := fmt.Errorf("ctx: %w", connect.NewError(connect.CodeInternal, errCause))

		resp, err, _ := run(t, ctxWithID(t, requestID), nil, handlerErr)

		requireRedacted(t, resp, err, requestID)
	})

	t.Run("a cancelled request is replaced like any non-connect error", func(t *testing.T) {
		handlerErr := fmt.Errorf("query vendeur: %w", context.Canceled)

		resp, err, logs := run(t, ctxWithID(t, requestID), nil, handlerErr)

		requireRedacted(t, resp, err, requestID)
		assert.NotContains(t, err.Error(), "query vendeur")
		assert.Contains(t, handlerErrorLine(t, logs), "query vendeur")
	})

	t.Run("a CodeInternal without a cause is replaced without panicking", func(t *testing.T) {
		resp, err, logs := run(t, ctxWithID(t, requestID), nil, connect.NewError(connect.CodeInternal, nil))

		requireRedacted(t, resp, err, requestID)
		assert.Contains(t, handlerErrorLine(t, logs), "request_id="+requestID)
	})

	t.Run("with WithInternalErrorDetail(true) the chain passes through", func(t *testing.T) {
		handlerErr := connect.NewError(connect.CodeInternal, errCause)
		opts := []pfconnect.InterceptorOption{pfconnect.WithInternalErrorDetail(true)}

		resp, err, logs := run(t, ctxWithID(t, requestID), opts, handlerErr)

		assert.Same(t, handlerErr, err)
		assert.NotNil(t, resp)
		assert.Contains(t, err.Error(), "connection refused")
		assert.Contains(t, handlerErrorLine(t, logs), "request_id="+requestID)
	})

	t.Run("WithInternalErrorDetail(false) redacts", func(t *testing.T) {
		opts := []pfconnect.InterceptorOption{pfconnect.WithInternalErrorDetail(false)}

		resp, err, _ := run(t, ctxWithID(t, requestID), opts, connect.NewError(connect.CodeInternal, errCause))

		requireRedacted(t, resp, err, requestID)
	})
}

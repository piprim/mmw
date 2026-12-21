// mmw/pkg/platform/connect/interceptors.go
package connect

import (
	"context"
	"errors"
	"log/slog"

	"connectrpc.com/connect"
	pfmiddleware "github.com/piprim/mmw/pkg/platform/middleware"
)

// InterceptorOption customises NewErrorLoggingInterceptor.
type InterceptorOption func(*interceptorOptions)

type interceptorOptions struct {
	exposeInternal bool
}

// WithInternalErrorDetail(true) lets the full error chain of an internal error
// reach the client instead of the neutral message. It is meant for development
// and testing only: pass the module's Environment.IsDevOrTesting().
func WithInternalErrorDetail(expose bool) InterceptorOption {
	return func(o *interceptorOptions) { o.exposeInternal = expose }
}

// NewErrorLoggingInterceptor returns a Connect interceptor that logs every
// error a handler returns and hides internal ones from the client.
//
// Every error is logged as "handler error" with the request ID (request_id),
// the procedure and the cause. A module's connectErrorFrom wraps the original
// error in a *connect.Error: it is unwrapped so the eris chain is logged with
// its stack trace. When the context has no request ID (unit test, in-process
// call, handler mounted outside pfserver), one is generated and used for both
// the log line and the client.
//
// An error that is not a *connect.Error, or whose code is CodeInternal or
// CodeUnknown, is then replaced by a CodeInternal error whose only message is
// "internal error (ref <request id>)": nil response, no detail, no metadata.
// Errors with any other code (the domain ones) pass untouched.
//
// WithInternalErrorDetail(true) turns the replacement off. Replacement is the
// default, so a caller that passes no option is safe.
//
// TODO(streaming): a connect.UnaryInterceptorFunc does nothing for streaming
// handlers. The first streaming RPC must come with a full connect.Interceptor
// (WrapStreamingHandler) that redacts and logs the same way.
func NewErrorLoggingInterceptor(logger *slog.Logger, opts ...InterceptorOption) connect.UnaryInterceptorFunc {
	var o interceptorOptions
	for _, opt := range opts {
		opt(&o)
	}

	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			resp, err := next(ctx, req)
			if err == nil {
				return resp, nil
			}

			id := pfmiddleware.RequestIDOrNew(ctx)
			connectErr, isConnect := errors.AsType[*connect.Error](err)

			errToLog := err
			if isConnect {
				if cause := connectErr.Unwrap(); cause != nil {
					errToLog = cause
				}
			}

			logger.Error("handler error",
				"request_id", id,
				"procedure", req.Spec().Procedure,
				"err", errToLog,
			)

			if o.exposeInternal {
				return resp, err
			}

			if isConnect && connectErr.Code() != connect.CodeInternal && connectErr.Code() != connect.CodeUnknown {
				return resp, err
			}

			return nil, connect.NewError(connect.CodeInternal, errors.New(pfmiddleware.InternalErrorMessage(id)))
		}
	}
}

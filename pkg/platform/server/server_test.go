package server_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pfconfig "github.com/piprim/mmw/pkg/platform/config"
	"github.com/piprim/mmw/pkg/platform/handover"
	"github.com/piprim/mmw/pkg/platform/middleware"
	"github.com/piprim/mmw/pkg/platform/server"
)

// newHandler builds the assembled server around an application that records whether it was reached.
func newHandler(allowed []string) (h http.Handler, reached *bool) {
	reached = new(bool)
	app := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		*reached = true
		w.WriteHeader(http.StatusOK)
	})

	srv := server.NewHTTPServer(server.HTTPServerInfra{
		Config:  &pfconfig.Server{Host: "localhost", AllowedOrigins: allowed},
		Handler: app,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	return srv.Handler(), reached
}

func TestHTTPServer_originGuard(t *testing.T) {
	allowed := []string{"https://app.example.com"}

	t.Run("refuses a cross-site POST before it reaches the application", func(t *testing.T) {
		h, reached := newHandler(allowed)
		req := httptest.NewRequest(http.MethodPost, "/core.v1.TodoService/CreateTodo", nil)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.Header.Set("Origin", "https://evil.example.com")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.False(t, *reached)
	})

	t.Run("lets a POST from an allowed origin through", func(t *testing.T) {
		h, reached := newHandler(allowed)
		req := httptest.NewRequest(http.MethodPost, "/core.v1.TodoService/CreateTodo", nil)
		req.Header.Set("Sec-Fetch-Site", "same-site")
		req.Header.Set("Origin", "https://app.example.com")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.True(t, *reached)
	})

	t.Run("answers a preflight from an allowed origin with credentials allowed", func(t *testing.T) {
		h, reached := newHandler(allowed)
		req := httptest.NewRequest(http.MethodOptions, "/core.v1.TodoService/CreateTodo", nil)
		req.Header.Set("Origin", "https://app.example.com")
		req.Header.Set("Access-Control-Request-Method", "POST")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		assert.Equal(t, "true", rec.Header().Get("Access-Control-Allow-Credentials"))
		assert.False(t, *reached, "the preflight is answered by the CORS layer")
	})
}

func TestHTTPServer_monit(t *testing.T) {
	// monit calls /debug/monit on a server whose only health check is fn.
	monit := func(t *testing.T, fn func(context.Context) (any, error)) (*httptest.ResponseRecorder, string) {
		t.Helper()

		var logs bytes.Buffer
		srv := server.NewHTTPServer(server.HTTPServerInfra{
			Config:    &pfconfig.Server{Host: "localhost"},
			Handler:   http.NotFoundHandler(),
			Logger:    slog.New(slog.NewTextHandler(&logs, nil)),
			HealthFns: server.HealthFns{"database": fn},
		})
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/monit", nil))

		return rec, logs.String()
	}
	failing := func(context.Context) (any, error) {
		return nil, errors.New("dial tcp 10.0.0.5:5432: connection refused")
	}

	t.Run("a failing check reports unhealthy, not the error text", func(t *testing.T) {
		rec, _ := monit(t, failing)

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.JSONEq(t, `{"database": "unhealthy", "health": 0}`, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "10.0.0.5")
	})

	t.Run("the cause is logged with the check's name and the request ID", func(t *testing.T) {
		rec, logs := monit(t, failing)

		var line string
		for l := range strings.SplitSeq(logs, "\n") {
			if strings.Contains(l, "health check failed") {
				line = l
			}
		}
		require.NotEmpty(t, line, "no \"health check failed\" line in:\n%s", logs)
		require.NotEmpty(t, rec.Header().Get("X-Request-ID"))
		assert.Contains(t, line, "check=database")
		assert.Contains(t, line, "10.0.0.5")
		assert.Contains(t, line, "request_id="+rec.Header().Get("X-Request-ID"))
	})

	t.Run("the check runs under the request context", func(t *testing.T) {
		var seen string
		rec, _ := monit(t, func(ctx context.Context) (any, error) {
			seen = middleware.GetRequestID(ctx)

			return "ok", nil
		})

		require.NotEmpty(t, seen)
		assert.Equal(t, rec.Header().Get("X-Request-ID"), seen)
	})

	t.Run("a healthy check keeps its value and status 200", func(t *testing.T) {
		rec, _ := monit(t, func(context.Context) (any, error) { return "ok", nil })

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.JSONEq(t, `{"database": "ok", "health": 42}`, rec.Body.String())
	})
}

// freePort returns a port nobody listens on. pfconfig.Port is an int16, so the
// OS's ephemeral range (32768 and up on Linux) does not fit: probe below it.
func freePort(t *testing.T) pfconfig.Port {
	t.Helper()
	for range 100 {
		port := 10000 + rand.IntN(22000)
		ln, err := net.Listen("tcp", fmt.Sprintf("localhost:%d", port))
		if err != nil {
			continue
		}
		require.NoError(t, ln.Close())
		return pfconfig.Port(port)
	}
	t.Fatal("no free port found")
	return 0
}

func newServer(port pfconfig.Port) *server.HTTPServer {
	return server.NewHTTPServer(server.HTTPServerInfra{
		Config:  &pfconfig.Server{Host: "localhost", Port: port, ShutdownTimeout: 5 * time.Second},
		Handler: http.NotFoundHandler(),
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}

// started counts the servers start launched in this test binary. Only Start
// calls handover.Listen here, and the handover registry is process-wide and
// never shrinks, so after the n-th start it must hold at least n listeners
// (this keeps the wait meaningful under -count>1).
var started int

// start runs srv.Start in the background; stop cancels it and returns Start's result.
func start(t *testing.T, srv *server.HTTPServer) (stop func() error) {
	t.Helper()
	started++
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Start(ctx) }()
	// Once: a failing test runs the cleanup while its own stop is still waiting.
	wait := sync.OnceValue(func() error {
		select {
		case err := <-done:
			return err
		case <-time.After(10 * time.Second):
			return fmt.Errorf("Start did not return after cancel")
		}
	})
	stop = func() error {
		cancel()
		return wait()
	}
	t.Cleanup(func() { _ = stop() })
	return stop
}

func waitUp(t *testing.T, addr string) {
	t.Helper()
	require.Eventually(t, func() bool {
		c, err := net.Dial("tcp", addr)
		if err == nil {
			_ = c.Close()
		}
		return err == nil
	}, 2*time.Second, 5*time.Millisecond)
}

func TestHTTPServer_Start(t *testing.T) {
	t.Run("NewHTTPServer does not bind the port", func(t *testing.T) {
		occupied, err := net.Listen("tcp", "localhost:0")
		require.NoError(t, err)
		defer occupied.Close()
		port := occupied.Addr().(*net.TCPAddr).Port
		// Ephemeral ports overflow the int16 pfconfig.Port; that is fine here:
		// nothing is bound, so any value shows NewHTTPServer does not try.
		srv := newServer(pfconfig.Port(port))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/monit", nil))
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("Start returns the bind error when the port is taken", func(t *testing.T) {
		port := freePort(t)
		occupied, err := net.Listen("tcp", fmt.Sprintf("localhost:%d", port))
		require.NoError(t, err)
		defer occupied.Close()

		done := make(chan error, 1)
		go func() { done <- newServer(port).Start(context.Background()) }()
		select {
		case err := <-done:
			assert.Error(t, err)
		case <-time.After(time.Second):
			t.Fatal("Start did not return the bind error within 1s")
		}
	})

	// The handover registry is process-wide: keep this the first case that
	// starts a server, so the wait cannot be satisfied by an earlier one
	// (and wait for `started`, not 1, for the runs that follow under -count).
	t.Run("Start registers its listener with handover before serving", func(t *testing.T) {
		port := freePort(t)
		stop := start(t, newServer(port))

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		require.NoError(t, handover.WaitListeners(ctx, started))

		resp, err := http.Get(fmt.Sprintf("http://localhost:%d/debug/monit", port))
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		require.NoError(t, stop())
	})

	t.Run("Start returns nil after the context is cancelled", func(t *testing.T) {
		port := freePort(t)
		stop := start(t, newServer(port))
		waitUp(t, fmt.Sprintf("localhost:%d", port))
		assert.NoError(t, stop())
	})

	t.Run("a connection accepted just before shutdown still gets its answer", func(t *testing.T) {
		port := freePort(t)
		addr := fmt.Sprintf("localhost:%d", port)
		stop := start(t, newServer(port))
		waitUp(t, addr)

		conn, err := net.Dial("tcp", addr)
		require.NoError(t, err)
		defer conn.Close()
		time.Sleep(50 * time.Millisecond) // let Serve accept it

		stopped := make(chan error, 1)
		go func() { stopped <- stop() }()
		time.Sleep(100 * time.Millisecond)

		_, err = io.WriteString(conn, "GET /debug/monit HTTP/1.1\r\nHost: localhost\r\n\r\n")
		require.NoError(t, err)
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		require.NoError(t, err, "the accepted connection was closed without an answer")
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.NoError(t, <-stopped)
	})
}

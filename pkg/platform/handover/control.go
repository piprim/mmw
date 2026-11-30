package handover

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"
)

// Wire protocol, frozen: a newer client talks to an older server during an
// upgrade. The client sends "reload\n"; the server answers "ok\n" or
// "error: <message>\n" and closes. Anything else is closed unanswered.
const (
	reloadCmd      = "reload\n"
	controlTimeout = 5 * time.Second
)

// ServeControl answers reload requests on ln. For each connection that
// sends "reload\n" it runs do and writes "ok\n" or "error: <message>\n". It returns nil right after
// the first successful do (reply written, ln closed), or ctx.Err().
func ServeControl(ctx context.Context, ln net.Listener, do func(context.Context) error) error {
	var (
		mu        sync.Mutex
		conns     = map[net.Conn]struct{}{}
		stopped   bool
		succeeded bool
		running   sync.Mutex // held while do runs: a second request is refused
		wg        sync.WaitGroup
	)
	// stop closes ln and every accepted connection but keep, so nothing
	// accepted by this process can run do any more.
	stop := func(keep net.Conn) {
		mu.Lock()
		defer mu.Unlock()
		if stopped {
			return
		}
		stopped = true
		_ = ln.Close()
		for c := range conns {
			if c != keep {
				_ = c.Close()
			}
		}
	}
	defer context.AfterFunc(ctx, func() { stop(nil) })()

	handle := func(conn net.Conn) {
		defer func() {
			_ = conn.Close()
			mu.Lock()
			delete(conns, conn)
			mu.Unlock()
		}()
		_ = conn.SetReadDeadline(time.Now().Add(controlTimeout))
		line, err := bufio.NewReaderSize(conn, len(reloadCmd)).ReadSlice('\n')
		if err != nil || string(line) != reloadCmd {
			return // a liveness probe or a stranger: never a handover
		}

		var reply string
		if !running.TryLock() {
			reply = "error: " + ErrInProgress.Error() + "\n"
		} else {
			defer running.Unlock()
			mu.Lock()
			draining := stopped
			mu.Unlock()
			if draining {
				return // a handover succeeded or ctx is done: the successor answers now
			}
			if err := do(ctx); err != nil {
				reply = "error: " + strings.ReplaceAll(err.Error(), "\n", " ") + "\n"
			} else {
				// Close ln before answering: a client that reads "ok" and
				// asks again must reach the successor, not us.
				mu.Lock()
				succeeded = true
				mu.Unlock()
				stop(conn)
				reply = "ok\n"
			}
		}
		_ = conn.SetWriteDeadline(time.Now().Add(controlTimeout))
		_, _ = io.WriteString(conn, reply)
	}

	var acceptErr error
	for {
		conn, err := ln.Accept()
		if err != nil {
			acceptErr = err
			break
		}
		mu.Lock()
		if stopped {
			mu.Unlock()
			_ = conn.Close()
			continue
		}
		conns[conn] = struct{}{}
		mu.Unlock()
		wg.Go(func() { handle(conn) })
	}
	stop(nil)
	wg.Wait()

	switch {
	case succeeded:
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	default:
		return fmt.Errorf("handover: control accept: %w", acceptErr)
	}
}

// RequestReload connects to the control socket at path, sends "reload\n"
// and waits for the answer. It returns nil on "ok", otherwise an error carrying the message.
// The handover can take as long as the server's ready timeout: ctx bounds the wait.
func RequestReload(ctx context.Context, path string) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return fmt.Errorf("handover: reload request: %w", err)
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()

	if _, err := io.WriteString(conn, reloadCmd); err != nil {
		return fmt.Errorf("handover: reload request to %s: %w", path, err)
	}
	answer, err := bufio.NewReader(io.LimitReader(conn, 4096)).ReadString('\n')
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		} else if errors.Is(err, io.EOF) {
			err = errors.New("closed without an answer")
		}
		return fmt.Errorf("handover: reload request to %s: %w", path, err)
	}
	answer = strings.TrimSuffix(answer, "\n")
	if answer == "ok" {
		return nil
	}
	return fmt.Errorf("handover: reload via %s failed: %s", path, strings.TrimPrefix(answer, "error: "))
}

// SdNotify sends state to $NOTIFY_SOCKET. No-op (nil) when it is unset.
func SdNotify(state string) error {
	path := os.Getenv("NOTIFY_SOCKET")
	if path == "" {
		return nil
	}
	// A leading '@' (abstract namespace) is translated by the net package.
	conn, err := net.DialTimeout("unixgram", path, controlTimeout)
	if err != nil {
		return fmt.Errorf("handover: sd_notify: %w", err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, state); err != nil {
		return fmt.Errorf("handover: sd_notify %q: %w", state, err)
	}
	return nil
}

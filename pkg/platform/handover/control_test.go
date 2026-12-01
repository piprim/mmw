//go:build linux

package handover_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/piprim/mmw/pkg/platform/handover"
)

// controlPath returns a socket path short enough for sun_path (108 bytes).
func controlPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ho")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "ctl.sock")
}

func reload(path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return handover.RequestReload(ctx, path)
}

// secondInstance runs a helper on the same control path and returns its
// stderr and exit error once it exited.
func secondInstance(t *testing.T, ctl string) (stderrText string, err error) {
	t.Helper()
	var stderr bytes.Buffer
	_, _, exited := launchHelper(t, defaultReadyTimeout, &stderr, "HELPER_CONTROL="+ctl)
	select {
	case err := <-exited:
		return stderr.String(), err
	case <-time.After(10 * time.Second):
		t.Fatal("second instance still running")
		return "", nil
	}
}

// assertNoHandover checks, after a pause, that the helper on addr still
// serves with pid and started no successor.
func assertNoHandover(t *testing.T, addr string, pid int) {
	t.Helper()
	time.Sleep(time.Second)
	t.Run("the serving PID is unchanged", func(t *testing.T) {
		assert.Equal(t, pid, pidOf(t, addr))
	})
	t.Run("no successor was started", func(t *testing.T) {
		assert.Empty(t, childrenOf(pid))
	})
}

func TestControl(t *testing.T) {
	t.Run("a reload request hands over and answers ok", func(t *testing.T) {
		ctl := controlPath(t)
		addrs, _ := startHelper(t, defaultReadyTimeout, "HELPER_CONTROL="+ctl)
		before := pidOf(t, addrs[0])

		err := reload(ctl)
		t.Run("the request succeeds", func(t *testing.T) {
			require.NoError(t, err)
		})
		t.Run("the serving PID changed", func(t *testing.T) {
			assert.NotEqual(t, before, pidOf(t, addrs[0]))
		})
		t.Run("the old process exits", func(t *testing.T) {
			assert.True(t, waitGone(before, 10*time.Second))
		})
	})

	t.Run("the successor answers the next reload request", func(t *testing.T) {
		ctl := controlPath(t)
		addrs, _ := startHelper(t, defaultReadyTimeout, "HELPER_CONTROL="+ctl)
		require.NoError(t, reload(ctl))
		second := pidOf(t, addrs[0])

		err := reload(ctl)
		t.Run("the second request succeeds", func(t *testing.T) {
			require.NoError(t, err)
		})
		t.Run("the serving PID changed again", func(t *testing.T) {
			assert.NotEqual(t, second, pidOf(t, addrs[0]))
		})
	})

	t.Run("an address the environment cannot carry verbatim is handed over", func(t *testing.T) {
		abstract := "ho-test-" + strconv.Itoa(os.Getpid())
		for name, addr := range map[string][2]string{
			"a path with a comma":          {filepath.Join(filepath.Dir(controlPath(t)), "c,tl=1.sock")},
			"a NUL-prefixed abstract name": {`\0` + abstract, "\x00" + abstract},
		} {
			t.Run(name, func(t *testing.T) {
				env, dial := addr[0], addr[1]
				if dial == "" {
					dial = env
				}
				startHelper(t, defaultReadyTimeout, "HELPER_CONTROL="+env)
				t.Run("the handover succeeds", func(t *testing.T) {
					require.NoError(t, reload(dial))
				})
				t.Run("the successor serves the inherited socket", func(t *testing.T) {
					assert.NoError(t, reload(dial))
				})
			})
		}
	})

	t.Run("a failed handover is reported to the client", func(t *testing.T) {
		ctl := controlPath(t)
		addrs, dir := startHelper(t, defaultReadyTimeout, "HELPER_CONTROL="+ctl)
		before := pidOf(t, addrs[0])
		touch(t, filepath.Join(dir, "fail"))

		err := reload(ctl)
		t.Run("the error carries the successor failure", func(t *testing.T) {
			require.Error(t, err)
			assert.Contains(t, err.Error(), handover.ErrSuccessor.Error())
		})
		t.Run("the serving PID is unchanged", func(t *testing.T) {
			assert.Equal(t, before, pidOf(t, addrs[0]))
		})
	})

	t.Run("a request during a handover is refused", func(t *testing.T) {
		ctl := controlPath(t)
		addrs, dir := startHelper(t, 2*time.Second, "HELPER_CONTROL="+ctl)
		pid := pidOf(t, addrs[0])
		touch(t, filepath.Join(dir, "hang"))

		first := make(chan error, 1)
		go func() { first <- reload(ctl) }()
		deadline := time.Now().Add(5 * time.Second)
		for len(childrenOf(pid)) == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}

		err := reload(ctl)
		t.Run("the concurrent request is refused as in progress", func(t *testing.T) {
			require.Error(t, err)
			assert.Contains(t, err.Error(), handover.ErrInProgress.Error())
		})
		t.Run("the first request reports the hung successor", func(t *testing.T) {
			err := <-first
			require.Error(t, err)
			assert.Contains(t, err.Error(), handover.ErrSuccessor.Error())
		})
	})

	t.Run("a stale socket file is replaced at start", func(t *testing.T) {
		t.Run("a plain file", func(t *testing.T) {
			ctl := controlPath(t)
			require.NoError(t, os.WriteFile(ctl, nil, 0o600))
			startHelper(t, defaultReadyTimeout, "HELPER_CONTROL="+ctl)
			assert.NoError(t, reload(ctl))
		})
		t.Run("a socket nobody listens on", func(t *testing.T) {
			ctl := controlPath(t)
			ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: ctl, Net: "unix"})
			require.NoError(t, err)
			ln.SetUnlinkOnClose(false)
			require.NoError(t, ln.Close())
			require.FileExists(t, ctl)

			startHelper(t, defaultReadyTimeout, "HELPER_CONTROL="+ctl)
			assert.NoError(t, reload(ctl))
		})
	})

	t.Run("a live socket is not stolen", func(t *testing.T) {
		ctl := controlPath(t)
		startHelper(t, defaultReadyTimeout, "HELPER_CONTROL="+ctl)

		stderr, err := secondInstance(t, ctl)
		t.Run("the second instance exits non-zero", func(t *testing.T) {
			require.Error(t, err)
			assert.Contains(t, stderr, "address already in use")
		})
		t.Run("the first instance still answers", func(t *testing.T) {
			assert.NoError(t, reload(ctl))
		})
	})

	t.Run("a connection that sends nothing triggers no handover", func(t *testing.T) {
		ctl := controlPath(t)
		addrs, _ := startHelper(t, defaultReadyTimeout, "HELPER_CONTROL="+ctl)
		pid := pidOf(t, addrs[0])

		conn, err := net.Dial("unix", ctl)
		require.NoError(t, err)
		require.NoError(t, conn.Close())

		conn, err = net.Dial("unix", ctl)
		require.NoError(t, err)
		defer conn.Close()
		_, err = io.WriteString(conn, "hello\n")
		require.NoError(t, err)
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
		answer, err := io.ReadAll(conn)
		t.Run("an unknown command is closed without an answer", func(t *testing.T) {
			require.NoError(t, err)
			assert.Empty(t, answer)
		})
		assertNoHandover(t, addrs[0], pid)
	})

	t.Run("the liveness probe of a second instance triggers no handover", func(t *testing.T) {
		ctl := controlPath(t)
		addrs, _ := startHelper(t, defaultReadyTimeout, "HELPER_CONTROL="+ctl)
		pid := pidOf(t, addrs[0])

		_, err := secondInstance(t, ctl)
		require.Error(t, err)
		assertNoHandover(t, addrs[0], pid)
	})

	t.Run("no socket means a quick, explicit error", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing.sock")
		start := time.Now()
		err := reload(missing)
		t.Run("the request fails", func(t *testing.T) {
			require.Error(t, err)
		})
		t.Run("the error names the path", func(t *testing.T) {
			require.Error(t, err)
			assert.Contains(t, err.Error(), missing)
		})
		t.Run("the failure takes less than a second", func(t *testing.T) {
			assert.Less(t, time.Since(start), time.Second)
		})
	})
}

func TestSdNotify(t *testing.T) {
	t.Run("sends the state to NOTIFY_SOCKET", func(t *testing.T) {
		path := controlPath(t)
		conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
		require.NoError(t, err)
		defer conn.Close()
		t.Setenv("NOTIFY_SOCKET", path)

		require.NoError(t, handover.SdNotify("MAINPID=42"))
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
		buf := make([]byte, 64)
		n, err := conn.Read(buf)
		require.NoError(t, err)
		assert.Equal(t, "MAINPID=42", string(buf[:n]))
	})

	t.Run("does nothing when NOTIFY_SOCKET is unset", func(t *testing.T) {
		t.Setenv("NOTIFY_SOCKET", "")
		assert.NoError(t, handover.SdNotify("READY=1"))
	})
}

func TestServeControl(t *testing.T) {
	listen := func(t *testing.T) (net.Listener, string) {
		t.Helper()
		path := controlPath(t)
		ln, err := net.Listen("unix", path)
		require.NoError(t, err)
		return ln, path
	}
	send := func(conn net.Conn, line string) string {
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(conn, line)
		b, _ := io.ReadAll(conn)
		return string(b)
	}

	t.Run("a connection accepted before a success never runs do", func(t *testing.T) {
		ln, path := listen(t)
		var calls atomic.Int32
		release := make(chan struct{})
		served := make(chan error, 1)
		go func() {
			served <- handover.ServeControl(context.Background(), ln, func(context.Context) error {
				calls.Add(1)
				<-release
				return nil
			})
		}()

		waiting, err := net.Dial("unix", path)
		require.NoError(t, err)
		defer waiting.Close()
		first, err := net.Dial("unix", path)
		require.NoError(t, err)
		defer first.Close()
		answer := make(chan string, 1)
		go func() { answer <- send(first, "reload\n") }()
		for calls.Load() == 0 {
			time.Sleep(time.Millisecond)
		}
		close(release)

		t.Run("the first request is answered ok", func(t *testing.T) {
			assert.Equal(t, "ok\n", <-answer)
		})
		t.Run("the waiting connection is closed unanswered", func(t *testing.T) {
			assert.Empty(t, send(waiting, "reload\n"))
		})
		t.Run("do ran once", func(t *testing.T) {
			assert.Equal(t, int32(1), calls.Load())
		})
		t.Run("ServeControl returns nil", func(t *testing.T) {
			select {
			case err := <-served:
				assert.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("ServeControl did not return")
			}
		})
	})

	t.Run("a cancelled context stops serving", func(t *testing.T) {
		ln, path := listen(t)
		ctx, cancel := context.WithCancel(context.Background())
		served := make(chan error, 1)
		go func() {
			served <- handover.ServeControl(ctx, ln, func(context.Context) error { return nil })
		}()
		idle, err := net.Dial("unix", path)
		require.NoError(t, err)
		defer idle.Close()
		cancel()

		t.Run("ServeControl returns ctx.Err() without waiting for the idle connection", func(t *testing.T) {
			select {
			case err := <-served:
				assert.ErrorIs(t, err, context.Canceled)
			case <-time.After(time.Second):
				t.Fatal("ServeControl did not return")
			}
		})
	})

	t.Run("a failed do is answered with its message and serving goes on", func(t *testing.T) {
		ln, path := listen(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			_ = handover.ServeControl(ctx, ln, func(context.Context) error { return errors.New("boom") })
		}()
		for i := range 2 {
			conn, err := net.Dial("unix", path)
			require.NoError(t, err)
			got := send(conn, "reload\n")
			conn.Close()
			t.Run(fmt.Sprintf("request %d gets the error line", i+1), func(t *testing.T) {
				assert.Equal(t, "error: boom\n", got)
			})
		}
	})
}

//go:build linux

package handover_test

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/piprim/mmw/pkg/platform/handover"
)

const defaultReadyTimeout = 10 * time.Second

func pidOf(t *testing.T, addr string) int {
	t.Helper()
	r, err := get(addr, "/pid")
	require.NoError(t, err)
	require.Equal(t, 200, r.status)
	pid, err := strconv.Atoi(r.body)
	require.NoError(t, err)
	return pid
}

func upgrade(t *testing.T, addr string) int {
	t.Helper()
	r, err := post(addr, "/upgrade")
	require.NoError(t, err)
	require.Equal(t, 200, r.status, r.body)
	pid, err := strconv.Atoi(r.body)
	require.NoError(t, err)
	return pid
}

func waitGone(pid int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

// fds returns the smallest of a few /fds reads, so a connection the server
// has not finished closing yet does not count.
func fds(t *testing.T, addr string) int {
	t.Helper()
	least := -1
	for range 5 {
		r, err := get(addr, "/fds")
		require.NoError(t, err)
		n, err := strconv.Atoi(r.body)
		require.NoError(t, err)
		if least < 0 || n < least {
			least = n
		}
		time.Sleep(20 * time.Millisecond)
	}
	return least
}

func touch(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, nil, 0o600))
}

func TestUpgrade(t *testing.T) {
	t.Run("three successive handovers lose no request", func(t *testing.T) {
		addrs, _ := startHelper(t, defaultReadyTimeout)

		var requests, failures atomic.Int64
		var firstErr atomic.Value
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, addr := range addrs {
					requests.Add(1)
					r, err := get(addr, "/pid")
					if err == nil && r.status != 200 {
						err = errors.New("status " + strconv.Itoa(r.status))
					}
					if err != nil {
						failures.Add(1)
						firstErr.CompareAndSwap(nil, err.Error())
					}
				}
			}
		})

		for range 3 {
			upgrade(t, addrs[0])
			time.Sleep(100 * time.Millisecond)
		}
		close(stop)
		wg.Wait()

		assert.Zero(t, failures.Load(), "first error: %v", firstErr.Load())
		assert.Greater(t, requests.Load(), int64(10))
	})

	t.Run("the serving PID changes at each handover and the old process exits", func(t *testing.T) {
		addrs, _ := startHelper(t, defaultReadyTimeout)
		for range 3 {
			old := pidOf(t, addrs[0])
			pid := upgrade(t, addrs[0])
			assert.NotEqual(t, old, pid)
			for _, addr := range addrs {
				assert.Equal(t, pid, pidOf(t, addr))
			}
			assert.True(t, waitGone(old, 5*time.Second), "old process %d still alive", old)
		}
	})

	t.Run("open descriptors do not grow across generations", func(t *testing.T) {
		addrs, _ := startHelper(t, defaultReadyTimeout)
		perGen := map[int]int{1: fds(t, addrs[0])}
		for gen := 2; gen <= 4; gen++ {
			old := pidOf(t, addrs[0])
			upgrade(t, addrs[0])
			require.True(t, waitGone(old, 5*time.Second))
			perGen[gen] = fds(t, addrs[0])
		}

		t.Run("a successor holds no more descriptors than the first generation", func(t *testing.T) {
			assert.Equal(t, perGen[1], perGen[2])
		})
		t.Run("generation 4 holds as many descriptors as generation 2", func(t *testing.T) {
			assert.Equal(t, perGen[2], perGen[4])
		})
	})

	t.Run("a request in flight during the handover completes on the old process", func(t *testing.T) {
		addrs, _ := startHelper(t, defaultReadyTimeout)
		old := pidOf(t, addrs[0])

		slow := make(chan response, 1)
		slowErr := make(chan error, 1)
		go func() {
			r, err := post(addrs[1], "/slow")
			slow <- r
			slowErr <- err
		}()
		time.Sleep(100 * time.Millisecond)
		pid := upgrade(t, addrs[0])

		r := <-slow
		require.NoError(t, <-slowErr)
		assert.Equal(t, 200, r.status)
		assert.Equal(t, strconv.Itoa(old), r.body)
		assert.NotEqual(t, old, pid)
	})

	t.Run("a successor that exits leaves the old process serving", func(t *testing.T) {
		addrs, dir := startHelper(t, defaultReadyTimeout)
		old := pidOf(t, addrs[0])
		fdsBefore := fds(t, addrs[0])
		touch(t, filepath.Join(dir, "fail"))

		start := time.Now()
		r, err := post(addrs[0], "/upgrade")
		elapsed := time.Since(start)
		require.NoError(t, err)
		assert.Equal(t, 500, r.status)
		assert.Contains(t, r.body, handover.ErrSuccessor.Error())
		for _, addr := range addrs {
			assert.Equal(t, old, pidOf(t, addr))
		}

		t.Run("the failure is reported well inside the ready timeout", func(t *testing.T) {
			assert.Less(t, elapsed, 3*time.Second)
		})
		t.Run("the old process holds no more descriptors after the failure", func(t *testing.T) {
			assert.Equal(t, fdsBefore, fds(t, addrs[0]))
		})

		require.NoError(t, os.Remove(filepath.Join(dir, "fail")))
		assert.NotEqual(t, old, upgrade(t, addrs[0]))
		// A listener left in blocking mode by the failed attempt would hang
		// in Close with an Accept parked in the kernel.
		t.Run("the old process still drains and exits at the next handover", func(t *testing.T) {
			assert.True(t, waitGone(old, 5*time.Second))
		})
	})

	t.Run("a successor that never gets ready is killed after the timeout", func(t *testing.T) {
		addrs, dir := startHelper(t, time.Second)
		old := pidOf(t, addrs[0])
		touch(t, filepath.Join(dir, "hang"))

		start := time.Now()
		r, err := post(addrs[0], "/upgrade")
		require.NoError(t, err)
		assert.Equal(t, 500, r.status)
		assert.Less(t, time.Since(start), 3*time.Second)
		for _, addr := range addrs {
			assert.Equal(t, old, pidOf(t, addr))
		}
		assert.Empty(t, childrenOf(old))
	})

	t.Run("an inherited listener the successor does not claim is closed", func(t *testing.T) {
		moved := "localhost:" + strconv.Itoa(freePort(t))
		addrs, _ := startHelper(t, defaultReadyTimeout, "HELPER_SUCCESSOR_ADDR2="+moved)
		old := pidOf(t, addrs[0])
		pid := upgrade(t, addrs[0])
		require.True(t, waitGone(old, 5*time.Second), "old process %d still alive", old)

		t.Run("the successor serves on the new address", func(t *testing.T) {
			assert.Equal(t, pid, pidOf(t, moved))
		})
		t.Run("a connection to the old address is refused", func(t *testing.T) {
			conn, err := net.DialTimeout("tcp", addrs[1], time.Second)
			if err == nil {
				conn.Close()
			}
			assert.ErrorIs(t, err, syscall.ECONNREFUSED)
		})
	})

	t.Run("a second upgrade during a handover is refused", func(t *testing.T) {
		addrs, dir := startHelper(t, 2*time.Second)
		touch(t, filepath.Join(dir, "hang"))

		bodies := make([]string, 2)
		var wg sync.WaitGroup
		for i := range bodies {
			wg.Go(func() {
				r, err := post(addrs[0], "/upgrade")
				if err != nil {
					bodies[i] = err.Error()
					return
				}
				bodies[i] = r.body
			})
		}
		wg.Wait()

		refused := 0
		for _, b := range bodies {
			if strings.Contains(b, handover.ErrInProgress.Error()) {
				refused++
			}
		}
		assert.Equal(t, 1, refused, "bodies: %q", bodies)
	})
}

func TestListen(t *testing.T) {
	t.Run("binds a new listener without a parent", func(t *testing.T) {
		ln, err := handover.Listen("tcp", "localhost:0")
		require.NoError(t, err)
		defer ln.Close()
		assert.False(t, handover.IsSuccessor())
		assert.NoError(t, handover.Ready())
	})

	t.Run("returns the bind error when the port is taken", func(t *testing.T) {
		taken, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer taken.Close()

		_, err = handover.Listen("tcp", taken.Addr().String())
		assert.ErrorIs(t, err, syscall.EADDRINUSE)
	})

	t.Run("binds an abstract socket without touching the filesystem", func(t *testing.T) {
		t.Chdir(t.TempDir())
		for _, prefix := range []string{"@", "\x00"} {
			t.Run(strconv.Quote(prefix), func(t *testing.T) {
				name := "ho-test-" + strconv.Itoa(os.Getpid()) + "-" + strconv.Itoa(int(prefix[0]))
				// A file of that name must survive: the address is not a path.
				require.NoError(t, os.WriteFile("@"+name, nil, 0o600))
				ln, err := handover.Listen("unix", prefix+name)
				require.NoError(t, err)
				defer ln.Close()
				assert.FileExists(t, "@"+name)
			})
		}
	})

	t.Run("a live socket it may not connect to is left in place", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root connects regardless of the socket mode")
		}
		path := controlPath(t)
		live, err := net.Listen("unix", path)
		require.NoError(t, err)
		defer live.Close()
		require.NoError(t, os.Chmod(path, 0))

		_, err = handover.Listen("unix", path)
		t.Run("the permission error is returned", func(t *testing.T) {
			assert.ErrorIs(t, err, syscall.EACCES)
		})
		t.Run("the socket file is still there", func(t *testing.T) {
			assert.FileExists(t, path)
		})
	})

	t.Run("a live socket with a full accept queue is left in place", func(t *testing.T) {
		path := controlPath(t)
		fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
		require.NoError(t, err)
		defer syscall.Close(fd)
		require.NoError(t, syscall.Bind(fd, &syscall.SockaddrUnix{Name: path}))
		require.NoError(t, syscall.Listen(fd, 0)) // one pending connection fills it
		pending, err := net.Dial("unix", path)
		require.NoError(t, err)
		defer pending.Close()

		_, err = handover.Listen("unix", path)
		t.Run("the address is reported in use", func(t *testing.T) {
			assert.ErrorIs(t, err, syscall.EADDRINUSE)
		})
		t.Run("the socket file is still there", func(t *testing.T) {
			assert.FileExists(t, path)
		})
	})
}

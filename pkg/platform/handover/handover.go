// Package handover passes a process's listening sockets to a successor
// process, so a binary can be replaced without refusing a connection.
//
// The running process calls Upgrade: it starts the new binary with every
// listener returned by Listen, waits until the successor calls Ready, and
// can then drain and exit. The successor's Listen calls return the inherited
// sockets instead of binding new ones.
//
// The state is process-wide: inherited descriptors belong to the process.
package handover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	envFDs     = "MMW_HANDOVER_FDS"
	envReadyFD = "MMW_HANDOVER_READY_FD"
	readyMsg   = "ready\n"
)

var (
	ErrInProgress = errors.New("handover in progress")
	ErrSuccessor  = errors.New("successor did not become ready")
)

type entry struct {
	key string // network@addr, as passed to Listen
	ln  net.Listener
}

var (
	loadOnce sync.Once
	loadErr  error

	mu        sync.Mutex
	inherited map[string]*os.File // not yet claimed by Listen
	readyFile *os.File            // nil once Ready has written, or without a parent
	successor bool
	listeners []entry
	changed   = make(chan struct{}) // closed and replaced at each registration

	upgrading atomic.Bool
)

// Before main can start a subprocess: inherited descriptors arrive without
// close-on-exec, and a child holding the ready pipe would hide our death
// from the parent until its timeout.
func init() { _ = load() } //nolint:gochecknoinits // must run before main; Listen and Ready report loadErr

// load reads the environment set by the parent, once.
func load() error {
	loadOnce.Do(func() {
		inherited = map[string]*os.File{}

		if v := os.Getenv(envReadyFD); v != "" {
			fd, err := strconv.Atoi(v)
			if err != nil {
				loadErr = fmt.Errorf("handover: parse %s=%q: %w", envReadyFD, v, err)
				return
			}
			syscall.CloseOnExec(fd)
			readyFile = os.NewFile(uintptr(fd), "handover-ready")
			successor = true
		}

		if v := os.Getenv(envFDs); v != "" {
			var fds map[string]int
			if err := json.Unmarshal([]byte(v), &fds); err != nil {
				loadErr = fmt.Errorf("handover: parse %s=%q: %w", envFDs, v, err)
				return
			}
			for key, fd := range fds {
				// Unclaimed descriptors must not leak into our own successor.
				syscall.CloseOnExec(fd)
				inherited[key] = os.NewFile(uintptr(fd), key)
			}
		}

		// Our own children must not mistake these for theirs.
		_ = os.Unsetenv(envFDs)
		_ = os.Unsetenv(envReadyFD)
	})
	return loadErr
}

// Listen returns the listener this process inherited for (network, addr),
// or binds a new one. Every listener it returns is passed to the successor.
func Listen(network, addr string) (net.Listener, error) {
	if err := load(); err != nil {
		return nil, err
	}
	key := network + "@" + addr

	mu.Lock()
	defer mu.Unlock()

	var ln net.Listener
	if f, ok := inherited[key]; ok {
		delete(inherited, key)
		var err error
		ln, err = net.FileListener(f)
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("handover: inherited listener %s: %w", key, err)
		}
	} else {
		if strings.HasPrefix(network, "unix") {
			if err := clearStaleSocket(network, addr); err != nil {
				return nil, err
			}
		}
		var err error
		ln, err = net.Listen(network, addr)
		if err != nil {
			return nil, fmt.Errorf("handover: %w", err)
		}
	}

	// The successor serves on the same path: closing ours must not remove it.
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}

	listeners = append(listeners, entry{key: key, ln: ln})
	close(changed)
	changed = make(chan struct{})
	return ln, nil
}

// clearStaleSocket removes a Unix socket file nobody listens on any more,
// and refuses one that still answers.
func clearStaleSocket(network, addr string) error {
	if addr == "" || addr[0] == '@' || addr[0] == 0 {
		return nil // unnamed or abstract: no file to clear
	}
	conn, err := net.Dial(network, addr)
	switch {
	case err == nil:
		conn.Close()
		return fmt.Errorf("handover: listen %s %s: %w", network, addr, syscall.EADDRINUSE)
	case errors.Is(err, syscall.EAGAIN): // alive, its accept queue is full
		return fmt.Errorf("handover: listen %s %s: %w", network, addr, syscall.EADDRINUSE)
	case errors.Is(err, os.ErrNotExist):
		return nil // nothing to clear
	case !errors.Is(err, syscall.ECONNREFUSED):
		// Anything else (EACCES...) does not prove nobody listens: keep the file.
		return fmt.Errorf("handover: probe socket %s: %w", addr, err)
	}
	// ECONNREFUSED: a socket nobody listens on, or a plain file.
	if err := os.Remove(addr); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("handover: remove stale socket %s: %w", addr, err)
	}
	return nil
}

// WaitListeners blocks until at least n listeners have been returned by Listen.
func WaitListeners(ctx context.Context, n int) error {
	for {
		mu.Lock()
		count, ch := len(listeners), changed
		mu.Unlock()
		if count >= n {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return fmt.Errorf("handover: waiting for %d listeners, have %d: %w", n, count, ctx.Err())
		}
	}
}

// IsSuccessor reports whether this process was started by Upgrade.
func IsSuccessor() bool {
	_ = load()
	mu.Lock()
	defer mu.Unlock()
	return successor
}

// Ready tells the parent this process is serving. No-op without a parent.
// It closes every inherited listener no Listen call has claimed (an address
// that changed between versions), so clients are refused there instead of
// waiting in a backlog nobody reads.
func Ready() error {
	if err := load(); err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	for key, f := range inherited {
		f.Close()
		delete(inherited, key)
	}
	if readyFile == nil {
		return nil
	}
	_, err := io.WriteString(readyFile, readyMsg)
	readyFile.Close()
	readyFile = nil
	if err != nil {
		return fmt.Errorf("handover: notify parent: %w", err)
	}
	return nil
}

// Upgrade starts binary with every registered listener, waits until it
// calls Ready, and returns its PID. On failure or timeout the successor is
// killed and reaped and this process is left untouched.
func Upgrade(ctx context.Context, binary string, args []string, readyTimeout time.Duration) (pid int, err error) {
	if !upgrading.CompareAndSwap(false, true) {
		return 0, ErrInProgress
	}
	defer upgrading.Store(false)

	mu.Lock()
	entries := append([]entry(nil), listeners...)
	mu.Unlock()

	// ExtraFiles[i] becomes descriptor 3+i in the successor.
	var files []*os.File
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	// JSON: a key may hold a comma, or the NUL of an abstract Unix address,
	// which the environment cannot carry.
	fds := make(map[string]int, len(entries))
	for _, e := range entries {
		f, err := dupListener(e.ln, e.key)
		if err != nil {
			return 0, fmt.Errorf("handover: duplicate listener %s: %w", e.key, err)
		}
		files = append(files, f)
		fds[e.key] = 2 + len(files)
	}

	fdsJSON, err := json.Marshal(fds)
	if err != nil {
		return 0, fmt.Errorf("handover: encode listeners: %w", err)
	}

	r, w, err := os.Pipe()
	if err != nil {
		return 0, fmt.Errorf("handover: ready pipe: %w", err)
	}
	defer r.Close()
	files = append(files, w)

	cmd := exec.Command(binary, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.ExtraFiles = files
	cmd.Env = append(withoutHandoverEnv(os.Environ()),
		envFDs+"="+string(fdsJSON),
		envReadyFD+"="+strconv.Itoa(2+len(files)),
	)
	err = cmd.Start()
	// The successor holds its own copies now (or never will).
	for _, f := range files {
		f.Close()
	}
	files = nil
	if err != nil {
		return 0, fmt.Errorf("handover: start %s: %w", binary, err)
	}

	ready := make(chan error, 1)
	go func() {
		buf := make([]byte, len(readyMsg))
		_, err := io.ReadFull(r, buf)
		if err == nil && string(buf) != readyMsg {
			err = fmt.Errorf("unexpected message %q", buf)
		}
		ready <- err
	}()

	timer := time.NewTimer(readyTimeout)
	defer timer.Stop()
	select {
	case err = <-ready:
		if err == nil {
			return cmd.Process.Pid, nil
		}
		err = fmt.Errorf("%w: %w", ErrSuccessor, err)
	case <-timer.C:
		err = fmt.Errorf("%w: not ready after %s", ErrSuccessor, readyTimeout)
	case <-ctx.Done():
		err = fmt.Errorf("%w: %w", ErrSuccessor, ctx.Err())
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	return 0, fmt.Errorf("handover: %w", err)
}

// dupListener duplicates ln's descriptor for a child process.
//
// Not ln.File(): exec calls Fd() on that file, which puts the socket into
// blocking mode. The mode belongs to the open file description, shared with
// ln, whose Accept would then park in the kernel and deadlock its Close.
// os.NewFile leaves a descriptor that is already non-blocking alone.
func dupListener(ln net.Listener, name string) (*os.File, error) {
	sc, ok := ln.(syscall.Conn)
	if !ok {
		return nil, errors.New("cannot be passed on")
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return nil, fmt.Errorf("raw conn: %w", err)
	}
	var (
		dup   uintptr
		errno syscall.Errno
	)
	err = rc.Control(func(fd uintptr) {
		dup, _, errno = syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_DUPFD_CLOEXEC, 0)
	})
	if err == nil && errno != 0 {
		err = errno
	}
	if err != nil {
		return nil, fmt.Errorf("dup: %w", err)
	}

	return os.NewFile(dup, name), nil
}

func withoutHandoverEnv(env []string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, envFDs+"=") && !strings.HasPrefix(kv, envReadyFD+"=") {
			out = append(out, kv)
		}
	}
	return out
}

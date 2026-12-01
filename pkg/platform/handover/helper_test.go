//go:build linux

package handover_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/piprim/mmw/pkg/platform/handover"
)

// TestMain re-executes this test binary as the helper server when
// HANDOVER_HELPER=1: every generation of the handover chain is this binary.
func TestMain(m *testing.M) {
	if os.Getenv("HANDOVER_HELPER") == "1" {
		helperMain()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func helperMain() {
	addrs := strings.Split(os.Getenv("HELPER_ADDRS"), ",")
	dir := os.Getenv("HELPER_DIR")
	timeout, err := time.ParseDuration(os.Getenv("HELPER_READY_TIMEOUT"))
	if err != nil {
		fatal(err)
	}

	if handover.IsSuccessor() {
		if exists(filepath.Join(dir, "fail")) {
			os.Exit(1)
		}
		if exists(filepath.Join(dir, "hang")) {
			select {}
		}
		// A new version listening elsewhere: the inherited second listener goes unclaimed.
		if addr := os.Getenv("HELPER_SUCCESSOR_ADDR2"); addr != "" {
			addrs[1] = addr
		}
	}

	handOver := func(ctx context.Context) (int, error) {
		return handover.Upgrade(ctx, os.Args[0], nil, timeout)
	}
	pid := strconv.Itoa(os.Getpid())
	servers := make([]*http.Server, len(addrs))
	listeners := make([]net.Listener, len(addrs))
	done := make(chan struct{})

	// http.Server.Shutdown drops a request read after it started, so a
	// connection accepted but not read yet would fail. Drain in order: stop
	// accepting, let every accepted connection read its request, then Shutdown.
	var serving sync.WaitGroup
	var closing atomic.Bool
	var fresh sync.Map // connections still in http.StateNew
	var freshCount atomic.Int64
	connState := func(c net.Conn, st http.ConnState) {
		if st == http.StateNew {
			fresh.Store(c, struct{}{})
			freshCount.Add(1)
		} else if _, ok := fresh.LoadAndDelete(c); ok {
			freshCount.Add(-1)
		}
	}
	stopAccepting := func() {
		closing.Store(true)
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}
	shutdown := func() {
		stopAccepting()
		serving.Wait()
		for deadline := time.Now().Add(5 * time.Second); freshCount.Load() > 0 && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, s := range servers {
			_ = s.Shutdown(ctx)
		}
		close(done)
	}

	for i, addr := range addrs {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /pid", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, pid)
		})
		mux.HandleFunc("GET /fds", func(w http.ResponseWriter, _ *http.Request) {
			entries, err := os.ReadDir("/proc/self/fd")
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_, _ = io.WriteString(w, strconv.Itoa(len(entries)))
		})
		mux.HandleFunc("POST /slow", func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(500 * time.Millisecond)
			_, _ = io.WriteString(w, pid)
		})
		if i == 0 {
			mux.HandleFunc("POST /upgrade", func(w http.ResponseWriter, r *http.Request) {
				newPID, err := handOver(r.Context())
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				_, _ = io.WriteString(w, strconv.Itoa(newPID))
				// Shutdown waits for this handler: run it once the handler returned.
				go shutdown()
			})
		}

		ln, err := handover.Listen("tcp", addr)
		if err != nil {
			fatal(err)
		}
		listeners[i] = ln
		servers[i] = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, ConnState: connState}
		serving.Go(func() {
			if err := servers[i].Serve(ln); err != nil && !closing.Load() && !errors.Is(err, http.ErrServerClosed) {
				fatal(err)
			}
		})
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := handover.WaitListeners(ctx, len(addrs)); err != nil {
		fatal(err)
	}
	var ctl net.Listener
	if path := os.Getenv("HELPER_CONTROL"); path != "" {
		// An environment variable cannot carry the NUL of an abstract address.
		path = strings.Replace(path, `\0`, "\x00", 1)
		if ctl, err = handover.Listen("unix", path); err != nil {
			fatal(err)
		}
	}
	if err := handover.Ready(); err != nil {
		fatal(err)
	}
	if ctl != nil {
		err := handover.ServeControl(context.Background(), ctl, func(ctx context.Context) error {
			if _, err := handOver(ctx); err != nil {
				return err
			}
			// Stop accepting before "ok" is written: a client that then
			// connects must reach the successor.
			stopAccepting()
			return nil
		})
		if err != nil {
			fatal(err)
		}
		go shutdown()
	}
	<-done
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "helper:", err)
	os.Exit(2)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

var client = &http.Client{
	Transport: &http.Transport{DisableKeepAlives: true},
	Timeout:   15 * time.Second,
}

// startHelper starts the first generation of the helper chain on two free
// ports, with env added to its environment, waits until it serves and kills
// every process of the chain in t.Cleanup.
func startHelper(t *testing.T, readyTimeout time.Duration, env ...string) (addrs [2]string, dir string) {
	t.Helper()
	addrs, dir, _ = launchHelper(t, readyTimeout, os.Stderr, env...)
	deadline := time.Now().Add(10 * time.Second)
	for _, addr := range addrs {
		for {
			if _, err := get(addr, "/pid"); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("helper not serving on %s", addr)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	return addrs, dir
}

// launchHelper starts the first generation of the helper chain without
// waiting for it to serve; exited receives the result of its Wait.
func launchHelper(t *testing.T, readyTimeout time.Duration, stderr io.Writer, env ...string) (addrs [2]string, dir string, exited <-chan error) {
	t.Helper()
	dir = t.TempDir()
	for i := range addrs {
		addrs[i] = "localhost:" + strconv.Itoa(freePort(t))
	}

	b := make([]byte, 8)
	_, _ = rand.Read(b)
	token := "HANDOVER_TOKEN=" + hex.EncodeToString(b)

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(),
		"HANDOVER_HELPER=1",
		"HELPER_ADDRS="+addrs[0]+","+addrs[1],
		"HELPER_DIR="+dir,
		"HELPER_READY_TIMEOUT="+readyTimeout.String(),
		token,
	)
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdout, cmd.Stderr = os.Stdout, stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	waited := make(chan struct{})
	exit := make(chan error, 1)
	go func() { exit <- cmd.Wait(); close(waited) }()

	t.Cleanup(func() {
		// Successors are not children of the test: find the whole chain by
		// the token every generation inherits.
		deadline := time.Now().Add(5 * time.Second)
		for {
			pids := pidsWithEnv(token)
			if len(pids) == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Errorf("helper processes still alive: %v", pids)
				break
			}
			for _, pid := range pids {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
			time.Sleep(20 * time.Millisecond)
		}
		<-waited
	})
	return addrs, dir, exit
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("free port: %v", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// pidsWithEnv returns the live processes whose initial environment holds kv.
func pidsWithEnv(kv string) []int {
	var pids []int
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		env, err := os.ReadFile(filepath.Join("/proc", e.Name(), "environ"))
		if err != nil {
			continue
		}
		for _, v := range strings.Split(string(env), "\x00") {
			if v == kv {
				pids = append(pids, pid)
				break
			}
		}
	}
	return pids
}

// childrenOf returns the processes whose parent is pid.
func childrenOf(pid int) []int {
	var kids []int
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		child, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
		if err != nil {
			continue
		}
		// Fields after the ")" closing comm: state ppid ...
		fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
		if len(fields) > 1 && fields[1] == strconv.Itoa(pid) {
			kids = append(kids, child)
		}
	}
	return kids
}

type response struct {
	status int
	body   string
}

func do(method, addr, path string) (response, error) {
	req, err := http.NewRequest(method, "http://"+addr+path, nil)
	if err != nil {
		return response{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return response{}, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return response{}, err
	}
	return response{status: resp.StatusCode, body: strings.TrimSpace(string(b))}, nil
}

func get(addr, path string) (response, error)  { return do(http.MethodGet, addr, path) }
func post(addr, path string) (response, error) { return do(http.MethodPost, addr, path) }

//go:build !windows

package local

import (
	"bufio"
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestServe_StampsStoreAfterPublishingStatus covers the order the daemon
// starts things in: the status file the spawning process waits 5 seconds
// for appears while the modification-time pass is still reading the store,
// and the store repairs itself once the pass gets through it.
//
// A named pipe among the conversation files holds the pass: opening one
// for reading returns only once this test opens the write end, so the pass
// cannot reach the marker until the test lets it.
func TestServe_StampsStoreAfterPublishingStatus(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "local")
	storage, err := NewStorage(dir)
	require.NoError(t, err)
	activity := time.Now().Add(-90 * 24 * time.Hour).Truncate(time.Second)
	seedConversation(t, storage, "conv-A", activity)
	blocker := filepath.Join(dir, ConversationsDir, "conv-blocker.jsonl")
	require.NoError(t, syscall.Mkfifo(blocker, 0o600))

	logger := testLogger(t)
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- Serve(ctx, dir, 0, logger) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-served)
	})
	t.Cleanup(func() {
		if w, err := os.OpenFile(blocker, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = w.Close()
		}
	})

	require.Eventually(t, func() bool {
		s, err := IsRunning(dir)
		return err == nil && s != nil
	}, 5*time.Second, 20*time.Millisecond, "daemon published its status and serves")

	meta, err := readStoreMeta(dir)
	require.NoError(t, err)
	require.False(t, meta.MtimeStamped, "the daemon serves while the pass is still reading")

	w, err := os.OpenFile(blocker, os.O_WRONLY, 0)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	require.Eventually(t, func() bool {
		meta, err := readStoreMeta(dir)
		return err == nil && meta.MtimeStamped
	}, 5*time.Second, 20*time.Millisecond, "store marked as stamped")

	info, err := os.Stat(filepath.Join(dir, ConversationsDir, "conv-A.jsonl"))
	require.NoError(t, err)
	assert.WithinDuration(t, activity, info.ModTime(), stampTolerance)
}

func TestStop_EndpointDeadButProcessAlive(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cmdline      string
		cmdlineError error
		liveEndpoint bool
		wantStop     bool
		wantAlive    bool
		wantErr      string
		wantStatus   bool
	}{
		{name: "signals daemon-looking process", cmdline: "/usr/local/bin/sigil local serve", wantStop: true},
		{name: "signals agento11y daemon", cmdline: "/usr/local/bin/agento11y local serve", wantStop: true},
		{name: "signals agento11y.exe daemon", cmdline: "/usr/local/bin/agento11y.exe local serve", wantStop: true},
		{name: "signals daemon-looking process with spaces in path", cmdline: "/tmp/Sigil Dev/sigil local serve", wantStop: true},
		{name: "signals go run dev daemon", cmdline: "/Users/x/Library/Caches/go-build/ab/cd-d/main local serve", wantStop: true},
		{name: "does not signal unrelated live pid", cmdline: "sleep 60", wantAlive: true},
		{name: "does not signal main without local serve suffix", cmdline: "/tmp/main serve", wantAlive: true},
		{name: "does not signal non-sigil binary with local serve suffix", cmdline: "/tmp/python local serve", wantAlive: true},
		{name: "does not signal unrelated live pid with healthy endpoint", cmdline: "sleep 60", liveEndpoint: true, wantAlive: true},
		{name: "keeps status when pid identity cannot be checked", cmdlineError: errors.New("ps failed"), wantAlive: true, wantErr: "identify recorded daemon", wantStatus: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.Command(os.Args[0], "-test.run=^TestIdleHelperProcess$")
			cmd.Env = append(os.Environ(), idleHelperEnv+"=1")
			require.NoError(t, cmd.Start())
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			waited := false
			t.Cleanup(func() {
				if waited {
					return
				}
				_ = cmd.Process.Kill()
				_ = <-done
			})

			withProcessCommandLine(t, func(pid int) (string, error) {
				require.Equal(t, cmd.Process.Pid, pid)
				return tc.cmdline, tc.cmdlineError
			})

			endpoint := "http://127.0.0.1:1"
			if tc.liveEndpoint {
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				}))
				t.Cleanup(ts.Close)
				endpoint = ts.URL
			}
			require.NoError(t, SaveStatus(dir, Status{PID: cmd.Process.Pid, Port: 1, Endpoint: endpoint}))
			stopped, err := Stop(dir)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantStop, stopped)
			if tc.wantAlive {
				assert.True(t, pidAlive(cmd.Process.Pid))
			} else {
				select {
				// Stop killed the process, so Wait reports the signal.
				case _ = <-done:
					waited = true
				case <-time.After(time.Second):
					t.Fatal("daemon process still running after Stop returned")
				}
			}
			_, err = os.Stat(filepath.Join(dir, StatusFile))
			if tc.wantStatus {
				assert.NoError(t, err, "status file should remain when daemon identity cannot be checked")
			} else {
				assert.True(t, os.IsNotExist(err), "status file should be removed")
			}
		})
	}
}

func TestUnixDaemonProcessRechecksIdentityBeforeTerminate(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestIdleHelperProcess$")
	cmd.Env = append(os.Environ(), idleHelperEnv+"=1")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	cmdline := "/usr/local/bin/agento11y local serve"
	withProcessCommandLine(t, func(pid int) (string, error) {
		require.Equal(t, cmd.Process.Pid, pid)
		return cmdline, nil
	})
	proc, err := openDaemonProcess(Status{PID: cmd.Process.Pid})
	require.NoError(t, err)
	require.NotNil(t, proc)
	defer proc.close()

	cmdline = "sleep 60"
	require.NoError(t, proc.terminate())
	assert.True(t, pidAlive(cmd.Process.Pid))
}

func trustDaemonHelperProcess(t *testing.T, wantPID int) {
	withProcessCommandLine(t, func(pid int) (string, error) {
		require.Equal(t, wantPID, pid)
		return "/tmp/agento11y -test.run=^TestLocalDaemonHelperProcess$ local serve", nil
	})
}

func withProcessCommandLine(t *testing.T, fn func(int) (string, error)) {
	t.Helper()
	prev := processCommandLineFn
	t.Cleanup(func() { processCommandLineFn = prev })
	processCommandLineFn = fn
}

// TestStop_WaitsPastTheDrain stops a process that takes four seconds to honor
// SIGTERM, the way the daemon does when a slow request is in flight and it
// drains for drainTimeout first. Stop has to outlast that drain: before the
// wait exceeded it, this reported "did not exit within 3s" and exited 1 for a
// daemon that exited a moment later.
func TestStop_WaitsPastTheDrain(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh command unavailable")
	}
	dir := t.TempDir()
	// The shell prints "ready" once the trap is armed; signaling it before
	// that would hit the default action and end the process at once.
	cmd := exec.Command("sh", "-c", `trap 'sleep 4; exit 0' TERM; echo ready; while :; do sleep 0.1; done`)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	ready, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "ready\n", ready)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	waited := false
	t.Cleanup(func() {
		if waited {
			return
		}
		_ = cmd.Process.Kill()
		_ = <-done
	})
	withProcessCommandLine(t, func(pid int) (string, error) {
		require.Equal(t, cmd.Process.Pid, pid)
		return "/usr/local/bin/agento11y local serve", nil
	})
	require.NoError(t, SaveStatus(dir, Status{PID: cmd.Process.Pid, Port: 1, Endpoint: "http://127.0.0.1:1"}))

	stopped, err := Stop(dir)
	require.NoError(t, err, "a daemon still draining after SIGTERM is within the stop wait")
	assert.True(t, stopped)
	select {
	// Stop killed the process, so Wait reports the signal.
	case _ = <-done:
		waited = true
	case <-time.After(time.Second):
		t.Fatal("process still running after Stop returned")
	}
	_, err = os.Stat(filepath.Join(dir, StatusFile))
	assert.True(t, os.IsNotExist(err), "status file should be removed once the daemon exits")
}

// testLogger routes a daemon's diagnostics into the test's output, so a
// failing test reports what the daemon was doing. Call it from the test
// goroutine: it registers the cleanup that stops the writer, and t.Log
// panics once the test and its cleanups are done.
func testLogger(t *testing.T) *log.Logger {
	w := &testLogWriter{t: t}
	t.Cleanup(w.stop)
	return log.New(w, "", 0)
}

type testLogWriter struct {
	t *testing.T

	mu      sync.Mutex
	stopped bool
}

func (w *testLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.stopped {
		w.t.Log(strings.TrimRight(string(p), "\n"))
	}
	return len(p), nil
}

// stop drops later lines. A goroutine the test did not join can still hold
// the logger, and writing from one after the test ends takes the whole run
// down.
func (w *testLogWriter) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
}

// notADaemon makes the identity check read this test binary's command line for
// the test's PID, so Stop sees a live process that is not an agento11y daemon.
func notADaemon(t *testing.T) {
	t.Helper()
	withProcessCommandLine(t, func(pid int) (string, error) {
		require.Equal(t, os.Getpid(), pid)
		return os.Args[0] + " -test.run=" + t.Name(), nil
	})
}

// failOnStopSignal fails the test when this process gets SIGTERM or SIGINT.
// Notify also keeps such a signal from killing the test binary.
func failOnStopSignal(t *testing.T) {
	t.Helper()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	t.Cleanup(func() {
		// Delivery is asynchronous, so give a late signal time to arrive.
		select {
		case sig := <-signals:
			t.Errorf("Stop signalled the host process: %v", sig)
		case <-time.After(100 * time.Millisecond):
		}
		signal.Stop(signals)
	})
}

// TestStop_InProcessHost stops a receiver that this test process hosts, the
// way an app embeds it. Its PID never exits, so Stop must wait for serve.lock
// rather than for the process, and must not signal it.
func TestStop_InProcessHost(t *testing.T) {
	dir := t.TempDir()
	rs := startTestServer(t, dir)
	notADaemon(t)
	failOnStopSignal(t)
	waited := make(chan error, 1)
	go func() { waited <- rs.wait() }()

	stopped, err := Stop(dir)
	require.NoError(t, err)
	assert.True(t, stopped)
	select {
	case err := <-waited:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("the host's wait did not return after Stop")
	}
	assert.False(t, serveLockHeld(dir))
	_, err = os.Stat(filepath.Join(dir, StatusFile))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

// newHostEndpoint answers /healthz with 200 and POST /api/v1/shutdown with
// shutdownCode, and stops nothing.
func newHostEndpoint(t *testing.T, shutdownCode int) (endpoint string, shutdowns *atomic.Int32) {
	t.Helper()
	shutdowns = new(atomic.Int32)
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
		case "/api/v1/shutdown":
			shutdowns.Add(1)
			w.WriteHeader(shutdownCode)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(host.Close)
	return host.URL, shutdowns
}

func TestStop_HostThatKeepsTheServeLock(t *testing.T) {
	dir := t.TempDir()
	lock, err := acquireServeLock(dir)
	require.NoError(t, err)
	t.Cleanup(lock.Release)
	endpoint, shutdowns := newHostEndpoint(t, http.StatusAccepted)
	notADaemon(t)
	failOnStopSignal(t)
	require.NoError(t, SaveStatus(dir, Status{PID: os.Getpid(), Port: 1, Endpoint: endpoint, StartedAt: "2026-12-09T00:00:00Z"}))

	begin := time.Now()
	stopped, err := Stop(dir)
	require.ErrorContains(t, err, "did not release "+ServeLockFile)
	assert.False(t, stopped)
	assert.GreaterOrEqual(t, time.Since(begin), stopTimeout)
	assert.EqualValues(t, 1, shutdowns.Load())
	_, err = os.Stat(filepath.Join(dir, StatusFile))
	assert.NoError(t, err, "a receiver that still serves keeps its status")
}

// TestStop_HostAlreadyDraining covers a host whose endpoint is gone but which
// still holds serve.lock while it finishes background work.
func TestStop_HostAlreadyDraining(t *testing.T) {
	dir := t.TempDir()
	lock, err := acquireServeLock(dir)
	require.NoError(t, err)
	notADaemon(t)
	failOnStopSignal(t)
	require.NoError(t, SaveStatus(dir, Status{PID: os.Getpid(), Port: 1, Endpoint: "http://127.0.0.1:1"}))
	time.AfterFunc(200*time.Millisecond, lock.Release)

	stopped, err := Stop(dir)
	require.NoError(t, err)
	assert.True(t, stopped)
	_, err = os.Stat(filepath.Join(dir, StatusFile))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

// TestStop_HostRefusesShutdown covers a live endpoint that holds serve.lock
// but does not accept the shutdown. Stop treats the record as stale, but the
// status file belongs to the lock holder, so Stop leaves it.
func TestStop_HostRefusesShutdown(t *testing.T) {
	dir := t.TempDir()
	lock, err := acquireServeLock(dir)
	require.NoError(t, err)
	t.Cleanup(lock.Release)
	endpoint, shutdowns := newHostEndpoint(t, http.StatusNotFound)
	notADaemon(t)
	failOnStopSignal(t)
	require.NoError(t, SaveStatus(dir, Status{PID: os.Getpid(), Port: 1, Endpoint: endpoint}))

	stopped, err := Stop(dir)
	require.NoError(t, err)
	assert.False(t, stopped)
	assert.EqualValues(t, 1, shutdowns.Load())
	_, err = os.Stat(filepath.Join(dir, StatusFile))
	assert.NoError(t, err, "Stop removed the status while serve.lock was held")
}

// TestEnsureRunning_KeepsTheServeLockHoldersStatus covers a start that finds a
// record while another receiver holds serve.lock. That receiver writes the
// record, so the start must not delete it.
func TestEnsureRunning_KeepsTheServeLockHoldersStatus(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status func(t *testing.T) Status
	}{
		{name: "the recorded process is gone", status: func(*testing.T) Status {
			return Status{PID: 999999, Port: 1, Endpoint: "http://127.0.0.1:1"}
		}},
		{name: "the recorded endpoint refuses the shutdown", status: func(t *testing.T) Status {
			var probes atomic.Int32
			host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// The two IsRunning checks in ensureRunning must fail, or it
				// returns the record without calling Stop.
				if r.URL.Path == "/healthz" && probes.Add(1) > 2 {
					w.WriteHeader(http.StatusOK)
					return
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			t.Cleanup(host.Close)
			notADaemon(t)
			failOnStopSignal(t)
			return Status{PID: os.Getpid(), Port: 1, Endpoint: host.URL}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			lock, err := acquireServeLock(dir)
			require.NoError(t, err)
			t.Cleanup(lock.Release)
			record := tc.status(t)
			require.NoError(t, SaveStatus(dir, record))

			_, err = ensureRunning(context.Background(), dir, nil, func(context.Context, string, *log.Logger) (*Status, error) {
				return nil, errors.New("another receiver serves")
			})
			require.Error(t, err)

			got, err := LoadStatus(dir)
			require.NoError(t, err)
			require.NotNil(t, got, "the start removed the status while serve.lock was held")
			assert.Equal(t, record, *got)
		})
	}
}

// TestStop_HostShutdownGetsNoReply covers a host whose POST /api/v1/shutdown
// gets no reply: it answers after the client gives up, or drops the
// connection. Either way the host may still be draining, so Stop waits for
// serve.lock and keeps the status until the lock frees.
func TestStop_HostShutdownGetsNoReply(t *testing.T) {
	for name, shutdown := range map[string]http.HandlerFunc{
		"slow reply": func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(700 * time.Millisecond)
			w.WriteHeader(http.StatusAccepted)
		},
		"connection dropped": func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			lock, err := acquireServeLock(dir)
			require.NoError(t, err)
			host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/shutdown" {
					shutdown(w, r)
					return
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(host.Close)
			notADaemon(t)
			failOnStopSignal(t)
			require.NoError(t, SaveStatus(dir, Status{PID: os.Getpid(), Port: 1, Endpoint: host.URL}))
			time.AfterFunc(time.Second, func() {
				_, err := os.Stat(filepath.Join(dir, StatusFile))
				assert.NoError(t, err, "Stop removed the status while serve.lock was held")
				lock.Release()
			})

			stopped, err := Stop(dir)
			require.NoError(t, err)
			assert.True(t, stopped)
			_, err = os.Stat(filepath.Join(dir, StatusFile))
			assert.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

// TestEnsureRunning_ReusesAReceiverItMayNotSignal records a receiver in a
// process this test may not signal, as a sandboxed caller sees one started
// outside its sandbox. kill(pid, 0) fails with EPERM for it, which means the
// process exists, so status reports it and EnsureRunning starts nothing.
func TestEnsureRunning_ReusesAReceiverItMayNotSignal(t *testing.T) {
	pid := unsignalablePID(t)
	assert.True(t, pidAlive(pid))
	assert.False(t, pidSignalable(pid))

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(ts.Close)
	dir := t.TempDir()
	recorded := Status{PID: pid, Port: 1, Endpoint: ts.URL, StartedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	require.NoError(t, SaveStatus(dir, recorded))

	status, err := IsRunning(dir)
	require.NoError(t, err)
	require.NotNil(t, status)
	assert.Equal(t, recorded, *status)

	status, err = ensureRunning(context.Background(), dir, nil, func(context.Context, string, *log.Logger) (*Status, error) {
		t.Fatal("EnsureRunning started a second receiver")
		return nil, nil
	})
	require.NoError(t, err)
	require.NotNil(t, status)
	assert.Equal(t, recorded, *status)
}

// TestEnsureRunning_ReplacesAStaleRecordItMayNotSignal records a dead receiver
// whose PID now belongs to a process this test may not signal. serve.lock is
// free, so no receiver serves the store: EnsureRunning starts one without
// asking ps, which a sandbox or hidepid may block, about the PID.
func TestEnsureRunning_ReplacesAStaleRecordItMayNotSignal(t *testing.T) {
	pid := unsignalablePID(t)
	withProcessCommandLine(t, func(int) (string, error) {
		return "", errors.New("ps blocked")
	})
	dir := t.TempDir()
	require.NoError(t, SaveStatus(dir, Status{PID: pid, Port: 1, Endpoint: "http://127.0.0.1:1"}))

	started := Status{PID: os.Getpid(), Port: 2, Endpoint: "http://127.0.0.1:2"}
	status, err := ensureRunning(context.Background(), dir, nil, func(context.Context, string, *log.Logger) (*Status, error) {
		return &started, nil
	})
	require.NoError(t, err)
	assert.Equal(t, started, *status)
	_, err = os.Stat(filepath.Join(dir, StatusFile))
	assert.ErrorIs(t, err, os.ErrNotExist, "the stale record should be removed")
}

// TestEnsureRunning_LeavesAReceiverItMayNotSignal records a receiver that holds
// serve.lock but misses its health check, in a process this test may not
// signal. Other sessions may still use it, so EnsureRunning reports the miss
// instead of stopping it, and keeps the record.
func TestEnsureRunning_LeavesAReceiverItMayNotSignal(t *testing.T) {
	pid := unsignalablePID(t)
	withProcessCommandLine(t, func(int) (string, error) {
		t.Fatal("EnsureRunning tried to identify the receiver for Stop")
		return "", nil
	})
	dir := t.TempDir()
	lock, err := acquireServeLock(dir)
	require.NoError(t, err)
	t.Cleanup(lock.Release)
	recorded := Status{PID: pid, Port: 1, Endpoint: "http://127.0.0.1:1"}
	require.NoError(t, SaveStatus(dir, recorded))

	_, err = ensureRunning(context.Background(), dir, nil, func(context.Context, string, *log.Logger) (*Status, error) {
		t.Fatal("EnsureRunning started a second receiver")
		return nil, nil
	})
	require.ErrorContains(t, err, "may not signal it")
	status, err := LoadStatus(dir)
	require.NoError(t, err)
	require.NotNil(t, status)
	assert.Equal(t, recorded, *status)
}

// unsignalablePID returns a live PID this test may not signal. PID 1 is init
// or launchd, which belongs to root. Inside a PID namespace, such as a
// container or bubblewrap, it can be the caller's, and the test skips.
func unsignalablePID(t *testing.T) int {
	t.Helper()
	const pid = 1
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.EPERM) {
		t.Skipf("kill(%d, 0) returned %v, not EPERM", pid, err)
	}
	return pid
}

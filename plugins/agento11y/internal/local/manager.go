package local

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/dotenv"
	"github.com/grafana/agento11y/plugins/agento11y/internal/filelock"
)

// Status describes the running local receiver daemon.
type Status struct {
	PID       int    `json:"pid"`
	Port      int    `json:"port"`
	Endpoint  string `json:"endpoint"`
	StartedAt string `json:"started_at"`
	// HealthKey is the secret the receiver answers /healthz challenges with.
	// Records written before it existed have none, and endpointAlive accepts
	// any 200 for those.
	HealthKey string `json:"health_key,omitempty"`
}

// DefaultPort is the first port the daemon tries when no explicit
// port is requested. Picked to avoid clashes with the usual dev-tool
// crowd (3000/5000/8000/8080/9090/4317-4318/11434/…) while staying
// memorable. Bumps upward by 1 on conflict, see listenLocal.
const DefaultPort = 8765

// maxPortBumps caps the linear probe from DefaultPort upwards when
// the preferred port is taken. Beyond this we give up rather than
// scanning the whole ephemeral range — something is wrong if 32
// consecutive ports are all bound.
const maxPortBumps = 32

// listenLocal returns a listener on 127.0.0.1 at the preferred port,
// or at the next free port up to maxPortBumps slots above it. When
// preferred <= 0 the kernel picks any free port (legacy behaviour
// retained so tests/callers can still ask for ephemeral binding).
func listenLocal(preferred int) (net.Listener, error) {
	if preferred <= 0 {
		return net.Listen("tcp", "127.0.0.1:0")
	}
	var lastErr error
	for i := 0; i <= maxPortBumps; i++ {
		p := preferred + i
		if p > 65535 {
			break
		}
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err == nil {
			return l, nil
		}
		lastErr = err
		if !addrInUse(err) {
			// Permission denied, IPv6 misconfig, etc. — don't keep
			// trying other ports, the next bind will fail the same way.
			return nil, err
		}
	}
	return nil, fmt.Errorf("no free port in [%d, %d]: %w", preferred, preferred+maxPortBumps, lastErr)
}

// LoadStatus reads the persisted status file under dir. Returns
// (nil, nil) when no status file exists.
func LoadStatus(dir string) (*Status, error) {
	data, err := readShared(filepath.Join(dir, StatusFile))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var s Status
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("parse status: %w", err)
	}
	return &s, nil
}

// SaveStatus writes the daemon's status file with 0o600 permissions.
//
// The bytes go to a temp file in dir and are renamed into place, so a reader
// never sees a half-written file. Writing in place would truncate first, and
// LoadStatus takes no lock: EnsureRunning probes the status before acquiring
// the daemon lock, and `local status` reads it at any time, so those readers
// would fail on an empty file while a daemon records itself.
func SaveStatus(dir string, s Status) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(dir, StatusFile, data)
}

// RemoveStatus deletes the status file. Missing-file errors are ignored.
func RemoveStatus(dir string) error {
	err := os.Remove(filepath.Join(dir, StatusFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// removeStatusIf deletes the status file only when it still records the
// receiver s describes, so a receiver that finishes, or a Stop that races a
// hook, cannot delete the status of a newer receiver.
func removeStatusIf(dir string, s Status) error {
	current, err := LoadStatus(dir)
	if err != nil || current == nil {
		return err
	}
	if current.PID != s.PID || current.StartedAt != s.StartedAt {
		return nil
	}
	return RemoveStatus(dir)
}

// removeStaleStatus is removeStatusIf for Stop, which does not hold the serve
// lock. A receiver writes its status only while it holds that lock, so Stop
// takes the lock for the check and the delete. A receiver that starts in
// between cannot write its status. While a receiver holds the lock, the
// status file belongs to it, and nothing is removed.
func removeStaleStatus(dir string, s Status) error {
	lock, err := tryServeLock(dir)
	if errors.Is(err, filelock.ErrBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer lock.Release()
	return removeStatusIf(dir, s)
}

// IsRunning probes the recorded daemon. Returns the status when the
// process exists and the HTTP endpoint responds, otherwise nil.
func IsRunning(dir string) (*Status, error) {
	s, err := LoadStatus(dir)
	if err != nil {
		return nil, err
	}
	if s == nil {
		return nil, nil
	}
	if !pidAlive(s.PID) {
		return nil, nil
	}
	if !endpointAlive(*s) {
		return nil, nil
	}
	return s, nil
}

// EnsureRunning returns the current daemon status, starting it if no
// healthy daemon is recorded. Concurrent callers are serialised by an
// exclusive flock on dir/LockFile so a race between two `--local`
// launches (or `agento11y local start`) cannot spawn duplicate daemons.
func EnsureRunning(ctx context.Context, dir string, logger *log.Logger) (*Status, error) {
	return ensureRunning(ctx, dir, logger, startDaemonFn)
}

// ensureRunning is EnsureRunning with the receiver launcher passed in as start.
// It returns ctx's error when ctx ends while it waits for the start lock.
func ensureRunning(ctx context.Context, dir string, logger *log.Logger, start func(ctx context.Context, dir string, logger *log.Logger) (*Status, error)) (*Status, error) {
	if s, err := IsRunning(dir); err != nil {
		return nil, err
	} else if s != nil {
		return s, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir: %w", err)
	}
	lock, err := acquireDaemonLock(ctx, dir)
	if err != nil {
		return nil, err
	}
	defer lock.Release()
	// Re-check inside the lock — a concurrent caller may have just
	// finished spawning a healthy daemon while we were waiting.
	if s, err := IsRunning(dir); err != nil {
		return nil, err
	} else if s != nil {
		return s, nil
	}
	// A record that Stop or removeStaleStatus keeps belongs to the receiver
	// that holds serve.lock.
	if s, err := LoadStatus(dir); err != nil {
		return nil, err
	} else if s != nil && pidAlive(s.PID) {
		// A receiver this process may not signal, such as one outside its
		// sandbox, serves other sessions too. A missed health check here
		// must not shut it down.
		if !pidSignalable(s.PID) && serveLockHeld(dir) {
			return nil, fmt.Errorf("receiver in pid %d does not answer %s/healthz, and this process may not signal it", s.PID, s.Endpoint)
		}
		if _, err := Stop(dir); err != nil {
			return nil, err
		}
	} else if s != nil {
		_ = removeStaleStatus(dir, *s)
	}
	return start(ctx, dir, logger)
}

// startDaemonFn is a test seam — production points at startDaemon,
// tests can swap in an in-process server.
var startDaemonFn = startDaemon

// startDaemon launches `agento11y local serve` as a detached child process.
// The parent waits for the child to write its status file, then returns
// the recorded endpoint. The child detaches through daemonSysProcAttr so it
// survives the parent exiting.
func startDaemon(ctx context.Context, dir string, logger *log.Logger) (*Status, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir: %w", err)
	}
	bin, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve agento11y binary: %w", err)
	}
	// os.Executable() is the test binary when a test reaches this function. A
	// test binary ignores the "local serve" arguments and runs its whole suite
	// again, and that suite starts another daemon, so the processes multiply.
	// Tests must install a stub with SetStartDaemonForTesting.
	if looksLikeTestBinary(bin) {
		return nil, fmt.Errorf("refusing to start the daemon from test binary %s: stub it with local.SetStartDaemonForTesting", filepath.Base(bin))
	}

	logPath := filepath.Join(dir, "server.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open log: %w", err)
	}

	cmd := exec.Command(bin, "local", "serve")
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = daemonSysProcAttr()
	// Inherit env so SIGIL_DEBUG and XDG_* flow through.
	cmd.Env = os.Environ()
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("start daemon: %w", err)
	}
	// Close the log handle in this process; the child has its own copy.
	_ = logFile.Close()

	// Wait up to ~5s for the child to write its status file.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			_ = cmd.Process.Kill()
			return nil, ctx.Err()
		}
		if s, err := IsRunning(dir); err == nil && s != nil {
			if logger != nil {
				logger.Printf("local: daemon started pid=%d port=%d", s.PID, s.Port)
			}
			return s, nil
		}
		// Check the child exited prematurely so we don't block forever.
		if childExited(cmd.Process.Pid) {
			body, _ := os.ReadFile(logPath)
			return nil, fmt.Errorf("daemon exited prematurely: %s", strings.TrimSpace(string(body)))
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	return nil, fmt.Errorf("daemon did not become ready within 5s")
}

// SetStartDaemonForTesting replaces the daemon launcher with fn for the
// remainder of the test binary's life (callers should restore the prior
// value via t.Cleanup).
func SetStartDaemonForTesting(fn func(ctx context.Context, dir string, logger *log.Logger) (*Status, error)) (restore func()) {
	prev := startDaemonFn
	startDaemonFn = fn
	return func() { startDaemonFn = prev }
}

// drainTimeout bounds how long the daemon lets in-flight requests finish
// before it closes the server regardless.
const drainTimeout = 3 * time.Second

// stopTimeout bounds how long Stop waits for the daemon to exit.
const stopTimeout = drainTimeout + 2*time.Second

// Stop asks the recorded daemon to exit after verifying its identity. If the
// recorded PID is not a live agento11y daemon, Stop sends no signal and
// stopHost decides the result: (false, nil) for a stale record, (true, nil)
// once a host releases serve.lock. A dead health
// endpoint does not prevent termination because the daemon may be wedged.
// Identity and timeout errors leave the status file in place.
func Stop(dir string) (bool, error) {
	s, err := LoadStatus(dir)
	if err != nil {
		return false, err
	}
	if s == nil {
		return false, nil
	}
	// A process that refuses the probe may belong to another user or sit
	// outside a sandbox, where ps may not read it either. Without serve.lock
	// held, no receiver serves dir, so its PID was reused and the record is
	// stale.
	if !pidSignalable(s.PID) && !serveLockHeld(dir) {
		_ = removeStaleStatus(dir, *s)
		return false, nil
	}
	proc, err := openDaemonProcess(*s)
	if err != nil {
		return false, fmt.Errorf("identify recorded daemon pid %d: %w", s.PID, err)
	}
	if proc == nil {
		return stopHost(dir, *s)
	}
	defer proc.close()

	shutdownErr := requestShutdown(s.Endpoint)
	if shutdownErr == nil {
		// Give the HTTP server time to drain before falling back to the
		// platform process termination call.
		graceDeadline := time.Now().Add(stopTimeout)
		for time.Now().Before(graceDeadline) {
			if !proc.alive() {
				_ = removeStaleStatus(dir, *s)
				return true, nil
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	if !proc.alive() {
		_ = removeStaleStatus(dir, *s)
		return true, nil
	}
	if err := proc.terminate(); err != nil {
		if shutdownErr != nil {
			return false, fmt.Errorf("request graceful shutdown: %v; terminate process: %w", shutdownErr, err)
		}
		return false, err
	}
	// Poll for the daemon to exit. The deadline covers the platform
	// termination fallback.
	deadline := time.Now().Add(stopTimeout)
	for time.Now().Before(deadline) {
		if !proc.alive() {
			_ = removeStaleStatus(dir, *s)
			return true, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false, fmt.Errorf("daemon (pid %d) did not exit within %s", s.PID, stopTimeout)
}

// stopHost stops a receiver whose recorded PID is not an agento11y daemon,
// such as an app that runs the receiver in its own process. That process does
// not exit when the receiver stops, so Stop sends it no signal and waits for
// serve.lock instead. A free lock means the record is stale.
func stopHost(dir string, s Status) (bool, error) {
	if !pidAlive(s.PID) || !serveLockHeld(dir) {
		_ = removeStaleStatus(dir, s)
		return false, nil
	}
	if endpointAlive(s) {
		var refused *shutdownRefusedError
		if err := requestShutdown(s.Endpoint); errors.As(err, &refused) {
			// A reply other than 202 comes from something that is not a
			// receiver, so the record is stale. While serve.lock is held,
			// the holder replaces the record, so it stays.
			_ = removeStaleStatus(dir, s)
			return false, nil
		}
	}
	// Without a live endpoint, or when the POST got no reply, the host may
	// already be draining, so only the wait is left.
	deadline := time.Now().Add(stopTimeout)
	for serveLockHeld(dir) {
		if !time.Now().Before(deadline) {
			return false, fmt.Errorf("receiver in pid %d did not release %s within %s", s.PID, ServeLockFile, stopTimeout)
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = removeStaleStatus(dir, s)
	return true, nil
}

// shutdownRefusedError reports a reply other than 202 to POST
// /api/v1/shutdown.
type shutdownRefusedError struct {
	url  string
	code int
}

func (e *shutdownRefusedError) Error() string {
	return fmt.Sprintf("POST %s returned HTTP %d", e.url, e.code)
}

func requestShutdown(endpoint string) error {
	if strings.TrimSpace(endpoint) == "" {
		return errors.New("no daemon endpoint")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(endpoint, "/")+"/api/v1/shutdown", strings.NewReader("{}"))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusAccepted {
		return &shutdownRefusedError{url: req.URL.String(), code: resp.StatusCode}
	}
	return nil
}

// Serve runs the local receiver synchronously. Listens on 127.0.0.1
// at port (or the next free slot above it if it's taken). port == 0
// asks the kernel for any free port — used by tests; in production the
// CLI passes DefaultPort so the daemon URL stays predictable across
// restarts. Writes the status file and blocks until ctx is done or a
// SIGTERM is received.
func Serve(ctx context.Context, dir string, port int, logger *log.Logger) error {
	rs, err := startServer(ctx, dir, port, logger, serveOptions{})
	if err != nil {
		return err
	}
	return rs.wait()
}

// serveOptions holds the settings that differ by host. The zero value is what
// `agento11y local serve` uses.
type serveOptions struct {
	// configPath is the config.env the server reads. Empty means
	// dotenv.FilePath().
	configPath string
	// env replaces the process environment for the server's environment
	// settings when non-nil. It is a resolved environment, as dotenv.Resolve
	// returns it.
	env     map[string]string
	migrate func(context.Context, *Storage, *eventHub)
}

type runningServer struct {
	dir     string
	status  Status
	srv     *Server
	httpSrv *http.Server
	lock    *filelock.Lock

	// ctx is done once shutdown starts: the caller's ctx ended, or a client
	// sent POST /api/v1/shutdown.
	ctx      context.Context
	stop     context.CancelFunc
	serveErr chan error

	// cancelRequests ends every request context. Teardown calls it once the
	// HTTP drain is over, so a hook evaluation in the drain still finishes
	// and a long viewer read stops at its next file.
	cancelRequests context.CancelFunc

	// requests tracks running handlers. The handlers that store generations
	// call persistGenerations, which takes no context, so a handler can
	// outlive the HTTP drain. Once closing is
	// set, a late request is refused rather than added to a WaitGroup that
	// teardown already waits on.
	requestsMu sync.Mutex
	closing    bool
	requests   sync.WaitGroup

	waitOnce sync.Once
	waitErr  error
}

// startServer starts a receiver on dir and returns once it serves and its
// status file exists. It fails when another receiver holds dir's serve lock.
func startServer(ctx context.Context, dir string, port int, logger *log.Logger, opts serveOptions) (*runningServer, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lock, err := acquireServeLock(dir)
	if err != nil {
		return nil, err
	}
	storage, err := OpenStorage(dir, logger)
	if err != nil {
		lock.Release()
		return nil, err
	}
	listener, err := listenLocal(port)
	if err != nil {
		_ = storage.Close()
		lock.Release()
		return nil, fmt.Errorf("listen: %w", err)
	}
	actualPort := listener.Addr().(*net.TCPAddr).Port
	configPath := opts.configPath
	if configPath == "" {
		configPath = dotenv.FilePath()
	}
	serveCtx, stopServe := context.WithCancel(ctx)
	srv := NewServer(storage, logger, configPath)
	if opts.env != nil {
		srv.useEnv(opts.env)
	}
	srv.SetShutdown(stopServe)
	requestsCtx, cancelRequests := context.WithCancel(context.Background())
	rs := &runningServer{
		dir:            dir,
		srv:            srv,
		lock:           lock,
		ctx:            serveCtx,
		stop:           stopServe,
		cancelRequests: cancelRequests,
		status: Status{
			PID:       os.Getpid(),
			Port:      actualPort,
			Endpoint:  fmt.Sprintf("http://127.0.0.1:%d", actualPort),
			StartedAt: time.Now().UTC().Format(time.RFC3339Nano),
			HealthKey: newHealthKey(),
		},
		serveErr: make(chan error, 1),
	}
	rs.httpSrv = &http.Server{
		Handler:           rs,
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return requestsCtx },
	}

	// A history import exports through this same address, so the server has to
	// know it. The port is only settled once the listener exists.
	srv.SetLocalEndpoint(rs.status.Endpoint)
	srv.healthKey = rs.status.HealthKey
	// The summary cache starts empty, so without this the viewer decodes the
	// whole store one request at a time after a restart.
	srv.WarmSummariesOnFirstRead()
	if err := SaveStatus(dir, rs.status); err != nil {
		stopServe()
		cancelRequests()
		srv.Close()
		_ = listener.Close()
		_ = storage.Close()
		lock.Release()
		return nil, fmt.Errorf("save status: %w", err)
	}

	if logger != nil {
		logger.Printf("local: serving on %s (dir=%s)", rs.status.Endpoint, dir)
	}

	// The launcher waits only five seconds for the status file. Copying an
	// existing store can take much longer.
	if opts.migrate == nil {
		opts.migrate = migrateStoreOnStartup
	}
	srv.background.Go(srv.scheduleMemoryCleanup)
	srv.background.Go(func() {
		storage.PruneGuardLog(time.Now().UTC(), guardLogRetention)
		opts.migrate(srv.ctx, storage, srv.hub)
		if err := newStoreMigrator(storage).backfillReplay(srv.ctx); err != nil && !errors.Is(err, context.Canceled) {
			storage.logf("local: Guard Replay backfill incomplete, will retry on next start: %v", err)
		}
	})

	go func() {
		err := rs.httpSrv.Serve(listener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			rs.serveErr <- err
			return
		}
		rs.serveErr <- nil
	}()
	return rs, nil
}

// ServeHTTP passes a request to the server until teardown has drained the HTTP
// server, and answers 503 after that.
func (rs *runningServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rs.requestsMu.Lock()
	if rs.closing {
		rs.requestsMu.Unlock()
		http.Error(w, "the receiver is shutting down", http.StatusServiceUnavailable)
		return
	}
	rs.requests.Add(1)
	rs.requestsMu.Unlock()
	defer rs.requests.Done()
	rs.srv.ServeHTTP(w, r)
}

// wait blocks until the receiver stops, then tears it down. When it returns,
// no goroutine the receiver started is running, the status file it wrote is
// gone and the serve lock is free. Later calls return the first result.
func (rs *runningServer) wait() error {
	rs.waitOnce.Do(func() {
		select {
		case <-rs.ctx.Done():
		case rs.waitErr = <-rs.serveErr:
		}
		rs.teardown()
	})
	return rs.waitErr
}

func (rs *runningServer) teardown() {
	// Cancelling both contexts stops the migration pass, the summary warm,
	// history imports and forward deliveries. Close also closes the event
	// hub, so open SSE streams return instead of holding the drain open.
	rs.stop()
	rs.srv.Close()
	// A history import exports into this server, so its last batch needs the
	// HTTP server. Wait for the import before the drain closes the listener.
	rs.srv.waitImports()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	if err := rs.httpSrv.Shutdown(shutdownCtx); err != nil {
		_ = rs.httpSrv.Close()
	}
	cancel()
	rs.cancelRequests()
	rs.requestsMu.Lock()
	rs.closing = true
	rs.requestsMu.Unlock()
	rs.requests.Wait()
	rs.srv.forward.wait()
	rs.srv.waitBackground()
	if err := rs.srv.storage.Close(); err != nil {
		rs.srv.storage.logf("local: close SQLite store: %v", err)
	}
	_ = removeStatusIf(rs.dir, rs.status)
	rs.lock.Release()
}

// looksLikeTestBinary reports whether path is a Go test binary. `go test` names
// them "<pkg>.test", and "<pkg>.test.exe" on Windows.
func looksLikeTestBinary(path string) bool {
	return strings.HasSuffix(strings.TrimSuffix(filepath.Base(path), ".exe"), ".test")
}

// imageIsDaemon reports whether an executable path names an agento11y
// binary. Release builds and `go build` name the binary "agento11y" (or the
// legacy "sigil"); `go run` compiles it to "main" in the build cache. Accept
// all three, otherwise a daemon started under the other name or from a dev
// build fails this check, Stop deletes the status file, and the daemon is
// orphaned on its port.
//
// Windows paths are case-insensitive and end in ".exe", so the comparison
// lowercases the name and removes that extension on every platform.
func imageIsDaemon(exe string) bool {
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(exe)), ".exe")
	return strings.HasPrefix(base, "agento11y") || strings.HasPrefix(base, "sigil") || base == "main"
}

// ForwardPosture is what a running daemon would send to its recipients right now, for
// callers outside the viewer. The launcher prints a privacy claim before
// handing the terminal to the agent, and only the daemon knows the resolved
// answer: it reads config.env ahead of its own environment, so the launcher's
// process environment can disagree with it.
type ForwardPosture struct {
	// Enabled reports whether forwarding is configured, not whether delivery succeeded.
	Enabled     bool
	Generations bool
	OTLP        bool
	// DestinationCount includes the primary telemetry recipient, when configured.
	// Older daemons without a destination list count as one when enabled.
	DestinationCount int
	Destinations     []ForwardDestinationPosture
	Legs             map[string]ForwardDeliveryLeg
	Failures         []ForwardDeliveryFailure
	HookFailOpens    int
	ForwardingPath   string
	ForwardingError  string
	// Mode is the content level of the forwarded copy (forwardMode*).
	Mode string
	// Hooks reports whether guard evaluation is relayed to Cloud, which sends
	// the content being evaluated regardless of Mode. See handleHookEvaluate.
	Hooks bool
	// LocalRules counts the rules in guards.toml that can act locally. It
	// is independent of Hooks: rules can enforce here with nothing forwarded at
	// all. It says nothing about GUARDS_ENABLED, which the launcher resolves from
	// its own environment because that is what the agent child inherits.
	LocalRules int
}

// ForwardDestinationPosture contains the daemon's best-effort delivery snapshot.
// Hooks and the top-level legs still refer only to the primary destination.
type ForwardDestinationPosture = forwardDestinationStatus
type ForwardDeliveryLeg = forwardLeg
type ForwardDeliveryFailure = forwardFailure

// FetchForwardPosture asks a running daemon what it would forward. A non-nil
// error means the daemon could not be reached or did not answer in time, in
// which case the caller must not claim any particular posture, and should say
// why: the hedged wording it falls back to is otherwise indistinguishable from
// a daemon that reported "nothing is forwarded".
func FetchForwardPosture(ctx context.Context, endpoint string) (ForwardPosture, error) {
	if strings.TrimSpace(endpoint) == "" {
		return ForwardPosture{}, errors.New("no daemon endpoint")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(endpoint, "/")+"/api/v1/config", nil)
	if err != nil {
		return ForwardPosture{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ForwardPosture{}, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return ForwardPosture{}, fmt.Errorf("GET %s returned HTTP %d", req.URL, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return ForwardPosture{}, errors.New("could not read daemon forwarding status: the read failed or the response exceeded 1 MiB")
	}
	return DecodeForwardPosture(data)
}

// DecodeForwardPosture rejects incomplete status instead of inferring a privacy claim from zero values.
func DecodeForwardPosture(data []byte) (ForwardPosture, error) {
	invalid := errors.New("invalid daemon forwarding status; check daemon availability with `agento11y local status`. Use `agento11y --version` for the installed binary's version, which may differ from the running daemon")
	var body struct {
		ForwardStatus json.RawMessage   `json:"forwardStatus"`
		LocalGuards   localGuardsStatus `json:"localGuards"`
	}
	if json.Unmarshal(data, &body) != nil {
		return ForwardPosture{}, invalid
	}
	fields, err := forwardPostureObject(body.ForwardStatus, "enabled", "mode", "generations", "otlp", "hooks")
	if err != nil {
		return ForwardPosture{}, invalid
	}
	var status forwardStatus
	if json.Unmarshal(body.ForwardStatus, &status) != nil {
		return ForwardPosture{}, invalid
	}
	switch status.Mode {
	case forwardModeOff:
		if status.Enabled || status.Generations || status.OTLP || status.Hooks {
			return ForwardPosture{}, invalid
		}
	case forwardModeMetadataOnly, forwardModeFull:
		if !status.Enabled {
			return ForwardPosture{}, invalid
		}
	default:
		return ForwardPosture{}, invalid
	}
	if raw, ok := fields["destinations"]; ok {
		var destinations []json.RawMessage
		if json.Unmarshal(raw, &destinations) != nil || destinations == nil {
			return ForwardPosture{}, invalid
		}
		seen := map[string]bool{}
		for i, raw := range destinations {
			if _, err := forwardPostureObject(raw, "name", "endpoint", "otlpEndpoint", "httpGenerations", "otlp", "revision"); err != nil {
				return ForwardPosture{}, invalid
			}
			destination := status.Destinations[i]
			if strings.TrimSpace(destination.Name) == "" || hasForwardControl(destination.Name) || seen[destination.Name] {
				return ForwardPosture{}, invalid
			}
			seen[destination.Name] = true
			if !validForwardDeliveryShape(raw, true) {
				return ForwardPosture{}, invalid
			}
		}
	}
	if !validForwardDeliveryShape(body.ForwardStatus, false) {
		return ForwardPosture{}, invalid
	}
	count := len(status.Destinations)
	if _, ok := fields["destinations"]; !ok && status.Enabled {
		count = 1
	}
	return ForwardPosture{
		Enabled: status.Enabled, Mode: status.Mode, Generations: status.Generations,
		OTLP: status.OTLP, Hooks: status.Hooks, LocalRules: body.LocalGuards.Rules,
		DestinationCount: count, Destinations: status.Destinations,
		Legs: status.Legs, Failures: status.Failures, HookFailOpens: status.HookFailOpens,
		ForwardingPath: status.ForwardingPath, ForwardingError: status.ForwardingError,
	}, nil
}

func forwardPostureObject(data []byte, required ...string) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return nil, errors.New("expected an object")
	}
	for _, value := range fields {
		if strings.TrimSpace(string(value)) == "null" {
			return nil, errors.New("unexpected null field")
		}
	}
	for _, key := range required {
		if _, ok := fields[key]; !ok {
			return nil, errors.New("missing required field")
		}
	}
	return fields, nil
}

func validForwardDeliveryShape(data []byte, destination bool) bool {
	fields, err := forwardPostureObject(data)
	if err != nil {
		return false
	}
	if raw, ok := fields["legs"]; ok {
		legs, err := forwardPostureObject(raw)
		if err != nil {
			return false
		}
		for _, raw := range legs {
			leg, err := forwardPostureObject(raw)
			if err != nil {
				return false
			}
			// Older daemons report primary timestamps without counters.
			// Require all four counters for per-destination legs, and for any leg with a counter.
			counters := []string{"attempted", "succeeded", "failed", "dropped"}
			requireCounters := destination
			for _, key := range counters {
				if _, ok := leg[key]; ok {
					requireCounters = true
				}
			}
			if requireCounters {
				if _, err := forwardPostureObject(raw, counters...); err != nil {
					return false
				}
			}
		}
	}
	if raw, ok := fields["failures"]; ok {
		var failures []json.RawMessage
		if json.Unmarshal(raw, &failures) != nil || failures == nil {
			return false
		}
		for _, raw := range failures {
			if _, err := forwardPostureObject(raw, "at", "label", "detail"); err != nil {
				return false
			}
		}
	}
	return true
}

// endpointAlive returns true when GET <endpoint>/healthz responds within
// 500ms. /healthz is the JSON liveness probe; / now serves the viewer
// HTML and would be wasteful (and ambiguous) to fetch on every check.
// When s has a health key, the reply must also carry the HMAC of a fresh
// challenge under it. Once the receiver exits, another process can take its
// port, and without the key any 200 from that process would pass.
func endpointAlive(s Status) bool {
	if s.Endpoint == "" {
		return false
	}
	target := strings.TrimRight(s.Endpoint, "/") + "/healthz"
	challenge := ""
	if s.HealthKey != "" {
		challenge = rand.Text()
		target += "?" + url.Values{healthChallengeParam: {challenge}}.Encode()
	}
	client := &http.Client{Timeout: 500 * time.Millisecond}
	resp, err := client.Get(target)
	if err != nil {
		return false
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	if s.HealthKey == "" {
		return true
	}
	var health struct {
		Proof string `json:"proof"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&health); err != nil {
		return false
	}
	return hmac.Equal([]byte(health.Proof), []byte(healthProof(s.HealthKey, challenge)))
}

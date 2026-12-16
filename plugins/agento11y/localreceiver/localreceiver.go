// Package localreceiver lets a program host the agento11y local receiver in
// its own process.
//
// The local receiver stores the generations that coding agents send in local
// mode and serves the viewer. It is the same receiver that `agento11y local
// serve` runs as a background daemon, and it uses the same state directory,
// status file and locks. So agento11y's hooks send to a receiver that a
// program hosts, `agento11y local status` reports that program's PID, and
// `agento11y local stop` asks that program to stop the receiver.
//
// The package never changes the process environment. Where it reads a setting
// from config.env, the process environment wins over the file, as for the
// hooks. One difference remains: a history import that the viewer starts reads
// AGENTO11Y_USER_ID, AGENTO11Y_TAGS, AGENTO11Y_AGENT_NAME and the other SDK
// client settings from the process environment only. `agento11y local serve`
// also takes them from config.env.
package localreceiver

import (
	"context"
	"io"
	"log"
	"os"

	"github.com/grafana/agento11y/plugins/agento11y/internal/dotenv"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
)

// DefaultPort is the port the receiver listens on unless it is taken. When it
// is taken, the receiver takes the next free port above it.
const DefaultPort = local.DefaultPort

// Status is what a running receiver records in its state directory.
type Status = local.Status

// Options configures Ensure.
type Options struct {
	// StateDir is the receiver's state directory. Empty means the directory
	// that Paths returns.
	StateDir string
	// ConfigPath is the config.env file the receiver reads. Empty means the
	// file that Paths returns.
	ConfigPath string
	// Port is the port a new receiver listens on. Use DefaultPort, so that
	// agents find the receiver at the same address after a restart. 0 asks
	// for any free port.
	Port int
	// Logger receives the receiver's log lines. Nil discards them.
	Logger *log.Logger
}

// Paths returns the state directory and the config.env path that agento11y
// uses for the current user.
func Paths() (stateDir, configPath string) {
	return local.StateDir(), dotenv.FilePath()
}

// LocalMode reports whether local mode is on, so that agento11y's hooks send
// to the local receiver. Local mode is on unless AGENTO11Y_LOCAL (or the
// legacy SIGIL_LOCAL) turns it off. It makes the same decision as the hooks:
// the process environment wins over the config.env file at configPath, and
// the value is parsed as the hooks parse it. An empty configPath means the
// file that Paths returns, as in Options.
func LocalMode(configPath string) bool {
	if configPath == "" {
		configPath = dotenv.FilePath()
	}
	env := dotenv.Resolve(os.Environ(), dotenv.LoadDotenv(configPath, nil))
	return envconfig.LocalMode(func(suffix string) (string, string, bool) {
		return envconfig.LookupMap(env, suffix)
	})
}

// Running returns the status of the receiver recorded in stateDir when its
// process is alive and its endpoint answers, and nil otherwise.
func Running(stateDir string) (*Status, error) {
	return local.IsRunning(stateDir)
}

// Ensure returns the endpoint of a healthy receiver for o.StateDir. When none
// is recorded, it starts a receiver in this process and returns it as r.
// When another process, or an earlier Ensure, already hosts the receiver, r
// is nil.
//
// ctx bounds only the start, including the wait for another process that is
// starting a receiver at the same time. A receiver that Ensure starts keeps
// running after ctx ends, until r.Close or a client's shutdown request.
//
// The receiver reads the allowed hosts, AGENTO11Y_LOCAL_WEB_DIR and the
// history import's settings once, when it starts. While it runs, it reads the
// forwarding and viewer settings in config.env and the guard rules in
// guards.toml again, as `agento11y local serve` does. Ensure does not change the process
// environment.
func Ensure(ctx context.Context, o Options) (endpoint string, r *Receiver, err error) {
	stateDir, configPath := o.StateDir, o.ConfigPath
	if stateDir == "" || configPath == "" {
		defaultState, defaultConfig := Paths()
		if stateDir == "" {
			stateDir = defaultState
		}
		if configPath == "" {
			configPath = defaultConfig
		}
	}
	logger := o.Logger
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	status, hosted, err := local.EnsureHosted(ctx, stateDir, local.HostOptions{
		Port:       o.Port,
		ConfigPath: configPath,
		Logger:     logger,
	})
	if err != nil {
		return "", nil, err
	}
	if hosted == nil {
		return status.Endpoint, nil, nil
	}
	return status.Endpoint, &Receiver{hosted: hosted}, nil
}

// Receiver is a receiver that runs in this process.
type Receiver struct {
	hosted *local.Hosted
}

// Endpoint returns the receiver's base URL, such as http://127.0.0.1:8765.
func (r *Receiver) Endpoint() string { return r.hosted.Status().Endpoint }

// Stopping returns a channel that is closed once the receiver starts to shut
// down: after Close, or after a client sends POST /api/v1/shutdown, as
// `agento11y local stop` does. A program that wants a receiver again can call
// Close and then Ensure.
func (r *Receiver) Stopping() <-chan struct{} { return r.hosted.Stopping() }

// Close starts the shutdown if it has not started, and waits until the
// receiver has stopped or ctx ends. When Close returns nil, the receiver has
// finished its work and removed its status file, and another Ensure can start
// a new receiver.
func (r *Receiver) Close(ctx context.Context) error { return r.hosted.Close(ctx) }

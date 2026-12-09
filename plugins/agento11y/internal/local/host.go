package local

import (
	"context"
	"log"
	"os"

	"github.com/grafana/agento11y/plugins/agento11y/internal/dotenv"
)

// HostOptions configures a receiver that runs in the calling process.
type HostOptions struct {
	// Port is the port to listen on, or the next free one above it. 0 asks
	// for any free port.
	Port int
	// ConfigPath is the config.env the receiver reads. Empty means
	// dotenv.FilePath().
	ConfigPath string
	Logger     *log.Logger
}

// Hosted is a receiver that runs in the calling process.
type Hosted struct {
	rs   *runningServer
	done chan struct{}
	err  error
}

// EnsureHosted returns the status of the healthy receiver recorded in dir. When
// there is none, it starts one in the calling process and returns it as
// Hosted too. ctx bounds only the start; the receiver runs until Close or a
// shutdown request.
//
// At start, the receiver merges config.env under the process environment, as
// dotenv.Resolve does, and reads the allowed hosts, LOCAL_WEB_DIR and the
// history import's settings from the result. It does not change the process
// environment.
func EnsureHosted(ctx context.Context, dir string, opts HostOptions) (*Status, *Hosted, error) {
	var hosted *Hosted
	status, err := ensureRunning(ctx, dir, opts.Logger, func(ctx context.Context, dir string, logger *log.Logger) (*Status, error) {
		configPath := opts.ConfigPath
		if configPath == "" {
			configPath = dotenv.FilePath()
		}
		env := dotenv.Resolve(os.Environ(), dotenv.LoadDotenv(configPath, logger))
		// startServer derives the serve context from its ctx, which here
		// belongs to the caller and may end as soon as the start is over.
		rs, err := startServer(context.WithoutCancel(ctx), dir, opts.Port, logger, serveOptions{configPath: configPath, env: env})
		if err != nil {
			return nil, err
		}
		hosted = &Hosted{rs: rs, done: make(chan struct{})}
		go func() {
			hosted.err = rs.wait()
			close(hosted.done)
		}()
		s := rs.status
		return &s, nil
	})
	if err != nil {
		return nil, nil, err
	}
	return status, hosted, nil
}

// Status is the status the receiver recorded.
func (h *Hosted) Status() Status { return h.rs.status }

// Stopping is closed once shutdown starts.
func (h *Hosted) Stopping() <-chan struct{} { return h.rs.ctx.Done() }

// Close starts shutdown if it has not started, then waits until the teardown
// is over or ctx ends. After a nil return the receiver's goroutines have
// stopped, its status file is gone and its serve lock is free.
func (h *Hosted) Close(ctx context.Context) error {
	h.rs.stop()
	// Checked first, so that an expired ctx does not hide a finished teardown.
	select {
	case <-h.done:
		return h.err
	default:
	}
	select {
	case <-h.done:
		return h.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

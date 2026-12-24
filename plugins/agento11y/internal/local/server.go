package local

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/go/proto/agento11y/wire"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/guard"
	"github.com/grafana/agento11y/plugins/agento11y/internal/dotenv"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/grafana/agento11y/plugins/agento11y/internal/localhealth"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

// Maximum body sizes accepted by the receiver. These guard against
// runaway agents filling the local disk; they are generous enough for
// realistic LLM transcripts.
const (
	maxGenerationBodyBytes  = 64 * 1024 * 1024 // 64 MiB
	maxOTLPBodyBytes        = 16 * 1024 * 1024 // 16 MiB (metrics)
	maxOTLPTraceBodyBytes   = 64 * 1024 * 1024 // 64 MiB (compressed and expanded)
	maxHookBodyBytes        = 4 * 1024 * 1024  // 4 MiB
	maxBranchMergeBodyBytes = 256 * 1024
	maxBranchMergeRows      = 500

	otlpTracesPath   = "/otlp/v1/traces"
	otlpMetricsPath  = "/otlp/v1/metrics"
	noncePlaceholder = "{{AGENTO11Y_CSP_NONCE}}"
	themePlaceholder = "{{AGENTO11Y_THEME}}"
)

// Server is the in-process HTTP handler that records generations from
// local agent sessions and serves the local viewer API.
type Server struct {
	storage    *Storage
	logger     *log.Logger
	now        func() time.Time
	configPath string
	configMu   sync.Mutex
	memory     memoryStore
	guards     guardeval.Config
	// guardsMu protects the compiled-engine cache. The cache is keyed by the
	// SHA-256 of the file bytes so a rewrite is picked up on the next request
	// without recompiling an unchanged ruleset on every hook.
	guardsMu     sync.Mutex
	guardsDigest [sha256.Size]byte
	guardsEngine *guardeval.Engine
	allowedHosts []string
	// labsEnv is the experimental opt-in from the starting environment when it
	// did not come from config.env. See startupLabs.
	labsEnv string
	// lookupEnv and getenv read the settings that come from the environment:
	// the allowed hosts, LOCAL_WEB_DIR, the Labs opt-in and the history
	// import's transport. They read the process environment unless useEnv
	// replaces them.
	lookupEnv envconfig.Lookup
	getenv    func(string) string
	mux       *http.ServeMux
	forward   *forwardLoader
	hub       *eventHub
	replays   replayRuns
	shutdown  func()
	// healthKey answers /healthz challenges. startServer sets it before the
	// listener serves and never changes it, so reads take no lock. Empty
	// leaves challenges unanswered.
	healthKey string
	// eventPingInterval overrides defaultEventPingInterval for tests; zero
	// uses the default.
	eventPingInterval time.Duration

	// ctx is the parent of the server's background work: the startup
	// migration pass, the summary warm, history imports and forward
	// dispatch. Close cancels it.
	ctx    context.Context
	cancel context.CancelFunc
	// background tracks the migration pass and the warm, so a teardown can
	// wait for them.
	background sync.WaitGroup

	// warmStore fills the summary cache of the active read source in the
	// background and reports whether that source was SQLite. Serve sets it;
	// a nil hook means no warming. A viewer read starts it unless a warm is
	// running or the last successful warm used the current read source, so
	// the migration's switch to SQLite warms once more.
	warmStore func() (sqlReads bool, err error)
	warmMu    sync.Mutex
	warming   bool
	warmed    warmSource

	// importMu guards the history-import fields below. One import runs at a
	// time: two would write the same ledger and race on it.
	importMu sync.Mutex
	// localEndpoint is this daemon's own address, which an import exports to.
	// Serve sets it once the listener has a port.
	localEndpoint string
	// activeImport is the run ID of the import in flight, empty when none is.
	activeImport string
	// importRuns holds the most recent runs, newest last. It is in-memory
	// only: the ledger is the durable record of what was imported, so a run
	// list that does not survive a restart costs nothing.
	importRuns []*importRun
	// runImportFn runs one import. Tests replace it to hold a run open.
	runImportFn importRunner
	// imports tracks running imports. An import exports into this server, so
	// teardown waits for it before the HTTP server stops. Once importsClosed
	// is set, a new import is refused rather than added to a WaitGroup that
	// teardown already waits on.
	imports       sync.WaitGroup
	importsClosed bool
}

// NewServer builds a Server backed by the given storage. logger may be
// nil — the server logs only diagnostic information. configPath is the
// dotenv file the Settings API reads and writes, and the same file the
// Cloud forwarder resolves its configuration from; an empty path disables
// persistence (reads return defaults, writes fail) but keeps the rest of
// the server usable for tests.
//
// guards.toml is resolved in configPath's directory. An empty configPath
// disables local rules.
func NewServer(storage *Storage, logger *log.Logger, configPath string) *Server {
	return newServer(storage, logger, configPath, guardeval.FilePath(configPath))
}

// newServer is the test seam: it takes the guards ruleset path explicitly so a
// test can point it at a temp file without also relocating config.env.
func newServer(storage *Storage, logger *log.Logger, configPath, guardsPath string) *Server {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	if storage != nil {
		storage.SetLogger(logger)
	}
	guardConfig := guardeval.Config{RulesPath: guardsPath, Logger: logger}
	s := &Server{
		storage:    storage,
		logger:     logger,
		configPath: configPath,
		guards:     guardConfig,
		lookupEnv:  envconfig.LookupEnv,
		getenv:     os.Getenv,
		now:        func() time.Time { return time.Now().UTC() },
		forward:    newForwardLoader(configPath, logger),
		hub:        newEventHub(),
	}
	s.allowedHosts = allowedHostsFromEnv(s.lookupEnv)
	s.labsEnv = s.startupLabs()
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.forward.ctx = s.ctx
	s.runImportFn = s.runImport
	s.mux = s.routes()
	if storage != nil {
		s.pruneMemory()
	}
	return s
}

// useEnv makes the server read its environment settings from env, a resolved
// environment as dotenv.Resolve returns it, instead of the process
// environment. Call it before the server handles a request.
func (s *Server) useEnv(env map[string]string) {
	s.lookupEnv = func(suffix string) (string, string, bool) { return envconfig.LookupMap(env, suffix) }
	s.getenv = func(key string) string { return env[key] }
	s.allowedHosts = allowedHostsFromEnv(s.lookupEnv)
	s.labsEnv = s.startupLabs()
}

// Close releases server resources. It cancels the server's background work
// and closes the event hub, so open SSE connections return promptly instead
// of holding the HTTP shutdown deadline. Safe to call more than once.
func (s *Server) Close() {
	s.cancel()
	s.replays.clear()
	s.hub.closeAll()
}

// waitBackground waits for the migration pass and the summary warm. Call it after
// Close, once no handler is running, because a handler starts the warm.
func (s *Server) waitBackground() {
	s.background.Wait()
}

// waitImports refuses new history imports and waits for the running ones. Call
// it after Close, which cancels them, and while the HTTP server still serves,
// so the last batch of each import can still reach this server.
func (s *Server) waitImports() {
	s.importMu.Lock()
	s.importsClosed = true
	s.importMu.Unlock()
	s.imports.Wait()
}

// SetShutdown sets the function the shutdown endpoint calls after accepting a
// request. Serve uses it to cancel the daemon's serving context.
func (s *Server) SetShutdown(shutdown func()) {
	s.shutdown = shutdown
}

// WarmSummariesOnFirstRead arms the background summary-cache warm. The first
// warm starts once the first viewer read has answered, and stops when Close is
// called. Nothing warms before that read. Several commands start a daemon
// without opening the viewer: an agent session in local mode, `local start`,
// `local restart`, `history import`. Warming at startup would make each of
// them decode the whole store and hold it resident until the daemon exits.
func (s *Server) WarmSummariesOnFirstRead() {
	s.warmStore = func() (bool, error) { return s.storage.warmSummaries(s.ctx) }
}

type warmSource int

const (
	warmNone warmSource = iota
	warmJSONL
	warmSQL
)

func warmSourceFor(sqlReads bool) warmSource {
	if sqlReads {
		return warmSQL
	}
	return warmJSONL
}

// warmSummariesInBackground starts a warm after a viewer read finishes. It
// runs after the response so the request the user is waiting on does not
// queue behind the rest of the store.
func (s *Server) warmSummariesInBackground() {
	if s.warmStore == nil {
		return
	}
	sqlReads, err := s.storage.sqliteReadsReady()
	if err != nil {
		return
	}
	s.warmMu.Lock()
	defer s.warmMu.Unlock()
	if s.warming || s.warmed == warmSourceFor(sqlReads) {
		return
	}
	s.warming = true
	s.background.Go(func() {
		sqlReads, err := s.warmStore()
		s.warmMu.Lock()
		defer s.warmMu.Unlock()
		s.warming = false
		if err == nil {
			s.warmed = warmSourceFor(sqlReads)
		}
	})
}

func (s *Server) routes() *http.ServeMux {
	mux := http.NewServeMux()
	s.memoryRoutes(mux)
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /conversations/{id}", s.handleIndex)
	mux.HandleFunc("GET /conversations/{id}/{$}", s.handleIndex)
	mux.HandleFunc("GET /memory", s.handleIndex)
	mux.HandleFunc("GET /memory/{$}", s.handleIndex)
	mux.HandleFunc("GET /settings", s.handleIndex)
	mux.HandleFunc("GET /settings/{$}", s.handleIndex)
	mux.HandleFunc("GET /security", s.handleIndex)
	mux.HandleFunc("GET /security/{$}", s.handleIndex)
	mux.HandleFunc("GET /security/replay", s.handleIndex)
	mux.HandleFunc("GET /security/replay/{$}", s.handleIndex)
	mux.HandleFunc("GET /analytics", s.handleIndex)
	mux.HandleFunc("GET /analytics/{$}", s.handleIndex)
	mux.HandleFunc("GET /assets/app.css", s.handleAppCSS)
	mux.HandleFunc("GET /assets/app.js", s.handleAppJS)
	mux.HandleFunc("GET /assets/vendor/{file}", s.handleVendorAsset)
	mux.HandleFunc("GET /assets/fonts/{file}", s.handleFontAsset)
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("POST /api/v1/shutdown", s.handleShutdown)
	mux.HandleFunc("GET /api/v1/conversations", s.handleListConversations)
	mux.HandleFunc("GET /api/v1/search", s.handleSearch)
	mux.HandleFunc("GET /api/v1/search/capabilities", s.handleSearchCapabilities)
	mux.HandleFunc("GET /api/v1/events", s.handleEvents)
	mux.HandleFunc("GET /api/v1/metrics/conversations", s.handleConversationMetrics)
	mux.HandleFunc("POST /api/v1/metrics/branch-merges", s.handleBranchMerges)
	mux.HandleFunc("POST /api/v1/transcripts:redact", s.handleRedactTranscript)
	mux.HandleFunc("GET /api/v1/metrics/tokens", s.handleTokenMetrics)
	mux.HandleFunc("GET /api/v1/metrics/tools", s.handleToolMetrics)
	mux.HandleFunc("GET /api/v1/metrics/skills-tools", s.handleSkillsToolsMetrics)
	mux.HandleFunc("GET /api/v1/metrics/guards", s.handleGuardMetrics)
	mux.HandleFunc("GET /api/v1/config", s.handleGetConfig)
	mux.HandleFunc("POST /api/v1/config:preview", s.handlePreviewConfig)
	mux.HandleFunc("PUT /api/v1/config", s.handleSaveConfig)
	mux.HandleFunc("PATCH /api/v1/config", s.handlePatchConfig)
	mux.HandleFunc("GET /api/v1/guards", s.handleGetGuards)
	mux.HandleFunc("PUT /api/v1/guards", s.handlePutGuards)
	mux.HandleFunc("POST /api/v1/guards:replay", s.handleGuardReplay)
	mux.HandleFunc("GET /api/v1/guards/events", s.handleGuardEvents)
	mux.HandleFunc("GET /api/v1/conversations/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.handleConversationDetail(w, r, r.PathValue("id"))
	})
	mux.HandleFunc("GET /api/v1/history/agents", s.handleHistoryAgents)
	mux.HandleFunc("GET /api/v1/history/offer", s.handleHistoryOffer)
	mux.HandleFunc("POST /api/v1/history/offer:dismiss", s.handleHistoryDismiss)
	mux.HandleFunc("GET /api/v1/history/plan", s.handleHistoryPlan)
	mux.HandleFunc("POST /api/v1/history:import", s.handleHistoryImport)
	mux.HandleFunc("GET /api/v1/history/runs/{runID}", s.handleHistoryRunStatus)
	// The path is /api/v1/history/runs/{runID}:cancel. A ServeMux wildcard has
	// to be a whole segment, so the segment is matched as one value and the
	// handler splits the action off it.
	mux.HandleFunc("POST /api/v1/history/runs/{runAction}", s.handleHistoryRunCancel)
	mux.HandleFunc("POST /api/v1/generations:export", s.handleGenerations)
	mux.HandleFunc("POST "+otlpTracesPath, s.handleOTLP)
	mux.HandleFunc("POST "+otlpMetricsPath, s.handleOTLP)
	// Cloud-style hook endpoint with no run prefix. The agento11y SDK strips
	// the path from API.Endpoint before appending /api/v1/hooks:evaluate,
	// so we must accept the bare path too — otherwise local hook
	// evaluation 404s.
	mux.HandleFunc("POST "+hookEvaluatePath, s.handleHookEvaluate)
	return mux
}

// mediaTypeAccepted permits only types that a browser cannot send cross-site
// without a preflight. The OTLP routes also accept binary protobuf.
func mediaTypeAccepted(path, header string) bool {
	mediaType, _, err := mime.ParseMediaType(header)
	if err != nil {
		return false
	}

	switch mediaType {
	case wire.ContentTypeJSON:
		return true
	case wire.ContentTypeProto:
		return path == otlpTracesPath || path == otlpMetricsPath
	default:
		return false
	}
}

// ServeHTTP routes incoming requests to the appropriate handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	securityHeaders(w.Header())

	if err := checkRequestOrigin(r, s.allowedHosts); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}

	if writeWithUnsupportedMediaType(r) {
		s.logger.Printf("local: refused %s %q: Content-Type %q", r.Method, r.URL.Path, r.Header.Get("Content-Type"))
		http.Error(w, "unsupported media type", http.StatusUnsupportedMediaType)
		return
	}

	s.mux.ServeHTTP(w, r)
}

func writeWithUnsupportedMediaType(r *http.Request) bool {
	return (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch) &&
		!mediaTypeAccepted(r.URL.Path, r.Header.Get("Content-Type"))
}

func securityHeaders(header http.Header) {
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Referrer-Policy", "no-referrer")
	header.Set("X-Frame-Options", "DENY")
	header.Set("Cross-Origin-Resource-Policy", "same-origin")
	header.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
}

func documentCSP(nonce string) string {
	return "default-src 'self'; " +
		"script-src 'self' 'nonce-" + nonce + "'; " +
		"style-src 'self'; " +
		"img-src 'self' data:; " +
		"font-src 'self'; " +
		"connect-src 'self' https://models.dev; " +
		"object-src 'none'; " +
		"frame-ancestors 'none'; " +
		"base-uri 'none'; " +
		"form-action 'none'"
}

// devAsset returns the on-disk copy of a web asset when the
// AGENTO11Y_LOCAL_WEB_DIR (or legacy SIGIL_LOCAL_WEB_DIR) variable points
// at the web/ source dir, so the frontend can be iterated on with a
// browser reload instead of a Go rebuild. Unset returns the embedded copy.
// Dev-only convenience — no caching, no file watching.
func (s *Server) devAsset(name string, embedded []byte) []byte {
	dir, _, ok := s.lookupEnv("LOCAL_WEB_DIR")
	if !ok {
		return embedded
	}
	if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
		return b
	}
	return embedded
}

func (s *Server) handleIndex(w http.ResponseWriter, _ *http.Request) {
	nonce := rand.Text()
	body := s.devAsset("index.html", indexHTML)
	if !bytes.Contains(body, []byte(noncePlaceholder)) {
		s.logger.Printf("local: index.html missing CSP nonce placeholder %q", noncePlaceholder)
	}
	if !bytes.Contains(body, []byte(themePlaceholder)) {
		s.logger.Printf("local: index.html missing theme placeholder %q", themePlaceholder)
	}
	theme := parseTheme(dotenv.LoadDotenv(s.configPath, s.logger))
	body = bytes.ReplaceAll(body, []byte(noncePlaceholder), []byte(nonce))
	body = bytes.ReplaceAll(body, []byte(themePlaceholder), []byte(theme))

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Security-Policy", documentCSP(nonce))
	_, _ = w.Write(body)
}

func (s *Server) handleAppCSS(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(s.devAsset("app.css", appCSS))
}

// handleAppJS serves the compiled viewer. A compile error is reported as a 500
// carrying esbuild's message: a blank page with a working status code would
// send whoever edited the source looking at the browser console for a runtime
// fault that is not there.
func (s *Server) handleAppJS(w http.ResponseWriter, _ *http.Request) {
	bundle, err := viewerBundle(s.lookupEnv)
	if err != nil {
		s.logger.Printf("local: viewer bundle failed: %v", err)
		http.Error(w, "viewer bundle failed:\n"+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(bundle)
}

func (s *Server) handleVendorAsset(w http.ResponseWriter, r *http.Request) {
	s.serveStatic(w, r, "vendor", ".js", "application/javascript; charset=utf-8")
}

func (s *Server) handleFontAsset(w http.ResponseWriter, r *http.Request) {
	s.serveStatic(w, r, "fonts", ".woff2", "font/woff2")
}

// serveStatic returns one vendored asset from [webStatic]. The file name comes
// from the URL, so it is checked against the expected extension and rejected if
// it carries any path at all: only a bare name inside the named directory is
// servable.
//
// These assets are versioned by their content and never change for a given
// binary, so they are cached for a year. app.css and app.js stay no-cache,
// because LOCAL_WEB_DIR reloads them from disk during development.
func (s *Server) serveStatic(w http.ResponseWriter, r *http.Request, dir, ext, contentType string) {
	name := r.PathValue("file")
	if name == "" || strings.Contains(name, "/") || strings.Contains(name, `\`) ||
		strings.Contains(name, "..") || !strings.HasSuffix(name, ext) {
		http.NotFound(w, r)
		return
	}
	body, err := webStatic.ReadFile("web/" + dir + "/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	_, _ = w.Write(body)
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	body := map[string]any{
		"status":       "ok",
		"capabilities": []string{localhealth.OTelGenerationCapability},
	}
	challenge := r.URL.Query().Get(healthChallengeParam)
	if s.healthKey != "" && challenge != "" && len(challenge) <= maxHealthChallenge {
		body["proof"] = healthProof(s.healthKey, challenge)
	}
	s.writeJSON(w, http.StatusOK, body)
}

func (s *Server) handleShutdown(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusAccepted)
	if s.shutdown != nil {
		go s.shutdown()
	}
}

// generationsRequest mirrors the proto-JSON ExportGenerationsRequest
// envelope used by the HTTP exporter. The local receiver stores each
// generation exactly as it arrived; the query layer decodes only the
// fields needed by the viewer.
type generationsRequest struct {
	Generations []json.RawMessage `json:"generations"`
}

// generationsResponse is the JSON shape the SDK's HTTP exporter parses.
// Matches agento11y.v1 ExportGenerationsResponse / ExportGenerationResult.
type generationsResponse struct {
	Results []generationResult `json:"results"`
}

type generationResult struct {
	GenerationID string `json:"generation_id"`
	Accepted     bool   `json:"accepted"`
	Error        string `json:"error,omitempty"`
}

// generationRecord is one JSONL line in conversations/<conversation_id>.jsonl.
type generationRecord struct {
	ReceivedAt     string          `json:"received_at"`
	GenerationID   string          `json:"generation_id"`
	ConversationID string          `json:"conversation_id"`
	Generation     json.RawMessage `json:"generation"`
}

// pendingGeneration is one decoded generation waiting to be appended,
// carrying its position in the request so the per-record result keeps its
// request position.
type pendingGeneration struct {
	childSession string
	index        int
	record       generationRecord
}

func (s *Server) handleGenerations(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxGenerationBodyBytes+1))
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(body) > maxGenerationBodyBytes {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	var req generationsRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "decode body: "+err.Error(), http.StatusBadRequest)
		return
	}

	resp, accepted, err := s.persistGenerations(req.Generations)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errJSONLRecordTooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		http.Error(w, err.Error(), status)
		return
	}

	// HTTP generation forwarding remains best effort and follows local storage.
	// OTel ingest deliberately does not use this HTTP forwarding branch.
	if len(accepted) > 0 && !isForwardedRequest(r) {
		s.forward.dispatchGenerations(s.forward.load(), accepted)
	}
	s.writeJSON(w, http.StatusOK, resp)
}

// Validate the complete batch before opening files. HTTP reports storage failures
// per record; OTLP must reject the request if any result is not accepted.
func (s *Server) persistGenerations(generations []json.RawMessage) (generationsResponse, []json.RawMessage, error) {
	receivedAt := s.now().Format(time.RFC3339Nano)
	resp := generationsResponse{Results: make([]generationResult, len(generations))}

	// Group the request by conversation so each conversation file is opened
	// once, however many generations the batch carries for it. Results stay
	// indexed by request position: grouping does not reorder them.
	var order []string
	groups := map[string][]pendingGeneration{}
	stored := make([]json.RawMessage, len(generations))
	for i, raw := range generations {
		var gen storedGeneration
		if err := json.Unmarshal(raw, &gen); err != nil {
			// Retain the HTTP endpoint's per-entry decode rejection. The
			// validation pass still finishes before any append. Marked OTel
			// generations were already validated as a whole by generationSpans.
			resp.Results[i] = generationResult{Error: "decode generation: " + err.Error()}
			continue
		}
		// json.Unmarshal allocates a fresh slice per RawMessage element, so
		// raw is private to this request and needs no copy.
		if !validConversationID(gen.ConversationID) {
			return resp, nil, fmt.Errorf("invalid conversation_id")
		}
		stored[i] = raw
		if _, ok := groups[gen.ConversationID]; !ok {
			order = append(order, gen.ConversationID)
		}
		child, _ := gen.Metadata["codex.child_session_id"].(string)
		groups[gen.ConversationID] = append(groups[gen.ConversationID], pendingGeneration{
			childSession: child,
			index:        i,
			record: generationRecord{
				ReceivedAt:     receivedAt,
				GenerationID:   gen.ID,
				ConversationID: gen.ConversationID,
				Generation:     stored[i],
			},
		})
	}

	// Check final encoded records, not raw generation sizes: RawMessage HTML
	// escaping and the wrapper can grow a record beyond the reader's limit.
	for _, pending := range groups {
		for _, p := range pending {
			if _, err := encodeJSONLRecord(p.record); err != nil {
				return resp, nil, fmt.Errorf("generation %d: %w", p.index, err)
			}
		}
	}

	// One change event per conversation the request wrote to. The viewer
	// coalesces a burst into a single refresh anyway, so a per-generation
	// event would multiply full-store refetches during a large import.
	var events []changeEvent
	for _, convID := range order {
		pending := groups[convID]
		recs := make([]generationRecord, len(pending))
		for i, p := range pending {
			recs[i] = p.record
		}
		written, err := s.storage.AppendGenerations(convID, recs)
		if err != nil {
			s.logger.Printf("local: append generations: %v", err)
		}
		// A short write always carries an error today. Copy the message into
		// a local first, so a future path that returns a short count with a
		// nil error cannot dereference err here.
		reason := "append rejected"
		if err != nil {
			reason = err.Error()
		}
		for i, p := range pending {
			result := generationResult{GenerationID: p.record.GenerationID, Accepted: i < written}
			if !result.Accepted {
				result.Error = reason
				stored[p.index] = nil
			}
			resp.Results[p.index] = result
		}
		if written > 0 {
			s.reconcileMemory(pending[:written])
			events = append(events, changeEvent{
				ConversationID: convID,
				GenerationID:   recs[written-1].GenerationID,
			})
		}
	}

	// Notify connected viewers so the list (and any open matching
	// conversation) refreshes without waiting for the backstop poll.
	// Broadcast is non-blocking; a stalled subscriber cannot stall ingest.
	for _, ev := range events {
		s.hub.broadcast(ev)
	}

	accepted := make([]json.RawMessage, 0, len(generations))
	for _, raw := range stored {
		if raw != nil {
			accepted = append(accepted, raw)
		}
	}

	return resp, accepted, nil
}

// handleOTLP accepts local OTLP exporter traffic so local mode does not
// leak spans or metrics to a user-configured global collector. It retains
// generation records and a metadata-only projection of execute_tool spans for
// local analytics. Generation persistence must succeed before acknowledging.
//
// When Cloud forwarding is enabled the payload is also relayed to the
// configured Cloud OTLP endpoint.
func (s *Server) handleOTLP(w http.ResponseWriter, r *http.Request) {
	limit := maxOTLPBodyBytes
	if r.URL.Path == otlpTracesPath {
		limit = maxOTLPTraceBodyBytes
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)+1))
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(body) > limit {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}

	contentType := r.Header.Get("Content-Type")
	contentEncoding := r.Header.Get("Content-Encoding")
	decoded := body
	if isGzipEncoding(contentEncoding) {
		decoded, err = gunzipLimited(body, int64(limit))
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, errExpandedOTLPTooLarge) {
				status = http.StatusRequestEntityTooLarge
			}
			http.Error(w, "decode body: "+err.Error(), status)
			return
		}
	} else if strings.TrimSpace(contentEncoding) != "" && !strings.EqualFold(strings.TrimSpace(contentEncoding), "identity") {
		http.Error(w, "unsupported content encoding", http.StatusUnsupportedMediaType)
		return
	}
	hasGenerations := false
	var response []byte
	if r.URL.Path == otlpTracesPath {
		request, decodeErr := decodeTracePayload(decoded, contentType)
		if decodeErr != nil {
			http.Error(w, "decode traces: "+decodeErr.Error(), http.StatusBadRequest)
			return
		}
		// Generation ingestion currently supports only protobuf.
		if strings.Contains(strings.ToLower(contentType), "json") && traceHasGenerationMarker(request) {
			http.Error(w, "generation traces require protobuf", http.StatusBadRequest)
			return
		}
		generations, partial := generationSpans(request)
		if partial != nil {
			response, err = proto.Marshal(&coltracepb.ExportTraceServiceResponse{PartialSuccess: partial})
			if err != nil {
				http.Error(w, "encode trace response", http.StatusInternalServerError)
				return
			}
			body, err = proto.Marshal(request)
			if err != nil {
				http.Error(w, "encode accepted traces", http.StatusInternalServerError)
				return
			}
			contentEncoding = ""
		}
		hasGenerations = len(generations) > 0
		resp, _, persistErr := s.persistGenerations(generations)
		if persistErr != nil {
			status := http.StatusBadRequest
			if errors.Is(persistErr, errJSONLRecordTooLarge) {
				status = http.StatusRequestEntityTooLarge
			}
			http.Error(w, persistErr.Error(), status)
			return
		}
		for _, result := range resp.Results {
			if !result.Accepted {
				http.Error(w, "persist generation: "+result.Error, http.StatusInternalServerError)
				return
			}
		}
		// Tool projection must not fail generation confirmation.
		changed, appendErr := s.storage.appendToolSpans(toolSpanRecords(request))
		if appendErr != nil {
			s.logger.Printf("local: append tool spans: %v", appendErr)
		}
		for _, conversationID := range changed {
			s.hub.broadcast(changeEvent{ConversationID: conversationID})
		}
	}

	// Best-effort forwarding: metrics relay unchanged; recipients share
	// the trace copy, reduced only outside full capture mode.
	if signal := otlpSignalFromPath(r.URL.Path); signal != "" && !isForwardedRequest(r) {
		label := otlpForwardLabel(signal)
		if hasGenerations {
			label = forwardLabelOTLPGenerations
		}
		s.forward.dispatchOTLP(s.forward.load(), signal, contentType, contentEncoding, body, label)
	}

	if strings.Contains(strings.ToLower(contentType), "json") {
		w.Header().Set("Content-Type", wire.ContentTypeJSON)
		_, _ = w.Write([]byte("{}"))
		return
	}
	w.Header().Set("Content-Type", wire.ContentTypeProto)
	_, _ = w.Write(response)
}

// handleHookEvaluate answers the guard check before or after a tool call. The
// daemon reads and compiles guards.toml for every request, then runs local tool
// filters, regex evaluators, and redactions. Invalid rules are skipped
// individually. A local deny returns before relay, so rejected content stays on
// the machine. If Cloud guard forwarding is configured, surviving requests are
// evaluated there too.
//
// Except for local redactions, Cloud receives the tool call for postflight or
// the outgoing conversation for preflight regardless of CONTENT_CAPTURE_MODE.
// Guards must see the content they evaluate, so the viewer, launcher banner,
// and `agento11y doctor` report this posture.
//
// The decoder accepts three hook request spellings (see guardwire.go). Local
// redactions apply to the decoded input before the request is re-encoded for
// Cloud. Requests without redactions or local shell metadata retain their bytes.
func (s *Server) handleHookEvaluate(w http.ResponseWriter, r *http.Request) {
	body, ok := s.readHookSizedBody(w, r)
	if !ok {
		return
	}
	req, shellMetadata, err := decodeLocalHookEvaluateRequest(body)
	if err != nil {
		http.Error(w, "decode body: "+err.Error(), http.StatusBadRequest)
		return
	}

	cfg := s.forward.load()
	fallback := time.Duration(cfg.timeoutMs) * time.Millisecond
	if fallback <= 0 {
		fallback = time.Duration(envconfig.DefaultGuardsTimeoutMs) * time.Millisecond
	}
	timeout := hookTimeoutFromHeader(r, fallback)
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	start := time.Now()
	resp, localTransform, err := s.localEngine().EvaluateWithShellMetadata(ctx, req, shellMetadata)
	if err != nil {
		if isCallerAbort(err) {
			s.writeJSON(w, http.StatusOK, encodeHookEvaluateResponse(resp))
			return
		}
		// A local timeout is an evaluation failure, not a Cloud fail-open: the
		// ruleset did not finish, so the call is denied rather than relayed.
		resp = guardeval.FromHookResponse(denyFromCloudError(body, err))
		s.answerHook(w, r, req, start, resp, resp, guardDecidedNone)
		return
	}
	if resp.Action == agento11y.HookActionDeny {
		s.answerHook(w, r, req, start, resp, resp, guardDecidedLocal)
		return
	}

	// Never chain a payload another daemon relayed here, which would loop.
	if isForwardedRequest(r) || cfg.hookURL == "" {
		s.answerHook(w, r, req, start, resp, resp, guardDecidedLocal)
		return
	}
	// mergeCloudVerdict builds new slices, so a shallow copy keeps the local
	// verdict for the guard record.
	local := resp
	relayBody, redacted, prepareErr := prepareHookRelayBody(body, req, localTransform, s.logger)
	if prepareErr != nil {
		prepareErr = s.forward.recordHookFailure("prepare Cloud hook relay: %v", prepareErr)
		if cfg.failOpen {
			s.forward.recordFailOpen()
		} else {
			resp = guardeval.FromHookResponse(denyFromCloudError(body, prepareErr))
		}
		s.answerHook(w, r, req, start, resp, local, guardDecidedNone)
		return
	}
	if redacted {
		// AGENTO11Y_DEBUG only: confirms relay redaction without logging values.
		s.logger.Printf("local guards: relaying a redacted body to Cloud")
	}
	switch s.chainHookEvaluate(ctx, cfg, body, relayBody, localTransform, &resp) {
	case cloudAborted:
		s.writeJSON(w, http.StatusOK, encodeHookEvaluateResponse(resp))
	case cloudOK:
		s.answerHook(w, r, req, start, resp, local, guardDecidedCloud)
	default:
		s.answerHook(w, r, req, start, resp, local, guardDecidedNone)
	}
}

func prepareHookRelayBody(body []byte, req agento11y.HookEvaluateRequest, localTransform *guardeval.Transform, logger *log.Logger) ([]byte, bool, error) {
	body, err := stripShellMetadata(body)
	if err != nil {
		return nil, false, fmt.Errorf("strip local shell metadata: %w", err)
	}
	if localTransform == nil {
		return body, false, nil
	}
	relayInput, changed, dropped := guardeval.ApplyRelayTransform(req.Input, localTransform, logger)
	if len(dropped) > 0 {
		return nil, false, fmt.Errorf("local redaction of %s would produce invalid JSON", strings.Join(dropped, ", "))
	}
	if !changed {
		return body, false, nil
	}
	encoded, err := encodeRelayBody(req.Phase, req.Context, relayInput)
	if err != nil {
		return nil, false, fmt.Errorf("encode redacted request: %w", err)
	}
	return encoded, true, nil
}

// chainHookEvaluate merges the Cloud verdict after the local verdict. Cloud
// supplies the action, rule ID, and reason. A local transform survives when
// Cloud supplies none, and local evaluations remain first. The Cloud call
// uses whatever of ctx remains after local evaluation, so the two stages
// share the agent's hook budget. On failure, fail-open keeps the local
// verdict; fail-closed returns an evaluation-failure deny.
func (s *Server) chainHookEvaluate(ctx context.Context, cfg forwardConfig, originalBody, body []byte, localTransform *guardeval.Transform, resp *guardeval.Response) cloudResult {
	timeout := time.Duration(cfg.timeoutMs) * time.Millisecond
	if deadline, ok := ctx.Deadline(); ok {
		timeout = time.Until(deadline)
		if timeout <= 0 {
			if cfg.failOpen {
				s.forward.recordFailOpen()
				return cloudFailOpen
			}
			*resp = guardeval.FromHookResponse(denyFromCloudError(originalBody, context.DeadlineExceeded))
			return cloudFailClosed
		}
	}

	cloud, err := s.forward.evaluateCloudHook(ctx, cfg, timeout, body)
	switch {
	case err == nil:
		mergeCloudVerdict(resp, cloud, localTransform, s.logger)
		return cloudOK
	case isCallerAbort(err):
		// The agent stopped waiting, so whatever this handler writes is not a
		// verdict anything acted on. Leaving the counters alone here is the
		// same call evaluateCloudHook makes for the failure ring: a count of
		// abandoned waits would report unchecked allows that never happened.
		return cloudAborted
	case cfg.failOpen:
		// The agent cannot tell this allow from a Cloud allow, so count it:
		// the failure ring is cleared by the next success, and a guard that
		// silently stopped enforcing would otherwise leave no trace.
		s.forward.recordFailOpen()
		return cloudFailOpen
	default:
		*resp = guardeval.FromHookResponse(denyFromCloudError(originalBody, err))
		return cloudFailClosed
	}
}

// cloudResult is how a Cloud hook call ended.
type cloudResult int

const (
	// cloudOK merged a Cloud verdict.
	cloudOK cloudResult = iota
	// cloudAborted means the caller stopped waiting, so no verdict was acted on.
	cloudAborted
	// cloudFailOpen kept the local verdict without a Cloud answer.
	cloudFailOpen
	// cloudFailClosed replaced the verdict with an evaluation-failure deny.
	cloudFailClosed
)

// mergeCloudVerdict folds a Cloud response into the local one. Cloud decides
// the action, so its rule id and reason travel with it even when empty:
// carrying a local rule id under a Cloud action would name the wrong rule.
//
// The transform needs more care:
//
//   - Cloud sends no transform: its silence means "no opinion", so the local
//     rewrite stands.
//   - Cloud sends one: the local patterns run over it again with the relay
//     transform, including thinking, because Cloud does not state whether its
//     transformed input came from the redacted relay. If that would produce
//     invalid JSON, the local rewrite stands instead. Unusable tool-call
//     replacements keep the locally rewritten output.
//   - Cloud denies: the call does not run, so the local rewrite is not
//     re-attached. Only what Cloud sent survives.
func mergeCloudVerdict(resp *guardeval.Response, cloud agento11y.HookEvaluateResponse, localTransform *guardeval.Transform, logger *log.Logger) {
	localTransformed := resp.TransformedInput
	localEvaluations := resp.Evaluations
	localRuleID := resp.RuleID
	cloudResponse := guardeval.FromHookResponse(cloud)

	*resp = cloudResponse
	var dropped []string
	switch {
	case cloud.Action == agento11y.HookActionDeny:
	case cloud.TransformedInput == nil:
		resp.TransformedInput = localTransformed
	case localTransform != nil:
		redacted, _, drops := guardeval.ApplyRelayTransform(*cloud.TransformedInput, localTransform, logger)
		dropped = drops
		if len(drops) > 0 {
			resp.TransformedInput = localTransformed
		} else {
			resp.TransformedInput = &redacted
			preserveLocalToolCallTransforms(localTransformed, resp.TransformedInput, logger)
		}
	}
	merged := append([]guardeval.Evaluation{}, localEvaluations...)
	merged = append(merged, droppedRedactionEvaluations(localRuleID, dropped)...)
	resp.Evaluations = append(merged, cloudResponse.Evaluations...)
}

func preserveLocalToolCallTransforms(local, cloud *agento11y.HookInput, logger *log.Logger) {
	if local == nil || cloud == nil {
		return
	}
	localResponse := &agento11y.HookEvaluateResponse{TransformedInput: local}
	cloudResponse := &agento11y.HookEvaluateResponse{TransformedInput: cloud}
	// SDK response decoders drop nameless calls, hiding candidates from identity checks.
	cloudHasNamelessCalls := false
	for _, message := range cloud.Output {
		for _, part := range message.Parts {
			if part.Kind == agento11y.PartKindToolCall && part.ToolCall != nil && part.ToolCall.Name == "" {
				cloudHasNamelessCalls = true
			}
		}
	}
	for _, message := range local.Output {
		for _, part := range message.Parts {
			if part.Kind != agento11y.PartKindToolCall || part.ToolCall == nil {
				continue
			}
			call := part.ToolCall
			if guard.ExtractToolCallTransform(localResponse, call.ID, call.Name, nil) == nil {
				continue
			}
			if cloudHasNamelessCalls || guard.ExtractToolCallTransform(cloudResponse, call.ID, call.Name, logger) == nil {
				// An unusable replacement makes hosts use the original arguments.
				// Keep Cloud's other fields, but do not combine uncertain call identities.
				cloud.Output = local.Output
				return
			}
		}
	}
}

// droppedRedactionEvaluations reports local transforms that could not be
// applied to Cloud's transformed input. The Cloud rewrite is discarded, but
// the evaluation explains why its changes are absent.
func droppedRedactionEvaluations(ruleID string, dropped []string) []guardeval.Evaluation {
	out := make([]guardeval.Evaluation, 0, len(dropped))
	for _, what := range dropped {
		out = append(out, guardeval.Evaluation{
			RuleID:        ruleID,
			EvaluatorKind: "transform",
			Reason:        fmt.Sprintf("the local redaction of %s would make Cloud's rewrite invalid JSON, so Cloud's rewrite was discarded", what),
		})
	}
	return out
}

func (s *Server) readHookSizedBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxHookBodyBytes+1))
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return nil, false
	}
	if len(body) > maxHookBodyBytes {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return nil, false
	}
	return body, true
}

// configResponse is the GET, PUT, and PATCH /api/v1/config payload:
// the page-managed settings, the rendered config.env preview, and a display
// path for the file. It never includes the endpoint, tenant id, or auth
// token — those keys are not part of Settings and are never read back into
// the response.
//
// It also carries the daemon's current Cloud forwarding posture so the viewer
// can show what would leave this machine right now, including a reason when
// the user opted in but the target is unusable.
type configResponse struct {
	Settings Settings `json:"settings"`
	Preview  string   `json:"preview"`
	Path     string   `json:"path"`
	// Labs shows Settings > Labs. Memory stays off without it, whatever
	// Settings.Memory stores.
	Labs bool `json:"labs"`
	// StackURL is the stack `agento11y login` was pointed at, read back so the
	// connect flow can prefill its setup-page link. It is read-only: it is not
	// part of Settings, so a save never writes or deletes it.
	StackURL string `json:"stackUrl"`
	// Generation transport is read-only status, resolved even with forwarding
	// off. Read or selection failures leave the protocol empty, not defaulted.
	GenerationProtocol      string        `json:"generationProtocol"`
	GenerationProtocolError string        `json:"generationProtocolError"`
	ForwardStatus           forwardStatus `json:"forwardStatus"`
	// LocalGuards reports local-rule posture separately from Cloud forwarding;
	// either can be active without the other.
	LocalGuards localGuardsStatus `json:"localGuards"`
}

type localGuardsStatus struct {
	guardeval.Posture
	// Enabled reflects GUARDS_ENABLED from config.env and defaults to false. A
	// host using that setting sends no hook requests. Launchers resolve their own
	// environment because the daemon cannot observe process-level overrides.
	Enabled bool `json:"enabled"`
}

// configRequest is the POST :preview / PUT body: the form state the viewer
// edits.
type configRequest struct {
	Settings Settings `json:"settings"`
}

// startupLabs returns the experimental opt-in from the receiver's starting
// environment. The launcher merges config.env into that environment, so a
// value equal to the file's came from the file. Ignore it, so that later
// edits to the file apply without a restart.
func (s *Server) startupLabs() string {
	v := strings.TrimSpace(s.getenv(labsKey))
	if v == "" {
		return ""
	}
	if file, err := dotenv.ReadDotenv(s.configPath, s.logger); err == nil && strings.TrimSpace(file[labsKey]) == v {
		return ""
	}
	return v
}

// labsEnabled lets a shell value win over config.env, as dotenv.Resolve does.
func (s *Server) labsEnabled(file map[string]string) bool {
	if s.labsEnv != "" {
		return envconfig.ParseBool(s.labsEnv)
	}
	return envconfig.ParseBool(file[labsKey])
}

// storedMemorySettings checks the receiver's file on every request. Never
// fall back to the process environment or trust a partial read. The caller
// holds configMu.
func (s *Server) storedMemorySettings() (enabled, autoApprove, labs bool) {
	env, err := dotenv.ReadDotenv(s.configPath, s.logger)
	if err != nil {
		return false, false, false
	}
	enabled, autoApprove = parseMemorySettings(env)
	return enabled, autoApprove, s.labsEnabled(env)
}

// memorySettings is what agents and the Memory API get. With Labs off,
// Memory is off whatever config.env stores.
func (s *Server) memorySettings() (enabled, autoApprove bool) {
	enabled, autoApprove, labs := s.storedMemorySettings()
	return enabled && labs, autoApprove && labs
}

// handleGetConfig hydrates Settings from the current config.env and returns
// them with a rendered preview. Only the page-managed keys are exposed.
func (s *Server) handleGetConfig(w http.ResponseWriter, _ *http.Request) {
	s.writeConfigResponse(w)
}

// stackURLFrom reads the saved stack URL. STACK_URL has no alias family:
// AliasSuffixes does not list it, and `agento11y login` writes only the
// AGENTO11Y_ spelling, so the raw key is the whole lookup.
func stackURLFrom(env map[string]string) string {
	return strings.TrimSpace(env["AGENTO11Y_STACK_URL"])
}

// handlePreviewConfig renders the config.env the given form state would
// produce, without writing. It backs the viewer's live preview panel.
func (s *Server) handlePreviewConfig(w http.ResponseWriter, r *http.Request) {
	settings, ok := s.decodeConfigRequest(w, r)
	if !ok {
		return
	}
	// A pending form (or older viewer) may not know about the latest PATCH.
	s.configMu.Lock()
	settings.Memory, settings.MemoryAutoApprove, _ = s.storedMemorySettings()
	s.configMu.Unlock()
	preview, err := dotenv.RenderManaged(settings.previewUpdates())
	if err != nil {
		http.Error(w, "render config: "+err.Error(), http.StatusBadRequest)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"preview": string(preview)})
}

// handleSaveConfig persists the given form state to config.env (merging with
// and preserving any keys the page does not manage) and returns the re-read
// settings plus preview so the client gets a clean saved snapshot.
func (s *Server) handleSaveConfig(w http.ResponseWriter, r *http.Request) {
	if s.configPath == "" {
		http.Error(w, "config persistence disabled", http.StatusServiceUnavailable)
		return
	}
	settings, ok := s.decodeConfigRequest(w, r)
	if !ok {
		return
	}
	s.applyConfigUpdates(w, settings.Updates())
}

// decodeConfigPatch accepts exactly one setting. Reading the field name
// separately rejects duplicate keys, including conflicting Memory choices.
func decodeConfigPatch(body []byte) (key, value string) {
	dec := json.NewDecoder(bytes.NewReader(body))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return "", ""
	}
	field, err := dec.Token()
	if err != nil {
		return "", ""
	}
	switch field {
	case "memory", "memoryAutoApprove":
		var enabled *bool
		if err := dec.Decode(&enabled); err != nil || enabled == nil {
			return "", ""
		}
		key, value = memoryConfigKey, strconv.FormatBool(*enabled)
		if field == "memoryAutoApprove" {
			key = memoryAutoApproveKey
		}
	case "theme":
		var theme Theme
		if err := dec.Decode(&theme); err != nil || (theme != themeDark && theme != themeLight && theme != themeSystem) {
			return "", ""
		}
		key, value = "AGENTO11Y_THEME", string(theme)
	default:
		return "", ""
	}
	if end, err := dec.Token(); err != nil || end != json.Delim('}') {
		return "", ""
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", ""
	}
	return key, value
}

func (s *Server) handlePatchConfig(w http.ResponseWriter, r *http.Request) {
	if s.configPath == "" {
		http.Error(w, "config persistence disabled", http.StatusServiceUnavailable)
		return
	}
	body, ok := s.readHookSizedBody(w, r)
	if !ok {
		return
	}
	key, value := decodeConfigPatch(body)
	if key == "" {
		http.Error(w, "expected a memory or memoryAutoApprove boolean or a theme (dark, light, or system)", http.StatusBadRequest)
		return
	}
	s.applyConfigUpdates(w, map[string]string{key: value})
}

func (s *Server) applyConfigUpdates(w http.ResponseWriter, updates map[string]string) {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	if updates[memoryConfigKey] == "true" || updates[memoryAutoApproveKey] == "true" {
		if env, err := dotenv.ReadDotenv(s.configPath, s.logger); err == nil && !s.labsEnabled(env) {
			http.Error(w, "Set "+labsKey+"=true to use Labs.", http.StatusConflict)
			return
		}
	}
	if updates[memoryAutoApproveKey] == "true" {
		if enabled, _ := s.memorySettings(); !enabled {
			http.Error(w, "Turn on Memory before enabling auto-approval.", http.StatusConflict)
			return
		}
	}
	if err := dotenv.UpdateDotenv(s.configPath, func(stored map[string]string) map[string]string {
		if memory, ok := updates[memoryConfigKey]; ok {
			// Enabling Memory must never opt the user into unattended approval.
			if memory == "false" || stored[memoryConfigKey] != "true" {
				updates[memoryAutoApproveKey] = ""
			}
			return updates
		}
		if _, ok := updates[memoryAutoApproveKey]; ok {
			return updates
		}
		return envconfig.UpdateExistingLegacyAliases(stored, updates)
	}, s.logger); err != nil {
		s.logger.Printf("local: write config: %v", err)
		http.Error(w, "write config: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if updates[memoryConfigKey] == "false" {
		s.memory.clearBindings()
	}
	s.writeConfigResponse(w)
}

// writeConfigResponse renders settings, preview, stack URL and protocol from
// one config.env snapshot. Read and protocol errors are status data: they must
// not turn an already-persisted settings save into an HTTP failure.
func (s *Server) writeConfigResponse(w http.ResponseWriter) {
	env, readErr := dotenv.ReadDotenv(s.configPath, s.logger)
	settings := ParseSettings(env)
	var protocol, protocolError string
	labs := readErr == nil && s.labsEnabled(env)
	if readErr != nil {
		settings.Memory, settings.MemoryAutoApprove = false, false
		protocolError = "read config: " + readErr.Error()
	} else {
		reader := envReader{file: env}
		selected, err := envconfig.SelectGenerationTransportWith(func(suffix string) (string, string, bool) {
			value, key := reader.family(suffix)
			return value, key, key != ""
		})
		if err != nil {
			protocolError = err.Error()
		} else {
			protocol = string(selected)
		}
	}
	preview, err := dotenv.RenderManaged(settings.previewUpdates())
	if err != nil {
		http.Error(w, "render config: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.writeJSON(w, http.StatusOK, configResponse{
		Settings:                settings,
		Preview:                 string(preview),
		Path:                    displayConfigPath(s.configPath),
		Labs:                    labs,
		StackURL:                stackURLFrom(env),
		GenerationProtocol:      protocol,
		GenerationProtocolError: protocolError,
		ForwardStatus:           s.forward.status(),
		LocalGuards:             s.localGuardsStatus(),
	})
}

// decodeConfigRequest reads and decodes a configRequest body, writing the
// appropriate HTTP error and returning ok=false on failure.
func (s *Server) decodeConfigRequest(w http.ResponseWriter, r *http.Request) (Settings, bool) {
	body, ok := s.readHookSizedBody(w, r)
	if !ok {
		return Settings{}, false
	}
	var req configRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "decode body: "+err.Error(), http.StatusBadRequest)
		return Settings{}, false
	}
	// A pasted value must not introduce another assignment (such as the
	// Memory opt-in) into the line-oriented config file.
	for _, v := range req.Settings.Updates() {
		if strings.ContainsAny(v, "\r\n") {
			http.Error(w, "config values must be single lines", http.StatusBadRequest)
			return Settings{}, false
		}
	}
	return req.Settings, true
}

// conversationListLimit caps how many matching conversations the list
// endpoint returns when the client does not pass a limit. Exact filters are
// checked before a candidate counts toward the cap, so those requests may
// scan more files. The viewer's list is not virtualised, so an unbounded
// response would hurt both ends. Same idiom as searchResultLimit: the default
// lives in the handler, and Storage.ListConversations keeps ≤ 0 as unbounded
// for its own callers.
const conversationListLimit = 200

// handleListConversations returns the aggregated conversation list as JSON.
// The response is newest-first. ?limit= caps matching rows. Exact time,
// workspace, branch, and tool/skill filters, plus the ?agent=, ?model=, ?status= and
// ?subagents= facets, are applied to each decoded candidate before it counts
// toward that cap; see ConversationListOptions.
//
// ?paged=1 opts into cursor paging: the response echoes "paged": true and,
// while more rows match, a next_cursor to pass back as ?cursor= with the same
// other parameters. Without paged the response shape is unchanged.
//
// total_conversations counts the conversation files in the store, before
// either bound. The viewer needs it to tell an empty store from an empty
// range: with a range-scoped page it cannot otherwise distinguish first
// launch from a quiet week, and the two want different notices.
func (s *Server) handleListConversations(w http.ResponseWriter, r *http.Request) {
	limit, ok := limitParam(w, r, conversationListLimit)
	if !ok {
		return
	}
	since, before, workspace, ok := metricsPeriodParams(w, r)
	if !ok {
		return
	}
	tool, skill, ok := conversationExecutionParams(w, r)
	if !ok {
		return
	}
	facets, ok := conversationFacetParams(w, r)
	if !ok {
		return
	}
	_, hasBefore := r.URL.Query()["before"]
	// A since-only request without facets is the normal ranged list and uses last
	// activity. Facets still use period-clipped summaries.
	branch, repo := branchParam(r), repoParam(r)
	exact := hasBefore || workspace != nil || branch != nil || tool != nil || skill != nil
	facets.Limit, facets.Since, facets.Before = limit, since, before
	facets.Workspace, facets.Branch, facets.Repo, facets.Tool, facets.Skill, facets.Exact = workspace, branch, repo, tool, skill, exact
	paged, cursor, ok := conversationPageParams(w, r)
	if !ok {
		return
	}
	var convs []ConversationSummary
	var next *ConversationCursor
	var total int
	var err error
	if paged {
		facets.After = cursor
		convs, next, total, err = s.storage.ListConversationsPage(r.Context(), facets)
	} else {
		convs, total, err = s.storage.ListConversations(r.Context(), facets)
	}
	if err != nil {
		s.logger.Printf("local: list conversations: %v", err)
		http.Error(w, "list conversations: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if convs == nil {
		// Distinguish "no data yet" from "daemon misconfigured": always
		// surface an array, never null, so the client can iterate without
		// guarding.
		convs = []ConversationSummary{}
	}
	response := map[string]any{
		"conversations":       convs,
		"total_conversations": total,
	}
	if skill != nil {
		response["applied_skill"] = *skill
	}
	if branch != nil {
		response["applied_branch"] = *branch
		if repo != nil {
			response["applied_repo"] = *repo
		}
	}
	if paged {
		// The last page has no next_cursor either, so only this field tells an
		// older receiver, which ignores paged, from the end of the list.
		response["paged"] = true
		if next != nil {
			response["next_cursor"] = encodeConversationCursor(*next)
		}
	}
	s.writeJSON(w, http.StatusOK, response)
	s.warmSummariesInBackground()
}

// branchParam reads the presence-sensitive ?branch= filter. A present but
// empty value selects sessions without a recorded branch. Handlers echo it as
// applied_branch so clients can confirm filter support.
func branchParam(r *http.Request) *string {
	values, present := r.URL.Query()["branch"]
	if !present {
		return nil
	}
	value := ""
	if len(values) > 0 {
		value = values[0]
	}
	return &value
}

// repoParam reads ?repo=, the repo of a pushed branch row. It only applies
// with ?branch=, and an empty value is no repo, because no pushed row has one.
// Handlers echo it as applied_repo next to applied_branch.
func repoParam(r *http.Request) *string {
	value := r.URL.Query().Get("repo")
	if value == "" {
		return nil
	}
	return &value
}

// conversationPageParams reads the opt-in ?paged= flag and the ?cursor= a
// previous paged response returned. A cursor without paged is rejected so a
// client cannot mistake an unpaged first page for the page it asked for.
func conversationPageParams(w http.ResponseWriter, r *http.Request) (paged bool, cursor *ConversationCursor, ok bool) {
	query := r.URL.Query()
	if raw := query.Get("paged"); raw != "" {
		value, err := strconv.ParseBool(raw)
		if err != nil {
			http.Error(w, "invalid paged: want 1 or 0", http.StatusBadRequest)
			return false, nil, false
		}
		paged = value
	}
	if !query.Has("cursor") {
		return paged, nil, true
	}
	if !paged {
		http.Error(w, "cursor requires paged=1", http.StatusBadRequest)
		return false, nil, false
	}
	c, valid := decodeConversationCursor(query.Get("cursor"))
	if !valid {
		http.Error(w, "invalid cursor", http.StatusBadRequest)
		return false, nil, false
	}
	return true, &c, true
}

func encodeConversationCursor(c ConversationCursor) string {
	data, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(data)
}

func decodeConversationCursor(raw string) (ConversationCursor, bool) {
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return ConversationCursor{}, false
	}
	var c ConversationCursor
	if err := json.Unmarshal(data, &c); err != nil || c.ModTime.IsZero() || c.ID == "" {
		return ConversationCursor{}, false
	}
	return c, true
}

// toolParam reads the presence-sensitive ?tool= filter. A present but empty
// value matches no tool, which is not the same as no filter at all.
func toolParam(r *http.Request) *string {
	values, present := r.URL.Query()["tool"]
	if !present {
		return nil
	}
	value := ""
	if len(values) > 0 {
		value = toolNameKey(values[0])
	}
	return &value
}

// Echo the requested skill as applied_skill so clients can confirm filter support.
// Normalize only in storage.
func conversationExecutionParams(w http.ResponseWriter, r *http.Request) (tool, skill *string, ok bool) {
	tool = toolParam(r)
	if r.URL.Query().Has("skill") {
		value := r.URL.Query().Get("skill")
		skill = &value
	}
	if tool != nil && skill != nil {
		http.Error(w, "tool and skill filters are mutually exclusive", http.StatusBadRequest)
		return nil, nil, false
	}
	return tool, skill, true
}

// conversationFacetParams reads ?agent=, ?model=, ?status= and ?subagents=
// into the option fields both conversation endpoints share. status and
// subagents are two independent predicates rather than one enum, because a
// caller can want errored subagent sessions.
func conversationFacetParams(w http.ResponseWriter, r *http.Request) (ConversationListOptions, bool) {
	query := r.URL.Query()
	opts := ConversationListOptions{
		Agent:  query.Get("agent"),
		Model:  query.Get("model"),
		Status: query.Get("status"),
	}
	if opts.Status != "" && opts.Status != "ok" && opts.Status != "err" {
		http.Error(w, `invalid status: want "ok" or "err"`, http.StatusBadRequest)
		return ConversationListOptions{}, false
	}
	if raw := query.Get("subagents"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			http.Error(w, "invalid subagents: want a non-negative integer", http.StatusBadRequest)
			return ConversationListOptions{}, false
		}
		opts.MinSubagents = n
	}
	return opts, true
}

// limitParam reads a ?limit= page size, falling back to def when the
// parameter is absent. A non-positive or unparseable value is a client
// error. ?since= and ?interval= reject a bad value the same way: a client
// that means "everything" passes a large number, not a value the server has
// to guess at.
func limitParam(w http.ResponseWriter, r *http.Request, def int) (int, bool) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return def, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		http.Error(w, "invalid limit: want a positive number", http.StatusBadRequest)
		return 0, false
	}
	return n, true
}

// searchResultLimit caps the number of hits the search endpoint returns
// when the client does not pass a limit. The cap exists to bound the
// response body on stores with thousands of conversations; the viewer
// renders the full list it receives.
const searchResultLimit = DefaultSearchLimit

// handleSearch runs a full-text search across every recorded conversation
// and returns the hits as JSON. Empty/whitespace queries are not an
// error; they yield {"hits":[],"mode":"fts"} so the client can treat "no
// query" the same as "no results" without a special case.
//
// The response carries mode ("fts") so the viewer can show a faint
// backend hint. Semantic search is not wired up in this build, so the
// mode is always "fts".
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	limit := searchResultLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	hits, err := s.storage.SearchConversations(r.Context(), q, limit)
	if err != nil {
		s.logger.Printf("local: search: %v", err)
		http.Error(w, "search: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if hits == nil {
		hits = []SearchHit{}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"hits": hits, "mode": "fts"})
}

// SearchCapabilities is the JSON shape /api/v1/search/capabilities
// returns: whether full-text search is available (always true here),
// whether semantic search is available (not in this build), and a short
// status string the UI can show. The search endpoint always uses FTS.
type SearchCapabilities struct {
	FullText   bool   `json:"fts"`
	Semantic   bool   `json:"semantic"`
	IndexState string `json:"indexState"`
	Status     string `json:"status"`
}

// handleSearchCapabilities reports the search backends available to the
// viewer. Full-text search is always available; semantic search is not
// wired up in this build, so it is reported unavailable.
func (s *Server) handleSearchCapabilities(w http.ResponseWriter, _ *http.Request) {
	s.writeJSON(w, http.StatusOK, SearchCapabilities{
		FullText:   true,
		Semantic:   false,
		IndexState: "unavailable",
		Status:     "Full-text search only",
	})
}

// handleTokenMetrics returns token usage aggregated per bucket and model
// as JSON, for the viewer's token chart. ?since= (RFC 3339) bounds the
// range and ?interval= sets the bucket width in seconds; when the client
// omits the interval the server derives one from the span it found and
// reports it as interval_seconds, which the viewer widens its bars to so a
// server bucket never straddles two of them. ?agent=, ?model=, ?status= and
// ?subagents= select sessions as the conversation endpoints do. An empty
// store returns an empty array, never null.
func (s *Server) handleTokenMetrics(w http.ResponseWriter, r *http.Request) {
	since, before, workspace, ok := metricsPeriodParams(w, r)
	if !ok {
		return
	}
	facets, ok := conversationFacetParams(w, r)
	if !ok {
		return
	}
	var interval time.Duration
	if raw := r.URL.Query().Get("interval"); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds <= 0 {
			http.Error(w, "invalid interval: want a positive number of seconds", http.StatusBadRequest)
			return
		}
		interval = time.Duration(seconds) * time.Second
	}
	branch, repo := branchParam(r), repoParam(r)
	points, used, err := s.storage.TokenUsagePoints(r.Context(), TokenUsageOptions{
		Since: since, Before: before, Workspace: workspace, Branch: branch, Repo: repo, Interval: interval,
		Agent: facets.Agent, Model: facets.Model, Status: facets.Status, MinSubagents: facets.MinSubagents,
	})
	if err != nil {
		s.logger.Printf("local: token metrics: %v", err)
		http.Error(w, "token metrics: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if points == nil {
		points = []TokenUsagePoint{}
	}
	// session_facets_applied tells the viewer this receiver filtered the
	// points by agent, model, status and subagents. An older receiver
	// ignores those parameters and omits the field.
	response := map[string]any{
		"points":                 points,
		"interval_seconds":       int64(used.Seconds()),
		"session_facets_applied": true,
	}
	if branch != nil {
		response["applied_branch"] = *branch
		if repo != nil {
			response["applied_repo"] = *repo
		}
	}
	s.writeJSON(w, http.StatusOK, response)
	s.warmSummariesInBackground()
}

// handleConversationMetrics returns lifetime conversation identity metadata
// with generation-derived analytics clipped to the requested period.
// It reads the same filters as the list endpoint, so a drill-down can show
// exact totals over the set the list is showing. The two differ where a row
// needs a generation inside the period; see ConversationMetrics.
func (s *Server) handleConversationMetrics(w http.ResponseWriter, r *http.Request) {
	limit, ok := limitParam(w, r, conversationListLimit)
	if !ok {
		return
	}
	since, before, workspace, ok := metricsPeriodParams(w, r)
	if !ok {
		return
	}
	facets, ok := conversationFacetParams(w, r)
	if !ok {
		return
	}
	tool, skill, ok := conversationExecutionParams(w, r)
	if !ok {
		return
	}
	order := r.URL.Query().Get("order")
	if order != "" && order != "tokens" {
		http.Error(w, `order must be "tokens"`, http.StatusBadRequest)
		return
	}
	facets.Limit, facets.Since, facets.Before = limit, since, before
	branch, repo := branchParam(r), repoParam(r)
	facets.Workspace, facets.Branch, facets.Repo, facets.Tool, facets.Skill, facets.Order = workspace, branch, repo, tool, skill, order
	rows, matched, aggregate, err := s.storage.ConversationMetrics(r.Context(), facets)
	if err != nil {
		s.logger.Printf("local: conversation metrics: %v", err)
		http.Error(w, "conversation metrics: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if rows == nil {
		rows = []ConversationSummary{}
	}
	response := map[string]any{
		"aggregate":             aggregate,
		"conversations":         rows,
		"matched_conversations": matched,
	}
	if skill != nil {
		response["applied_skill"] = *skill
	}
	if branch != nil {
		response["applied_branch"] = *branch
		if repo != nil {
			response["applied_repo"] = *repo
		}
	}
	s.writeJSON(w, http.StatusOK, response)
	s.warmSummariesInBackground()
}

// branchMergeRow is one BranchAggregate row the viewer asks merge status for.
// Repo only names the row back to the viewer; Workspace and Head are read.
type branchMergeRow struct {
	Name        string `json:"name"`
	Repo        string `json:"repo,omitempty"`
	Workspace   string `json:"workspace,omitempty"`
	Head        string `json:"head,omitempty"`
	MergeStatus string `json:"merge_status,omitempty"`
}

// transcriptRedactor matches email addresses too, because a shared
// transcript names people more often than a tool call does. The cost is
// that it can replace text in prose that only looks like an address.
var transcriptRedactor = redact.NewWithOptions(redact.Options{RedactEmailAddresses: true})

type transcriptMessages struct {
	Messages []string `json:"messages"`
}

// handleRedactTranscript returns the viewer's transcript messages with known
// secrets and email addresses replaced, in request order. The text is only
// held for the request: it is not logged, stored, cached or forwarded, and
// errors never echo it.
func (s *Server) handleRedactTranscript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	body, ok := s.readHookSizedBody(w, r)
	if !ok {
		return
	}
	var req transcriptMessages
	dec := json.NewDecoder(bytes.NewReader(body))
	// The request holds only the text, so session identifiers cannot ride
	// along with it.
	dec.DisallowUnknownFields()
	err := dec.Decode(&req)
	if err == nil {
		_, err = dec.Token()
		if errors.Is(err, io.EOF) {
			err = nil
		} else if err == nil {
			err = errors.New("trailing data")
		}
	}
	if err != nil || req.Messages == nil {
		http.Error(w, `invalid request: want {"messages": [string, ...]}`, http.StatusBadRequest)
		return
	}
	out := transcriptMessages{Messages: make([]string, len(req.Messages))}
	for i, message := range req.Messages {
		out.Messages[i] = transcriptRedactor.Redact(message)
	}
	s.writeJSON(w, http.StatusOK, out)
}

// handleBranchMerges fills git merge status for branch rows the overview
// already has, so the rest of analytics does not wait on git.
func (s *Server) handleBranchMerges(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBranchMergeBodyBytes+1))
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(body) > maxBranchMergeBodyBytes {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	var req struct {
		Branches []branchMergeRow `json:"branches"`
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
	}
	if len(req.Branches) > maxBranchMergeRows {
		http.Error(w, "too many branches", http.StatusBadRequest)
		return
	}
	rows := make([]BranchAggregate, len(req.Branches))
	for i, branch := range req.Branches {
		rows[i] = BranchAggregate{Name: branch.Name, Repo: branch.Repo, Workspace: branch.Workspace, Head: branch.Head}
	}
	annotateBranchMergeStatus(rows)
	out := make([]branchMergeRow, len(rows))
	for i, row := range rows {
		out[i] = branchMergeRow{Name: row.Name, Repo: row.Repo, Workspace: row.Workspace, MergeStatus: row.MergeStatus}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"branches": out})
}

// handleToolMetrics returns period-clipped tool counts and failures per
// matching conversation.
func (s *Server) handleToolMetrics(w http.ResponseWriter, r *http.Request) {
	limit, ok := limitParam(w, r, conversationListLimit)
	if !ok {
		return
	}
	since, before, workspace, ok := metricsPeriodParams(w, r)
	if !ok {
		return
	}
	rows, err := s.storage.ToolUsage(r.Context(), ConversationListOptions{
		Limit: limit, Since: since, Before: before, Workspace: workspace,
	})
	if err != nil {
		s.logger.Printf("local: tool metrics: %v", err)
		http.Error(w, "tool metrics: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if rows == nil {
		rows = []ConversationToolUsage{}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"conversations": rows})
	s.warmSummariesInBackground()
}

func (s *Server) handleSkillsToolsMetrics(w http.ResponseWriter, r *http.Request) {
	since, before, workspace, ok := metricsPeriodParams(w, r)
	if !ok {
		return
	}
	var interval time.Duration
	if raw := r.URL.Query().Get("interval"); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds <= 0 {
			http.Error(w, "invalid interval: want a positive number of seconds", http.StatusBadRequest)
			return
		}
		interval = time.Duration(seconds) * time.Second
	}
	metrics, err := s.storage.SkillsToolsMetrics(r.Context(), ToolAnalyticsOptions{
		Since: since, Before: before, Workspace: workspace, Interval: interval,
	})
	if err != nil {
		s.logger.Printf("local: skills-tools metrics: %v", err)
		http.Error(w, "skills-tools metrics: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.writeJSON(w, http.StatusOK, metrics)
	s.warmSummariesInBackground()
}

// metricsPeriodParams reads the half-open generation-time bounds and the
// presence-sensitive workspace filter shared by all metrics endpoints.
func metricsPeriodParams(w http.ResponseWriter, r *http.Request) (time.Time, time.Time, *string, bool) {
	parse := func(name string) (time.Time, bool) {
		values, present := r.URL.Query()[name]
		if !present {
			return time.Time{}, true
		}
		raw := ""
		if len(values) > 0 {
			raw = values[0]
		}
		value, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			http.Error(w, "invalid "+name+": want an RFC 3339 timestamp", http.StatusBadRequest)
			return time.Time{}, false
		}
		return value, true
	}
	since, ok := parse("since")
	if !ok {
		return time.Time{}, time.Time{}, nil, false
	}
	before, ok := parse("before")
	if !ok {
		return time.Time{}, time.Time{}, nil, false
	}
	var workspace *string
	if values, present := r.URL.Query()["workspace"]; present {
		value := ""
		if len(values) > 0 {
			value = values[0]
		}
		workspace = &value
	}
	return since, before, workspace, true
}

// handleConversationDetail returns the per-conversation generation
// list. 404s when no generations have been recorded for the given id.
func (s *Server) handleConversationDetail(w http.ResponseWriter, r *http.Request, id string) {
	if !validConversationID(id) {
		http.NotFound(w, r)
		return
	}
	detail, err := s.storage.ConversationDetailContext(r.Context(), id)
	if err != nil {
		s.logger.Printf("local: conversation detail %q: %v", id, err)
		http.Error(w, "conversation detail: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if detail == nil {
		http.NotFound(w, r)
		return
	}
	s.writeJSON(w, http.StatusOK, detail)
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "marshal response: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

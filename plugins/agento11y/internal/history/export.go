package history

import (
	"context"
	"errors"
	"log"
	"maps"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/cwdtag"
	"github.com/grafana/agento11y/plugins/agento11y/internal/emit"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/otel"
)

// Metadata keys carried with each backfilled generation. They are the minimal
// remote markers: enough for a dashboard to recognise backfilled and
// approximate data, and nothing more. The detailed per-turn audit stays in the
// local ledger, which is content-free by construction.
const (
	MetaBackfill        = "agento11y.import.backfill"            // always true for an imported turn
	MetaApproximate     = "agento11y.import.approximate"         // any flag below is set
	MetaApproxStartedAt = "agento11y.import.approx_started_at"   // StartedAt was synthesized
	MetaApproxCompleted = "agento11y.import.approx_completed_at" // CompletedAt was synthesized
	MetaApproxUsage     = "agento11y.import.approx_usage"        // token usage was missing or estimated
	MetaMissingModel    = "agento11y.import.missing_model"       // no model name was recoverable
	MetaTruncated       = "agento11y.import.truncated"           // the sanitizer truncated a field
)

// MetaConversationTitle mirrors the conversation title into generation
// metadata, which is where the local viewer reads it from.
//
// The literal is duplicated: internal/local declares the same key for its read
// path and imports this package, so this package cannot import it back.
// TestHistoryConversationTitleKeyMatches in internal/local, which can see both,
// fails if the two ever drift.
const MetaConversationTitle = "agento11y.conversation.title"

// placeholderModelName fills Model.Name when the source recorded none, so the
// export clears SDK validation, which requires both a provider and a name. The
// agent ID fills the provider. A turn with a placeholder model therefore still
// reads as the tool it came from rather than as a generic unknown.
const placeholderModelName = "unknown"

// ForwardMarkerHeader tells the local daemon that a request came from the
// daemon's own machine and must be stored without being relayed to Grafana
// Cloud. [NewTargetExporter] sets it on both export legs of a loopback import.
// That header is why an import stays on the machine whatever the forwarding
// setting says.
//
// The literal is duplicated: internal/local declares the same header for the
// receiving side and imports this package, so this package cannot import it
// back. TestHistoryForwardMarkerHeaderMatches in internal/local, which can see
// both, fails if the two ever drift.
const ForwardMarkerHeader = "X-Agento11y-Local-Forwarded"

// otelInstancePrefix names an import in OTel resource attributes. The suffix is
// a UUID per import: service.instance.id exists to keep concurrent producers on
// one host apart, and a fixed value would collide their cumulative metric
// series.
const otelInstancePrefix = "agento11y-history-import-"

// LiveAgentName returns the product name a live adapter emits for an agent. The
// registered IDs are already those names, so an imported generation carries the
// same identity as a live run that did not rename itself. A live run started
// with AGENTO11Y_AGENT_NAME exports under that name instead, and a backfill
// cannot reconstruct it. An importer that produces a more specific name, such
// as "codex/subagent", keeps it; this is only the default.
func LiveAgentName(id AgentID) string { return string(id) }

// Exporter turns normalized historical generations into backdated generation
// exports and, through the SDK recorder's tracer and meter, backdated OTel
// traces. [RunImport] owns ledger bookkeeping, so the exporter does none.
//
// Recording and delivery are separate: [Exporter.ExportHistoricalGeneration]
// hands a turn to the SDK's export queue, and [Exporter.Flush] confirms the
// queue reached the endpoint. RunImport flushes in batches. A large import
// therefore makes one request per hundred turns rather than one per turn.
type Exporter struct {
	// Target is the resolved destination used for both transport and ledger.
	// NewExporter alone leaves it unset for callers that own client setup.
	Target Target
	// Record validates and enqueues one prepared generation through the SDK
	// recorder. callErr is non-nil for a turn whose source recorded a call
	// failure, so the span and metrics carry an error type. skills are the
	// turn's skill loads, recorded as tool spans under the generation span.
	// NewExporter wires it to emit.Record; tests substitute a stub.
	Record func(ctx context.Context, start agento11y.GenerationStart, gen agento11y.Generation, callErr error, skills []SkillLoad) error
	// Confirm blocks until every generation enqueued so far reached the
	// endpoint. nil skips the confirmation, for a test stub that records into
	// memory and has nothing to deliver.
	Confirm func(ctx context.Context) error
	// ContentCapture is the mode the client exports with. Every source maps a
	// turn at full capture, so prepare drops the working-directory tag when
	// this mode may not carry it (package cwdtag). The zero value exports as
	// metadata_only and drops it too.
	ContentCapture agento11y.ContentCaptureMode
}

// NewExporter builds an Exporter that records through client and confirms
// delivery with client.Flush. The recorder backdates the generation span to the
// generation's StartedAt and CompletedAt, so a client with OTel providers wired
// produces backdated traces.
func NewExporter(client *agento11y.Client) *Exporter {
	return &Exporter{
		Record: func(ctx context.Context, start agento11y.GenerationStart, gen agento11y.Generation, callErr error, skills []SkillLoad) error {
			// Other tool activity lives in the generation's message parts
			// rather than in separate live tool spans. A skill is reported
			// only on a tool span, so a skill load gets one.
			var emitTools func(context.Context)
			if len(skills) > 0 {
				emitTools = func(genCtx context.Context) { recordSkillLoads(genCtx, client, gen, skills) }
			}
			return emit.Record(ctx, client, start, gen, callErr, emitTools)
		},
		Confirm: client.Flush,
	}
}

// endpoint is the generation-export endpoint the target writes to: its own, or
// the configured AGENTO11Y_ENDPOINT. An endpoint without a scheme gets the one
// the SDK would give it, http when AGENTO11Y_INSECURE is set and https
// otherwise, so the forward marker, the ledger and the viewer's offer all
// judge the URL the SDK sends to.
func (t Target) endpoint() string {
	if t.resolved != nil {
		return t.resolved.Endpoint
	}
	endpoint := strings.TrimSpace(t.Endpoint)
	if endpoint == "" {
		endpoint = strings.TrimSpace(envconfig.Getenv("ENDPOINT"))
	}
	if endpoint == "" {
		return ""
	}
	lower := strings.ToLower(endpoint)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		scheme := "https://"
		if envconfig.ParseBool(envconfig.Getenv("INSECURE")) {
			scheme = "http://"
		}
		endpoint = scheme + endpoint
	}
	return endpoint
}

// NewTargetExporter builds the production exporter for an import target.
//
// Endpoint, OTLP endpoint, and headers are passed explicitly rather than
// through the process environment. The local daemon resolves its own Cloud
// forwarding from those same variables, so setting them for the duration of an
// in-process import would change what the daemon forwards while the import
// runs.
func NewTargetExporter(ctx context.Context, target Target, logger *log.Logger) (*Exporter, func(context.Context) error, error) {
	resolved, err := ResolveTarget(target, logger)
	if err != nil {
		return nil, nil, err
	}
	t := resolved.effective()
	var providers *otel.Providers
	if t.OTLPEndpoint != "" {
		providers, err = otel.SetupWithOptions(ctx, otelInstancePrefix+uuid.NewString(), otel.Options{
			GenerationProtocol: t.Protocol,
			Endpoint:           t.OTLPEndpoint,
			Headers:            otlpHeaders(t.OTLPHeaders),
			Lookup:             t.Lookup,
			Getenv:             t.Getenv,
		})
		if err != nil {
			return nil, nil, err
		}
	}
	shutdownProviders := func(ctx context.Context) error {
		if providers == nil {
			return nil
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		return providers.Shutdown(cleanupCtx)
	}
	cfg := agento11y.Config{
		ContentCapture: envconfig.ResolveContentModeValue(logger, "", t.ContentMode),
		Logger:         logger,
		GenerationExport: agento11y.GenerationExportConfig{
			Protocol: t.Protocol,
			Endpoint: emit.ExportEndpointFor(t.Endpoint),
			Insecure: new(strings.HasPrefix(strings.ToLower(t.Endpoint), "http://")),
			Headers:  maps.Clone(t.Headers),
			Auth: agento11y.AuthConfig{
				Mode:          agento11y.ExportAuthModeBasic,
				TenantID:      t.TenantID,
				BasicUser:     t.TenantID,
				BasicPassword: t.AuthToken,
			},
		},
	}
	if envconfig.IsLocalEndpoint(t.Endpoint) {
		// Even placeholder Basic auth is unnecessary on the local receiver.
		cfg.GenerationExport.Auth = agento11y.AuthConfig{Mode: agento11y.ExportAuthModeNone}
	}
	if providers != nil {
		cfg.Tracer = providers.Tracer("agento11y.history")
	}
	if err := emit.ConfigureGenerationTransport(&cfg, providers, t.Protocol); err != nil {
		return nil, nil, errors.Join(err, shutdownProviders(ctx))
	}
	// Spans and generations carry their own timestamps, but a metric point is
	// stamped when it is exported, so recording an imported turn would count
	// weeks of history as usage on the import day. An import records no
	// metrics; dashboards read imported history from its generations.
	client := agento11y.NewClient(emit.WithoutMetrics(cfg))
	cleanup := func(ctx context.Context) error {
		// A cancelled import must still drain the client before its providers.
		// Each stage gets a fresh deadline, so one cannot exhaust the other.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		err := client.Shutdown(cleanupCtx)
		cancel()
		return errors.Join(err, shutdownProviders(ctx))
	}
	exporter := NewExporter(client)
	exporter.Target = resolved
	exporter.ContentCapture = cfg.ContentCapture
	return exporter, cleanup, nil
}

// otlpHeaders returns the header set for the OTLP leg. A non-nil result
// replaces the environment-derived headers and so keeps a Cloud Authorization
// header out of a loopback import. ResolveTarget freezes Cloud headers too.
func otlpHeaders(headers map[string]string) map[string]string {
	if headers == nil {
		return nil
	}
	return maps.Clone(headers)
}

// ExportHistoricalGeneration prepares one turn and hands it to the export
// queue. The turn is not on the wire when this returns; [Exporter.Flush]
// confirms that.
func (e *Exporter) ExportHistoricalGeneration(ctx context.Context, gen HistoricalGeneration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	g := gen // local copy; prepare mutates g.Gen
	e.prepare(&g)
	return e.Record(ctx, generationStart(g.Gen), g.Gen, historicalCallError(g.Gen), g.SkillLoads)
}

// recordSkillLoads records each skill load as a backdated load_skill tool
// span under the generation span in genCtx, shaped like the live hook's. It
// carries no arguments or result: the generation's tool call parts hold those.
func recordSkillLoads(genCtx context.Context, client *agento11y.Client, gen agento11y.Generation, skills []SkillLoad) {
	for _, s := range skills {
		_, rec := client.StartToolExecution(genCtx, agento11y.ToolExecutionStart{
			ToolName:        s.ToolName,
			ToolCallID:      s.CallID,
			ToolType:        "function",
			ConversationID:  gen.ConversationID,
			AgentName:       gen.AgentName,
			AgentVersion:    gen.AgentVersion,
			RequestModel:    gen.Model.Name,
			RequestProvider: gen.Model.Provider,
			StartedAt:       s.StartedAt,
			ExecutionKind:   agento11y.ToolExecutionKindLoadSkill,
			SkillName:       s.SkillName,
		})
		if s.Failed {
			rec.SetExecError(emit.ToolError(""))
		}
		rec.SetResult(agento11y.ToolExecutionEnd{CompletedAt: s.CompletedAt})
		rec.End()
	}
}

// Flush confirms that every turn handed over since the last Flush reached the
// destination. The SDK batches a hundred generations per request and retries a
// failed one with backoff, so this is where a transport failure surfaces.
func (e *Exporter) Flush(ctx context.Context) error {
	if e.Confirm == nil {
		return nil
	}
	return e.Confirm(ctx)
}

// historicalCallError returns a coarse, non-leaking error for a turn whose
// source recorded a call failure, so the recorder stamps an error type on the
// span and the metrics. The sanitized message stays in gen.CallError for the
// exported payload; the span path uses only this sentinel.
func historicalCallError(gen agento11y.Generation) error {
	if strings.TrimSpace(gen.CallError) == "" {
		return nil
	}
	return errHistoricalCall
}

var errHistoricalCall = errors.New("historical_call_error")

// prepare normalizes one historical generation for export in place: it enforces
// live-like agent identity and span shape, fills a placeholder model when the
// source had none, anchors a half-missing timestamp pair, and stamps the
// backfill and quality metadata. After prepare, g.Gen passes SDK validation and
// its span is backdated.
func (e *Exporter) prepare(g *HistoricalGeneration) {
	gen := &g.Gen
	q := &g.Quality

	if gen.AgentName == "" {
		gen.AgentName = LiveAgentName(g.Source.Agent)
	}
	if gen.Mode == "" {
		gen.Mode = agento11y.GenerationModeSync
	}
	if gen.OperationName == "" {
		gen.OperationName = "generateText"
	}
	if gen.ID == "" {
		gen.ID = g.Source.GenerationID()
	}

	// Validation requires both a model provider and a model name. A missing
	// model is filled with a placeholder and flagged.
	if gen.Model.Name == "" {
		gen.Model.Name = placeholderModelName
		q.MissingModel = true
	}
	if gen.Model.Provider == "" {
		gen.Model.Provider = string(g.Source.Agent)
	}

	// Usage with no recorded tokens means the source carried none.
	if gen.Usage == (agento11y.TokenUsage{}) {
		q.ApproxUsage = true
	}

	// The session's working directory usually holds the OS account name, and
	// the source's tag map is not this exporter's to change.
	if _, ok := gen.Tags[cwdtag.Key]; ok && !cwdtag.Allowed(e.ContentCapture) {
		gen.Tags = maps.Clone(gen.Tags)
		delete(gen.Tags, cwdtag.Key)
	}

	e.applyTimestamps(gen, q)
	stampQuality(gen, *q)
}

// applyTimestamps anchors a turn with one missing timestamp and flags the gaps
// in quality.
//
// When exactly one end is missing it is anchored to the known one, producing a
// zero-width span at that instant: leaving one end zero would let the SDK fill
// it with wall-clock now while the other stays historical, giving a span with a
// negative duration.
//
// When both ends are missing, both are left zero for the SDK to fill with now,
// which is a valid, non-backdated span.
func (e *Exporter) applyTimestamps(gen *agento11y.Generation, q *QualityReport) {
	sZero := gen.StartedAt.IsZero()
	cZero := gen.CompletedAt.IsZero()
	if !sZero && !cZero {
		return
	}

	if sZero && cZero {
		q.ApproxStartedAt = true
		q.ApproxCompletedAt = true
		return
	}

	if sZero {
		q.ApproxStartedAt = true
		gen.StartedAt = gen.CompletedAt
	} else {
		q.ApproxCompletedAt = true
		gen.CompletedAt = gen.StartedAt
	}
}

// stampQuality writes the backfill and quality markers into the generation
// metadata. The backfill marker is always set; an approximation flag is set
// only when true, which keeps the payload lean.
func stampQuality(gen *agento11y.Generation, q QualityReport) {
	if gen.Metadata == nil {
		gen.Metadata = map[string]any{}
	}
	if title := strings.TrimSpace(gen.ConversationTitle); title != "" {
		gen.Metadata[MetaConversationTitle] = title
	}
	gen.Metadata[MetaBackfill] = true

	approx := false
	set := func(key string, on bool) {
		if on {
			gen.Metadata[key] = true
			approx = true
		}
	}
	set(MetaApproxStartedAt, q.ApproxStartedAt)
	set(MetaApproxCompleted, q.ApproxCompletedAt)
	set(MetaApproxUsage, q.ApproxUsage)
	set(MetaMissingModel, q.MissingModel)
	set(MetaTruncated, q.Truncated)
	if approx {
		gen.Metadata[MetaApproximate] = true
	}
}

// generationStart projects the request-shaped fields of a normalized generation
// into the recorder seed. The recorder uses StartedAt as the span start time,
// so the seed must carry it for backdating to work.
func generationStart(g agento11y.Generation) agento11y.GenerationStart {
	return agento11y.GenerationStart{
		ID:                  g.ID,
		ConversationID:      g.ConversationID,
		ConversationTitle:   g.ConversationTitle,
		UserID:              g.UserID,
		AgentName:           g.AgentName,
		AgentVersion:        g.AgentVersion,
		Mode:                g.Mode,
		OperationName:       g.OperationName,
		Model:               g.Model,
		SystemPrompt:        g.SystemPrompt,
		Tools:               g.Tools,
		MaxTokens:           g.MaxTokens,
		Temperature:         g.Temperature,
		TopP:                g.TopP,
		ToolChoice:          g.ToolChoice,
		ThinkingEnabled:     g.ThinkingEnabled,
		ParentGenerationIDs: g.ParentGenerationIDs,
		EffectiveVersion:    g.EffectiveVersion,
		Tags:                g.Tags,
		Metadata:            g.Metadata,
		StartedAt:           g.StartedAt,
	}
}

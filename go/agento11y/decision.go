package agento11y

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// DecisionQuestionType is the answer type of one decision question.
//
// Decisions are experimental. See FeatureDecisions.
type DecisionQuestionType string

const (
	// DecisionPredicate is a true or false question with p(true).
	DecisionPredicate DecisionQuestionType = "predicate"
	// DecisionChoice picks one label from 2 to 255 declared options.
	DecisionChoice DecisionQuestionType = "choice"
	// DecisionScore picks a level on a declared scale of 2 to 255 levels.
	DecisionScore DecisionQuestionType = "score"
)

// DecisionQuestionRole says how a question contributes to the decision.
type DecisionQuestionRole string

const (
	// DecisionRolePrimary marks a question whose answer drives the decision.
	// It is the default. The first primary question is the headline answer.
	DecisionRolePrimary DecisionQuestionRole = "primary"
	// DecisionRoleShadow marks a question asked for comparison only.
	DecisionRoleShadow DecisionQuestionRole = "shadow"
	// DecisionRoleAuxiliary marks a supporting question.
	DecisionRoleAuxiliary DecisionQuestionRole = "auxiliary"
)

// DecisionAnsweredBy says what produced the final answers of a decision.
type DecisionAnsweredBy string

const (
	// DecisionAnsweredByModel means the decision model answered. It needs at
	// least one valid result; without one the decision is invalid.
	DecisionAnsweredByModel DecisionAnsweredBy = "model"
	// DecisionAnsweredByFallback means another model answered because the
	// decision model failed or timed out. Record the fallback call as a child
	// generation through the context that StartDecision returns. Like model, it
	// needs at least one valid result.
	DecisionAnsweredByFallback DecisionAnsweredBy = "fallback"
	// DecisionAnsweredByPolicy means application code decided without a model.
	// Results are optional: a policy decision may record only the outcome.
	DecisionAnsweredByPolicy DecisionAnsweredBy = "policy"
	// DecisionAnsweredByCache means a cached answer was reused. Results are
	// optional.
	DecisionAnsweredByCache DecisionAnsweredBy = "cache"
	// DecisionAnsweredByNone means nothing answered. The span status is ERROR,
	// and error.type comes from the call error, or is decision_incomplete.
	DecisionAnsweredByNone DecisionAnsweredBy = "none"
)

// DecisionQuestion declares one question of a decision.
//
// Key, Type, Role, Subject, labels, Threshold, Optional, and Condition are
// metadata and are sent in every content capture mode. Labels end up in
// metric attributes and storage, so they must not hold user content.
type DecisionQuestion struct {
	// Key identifies the question. Pattern ^[a-z0-9][a-z0-9_.-]{0,63}$.
	Key string
	// Type is the answer type.
	Type DecisionQuestionType
	// Role defaults to DecisionRolePrimary.
	Role DecisionQuestionRole
	// Subject names the candidate a per-candidate question is about. The pair
	// (Key, Subject) must be unique in a decision.
	Subject string
	// Options lists 2 to 255 unique labels of a choice question.
	Options []string
	// Levels lists 2 to 255 unique labels of a score question, lowest first.
	Levels []string
	// Threshold is the p(true) cut-off of a predicate question, from 0 to 1.
	Threshold *float64
	// Optional means the question may have no answer without being an error.
	Optional bool
	// Condition names the low-cardinality condition under which the question
	// is asked.
	Condition string
	// Prompt is content. It is dropped under metadata-only capture.
	Prompt string
}

// DecisionStart describes a decision call when it begins.
type DecisionStart struct {
	// ID is the unique decision id, 1 to 128 printable ASCII characters. The
	// SDK generates a UUIDv7 when it is empty.
	ID string
	// Name is the low-cardinality logical name, for example agent.followup_gate.
	// Required. Pattern ^[a-z0-9][a-z0-9_.:-]*$, at most 128 characters.
	Name string
	// Version is the version of the decision definition.
	Version string
	// CorrelationID joins the decision to later work and outcomes.
	CorrelationID string
	// ConversationID is optional. Empty reads the context value, if any.
	ConversationID string
	// AgentName falls back to the context value, then Config.AgentName.
	AgentName string
	// AgentVersion falls back to the context value, then Config.AgentVersion.
	AgentVersion string
	// Provider is the decision provider, for example openai. Required.
	Provider string
	// Model is the requested decision model.
	Model string
	// Questions lists 1 to 32 questions in declared order.
	Questions []DecisionQuestion
	// Input is content. The SDK truncates it to 64 KiB and drops it under
	// metadata-only capture.
	Input string
	// Tags are up to 32 string pairs, sent as agento11y.decision.tags.
	Tags map[string]string
	// ContentCapture overrides the client content capture mode.
	ContentCapture ContentCaptureMode
	// StartedAt defaults to the client clock.
	StartedAt time.Time
}

// DecisionResult is the answer to one question.
//
// Set the field that matches the question type: Bool for a predicate, Choice
// for a choice, and Level (with optional Score) for a score. Skipped and
// refused results carry no answer fields.
type DecisionResult struct {
	// Key and Subject select the question.
	Key     string
	Subject string
	// Bool is the predicate answer.
	Bool *bool
	// Choice is the chosen option label.
	Choice string
	// Score is the expected zero-based level index of a score answer.
	Score *float64
	// Level is the zero-based index of the most likely score level.
	Level *int
	// Probability is p(true) for a predicate, the probability of Choice, or
	// the probability of Level. From 0 to 1.
	Probability *float64
	// Distribution maps declared labels to probabilities. Predicates use the
	// keys "true" and "false". The values must sum to 0.98 to 1.02.
	Distribution map[string]float64
	// Skipped means the question was not asked.
	Skipped bool
	// SkipReason is a low-cardinality reason for Skipped.
	SkipReason string
	// Refused means the model refused to answer.
	Refused bool
	// Refusal is content: the refusal text.
	Refusal string
	// Reasoning is content.
	Reasoning string
}

// DecisionEnd describes the final answers of a decision.
type DecisionEnd struct {
	// Results holds one entry per asked question.
	Results []DecisionResult
	// AnsweredBy defaults to model when a valid result exists, else none.
	AnsweredBy DecisionAnsweredBy
	// Outcome is the application's final decision, if known.
	Outcome string
	// ReasonCode is a low-cardinality reason, for example timeout_fallback.
	ReasonCode string
	// ResponseModel is the model that answered; for a fallback answer, the
	// fallback model.
	ResponseModel string
	// ResponseID is the provider response id, if any.
	ResponseID string
	// Usage is the token usage of the call that answered, if known.
	Usage TokenUsage
	// CompletedAt defaults to the client clock at End.
	CompletedAt time.Time
}

// DecisionOutcome is an outcome of a decision that is known later.
type DecisionOutcome struct {
	// DecisionID, Name, and Outcome are required.
	DecisionID string
	Name       string
	Outcome    string
	// ReasonCode is an optional low-cardinality reason.
	ReasonCode string
	// CorrelationID is optional.
	CorrelationID string
	// Value is an optional numeric outcome.
	Value *float64
	// DecisionSpan links the outcome span to the decision span when valid.
	DecisionSpan trace.SpanContext
	// At defaults to the client clock.
	At time.Time
}

// DecisionRecorder records one decision span. Use Client.StartDecision.
//
// All methods are safe to call on a nil or no-op recorder and from several
// goroutines.
type DecisionRecorder struct {
	client      *Client
	ctx         context.Context
	span        trace.Span
	id          string
	seed        DecisionStart
	plan        decisionPlan
	startedAt   time.Time
	tags        map[string]string // client tags merged with the start context tags
	redact      bool
	truncated   bool
	tooLarge    bool
	startErr    error
	spanContext trace.SpanContext

	mu        sync.Mutex
	ended     bool
	callErr   error
	end       DecisionEnd
	hasResult bool
	finalErr  error
}

const (
	spanAttrRecord                 = "agento11y.record"
	spanAttrDecisionID             = "agento11y.decision.id"
	spanAttrDecisionName           = "agento11y.decision.name"
	spanAttrDecisionVersion        = "agento11y.decision.version"
	spanAttrDecisionCorrelationID  = "agento11y.decision.correlation_id"
	spanAttrDecisionAnsweredBy     = "agento11y.decision.answered_by"
	spanAttrDecisionOutcome        = "agento11y.decision.outcome"
	spanAttrDecisionReasonCode     = "agento11y.decision.reason_code"
	spanAttrDecisionQuestions      = "agento11y.decision.questions"
	spanAttrDecisionResults        = "agento11y.decision.results"
	spanAttrDecisionInput          = "agento11y.decision.input"
	spanAttrDecisionTruncated      = "agento11y.decision.truncated"
	spanAttrDecisionTags           = "agento11y.decision.tags"
	spanAttrDecisionOutcomeOf      = "agento11y.decision.outcome_of"
	spanAttrDecisionOutcomeValue   = "agento11y.decision.outcome.value"
	spanAttrLinkType               = "agento11y.link.type"
	metricAttrDecisionQuestionKey  = "agento11y.decision.question.key"
	metricAttrDecisionQuestionType = "agento11y.decision.question.type"
	metricAttrDecisionQuestionRole = "agento11y.decision.question.role"
	metricAttrDecisionAnswer       = "agento11y.decision.answer"

	metricDecisionAnswers     = "agento11y.decision.answers"
	metricDecisionProbability = "agento11y.decision.answer.probability"
	metricDecisionOutcomes    = "agento11y.decision.outcomes"

	decisionOperationName  = "decision"
	decisionOutcomeSpan    = "decision_outcome"
	decisionLinkDecidedBy  = "decided_by"
	decisionLinkOutcomeOf  = "outcome_of"
	decisionMaxQuestions   = 32
	decisionMaxLabels      = 255
	decisionMaxLabelRunes  = 64
	decisionMaxIDLen       = 128
	decisionMaxSubject     = 128
	decisionMaxTags        = 32
	decisionMaxJSONBytes   = 32 << 10
	decisionMaxInputBytes  = 64 << 10
	decisionMetricMaxLabel = 32

	decisionErrInvalid    = "decision_invalid"
	decisionErrTooLarge   = "decision_too_large"
	decisionErrIncomplete = "decision_incomplete"
)

// decisionProbabilityBuckets is the bucket advice for
// agento11y.decision.answer.probability.
var decisionProbabilityBuckets = []float64{0.05, 0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8, 0.9, 0.95, 0.99}

var (
	decisionNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.:-]*$`)
	decisionKeyPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)
)

type decisionQuestion struct {
	DecisionQuestion
	labels []string
}

type decisionPlan struct {
	name       string
	questions  []decisionQuestion
	primary    int
	tags       map[string]string
	questionsJ string
}

// StartDecision starts a decision span and returns a context for the decision
// call. Decisions are experimental: without the experimental opt-in it returns
// a no-op recorder whose Err returns ErrExperimentalFeatureDisabled.
//
// Invalid start input never stops the recording. The SDK drops the invalid
// part, records error.type=decision_invalid, and Err returns an error that
// wraps ErrDecisionInvalid.
//
// Start a fallback generation with the returned context so it becomes a child
// of the decision span.
func (c *Client) StartDecision(ctx context.Context, start DecisionStart) (context.Context, *DecisionRecorder) {
	if c == nil {
		return ctx, &DecisionRecorder{}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.RequireExperimental(FeatureDecisions); err != nil {
		return ctx, &DecisionRecorder{finalErr: err}
	}

	seed := normalizeDecisionStart(start)
	if seed.ConversationID == "" {
		if id, ok := ConversationIDFromContext(ctx); ok {
			seed.ConversationID = strings.TrimSpace(id)
		}
	}
	if seed.AgentName == "" {
		if name, ok := AgentNameFromContext(ctx); ok {
			seed.AgentName = strings.TrimSpace(name)
		}
	}
	if seed.AgentName == "" {
		seed.AgentName = strings.TrimSpace(c.config.AgentName)
	}
	if seed.AgentVersion == "" {
		if version, ok := AgentVersionFromContext(ctx); ok {
			seed.AgentVersion = strings.TrimSpace(version)
		}
	}
	if seed.AgentVersion == "" {
		seed.AgentVersion = strings.TrimSpace(c.config.AgentVersion)
	}
	startedAt := seed.StartedAt
	if startedAt.IsZero() {
		startedAt = c.now()
	}
	startedAt = startedAt.UTC()

	var errs []error
	id := seed.ID
	if id != "" && !validDecisionID(id) {
		errs = append(errs, fmt.Errorf("id must be 1 to %d printable ASCII characters", decisionMaxIDLen))
		id = ""
	}
	if id == "" {
		id = newUUIDv7(startedAt)
	}
	plan, planErrs := planDecision(seed)
	errs = append(errs, planErrs...)
	if seed.Provider == "" {
		errs = append(errs, errors.New("provider is required"))
	}

	// Same precedence as tool executions: the per-call mode, then the mode of
	// the parent generation in ctx, then the resolver and the client default.
	resolverMode := callContentCaptureResolver(ctx, c.config.ContentCaptureResolver, nil)
	clientDefault := resolveContentCaptureMode(resolverMode, c.config.ContentCapture)
	ctxMode, ctxSet := contentCaptureModeFromContext(ctx)
	mode := c.resolveOTelContentCaptureMode(resolveToolContentCaptureMode(seed.ContentCapture, ctxMode, ctxSet, clientDefault))
	redact := mode == ContentCaptureModeMetadataOnly || mode == ContentCaptureModeFullWithMetadataSpans

	// Context tags (WithTag/WithTags) apply as they do for generations and tool executions.
	tags := mergeTags(c.config.Tags, TagsFromContext(ctx))
	rec := &DecisionRecorder{client: c, id: id, seed: seed, plan: plan, startedAt: startedAt, redact: redact, tags: tags}
	if len(plan.questions) > 0 {
		questions := encodeDecisionQuestions(plan.questions, !redact)
		if len(questions) > decisionMaxJSONBytes && !redact {
			stripped := encodeDecisionQuestions(plan.questions, false)
			rec.truncated = len(stripped) < len(questions)
			questions = stripped
		}
		if len(questions) > decisionMaxJSONBytes {
			rec.tooLarge = true
		} else {
			rec.plan.questionsJ = questions
		}
	}
	if len(errs) > 0 {
		rec.startErr = fmt.Errorf("%w: %w", ErrDecisionInvalid, errors.Join(errs...))
	}
	if c.config.Debug != nil && *c.config.Debug && len(plan.questions) > 0 && !hasPrimaryQuestion(plan.questions) {
		c.config.Logger.Printf("agento11y: decision %q has no primary question; the first question is the headline answer", plan.name)
	}

	attrs := rec.startAttributes()
	tracer := c.tracer
	if tracer == nil {
		tracer = otel.Tracer(instrumentationName)
	}
	callCtx, span := tracer.Start(ctx, decisionSpanName(seed.Model, plan.name),
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithTimestamp(startedAt),
		trace.WithAttributes(attrs...),
	)
	setSpanTagAttributes(span, tags)
	rec.ctx = callCtx
	rec.span = span
	rec.spanContext = span.SpanContext()
	return callCtx, rec
}

// ID returns the decision id: the caller's id, or the generated UUIDv7.
func (r *DecisionRecorder) ID() string {
	if r == nil {
		return ""
	}
	return r.id
}

// SpanContext returns the decision span context. Keep it with the decision id
// to link later work and outcomes to the decision span.
func (r *DecisionRecorder) SpanContext() trace.SpanContext {
	if r == nil {
		return trace.SpanContext{}
	}
	return r.spanContext
}

// Link returns a decided_by link to this decision for work that it starts.
func (r *DecisionRecorder) Link() trace.Link {
	return DecisionLink(r.ID(), r.SpanContext())
}

// DecisionLink returns a span link for work that starts because of a decision.
// The link carries agento11y.link.type=decided_by and agento11y.decision.id.
// Pass it to trace.WithLinks when the work starts, also in another trace.
func DecisionLink(decisionID string, sc trace.SpanContext) trace.Link {
	return trace.Link{
		SpanContext: sc,
		Attributes: []attribute.KeyValue{
			attribute.String(spanAttrLinkType, decisionLinkDecidedBy),
			attribute.String(spanAttrDecisionID, strings.TrimSpace(decisionID)),
		},
	}
}

// SetCallError records the error of the decision call. It never puts the
// error message in attributes. When no answer follows, error.type comes from
// the error: timeout, canceled, or the SDK error classifier.
func (r *DecisionRecorder) SetCallError(err error) {
	if r == nil || err == nil {
		return
	}
	r.mu.Lock()
	r.callErr = err
	r.mu.Unlock()
}

// SetResult stores the final answers. A later call replaces an earlier one.
func (r *DecisionRecorder) SetResult(end DecisionEnd) {
	if r == nil {
		return
	}
	end.Results = slices.Clone(end.Results)
	for i := range end.Results {
		res := &end.Results[i]
		res.Bool = clonePtr(res.Bool)
		res.Score = clonePtr(res.Score)
		res.Level = clonePtr(res.Level)
		res.Probability = clonePtr(res.Probability)
		res.Distribution = maps.Clone(res.Distribution)
	}
	r.mu.Lock()
	r.end = end
	r.hasResult = true
	r.mu.Unlock()
}

// Err returns the validation error after End, or the experimental-disabled
// error of a no-op recorder. Call errors are not returned.
func (r *DecisionRecorder) Err() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.finalErr
}

// End finishes the decision span and records the decision metrics. End is
// idempotent. Without SetResult or SetCallError it records answered_by=none,
// status ERROR, and error.type=decision_incomplete.
func (r *DecisionRecorder) End() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.ended || r.span == nil || r.client == nil {
		r.ended = true
		r.mu.Unlock()
		return
	}
	r.ended = true
	callErr := r.callErr
	end := r.end
	hasResult := r.hasResult
	r.mu.Unlock()

	c := r.client
	completedAt := end.CompletedAt
	if completedAt.IsZero() {
		completedAt = c.now()
	}
	completedAt = completedAt.UTC()

	var errs []error
	results, resultErrs, primaryInvalid := validateDecisionResults(r.plan, end.Results)
	errs = append(errs, resultErrs...)

	answeredBy := DecisionAnsweredBy(strings.TrimSpace(string(end.AnsweredBy)))
	if hasResult && answeredBy != "" && !validAnsweredBy(answeredBy) {
		errs = append(errs, fmt.Errorf("unknown answered_by %q", answeredBy))
		answeredBy = ""
	}
	if !hasResult || answeredBy == "" {
		answeredBy = DecisionAnsweredByNone
		if len(results) > 0 {
			answeredBy = DecisionAnsweredByModel
		}
	}
	// A model or fallback answer must carry results; a successful
	// decision span without them is incomplete. Policy and cache answers may
	// record only the outcome.
	missingResults := len(results) == 0 &&
		(answeredBy == DecisionAnsweredByModel || answeredBy == DecisionAnsweredByFallback)
	if missingResults {
		errs = append(errs, fmt.Errorf("answered_by %s needs at least one valid result", answeredBy))
	}
	outcome := validLowName(strings.TrimSpace(end.Outcome), "outcome", &errs)
	reasonCode := validLowName(strings.TrimSpace(end.ReasonCode), "reason_code", &errs)

	attrs := []attribute.KeyValue{attribute.String(spanAttrDecisionAnsweredBy, string(answeredBy))}
	tooLarge := r.tooLarge
	truncated := r.truncated
	if len(results) > 0 && !tooLarge {
		encoded := encodeDecisionResults(r.plan, results, !r.redact)
		if len(encoded) > decisionMaxJSONBytes && !r.redact {
			stripped := encodeDecisionResults(r.plan, results, false)
			truncated = truncated || len(stripped) < len(encoded)
			encoded = stripped
		}
		if len(encoded) > decisionMaxJSONBytes {
			tooLarge = true
		} else {
			attrs = append(attrs, attribute.String(spanAttrDecisionResults, encoded))
		}
	}
	if truncated {
		attrs = append(attrs, attribute.Bool(spanAttrDecisionTruncated, true))
	}
	if outcome != "" {
		attrs = append(attrs, attribute.String(spanAttrDecisionOutcome, outcome))
	}
	if reasonCode != "" {
		attrs = append(attrs, attribute.String(spanAttrDecisionReasonCode, reasonCode))
	}
	if v := strings.TrimSpace(end.ResponseModel); v != "" {
		attrs = append(attrs, attribute.String(spanAttrResponseModel, v))
	}
	if v := strings.TrimSpace(end.ResponseID); v != "" {
		attrs = append(attrs, attribute.String(spanAttrResponseID, v))
	}
	if end.Usage.InputTokens != 0 {
		attrs = append(attrs, attribute.Int64(spanAttrInputTokens, end.Usage.InputTokens))
	}
	if end.Usage.OutputTokens != 0 {
		attrs = append(attrs, attribute.Int64(spanAttrOutputTokens, end.Usage.OutputTokens))
	}

	errorType := ""
	switch {
	case tooLarge:
		errorType = decisionErrTooLarge
		errs = append(errs, fmt.Errorf("questions or results exceed %d bytes", decisionMaxJSONBytes))
	case r.startErr != nil || primaryInvalid || missingResults:
		errorType = decisionErrInvalid
	case answeredBy == DecisionAnsweredByNone && callErr != nil:
		errorType = decisionCallErrorType(callErr)
	case answeredBy == DecisionAnsweredByNone:
		errorType = decisionErrIncomplete
	}
	if errorType != "" {
		attrs = append(attrs, attribute.String(spanAttrErrorType, errorType))
	}
	r.span.SetAttributes(attrs...)
	if callErr != nil && !r.redact {
		r.span.RecordError(callErr)
	}
	if errorType != "" {
		r.span.SetStatus(codes.Error, errorType)
	}

	c.recordDecisionMetrics(r.ctx, r, results, answeredBy, outcome, reasonCode, errorType, end.Usage, completedAt)
	r.span.End(trace.WithTimestamp(completedAt))

	var finalErr error
	if len(errs) > 0 || r.startErr != nil {
		if r.startErr != nil {
			errs = append([]error{r.startErr}, errs...)
		}
		finalErr = errors.Join(errs...)
		if !errors.Is(finalErr, ErrDecisionInvalid) {
			finalErr = fmt.Errorf("%w: %w", ErrDecisionInvalid, finalErr)
		}
	}
	r.mu.Lock()
	r.finalErr = finalErr
	r.mu.Unlock()
}

// RecordDecisionOutcome records a zero-duration decision outcome span and
// counts the outcome. It returns an error only when the outcome is invalid
// (wrapping ErrDecisionInvalid) or decisions are not enabled; then nothing is
// recorded.
func (c *Client) RecordDecisionOutcome(ctx context.Context, outcome DecisionOutcome) error {
	if c == nil {
		return ErrNilClient
	}
	if err := c.RequireExperimental(FeatureDecisions); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	decisionID := strings.TrimSpace(outcome.DecisionID)
	name := strings.TrimSpace(outcome.Name)
	value := strings.TrimSpace(outcome.Outcome)
	reasonCode := strings.TrimSpace(outcome.ReasonCode)
	var errs []error
	if !validDecisionID(decisionID) {
		errs = append(errs, fmt.Errorf("decision id must be 1 to %d printable ASCII characters", decisionMaxIDLen))
	}
	if !validDecisionName(name) {
		errs = append(errs, fmt.Errorf("invalid decision name %q", name))
	}
	if !validLowNameValue(value) {
		errs = append(errs, fmt.Errorf("invalid outcome %q", value))
	}
	if reasonCode != "" && !validLowNameValue(reasonCode) {
		errs = append(errs, fmt.Errorf("invalid reason_code %q", reasonCode))
	}
	if outcome.Value != nil && !isFinite(*outcome.Value) {
		errs = append(errs, errors.New("outcome value must be finite"))
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w: %w", ErrDecisionInvalid, errors.Join(errs...))
	}

	at := outcome.At
	if at.IsZero() {
		at = c.now()
	}
	at = at.UTC()
	attrs := []attribute.KeyValue{
		attribute.String(spanAttrRecord, "true"),
		attribute.String(sdkMetadataKeyName, sdkName),
		attribute.String(spanAttrDecisionOutcomeOf, decisionID),
		attribute.String(spanAttrDecisionName, name),
		attribute.String(spanAttrDecisionOutcome, value),
	}
	if reasonCode != "" {
		attrs = append(attrs, attribute.String(spanAttrDecisionReasonCode, reasonCode))
	}
	if v := strings.TrimSpace(outcome.CorrelationID); v != "" {
		attrs = append(attrs, attribute.String(spanAttrDecisionCorrelationID, v))
	}
	if outcome.Value != nil {
		attrs = append(attrs, attribute.Float64(spanAttrDecisionOutcomeValue, *outcome.Value))
	}
	opts := []trace.SpanStartOption{
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithTimestamp(at),
		trace.WithAttributes(attrs...),
	}
	if outcome.DecisionSpan.IsValid() {
		opts = append(opts, trace.WithLinks(trace.Link{
			SpanContext: outcome.DecisionSpan,
			Attributes: []attribute.KeyValue{
				attribute.String(spanAttrLinkType, decisionLinkOutcomeOf),
				attribute.String(spanAttrDecisionID, decisionID),
			},
		}))
	}
	tracer := c.tracer
	if tracer == nil {
		tracer = otel.Tracer(instrumentationName)
	}
	spanCtx, span := tracer.Start(ctx, decisionOutcomeSpan+" "+name, opts...)
	tags := mergeTags(c.config.Tags, TagsFromContext(ctx))
	setSpanTagAttributes(span, tags)
	c.recordDecisionOutcomeMetric(spanCtx, metricTagAttributes(tags), name, value, reasonCode)
	span.End(trace.WithTimestamp(at))
	return nil
}

func (r *DecisionRecorder) startAttributes() []attribute.KeyValue {
	seed := r.seed
	attrs := []attribute.KeyValue{
		attribute.String(spanAttrOperationName, decisionOperationName),
		attribute.String(spanAttrRecord, "true"),
		attribute.String(sdkMetadataKeyName, sdkName),
		attribute.String(spanAttrDecisionID, r.id),
	}
	optional := []struct{ key, value string }{
		{spanAttrDecisionName, r.plan.name},
		{spanAttrDecisionVersion, seed.Version},
		{spanAttrDecisionCorrelationID, seed.CorrelationID},
		{spanAttrProviderName, seed.Provider},
		{spanAttrRequestModel, seed.Model},
		{spanAttrConversationID, seed.ConversationID},
		{spanAttrAgentName, seed.AgentName},
		{spanAttrAgentVersion, seed.AgentVersion},
		{spanAttrDecisionQuestions, r.plan.questionsJ},
	}
	for _, kv := range optional {
		if kv.value != "" {
			attrs = append(attrs, attribute.String(kv.key, kv.value))
		}
	}
	if len(r.plan.tags) > 0 {
		attrs = append(attrs, attribute.String(spanAttrDecisionTags, encodeDecisionTags(r.plan.tags)))
	}
	if seed.Input != "" && !r.redact {
		input := truncateUTF8Bytes(seed.Input, decisionMaxInputBytes)
		if len(input) < len(seed.Input) {
			r.truncated = true
		}
		attrs = append(attrs, attribute.String(spanAttrDecisionInput, input))
	}
	if r.truncated {
		attrs = append(attrs, attribute.Bool(spanAttrDecisionTruncated, true))
	}
	if r.startErr != nil {
		attrs = append(attrs, attribute.String(spanAttrErrorType, decisionErrInvalid))
	}
	return attrs
}

func normalizeDecisionStart(start DecisionStart) DecisionStart {
	seed := start
	for _, field := range []*string{
		&seed.ID, &seed.Name, &seed.Version, &seed.CorrelationID, &seed.ConversationID,
		&seed.AgentName, &seed.AgentVersion, &seed.Provider, &seed.Model,
	} {
		*field = strings.TrimSpace(*field)
	}
	seed.Questions = slices.Clone(start.Questions)
	for i := range seed.Questions {
		seed.Questions[i].Options = slices.Clone(seed.Questions[i].Options)
		seed.Questions[i].Levels = slices.Clone(seed.Questions[i].Levels)
		if seed.Questions[i].Threshold != nil {
			seed.Questions[i].Threshold = new(*seed.Questions[i].Threshold)
		}
	}
	seed.Tags = maps.Clone(start.Tags)
	return seed
}

func planDecision(seed DecisionStart) (decisionPlan, []error) {
	var errs []error
	plan := decisionPlan{}
	if validDecisionName(seed.Name) {
		plan.name = seed.Name
	} else {
		errs = append(errs, fmt.Errorf("invalid decision name %q", seed.Name))
	}
	if len(seed.Questions) == 0 {
		errs = append(errs, errors.New("at least one question is required"))
	}
	seen := map[[2]string]bool{}
	for i, q := range seed.Questions {
		if len(plan.questions) == decisionMaxQuestions {
			errs = append(errs, fmt.Errorf("at most %d questions are allowed", decisionMaxQuestions))
			break
		}
		if err := validateDecisionQuestion(&q); err != nil {
			errs = append(errs, fmt.Errorf("question %d: %w", i, err))
			continue
		}
		id := [2]string{q.Key, q.Subject}
		if seen[id] {
			errs = append(errs, fmt.Errorf("question %d: duplicate key %q and subject %q", i, q.Key, q.Subject))
			continue
		}
		seen[id] = true
		labels := q.Options
		if q.Type == DecisionScore {
			labels = q.Levels
		}
		plan.questions = append(plan.questions, decisionQuestion{DecisionQuestion: q, labels: labels})
	}
	for i, q := range plan.questions {
		if q.Role == DecisionRolePrimary {
			plan.primary = i
			break
		}
	}
	if len(seed.Tags) > 0 {
		keys := make([]string, 0, len(seed.Tags))
		trimmed := map[string]string{}
		for k, v := range seed.Tags {
			if key := strings.TrimSpace(k); key != "" {
				trimmed[key] = strings.TrimSpace(v)
			}
		}
		for k := range trimmed {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		if len(keys) > decisionMaxTags {
			errs = append(errs, fmt.Errorf("at most %d tags are allowed", decisionMaxTags))
			keys = keys[:decisionMaxTags]
		}
		plan.tags = map[string]string{}
		for _, k := range keys {
			plan.tags[k] = trimmed[k]
		}
	}
	return plan, errs
}

func validateDecisionQuestion(q *DecisionQuestion) error {
	if !decisionKeyPattern.MatchString(q.Key) {
		return fmt.Errorf("invalid key %q", q.Key)
	}
	if q.Subject != "" && utf8.RuneCountInString(q.Subject) > decisionMaxSubject {
		return fmt.Errorf("subject longer than %d characters", decisionMaxSubject)
	}
	if q.Role == "" {
		q.Role = DecisionRolePrimary
	}
	switch q.Role {
	case DecisionRolePrimary, DecisionRoleShadow, DecisionRoleAuxiliary:
	default:
		return fmt.Errorf("unknown role %q", q.Role)
	}
	switch q.Type {
	case DecisionPredicate:
		if len(q.Options) > 0 || len(q.Levels) > 0 {
			return errors.New("a predicate has no options or levels")
		}
		if q.Threshold != nil && !isProbability(*q.Threshold) {
			return errors.New("threshold must be from 0 to 1")
		}
	case DecisionChoice, DecisionScore:
		labels, other := q.Options, q.Levels
		if q.Type == DecisionScore {
			labels, other = q.Levels, q.Options
		}
		if len(other) > 0 || q.Threshold != nil {
			return fmt.Errorf("a %s question has only its own labels", q.Type)
		}
		if err := validateDecisionLabels(labels); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown type %q", q.Type)
	}
	if q.Condition != "" && !validLowNameValue(q.Condition) {
		return fmt.Errorf("invalid condition %q", q.Condition)
	}
	return nil
}

func validateDecisionLabels(labels []string) error {
	if len(labels) < 2 || len(labels) > decisionMaxLabels {
		return fmt.Errorf("2 to %d labels are required, got %d", decisionMaxLabels, len(labels))
	}
	seen := make(map[string]bool, len(labels))
	for _, label := range labels {
		if n := utf8.RuneCountInString(label); n == 0 || n > decisionMaxLabelRunes {
			return fmt.Errorf("label %q must be 1 to %d characters", label, decisionMaxLabelRunes)
		}
		if seen[label] {
			return fmt.Errorf("duplicate label %q", label)
		}
		seen[label] = true
	}
	return nil
}

type decisionAnswer struct {
	DecisionResult
	question int
}

func validateDecisionResults(plan decisionPlan, results []DecisionResult) ([]decisionAnswer, []error, bool) {
	var (
		out  []decisionAnswer
		errs []error
		seen = map[[2]string]bool{}
	)
	index := make(map[[2]string]int, len(plan.questions))
	for i, q := range plan.questions {
		index[[2]string{q.Key, q.Subject}] = i
	}
	primaryValid := false
	for i, res := range results {
		id := [2]string{res.Key, res.Subject}
		qi, ok := index[id]
		var err error
		switch {
		case !ok:
			err = fmt.Errorf("no question with key %q and subject %q", res.Key, res.Subject)
		case seen[id]:
			err = fmt.Errorf("duplicate result for key %q and subject %q", res.Key, res.Subject)
		default:
			err = validateDecisionResult(plan.questions[qi], &res)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("result %d: %w", i, err))
			continue
		}
		seen[id] = true
		if qi == plan.primary {
			primaryValid = true
		}
		out = append(out, decisionAnswer{DecisionResult: res, question: qi})
	}
	// An optional primary question may stay unanswered.
	primaryInvalid := len(results) > 0 && len(plan.questions) > 0 && !primaryValid &&
		!plan.questions[plan.primary].Optional
	if primaryInvalid {
		q := plan.questions[plan.primary]
		errs = append(errs, fmt.Errorf("no valid result for primary question %q (subject %q)", q.Key, q.Subject))
	}
	return out, errs, primaryInvalid
}

func validateDecisionResult(q decisionQuestion, res *DecisionResult) error {
	if res.Refusal != "" {
		res.Refused = true
	}
	hasAnswer := res.Bool != nil || res.Choice != "" || res.Score != nil || res.Level != nil ||
		res.Probability != nil || len(res.Distribution) > 0
	if res.Skipped || res.Refused {
		if res.Skipped && res.Refused {
			return errors.New("a result cannot be both skipped and refused")
		}
		if hasAnswer {
			return errors.New("a skipped or refused result has no answer fields")
		}
		if res.SkipReason != "" && (!res.Skipped || !validLowNameValue(res.SkipReason)) {
			return fmt.Errorf("invalid skip_reason %q", res.SkipReason)
		}
		return nil
	}
	if res.SkipReason != "" {
		return errors.New("skip_reason requires skipped")
	}
	switch q.Type {
	case DecisionPredicate:
		if res.Bool == nil || res.Choice != "" || res.Score != nil || res.Level != nil {
			return errors.New("a predicate result needs Bool only")
		}
	case DecisionChoice:
		if res.Choice == "" || res.Bool != nil || res.Score != nil || res.Level != nil {
			return errors.New("a choice result needs Choice only")
		}
		if !slices.Contains(q.labels, res.Choice) {
			return fmt.Errorf("choice %q is not a declared option", res.Choice)
		}
	case DecisionScore:
		if res.Level == nil || res.Bool != nil || res.Choice != "" {
			return errors.New("a score result needs Level")
		}
		last := len(q.labels) - 1
		if *res.Level < 0 || *res.Level > last {
			return fmt.Errorf("level %d is outside 0 to %d", *res.Level, last)
		}
		if res.Score != nil && (!isFinite(*res.Score) || *res.Score < 0 || *res.Score > float64(last)) {
			return fmt.Errorf("score must be from 0 to %d", last)
		}
	}
	if res.Probability != nil && !isProbability(*res.Probability) {
		return errors.New("probability must be from 0 to 1")
	}
	if len(res.Distribution) > 0 {
		labels := q.labels
		if q.Type == DecisionPredicate {
			labels = []string{"true", "false"}
		}
		for label := range res.Distribution {
			if !slices.Contains(labels, label) {
				return fmt.Errorf("distribution label %q is not declared", label)
			}
		}
		// Sum in declared order so every SDK gets the same float result.
		sum := 0.0
		for _, label := range labels {
			if p, ok := res.Distribution[label]; ok {
				if !isProbability(p) {
					return errors.New("distribution values must be from 0 to 1")
				}
				sum += p
			}
		}
		if sum < 0.98 || sum > 1.02 {
			return fmt.Errorf("distribution sums to %v, not 0.98 to 1.02", sum)
		}
	}
	return nil
}

func (c *Client) recordDecisionMetrics(
	ctx context.Context,
	r *DecisionRecorder,
	results []decisionAnswer,
	answeredBy DecisionAnsweredBy,
	outcome, reasonCode, errorType string,
	usage TokenUsage,
	completedAt time.Time,
) {
	metricCtx := metricExemplarContext(ctx)
	identity := metricIdentityAttributes(r.seed.Provider, r.seed.Model, r.seed.AgentName, r.seed.AgentVersion)
	tags := metricTagAttributes(r.tags)
	operation := metricStringAttribute(spanAttrOperationName, decisionOperationName)
	name := metricStringAttribute(spanAttrDecisionName, r.plan.name)
	answered := metricStringAttribute(spanAttrDecisionAnsweredBy, string(answeredBy))

	if h := c.instruments.operationDuration; h != nil {
		duration := max(completedAt.Sub(r.startedAt).Seconds(), 0)
		attrs := append([]attribute.KeyValue{operation}, identity...)
		attrs = append(attrs, tags...)
		attrs = append(attrs, name, answered, metricStringAttribute(spanAttrErrorType, errorType))
		h.Record(metricCtx, duration, metric.WithAttributes(attrs...))
	}
	if h := c.instruments.tokenUsage; h != nil {
		for _, token := range []struct {
			kind  string
			value int64
		}{{metricTokenTypeInput, usage.InputTokens}, {metricTokenTypeOutput, usage.OutputTokens}} {
			if token.value == 0 {
				continue
			}
			attrs := append([]attribute.KeyValue{operation}, identity...)
			attrs = append(attrs, tags...)
			attrs = append(attrs, metricStringAttribute(metricAttrTokenType, token.kind))
			h.Record(metricCtx, token.value, metric.WithAttributes(attrs...))
		}
	}
	for _, res := range results {
		q := r.plan.questions[res.question]
		attrs := append([]attribute.KeyValue{
			name,
			metricStringAttribute(metricAttrDecisionQuestionKey, q.Key),
			metricStringAttribute(metricAttrDecisionQuestionType, string(q.Type)),
			metricStringAttribute(metricAttrDecisionQuestionRole, string(q.Role)),
			answered,
		}, tags...)
		if c.instruments.decisionAnswers != nil {
			answer := metricStringAttribute(metricAttrDecisionAnswer, decisionMetricAnswer(q, res.DecisionResult))
			c.instruments.decisionAnswers.Add(metricCtx, 1, metric.WithAttributes(append(attrs, answer)...))
		}
		if c.instruments.decisionProbability != nil && res.Probability != nil {
			c.instruments.decisionProbability.Record(metricCtx, *res.Probability, metric.WithAttributes(attrs...))
		}
	}
	if outcome != "" {
		c.recordDecisionOutcomeMetric(ctx, tags, r.plan.name, outcome, reasonCode)
	}
}

func (c *Client) recordDecisionOutcomeMetric(ctx context.Context, tags []attribute.KeyValue, name, outcome, reasonCode string) {
	if c.instruments.decisionOutcomes == nil {
		return
	}
	attrs := append([]attribute.KeyValue{
		metricStringAttribute(spanAttrDecisionName, name),
		metricStringAttribute(spanAttrDecisionOutcome, outcome),
		metricStringAttribute(spanAttrDecisionReasonCode, reasonCode),
	}, tags...)
	c.instruments.decisionOutcomes.Add(metricExemplarContext(ctx), 1, metric.WithAttributes(attrs...))
}

// decisionMetricAnswer returns the low-cardinality answer label of a result.
func decisionMetricAnswer(q decisionQuestion, res DecisionResult) string {
	switch {
	case res.Skipped:
		return "_skipped"
	case res.Refused:
		return "_refused"
	case q.Type == DecisionPredicate:
		if *res.Bool {
			return "true"
		}
		return "false"
	}
	var index int
	if q.Type == DecisionChoice {
		index = slices.Index(q.labels, res.Choice)
	} else {
		index = *res.Level
	}
	if index >= decisionMetricMaxLabel {
		return "_other"
	}
	return q.labels[index]
}

func decisionCallErrorType(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return classifyErrorCategory(err, true)
	}
}

func decisionSpanName(model, name string) string {
	switch {
	case model != "":
		return decisionOperationName + " " + model
	case name != "":
		return decisionOperationName + " " + name
	default:
		return decisionOperationName
	}
}

func hasPrimaryQuestion(questions []decisionQuestion) bool {
	for _, q := range questions {
		if q.Role == DecisionRolePrimary {
			return true
		}
	}
	return false
}

func validAnsweredBy(v DecisionAnsweredBy) bool {
	switch v {
	case DecisionAnsweredByModel, DecisionAnsweredByFallback, DecisionAnsweredByPolicy,
		DecisionAnsweredByCache, DecisionAnsweredByNone:
		return true
	}
	return false
}

func validDecisionID(id string) bool {
	if id == "" || len(id) > decisionMaxIDLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		if id[i] < 0x21 || id[i] > 0x7e {
			return false
		}
	}
	return true
}

func validDecisionName(name string) bool {
	return len(name) <= decisionMaxIDLen && decisionNamePattern.MatchString(name)
}

func validLowNameValue(v string) bool {
	return len(v) <= decisionMaxLabelRunes && decisionNamePattern.MatchString(v)
}

// validLowName returns v when it is empty or valid, and records an error and
// returns "" otherwise.
func validLowName(v, field string, errs *[]error) string {
	if v == "" || validLowNameValue(v) {
		return v
	}
	*errs = append(*errs, fmt.Errorf("invalid %s %q", field, v))
	return ""
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	return new(*p)
}

func isFinite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func isProbability(v float64) bool { return isFinite(v) && v >= 0 && v <= 1 }

// truncateUTF8Bytes cuts s to at most limit bytes without splitting a
// character.
func truncateUTF8Bytes(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// newUUIDv7 returns a lowercase RFC 9562 UUIDv7 for the given time.
func newUUIDv7(at time.Time) string {
	var b [16]byte
	if _, err := rand.Read(b[6:]); err != nil {
		return newRandomID("decision")
	}
	// The timestamp field holds 48 bits of Unix milliseconds.
	ms := uint64(min(max(at.UnixMilli(), 0), 1<<48-1))
	for i := range 6 {
		b[i] = byte(ms >> (40 - 8*i))
	}
	b[6] = b[6]&0x0f | 0x70
	b[8] = b[8]&0x3f | 0x80
	var out [36]byte
	hex.Encode(out[0:8], b[0:4])
	out[8] = '-'
	hex.Encode(out[9:13], b[4:6])
	out[13] = '-'
	hex.Encode(out[14:18], b[6:8])
	out[18] = '-'
	hex.Encode(out[19:23], b[8:10])
	out[23] = '-'
	hex.Encode(out[24:], b[10:])
	return string(out[:])
}

// ---------------------------------------------------------------------------
// Canonical JSON
//
// The Python SDK writes the same bytes. Field order is fixed by the wire
// contract, empty fields are omitted, and HTML characters are not escaped.
// ---------------------------------------------------------------------------

type canonicalObject struct {
	buf    *bytes.Buffer
	fields int
}

func (o *canonicalObject) key(name string) {
	if o.fields > 0 {
		o.buf.WriteByte(',')
	}
	o.fields++
	writeCanonicalString(o.buf, name)
	o.buf.WriteByte(':')
}

func (o *canonicalObject) str(name, value string) {
	if value != "" {
		o.key(name)
		writeCanonicalString(o.buf, value)
	}
}

func (o *canonicalObject) flag(name string, value bool) {
	if value {
		o.key(name)
		o.buf.WriteString("true")
	}
}

func (o *canonicalObject) num(name string, value *float64) {
	if value != nil {
		o.key(name)
		writeCanonicalNumber(o.buf, *value)
	}
}

func writeCanonicalString(buf *bytes.Buffer, s string) {
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	buf.Truncate(buf.Len() - 1) // Encode appends a newline.
}

func writeCanonicalNumber(buf *bytes.Buffer, v float64) {
	b, err := json.Marshal(v)
	if err != nil {
		buf.WriteString("0")
		return
	}
	buf.Write(b)
}

func writeCanonicalLabels(buf *bytes.Buffer, labels []string) {
	buf.WriteByte('[')
	for i, label := range labels {
		if i > 0 {
			buf.WriteByte(',')
		}
		writeCanonicalString(buf, label)
	}
	buf.WriteByte(']')
}

func encodeDecisionQuestions(questions []decisionQuestion, content bool) string {
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, q := range questions {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteByte('{')
		o := canonicalObject{buf: &buf}
		o.str("key", q.Key)
		o.str("subject", q.Subject)
		o.str("type", string(q.Type))
		o.str("role", string(q.Role))
		if len(q.Options) > 0 {
			o.key("options")
			writeCanonicalLabels(&buf, q.Options)
		}
		if len(q.Levels) > 0 {
			o.key("levels")
			writeCanonicalLabels(&buf, q.Levels)
		}
		o.num("threshold", q.Threshold)
		o.flag("optional", q.Optional)
		o.str("condition", q.Condition)
		if content {
			o.str("prompt", q.Prompt)
		}
		buf.WriteByte('}')
	}
	buf.WriteByte(']')
	return buf.String()
}

func encodeDecisionResults(plan decisionPlan, results []decisionAnswer, content bool) string {
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, res := range results {
		q := plan.questions[res.question]
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteByte('{')
		o := canonicalObject{buf: &buf}
		o.str("key", q.Key)
		o.str("subject", q.Subject)
		o.str("type", string(q.Type))
		switch {
		case res.Bool != nil:
			o.key("value")
			if *res.Bool {
				buf.WriteString("true")
			} else {
				buf.WriteString("false")
			}
		case res.Choice != "":
			o.str("value", res.Choice)
		default:
			o.num("value", res.Score)
		}
		if res.Level != nil {
			o.key("level")
			fmt.Fprintf(&buf, "%d", *res.Level)
		}
		o.num("probability", res.Probability)
		if len(res.Distribution) > 0 {
			labels := q.labels
			if q.Type == DecisionPredicate {
				labels = []string{"true", "false"}
			}
			o.key("distribution")
			buf.WriteByte('{')
			d := canonicalObject{buf: &buf}
			for _, label := range labels {
				if p, ok := res.Distribution[label]; ok {
					d.num(label, &p)
				}
			}
			buf.WriteByte('}')
		}
		o.flag("skipped", res.Skipped)
		o.str("skip_reason", res.SkipReason)
		o.flag("refused", res.Refused)
		if res.Refused {
			switch {
			case !content:
				o.key("refusal")
				buf.WriteString(`""`)
			default:
				o.str("refusal", res.Refusal)
			}
		}
		if content {
			o.str("reasoning", res.Reasoning)
		}
		buf.WriteByte('}')
	}
	buf.WriteByte(']')
	return buf.String()
}

func encodeDecisionTags(tags map[string]string) string {
	var buf bytes.Buffer
	buf.WriteByte('{')
	o := canonicalObject{buf: &buf}
	for _, k := range slices.Sorted(maps.Keys(tags)) {
		o.key(k)
		writeCanonicalString(&buf, tags[k])
	}
	buf.WriteByte('}')
	return buf.String()
}

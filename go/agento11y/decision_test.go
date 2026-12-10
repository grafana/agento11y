package agento11y

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

type decisionFixtureQuestion struct {
	Key       string   `json:"key"`
	Subject   string   `json:"subject"`
	Type      string   `json:"type"`
	Role      string   `json:"role"`
	Options   []string `json:"options"`
	Levels    []string `json:"levels"`
	Threshold *float64 `json:"threshold"`
	Optional  bool     `json:"optional"`
	Condition string   `json:"condition"`
	Prompt    string   `json:"prompt"`
}

type decisionFixtureResult struct {
	Key          string             `json:"key"`
	Subject      string             `json:"subject"`
	Value        any                `json:"value"`
	Level        *int               `json:"level"`
	Probability  *float64           `json:"probability"`
	Distribution map[string]float64 `json:"distribution"`
	Skipped      bool               `json:"skipped"`
	SkipReason   string             `json:"skip_reason"`
	Refused      bool               `json:"refused"`
	Refusal      string             `json:"refusal"`
	Reasoning    string             `json:"reasoning"`
}

type decisionFixturePoint struct {
	Attributes map[string]string `json:"attributes"`
	Value      int64             `json:"value"`
	Count      uint64            `json:"count"`
}

type decisionFixtureCase struct {
	ID          string `json:"id"`
	Gate        *bool  `json:"gate"`
	CaptureMode string `json:"capture_mode"`
	CallError   string `json:"call_error"`
	Start       *struct {
		ID             string                    `json:"id"`
		Name           string                    `json:"name"`
		Version        string                    `json:"version"`
		CorrelationID  string                    `json:"correlation_id"`
		ConversationID string                    `json:"conversation_id"`
		AgentName      string                    `json:"agent_name"`
		AgentVersion   string                    `json:"agent_version"`
		Provider       string                    `json:"provider"`
		Model          string                    `json:"model"`
		Input          string                    `json:"input"`
		Tags           map[string]string         `json:"tags"`
		Questions      []decisionFixtureQuestion `json:"questions"`
		StartedAt      time.Time                 `json:"started_at"`
	} `json:"start"`
	End *struct {
		Results       []decisionFixtureResult `json:"results"`
		AnsweredBy    string                  `json:"answered_by"`
		Outcome       string                  `json:"outcome"`
		ReasonCode    string                  `json:"reason_code"`
		ResponseModel string                  `json:"response_model"`
		ResponseID    string                  `json:"response_id"`
		Usage         struct {
			InputTokens  int64 `json:"input_tokens"`
			OutputTokens int64 `json:"output_tokens"`
		} `json:"usage"`
		CompletedAt time.Time `json:"completed_at"`
	} `json:"end"`
	Outcome *struct {
		DecisionID    string   `json:"decision_id"`
		Name          string   `json:"name"`
		Outcome       string   `json:"outcome"`
		ReasonCode    string   `json:"reason_code"`
		CorrelationID string   `json:"correlation_id"`
		Value         *float64 `json:"value"`
		DecisionSpan  *struct {
			TraceID string `json:"trace_id"`
			SpanID  string `json:"span_id"`
		} `json:"decision_span"`
		At time.Time `json:"at"`
	} `json:"outcome"`
	Expect struct {
		Error *string `json:"error"`
		Span  *struct {
			Name       string         `json:"name"`
			Kind       string         `json:"kind"`
			Status     string         `json:"status"`
			Attributes map[string]any `json:"attributes"`
			Links      []struct {
				TraceID    string            `json:"trace_id"`
				SpanID     string            `json:"span_id"`
				Attributes map[string]string `json:"attributes"`
			} `json:"links"`
		} `json:"span"`
		Metrics struct {
			Duration          map[string]string       `json:"duration"`
			Answers           *[]decisionFixturePoint `json:"answers"`
			AnswerProbability *[]decisionFixturePoint `json:"answer_probability"`
			Outcomes          *[]decisionFixturePoint `json:"outcomes"`
		} `json:"metrics"`
	} `json:"expect"`
}

// expandDecisionFixture replaces {"$repeat": s, "count": n, "prefix": p}
// objects with the strings they stand for.
func expandDecisionFixture(v any) any {
	switch v := v.(type) {
	case map[string]any:
		if text, ok := v["$repeat"].(string); ok {
			prefix, _ := v["prefix"].(string)
			return prefix + strings.Repeat(text, int(v["count"].(float64)))
		}
		for k, child := range v {
			v[k] = expandDecisionFixture(child)
		}
	case []any:
		for i, child := range v {
			v[i] = expandDecisionFixture(child)
		}
	}
	return v
}

func loadDecisionCases(t *testing.T) []decisionFixtureCase {
	t.Helper()
	data, err := os.ReadFile("../../conformance/decisions/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	expanded, err := json.Marshal(expandDecisionFixture(raw))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []decisionFixtureCase `json:"cases"`
	}
	if err := json.Unmarshal(expanded, &fixture); err != nil {
		t.Fatal(err)
	}
	return fixture.Cases
}

var uuidV7Pattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func newDecisionTestClient(t *testing.T, gate bool, mode ContentCaptureMode, configure ...func(*Config)) (*Client, *tracetest.SpanRecorder, *sdkmetric.ManualReader, *sdktrace.TracerProvider) {
	t.Helper()
	spans := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	cfg := Config{
		TracerProvider:             tp,
		MeterProvider:              mp,
		ContentCapture:             mode,
		EnableExperimentalFeatures: new(gate),
		testGenerationExporter:     &capturingGenerationExporter{},
	}
	for _, fn := range configure {
		fn(&cfg)
	}
	client := NewClient(cfg)
	t.Cleanup(func() {
		_ = client.Shutdown(context.Background())
		_ = tp.Shutdown(context.Background())
		_ = mp.Shutdown(context.Background())
	})
	return client, spans, reader, tp
}

func decisionCaptureMode(name string) ContentCaptureMode {
	switch name {
	case "full":
		return ContentCaptureModeFull
	case "metadata_only":
		return ContentCaptureModeMetadataOnly
	case "full_with_metadata_spans":
		return ContentCaptureModeFullWithMetadataSpans
	default:
		return ContentCaptureModeNoToolContent
	}
}

func decisionFixtureCallError(name string) error {
	switch name {
	case "":
		return nil
	case "timeout":
		return context.DeadlineExceeded
	case "canceled":
		return context.Canceled
	default:
		return errors.New(name)
	}
}

func runDecisionFixtureCase(t *testing.T, client *Client, tc decisionFixtureCase) error {
	t.Helper()
	if tc.Outcome != nil {
		o := tc.Outcome
		outcome := DecisionOutcome{
			DecisionID: o.DecisionID, Name: o.Name, Outcome: o.Outcome, ReasonCode: o.ReasonCode,
			CorrelationID: o.CorrelationID, Value: o.Value, At: o.At,
		}
		if o.DecisionSpan != nil {
			traceID, _ := trace.TraceIDFromHex(o.DecisionSpan.TraceID)
			spanID, _ := trace.SpanIDFromHex(o.DecisionSpan.SpanID)
			outcome.DecisionSpan = trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: spanID, TraceFlags: trace.FlagsSampled})
		}
		return client.RecordDecisionOutcome(context.Background(), outcome)
	}
	s := tc.Start
	start := DecisionStart{
		ID: s.ID, Name: s.Name, Version: s.Version, CorrelationID: s.CorrelationID, ConversationID: s.ConversationID,
		AgentName: s.AgentName, AgentVersion: s.AgentVersion, Provider: s.Provider, Model: s.Model,
		Input: s.Input, Tags: s.Tags, StartedAt: s.StartedAt,
	}
	for _, q := range s.Questions {
		start.Questions = append(start.Questions, DecisionQuestion{
			Key: q.Key, Subject: q.Subject, Type: DecisionQuestionType(q.Type), Role: DecisionQuestionRole(q.Role),
			Options: q.Options, Levels: q.Levels, Threshold: q.Threshold, Optional: q.Optional,
			Condition: q.Condition, Prompt: q.Prompt,
		})
	}
	_, rec := client.StartDecision(context.Background(), start)
	if err := decisionFixtureCallError(tc.CallError); err != nil {
		rec.SetCallError(err)
	}
	if e := tc.End; e != nil {
		end := DecisionEnd{
			AnsweredBy: DecisionAnsweredBy(e.AnsweredBy), Outcome: e.Outcome, ReasonCode: e.ReasonCode,
			ResponseModel: e.ResponseModel, ResponseID: e.ResponseID, CompletedAt: e.CompletedAt,
			Usage: TokenUsage{InputTokens: e.Usage.InputTokens, OutputTokens: e.Usage.OutputTokens},
		}
		for _, r := range e.Results {
			res := DecisionResult{
				Key: r.Key, Subject: r.Subject, Level: r.Level, Probability: r.Probability, Distribution: r.Distribution,
				Skipped: r.Skipped, SkipReason: r.SkipReason, Refused: r.Refused, Refusal: r.Refusal, Reasoning: r.Reasoning,
			}
			switch v := r.Value.(type) {
			case bool:
				res.Bool = &v
			case string:
				res.Choice = v
			case float64:
				res.Score = &v
			}
			end.Results = append(end.Results, res)
		}
		rec.SetResult(end)
	}
	rec.End()
	rec.End()
	return rec.Err()
}

// TestConformanceDecisions runs every case in conformance/decisions/cases.json
// and compares each attribute string byte for byte. The Python SDK runs the
// same cases, so equal results mean both SDKs emit identical strings.
func TestConformanceDecisions(t *testing.T) {
	for _, tc := range loadDecisionCases(t) {
		t.Run(tc.ID, func(t *testing.T) {
			gate := tc.Gate == nil || *tc.Gate
			client, spans, reader, _ := newDecisionTestClient(t, gate, decisionCaptureMode(tc.CaptureMode))
			err := runDecisionFixtureCase(t, client, tc)

			switch want := tc.Expect.Error; {
			case want == nil && err != nil:
				t.Errorf("error = %v, want nil", err)
			case want != nil && *want == "decision_invalid" && !errors.Is(err, ErrDecisionInvalid):
				t.Errorf("error = %v, want ErrDecisionInvalid", err)
			case want != nil && *want == "experimental_disabled" && !errors.Is(err, ErrExperimentalFeatureDisabled):
				t.Errorf("error = %v, want ErrExperimentalFeatureDisabled", err)
			}

			ended := spans.Ended()
			if tc.Expect.Span == nil {
				if len(ended) != 0 {
					t.Fatalf("spans = %d, want 0", len(ended))
				}
			} else {
				if len(ended) != 1 {
					t.Fatalf("spans = %d, want 1", len(ended))
				}
				assertDecisionSpan(t, ended[0], tc)
			}
			assertDecisionMetrics(t, reader, tc)
		})
	}
}

func assertDecisionSpan(t *testing.T, span sdktrace.ReadOnlySpan, tc decisionFixtureCase) {
	t.Helper()
	want := tc.Expect.Span
	kind := map[string]trace.SpanKind{"client": trace.SpanKindClient, "internal": trace.SpanKindInternal}[want.Kind]
	status := map[string]codes.Code{"unset": codes.Unset, "error": codes.Error}[want.Status]
	if span.Name() != want.Name || span.SpanKind() != kind || span.Status().Code != status {
		t.Errorf("span = %q %v %v, want %q %v %v", span.Name(), span.SpanKind(), span.Status().Code, want.Name, kind, status)
	}
	got := map[string]any{}
	for _, kv := range span.Attributes() {
		got[string(kv.Key)] = kv.Value.AsInterface()
	}
	if got[sdkMetadataKeyName] != sdkName {
		t.Errorf("%s = %v", sdkMetadataKeyName, got[sdkMetadataKeyName])
	}
	delete(got, sdkMetadataKeyName)
	if want.Attributes[spanAttrDecisionID] == "{uuidv7}" {
		id, _ := got[spanAttrDecisionID].(string)
		if !uuidV7Pattern.MatchString(id) {
			t.Errorf("generated id %q is not a UUIDv7", id)
		}
		got[spanAttrDecisionID] = "{uuidv7}"
	}
	for key := range mergedKeys(got, want.Attributes) {
		gotJSON, _ := json.Marshal(got[key])
		wantJSON, _ := json.Marshal(want.Attributes[key])
		if string(gotJSON) != string(wantJSON) {
			t.Errorf("attribute %s\n got: %s\nwant: %s", key, gotJSON, wantJSON)
		}
	}
	links := span.Links()
	if len(links) != len(want.Links) {
		t.Fatalf("links = %d, want %d", len(links), len(want.Links))
	}
	for i, link := range links {
		w := want.Links[i]
		attrs := map[string]string{}
		for _, kv := range link.Attributes {
			attrs[string(kv.Key)] = kv.Value.AsString()
		}
		if link.SpanContext.TraceID().String() != w.TraceID || link.SpanContext.SpanID().String() != w.SpanID ||
			fmt.Sprint(attrs) != fmt.Sprint(w.Attributes) {
			t.Errorf("link = %v %v %v, want %+v", link.SpanContext.TraceID(), link.SpanContext.SpanID(), attrs, w)
		}
	}
}

func mergedKeys(a, b map[string]any) map[string]struct{} {
	keys := map[string]struct{}{}
	for k := range a {
		keys[k] = struct{}{}
	}
	for k := range b {
		keys[k] = struct{}{}
	}
	return keys
}

func assertDecisionMetrics(t *testing.T, reader *sdkmetric.ManualReader, tc decisionFixtureCase) {
	t.Helper()
	var collected metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &collected); err != nil {
		t.Fatal(err)
	}
	byName := map[string]metricdata.Aggregation{}
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			byName[m.Name] = m.Data
		}
	}
	m := tc.Expect.Metrics
	if m.Duration != nil {
		hist, _ := byName[metricOperationDuration].(metricdata.Histogram[float64])
		if len(hist.DataPoints) != 1 {
			t.Fatalf("duration points = %d, want 1", len(hist.DataPoints))
		}
		for key, want := range m.Duration {
			if got, _ := hist.DataPoints[0].Attributes.Value(attribute.Key(key)); got.AsString() != want {
				t.Errorf("duration %s = %q, want %q", key, got.AsString(), want)
			}
		}
	}
	sumPoints := func(name string) []string {
		sum, _ := byName[name].(metricdata.Sum[int64])
		var out []string
		for _, p := range sum.DataPoints {
			out = append(out, decisionPointKey(p.Attributes, p.Value))
		}
		slices.Sort(out)
		return out
	}
	wantPoints := func(points []decisionFixturePoint, histogram bool) []string {
		var out []string
		for _, p := range points {
			v := p.Value
			if histogram {
				v = int64(p.Count)
			}
			out = append(out, decisionPointKey(attribute.NewSet(stringAttrs(p.Attributes)...), v))
		}
		slices.Sort(out)
		return out
	}
	if m.Answers != nil {
		if got, want := sumPoints(metricDecisionAnswers), wantPoints(*m.Answers, false); !slices.Equal(got, want) {
			t.Errorf("answers\n got: %v\nwant: %v", got, want)
		}
	}
	if m.Outcomes != nil {
		if got, want := sumPoints(metricDecisionOutcomes), wantPoints(*m.Outcomes, false); !slices.Equal(got, want) {
			t.Errorf("outcomes\n got: %v\nwant: %v", got, want)
		}
	}
	if m.AnswerProbability != nil {
		hist, _ := byName[metricDecisionProbability].(metricdata.Histogram[float64])
		var got []string
		for _, p := range hist.DataPoints {
			got = append(got, decisionPointKey(p.Attributes, int64(p.Count)))
		}
		slices.Sort(got)
		if want := wantPoints(*m.AnswerProbability, true); !slices.Equal(got, want) {
			t.Errorf("answer probability\n got: %v\nwant: %v", got, want)
		}
	}
}

func stringAttrs(m map[string]string) []attribute.KeyValue {
	out := make([]attribute.KeyValue, 0, len(m))
	for k, v := range m {
		out = append(out, attribute.String(k, v))
	}
	return out
}

func decisionPointKey(set attribute.Set, value int64) string {
	return fmt.Sprintf("%s=%d", set.Encoded(attribute.DefaultEncoder()), value)
}

// TestDecisionRecorderLifecycle checks the recorder behavior that the
// fixture cannot express: parenting, links, concurrency, and nil safety.
func TestDecisionRecorderLifecycle(t *testing.T) {
	client, spans, _, _ := newDecisionTestClient(t, true, ContentCaptureModeDefault)
	ctx, rec := client.StartDecision(context.Background(), DecisionStart{
		Name: "agent.followup_gate", Provider: "example-decider", Model: "decider-1",
		Questions: []DecisionQuestion{{Key: "act", Type: DecisionPredicate}},
	})
	_, gen := client.StartGeneration(ctx, GenerationStart{Model: ModelRef{Provider: "example", Name: "chat-small-1"}})
	gen.End()

	// Each goroutine changes its own answer after SetResult. The recorder owns
	// a copy, so the race detector sees no conflict with End.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			answer, p := i%2 == 0, 0.5
			rec.SetCallError(context.DeadlineExceeded)
			rec.SetResult(DecisionEnd{Results: []DecisionResult{{Key: "act", Bool: &answer, Probability: &p}}, AnsweredBy: DecisionAnsweredByFallback})
			answer, p = !answer, 2
			_ = rec.Err()
			rec.End()
		})
	}
	wg.Wait()
	if err := rec.Err(); err != nil {
		t.Fatalf("Err() = %v", err)
	}

	link := rec.Link()
	if !link.SpanContext.Equal(rec.SpanContext()) || !uuidV7Pattern.MatchString(rec.ID()) ||
		fmt.Sprint(link.Attributes) != fmt.Sprint([]attribute.KeyValue{
			attribute.String("agento11y.link.type", "decided_by"), attribute.String("agento11y.decision.id", rec.ID()),
		}) {
		t.Errorf("link = %+v, id = %q", link, rec.ID())
	}

	var decision, generation sdktrace.ReadOnlySpan
	for _, s := range spans.Ended() {
		if strings.HasPrefix(s.Name(), "decision ") {
			if decision != nil {
				t.Fatal("End recorded more than one decision span")
			}
			decision = s
		} else {
			generation = s
		}
	}
	if decision == nil || generation == nil || generation.Parent().SpanID() != decision.SpanContext().SpanID() {
		t.Fatalf("the fallback generation is not a child of the decision span")
	}

	var nilRec *DecisionRecorder
	nilRec.SetCallError(errors.New("x"))
	nilRec.SetResult(DecisionEnd{})
	nilRec.End()
	if nilRec.ID() != "" || nilRec.SpanContext().IsValid() || nilRec.Err() != nil {
		t.Error("nil recorder is not inert")
	}
	var nilClient *Client
	if _, noop := nilClient.StartDecision(context.Background(), DecisionStart{}); noop.Err() != nil {
		t.Error("nil client recorder reports an error")
	}
	if err := nilClient.RecordDecisionOutcome(context.Background(), DecisionOutcome{}); !errors.Is(err, ErrNilClient) {
		t.Errorf("nil client outcome error = %v", err)
	}
}

// TestDecisionTags checks that client tags and context tags reach the decision
// span, the outcome span, and every decision metric, as they do for generations.
func TestDecisionTags(t *testing.T) {
	client, spans, reader, _ := newDecisionTestClient(t, true, ContentCaptureModeDefault, func(c *Config) {
		c.Tags = map[string]string{"team": "core"}
	})
	ctx := WithTag(context.Background(), "mode", "shadow")
	_, rec := client.StartDecision(ctx, DecisionStart{
		Name: "agent.followup_gate", Provider: "example-decider",
		Questions: []DecisionQuestion{{Key: "act", Type: DecisionPredicate}},
	})
	rec.SetResult(DecisionEnd{Results: []DecisionResult{{Key: "act", Bool: new(true), Probability: new(0.8)}}, Outcome: "acted"})
	rec.End()
	if err := client.RecordDecisionOutcome(ctx, DecisionOutcome{DecisionID: rec.ID(), Name: "agent.followup_gate", Outcome: "acted"}); err != nil {
		t.Fatal(err)
	}

	want := []attribute.KeyValue{attribute.String("agento11y.tag.team", "core"), attribute.String("agento11y.tag.mode", "shadow")}
	hasTags := func(set attribute.Set) bool {
		for _, kv := range want {
			if v, ok := set.Value(kv.Key); !ok || v != kv.Value {
				return false
			}
		}
		return true
	}
	if ended := spans.Ended(); len(ended) != 2 {
		t.Fatalf("got %d spans, want the decision and the outcome span", len(ended))
	}
	for _, s := range spans.Ended() {
		if !hasTags(attribute.NewSet(s.Attributes()...)) {
			t.Errorf("span %q attributes = %v, want the client and context tags", s.Name(), s.Attributes())
		}
	}

	var collected metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &collected); err != nil {
		t.Fatal(err)
	}
	points := map[string]int{}
	for _, sm := range collected.ScopeMetrics {
		for _, m := range sm.Metrics {
			var sets []attribute.Set
			switch data := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range data.DataPoints {
					sets = append(sets, dp.Attributes)
				}
			case metricdata.Histogram[float64]:
				for _, dp := range data.DataPoints {
					sets = append(sets, dp.Attributes)
				}
			}
			for _, set := range sets {
				points[m.Name]++
				if !hasTags(set) {
					t.Errorf("metric %s attributes = %v, want the client and context tags", m.Name, set.ToSlice())
				}
			}
		}
	}
	for _, name := range []string{metricOperationDuration, metricDecisionAnswers, metricDecisionProbability, metricDecisionOutcomes} {
		if points[name] == 0 {
			t.Errorf("metric %s has no data points", name)
		}
	}
}

// TestDecisionContentCapture checks that every content field of a decision
// follows the mode set per call, then the mode of the parent generation in
// ctx, then the resolver and the client default.
func TestDecisionContentCapture(t *testing.T) {
	const secret = "secret-content"
	const (
		def  = ContentCaptureModeDefault
		md   = ContentCaptureModeMetadataOnly
		full = ContentCaptureModeFull
	)
	tests := []struct {
		name                           string
		client, resolver, parent, call ContentCaptureMode
		wantContent                    bool
	}{
		{"client_default", def, def, def, def, true},
		{"client_metadata_only", md, def, def, def, false},
		{"resolver_metadata_only", def, md, def, def, false},
		{"parent_metadata_only", def, def, md, def, false},
		{"parent_over_client", md, def, full, def, true},
		{"call_metadata_only", def, def, def, md, false},
		{"call_over_parent", def, def, md, full, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, spans, _, _ := newDecisionTestClient(t, true, tt.client, func(cfg *Config) {
				if tt.resolver != def {
					cfg.ContentCaptureResolver = func(context.Context, map[string]any) ContentCaptureMode { return tt.resolver }
				}
			})
			ctx := context.Background()
			if tt.parent != def {
				var gen *GenerationRecorder
				ctx, gen = client.StartGeneration(ctx, GenerationStart{
					Model: ModelRef{Provider: "example", Name: "chat-1"}, ContentCapture: tt.parent,
				})
				defer gen.End()
			}
			_, rec := client.StartDecision(ctx, DecisionStart{
				Name: "agent.followup_gate", Provider: "example-decider", Input: secret, ContentCapture: tt.call,
				Questions: []DecisionQuestion{{Key: "verdict", Type: DecisionChoice, Options: []string{"now", "later"}, Prompt: secret}},
			})
			rec.SetCallError(errors.New(secret))
			rec.SetResult(DecisionEnd{
				Results:    []DecisionResult{{Key: "verdict", Refused: true, Refusal: secret, Reasoning: secret}},
				AnsweredBy: DecisionAnsweredByFallback,
			})
			rec.End()
			if err := rec.Err(); err != nil {
				t.Fatalf("Err() = %v", err)
			}

			var dump strings.Builder
			for _, s := range spans.Ended() {
				if !strings.HasPrefix(s.Name(), "decision") {
					continue
				}
				fmt.Fprint(&dump, s.Attributes(), s.Status().Description)
				for _, e := range s.Events() {
					fmt.Fprint(&dump, e.Attributes)
				}
			}
			// Input, prompt, refusal, reasoning, and the exception event.
			if n := strings.Count(dump.String(), secret); tt.wantContent && n < 5 || !tt.wantContent && n != 0 {
				t.Errorf("content occurrences = %d, want content %v", n, tt.wantContent)
			}
		})
	}
}

// TestDecisionUUIDv7Timestamp checks that a generated id is a UUIDv7 whose
// 48-bit timestamp is the start time, clamped at the Unix epoch.
func TestDecisionUUIDv7Timestamp(t *testing.T) {
	tests := []struct {
		at     time.Time
		wantMS string
	}{
		{time.Date(1960, 1, 1, 0, 0, 0, 0, time.UTC), "000000000000"},
		{time.Unix(0, 0), "000000000000"},
		{time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), fmt.Sprintf("%012x", int64(1_767_225_600_000))},
		{time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC), fmt.Sprintf("%012x", int64(253_402_214_400_000))},
	}
	for _, tt := range tests {
		id := newUUIDv7(tt.at)
		if !uuidV7Pattern.MatchString(id) || strings.ReplaceAll(id, "-", "")[:12] != tt.wantMS {
			t.Errorf("newUUIDv7(%v) = %q, want timestamp %s", tt.at, id, tt.wantMS)
		}
	}
}

package hook

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/mapper"
	"github.com/grafana/agento11y/plugins/agento11y/internal/emit"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

type retryCollector struct {
	sync.Mutex
	genSpan, toolParent      []byte
	rejectGen, rejectMetrics bool
	accepted                 []string
	generations              []exportedGeneration
	rejectID                 string
	metricAttempts           int
	rejectFirst              bool
	tokens, tools            map[string]float64
	durations, toolCalls     map[string]float64
}

func newRetryCollector(t *testing.T, protocol string) *retryCollector {
	c := &retryCollector{
		rejectGen: true,
		tokens:    map[string]float64{},
		tools:     map[string]float64{},
		durations: map[string]float64{},
		toolCalls: map[string]float64{},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		c.Lock()
		defer c.Unlock()
		switch r.URL.Path {
		case "/healthz":
			_, _ = io.WriteString(w, `{"capabilities":["otel_generation_ingest_v1"]}`)
		case "/api/v1/generations:export":
			if c.rejectGen {
				w.WriteHeader(400)
				return
			}
			var req struct{ Generations []json.RawMessage }
			if err := json.Unmarshal(body, &req); err != nil {
				t.Error(err)
			}
			var batch []exportedGeneration
			for _, raw := range req.Generations {
				var g exportedGeneration
				if err := json.Unmarshal(raw, &g); err != nil {
					t.Error(err)
					return
				}
				g.Raw = raw
				if g.ID == c.rejectID {
					w.WriteHeader(400)
					return
				}
				batch = append(batch, g)
			}
			c.generations = append(c.generations, batch...)
			for _, g := range batch {
				c.accepted = append(c.accepted, g.ID)
			}
			writeAcceptedGenerationResponse(t, w, body)
		case "/v1/traces":
			var req coltracepb.ExportTraceServiceRequest
			if err := proto.Unmarshal(body, &req); err != nil {
				t.Error(err)
			}
			for _, rs := range req.ResourceSpans {
				for _, ss := range rs.ScopeSpans {
					for _, s := range ss.Spans {
						attrs := map[string]string{}
						for _, a := range s.Attributes {
							attrs[a.Key] = a.Value.GetStringValue()
						}
						if attrs["gen_ai.operation.name"] == "execute_tool" {
							c.toolParent = s.ParentSpanId
						} else if attrs["gen_ai.operation.name"] != "" {
							c.genSpan = s.SpanId
						}
						if attrs["agento11y.record"] == "true" {
							if c.rejectGen {
								w.WriteHeader(400)
								return
							}
							c.accepted = append(c.accepted, attrs["agento11y.generation.id"])
						}
					}
				}
			}
			w.Header().Set("Content-Type", "application/x-protobuf")
		case "/v1/metrics":
			c.metricAttempts++
			if c.rejectMetrics || (c.rejectFirst && c.metricAttempts == 1) {
				w.WriteHeader(400)
				return
			}
			var req colmetricpb.ExportMetricsServiceRequest
			if err := proto.Unmarshal(body, &req); err != nil {
				t.Error(err)
			}
			for _, rs := range req.ResourceMetrics {
				for _, ss := range rs.ScopeMetrics {
					for _, m := range ss.Metrics {
						for _, p := range m.GetHistogram().GetDataPoints() {
							key := fmt.Sprint(p.StartTimeUnixNano)
							tool := false
							for _, a := range p.Attributes {
								key += "," + a.Key + "=" + a.Value.String()
								if a.Key == "gen_ai.operation.name" && a.Value.GetStringValue() == "execute_tool" {
									tool = true
								}
							}
							switch m.Name {
							case "gen_ai.client.token.usage":
								c.tokens[key] = p.GetSum()
							case "gen_ai.client.operation.duration":
								if tool {
									c.tools[key] = float64(p.Count)
								} else {
									c.durations[key] = float64(p.Count)
								}
							case "gen_ai.client.tool_calls_per_operation":
								c.toolCalls[key] = float64(p.Count)
							}
						}
					}
				}
			}
			w.Header().Set("Content-Type", "application/x-protobuf")
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AGENTO11Y_PROTOCOL", protocol)
	t.Setenv("AGENTO11Y_ENDPOINT", server.URL)
	t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)
	t.Setenv("AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES", "false")
	return c
}

func TestMixedRecordClients(t *testing.T) {
	c := newRetryCollector(t, "")
	c.rejectGen = false
	ctx := t.Context()
	logger := log.Default()
	providers := emit.SetupOTel(ctx, "s", logger)
	clients := recordClients{providers: providers, logger: logger}
	pair, err := clients.directory("")
	require.NoError(t, err)
	var genAt, toolAt time.Time
	gen, endGen := pair.forRecord(true, &genAt)
	tool, endTool := pair.forRecord(false, &toolAt)
	gctx, rec := gen.StartGeneration(ctx, agento11y.GenerationStart{ID: "id", ConversationID: "s", Model: agento11y.ModelRef{Name: "model", Provider: "test"}})
	rec.SetResult(agento11y.Generation{Usage: agento11y.TokenUsage{InputTokens: 3}}, nil)
	_, tr := tool.StartToolExecution(gctx, agento11y.ToolExecutionStart{ToolName: "shell"})
	tr.End()
	endTool()
	rec.End()
	endGen()
	require.NoError(t, gen.Flush(ctx))
	require.NoError(t, gen.Shutdown(ctx))
	require.NoError(t, tool.Shutdown(ctx))
	require.NoError(t, providers.Shutdown(ctx))
	require.True(t, genAt.IsZero())
	require.False(t, toolAt.IsZero())
	c.Lock()
	defer c.Unlock()
	require.NotEmpty(t, c.genSpan)
	require.Equal(t, c.genSpan, c.toolParent)
	require.Empty(t, c.tokens)
	require.Equal(t, 1.0, total(c.tools))
}

func TestRetryAfterToolCollection(t *testing.T) {
	c := newRetryCollector(t, "")
	ctx := t.Context()
	logger := log.New(io.Discard, "", 0)
	p := Payload{SessionID: "sess", TurnID: "turn", TranscriptPath: writeHookTranscript(t, append(turnLines("turn"), retryUsage)...)}
	f := &fragment.Fragment{SessionID: p.SessionID, TurnID: p.TurnID, Model: "gpt-5", Tools: []fragment.ToolRecord{{ToolName: "shell"}}}
	require.NoError(t, fragment.Save(f))
	clients := recordClients{logger: logger, providers: emit.SetupOTel(ctx, p.SessionID, logger)}
	pair, err := clients.directory("")
	require.NoError(t, err)
	mapped := mapper.Map(mapper.Inputs{Fragment: f, TokenSnapshot: tokenSnapshotForStop(p, f, logger)})
	turn := clients.emitGeneration(ctx, pair, f, mapped, "")
	require.NotNil(t, turn.owner)
	// A periodic collection before the generation flush can only see the tool.
	require.NoError(t, clients.providers.FlushMetrics())
	c.Lock()
	assert.Empty(t, c.tokens)
	assert.Empty(t, c.durations)
	assert.Equal(t, 1.0, total(c.tools))
	c.rejectMetrics = true
	c.Unlock()
	clients.flush(ctx, nil)
	require.Error(t, clients.providers.ForceFlush())
	clients.shutdown(ctx, p.SessionID)
	pending := fragment.LoadTolerant("sess", "turn", logger)
	require.NotNil(t, pending)
	require.Equal(t, mapped.Generation.Usage, pending.RetryUsage)
	require.True(t, pending.Tools[0].MetricsDelivered)
	c.Lock()
	c.rejectMetrics = false
	c.rejectGen = false
	c.Unlock()
	Stop(p, config.Config{}, logger)
	c.Lock()
	defer c.Unlock()
	require.Equal(t, 53.0, total(c.tokens))
	require.Equal(t, 1.0, total(c.tools))
	require.Equal(t, c.genSpan, c.toolParent)
}

func total(series map[string]float64) float64 {
	var n float64
	for _, v := range series {
		n += v
	}
	return n
}

const retryUsage = `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":3,"output_tokens":50,"total_tokens":53},"last_token_usage":{"input_tokens":3,"output_tokens":50,"total_tokens":53}}}}`

func TestStopRetryMetrics(t *testing.T) {
	for name, protocol := range map[string]string{"HTTP": "http", "default OTel": ""} {
		for _, scenario := range []string{"delivered", "rejected", "shutdown", "late usage", "changed usage", "repeated", "missing rollout"} {
			if protocol == "http" && scenario == "shutdown" {
				continue
			}
			t.Run(name+"/"+scenario, func(t *testing.T) {
				c := newRetryCollector(t, protocol)
				c.rejectMetrics = scenario == "rejected"
				c.rejectFirst = scenario == "shutdown"
				logger := log.New(io.Discard, "", 0)
				p := Payload{SessionID: "sess", TurnID: "turn", TranscriptPath: writeHookTranscript(t, turnLines("turn")...)}
				if scenario == "changed usage" {
					appendLines(t, p.TranscriptPath, `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":3,"output_tokens":27,"total_tokens":30},"last_token_usage":{"input_tokens":3,"output_tokens":27,"total_tokens":30}}}}`)
				} else if scenario != "late usage" {
					appendLines(t, p.TranscriptPath, retryUsage)
				}
				require.NoError(t, fragment.Update("sess", "turn", logger, func(f *fragment.Fragment) bool {
					f.Model = "gpt-5"
					f.Tools = []fragment.ToolRecord{{ToolName: "shell", ToolUseID: "call"}}
					return true
				}))
				Stop(p, config.Config{}, logger)
				pending := fragment.LoadTolerant("sess", "turn", logger)
				require.NotNil(t, pending)
				require.True(t, pending.PendingRetry)
				require.Equal(t, scenario != "rejected", pending.Tools[0].MetricsDelivered)
				wantTools := 1.0
				if scenario == "missing rollout" {
					require.NoError(t, os.Remove(p.TranscriptPath))
					Stop(p, config.Config{}, logger)
					retry := fragment.LoadTolerant("sess", "turn", logger)
					require.NotNil(t, retry)
					require.Equal(t, pending.RetryUsage, retry.RetryUsage)
				}
				if scenario == "repeated" {
					Stop(p, config.Config{}, logger)
				}
				if scenario == "late usage" || scenario == "changed usage" {
					appendLines(t, p.TranscriptPath, retryUsage)
				}
				if scenario == "late usage" {
					wantTools++
					require.NoError(t, fragment.Update("sess", "turn", logger, func(f *fragment.Fragment) bool {
						f.Tools = append(f.Tools, fragment.ToolRecord{ToolName: "shell", ToolUseID: "second"})
						return true
					}))
				}
				c.Lock()
				assert.Empty(t, c.tokens)
				assert.Empty(t, c.durations)
				assert.Empty(t, c.toolCalls)
				if scenario == "shutdown" && c.metricAttempts != 2 {
					t.Errorf("got %d metric requests, want force flush and shutdown", c.metricAttempts)
				}
				c.genSpan = nil
				c.toolParent = nil
				c.rejectMetrics = false
				c.rejectGen = false
				c.Unlock()
				Stop(p, config.Config{}, logger)
				require.Nil(t, fragment.LoadTolerant("sess", "turn", logger))
				c.Lock()
				defer c.Unlock()
				require.Equal(t, []string{mapper.GenerationID("sess", "turn")}, c.accepted)
				require.NotEmpty(t, c.genSpan)
				require.Equal(t, c.genSpan, c.toolParent)
				assert.Equal(t, 53.0, total(c.tokens))
				assert.Equal(t, 1.0, total(c.durations))
				if protocol == "http" {
					assert.Equal(t, 1.0, total(c.toolCalls))
				}
				require.Equal(t, wantTools, total(c.tools))
			})
		}
	}
}

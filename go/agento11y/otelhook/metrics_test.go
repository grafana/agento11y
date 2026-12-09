package otelhook_test

import (
	"context"
	"slices"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/grafana/agento11y/go/agento11y/otelhook"
	"github.com/grafana/agento11y/go/otelgenai"
)

// TestClientMetricsCarryAgentIdentity checks the dimensions the hook adds to
// the client metrics of an invocation it owns. They must match the ones the
// client's OTel export mode adds, so both paths export the same series.
func TestClientMetricsCarryAgentIdentity(t *testing.T) {
	const (
		agentName    = "submission-analysis"
		agentVersion = "36e9652"
		agentNameKey = "gen_ai.agent.name"
		versionKey   = "gen_ai.agent.version"
	)
	callerAttrs := make([]attribute.KeyValue, 1, 4)
	callerAttrs[0] = attribute.String("team", "plugins")

	tests := []struct {
		name             string
		operation        otelgenai.Operation
		agentVersion     string
		vendor           any
		inclusive        bool
		metricAttributes []attribute.KeyValue
		want             map[attribute.Key]string
		absent           []attribute.Key
	}{
		{
			name:         "full identity",
			agentVersion: agentVersion,
			vendor:       otelhook.Generation{ID: "gen_1", InclusiveTokenSemantics: true},
			want: map[attribute.Key]string{
				agentNameKey:                agentName,
				versionKey:                  agentVersion,
				otelhook.AttrTokenSemantics: otelhook.TokenSemanticsInclusive,
			},
		},
		{
			name:   "no declared version and exclusive tokens",
			vendor: &otelhook.Generation{ID: "gen_1"},
			want:   map[attribute.Key]string{agentNameKey: agentName},
			absent: []attribute.Key{versionKey, otelhook.AttrTokenSemantics},
		},
		{
			name:             "caller metric attributes survive",
			agentVersion:     agentVersion,
			vendor:           otelhook.Generation{ID: "gen_1"},
			metricAttributes: callerAttrs,
			want: map[attribute.Key]string{
				"team":       "plugins",
				agentNameKey: agentName,
				versionKey:   agentVersion,
			},
			absent: []attribute.Key{otelhook.AttrTokenSemantics},
		},
		{
			// fetch_response reports no new usage, so the hook must not label
			// its duration with token semantics. It emits no token metric.
			name:         "fetch_response skips token semantics",
			operation:    otelgenai.OperationFetchResponse,
			agentVersion: agentVersion,
			vendor:       otelhook.Generation{ID: "gen_1", InclusiveTokenSemantics: true},
			want:         map[attribute.Key]string{agentNameKey: agentName, versionKey: agentVersion},
			absent:       []attribute.Key{otelhook.AttrTokenSemantics},
		},
		{
			name:         "invocation without vendor",
			agentVersion: agentVersion,
			absent:       []attribute.Key{agentNameKey, versionKey, otelhook.AttrTokenSemantics},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

			handler := otelgenai.NewHandler(
				otelgenai.WithMeterProvider(provider),
				otelgenai.WithCaptureMode(otelgenai.CaptureNoContent),
				otelgenai.WithEndHook(otelhook.New()),
			)
			callerBefore := slices.Clone(tt.metricAttributes)
			operation := tt.operation
			if operation == "" {
				operation = otelgenai.OperationChat
			}
			inv := &otelgenai.Invocation{
				Operation:        operation,
				Provider:         "anthropic",
				RequestModel:     "claude-sonnet-5-5",
				AgentName:        agentName,
				AgentVersion:     tt.agentVersion,
				MetricAttributes: tt.metricAttributes,
				Usage:            otelgenai.Usage{Reported: true, InputTokens: 120, OutputTokens: 30},
				Vendor:           tt.vendor,
			}
			ctx := handler.Start(context.Background(), inv)
			handler.End(ctx, inv)

			points := clientMetricPoints(t, reader)
			wantMetrics := []string{"gen_ai.client.operation.duration", "gen_ai.client.token.usage"}
			if operation == otelgenai.OperationFetchResponse {
				wantMetrics = wantMetrics[:1]
			}
			for _, metricName := range wantMetrics {
				if len(points[metricName]) == 0 {
					t.Fatalf("%s has no data points", metricName)
				}
			}
			for metricName, sets := range points {
				for _, set := range sets {
					for key, want := range tt.want {
						if got, ok := set.Value(key); !ok || got.AsString() != want {
							t.Errorf("%s point %s = %q (present %t), want %q", metricName, key, got.Emit(), ok, want)
						}
					}
					for _, key := range tt.absent {
						if got, ok := set.Value(key); ok {
							t.Errorf("%s point has %s = %q, want absent", metricName, key, got.Emit())
						}
					}
				}
			}
			if !slices.Equal(tt.metricAttributes, callerBefore) {
				t.Errorf("caller metric attributes changed to %v, want %v", tt.metricAttributes, callerBefore)
			}
			if spare := tt.metricAttributes[len(tt.metricAttributes):cap(tt.metricAttributes)]; len(spare) > 0 {
				for i, kv := range spare {
					if kv.Key != "" {
						t.Errorf("hook wrote %s into the caller's spare capacity at %d", kv.Key, len(tt.metricAttributes)+i)
					}
				}
			}
		})
	}
}

// clientMetricPoints returns the attribute set of every histogram data point,
// keyed by metric name.
func clientMetricPoints(t *testing.T, reader sdkmetric.Reader) map[string][]attribute.Set {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	points := map[string][]attribute.Set{}
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Histogram[float64]:
				for _, point := range data.DataPoints {
					points[m.Name] = append(points[m.Name], point.Attributes)
				}
			case metricdata.Histogram[int64]:
				for _, point := range data.DataPoints {
					points[m.Name] = append(points[m.Name], point.Attributes)
				}
			}
		}
	}
	return points
}

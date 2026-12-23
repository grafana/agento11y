package hook

import (
	"context"
	"slices"
	"sync"

	"go.opentelemetry.io/otel/metric"
)

// The SDK records histograms in End, before Flush can confirm the export.
// Stop ends records serially, so capturing one End excludes tools and compactions.
type metricBuffer struct {
	mu      sync.Mutex
	pending []func()
}

func (b *metricBuffer) capture(end func()) []func() {
	b.mu.Lock()
	b.pending = []func(){}
	b.mu.Unlock()

	end()

	b.mu.Lock()
	defer b.mu.Unlock()
	pending := b.pending
	b.pending = nil
	return pending
}

func (b *metricBuffer) record(measure func()) {
	b.mu.Lock()
	if b.pending != nil {
		b.pending = append(b.pending, measure)
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	measure()
}

// HTTP uses the configured meter. The OTel transport requests its own meter.
type bufferedMeterProvider struct {
	metric.MeterProvider
	buffer *metricBuffer
}

func (p bufferedMeterProvider) Meter(name string, opts ...metric.MeterOption) metric.Meter {
	return bufferedMeter{p.MeterProvider.Meter(name, opts...), p.buffer}
}

type bufferedMeter struct {
	metric.Meter
	buffer *metricBuffer
}

func (m bufferedMeter) Int64Histogram(name string, opts ...metric.Int64HistogramOption) (metric.Int64Histogram, error) {
	h, err := m.Meter.Int64Histogram(name, opts...)
	return bufferedInt64Histogram{h, m.buffer}, err
}

func (m bufferedMeter) Float64Histogram(name string, opts ...metric.Float64HistogramOption) (metric.Float64Histogram, error) {
	h, err := m.Meter.Float64Histogram(name, opts...)
	return bufferedFloat64Histogram{h, m.buffer}, err
}

type bufferedInt64Histogram struct {
	metric.Int64Histogram
	buffer *metricBuffer
}

func (h bufferedInt64Histogram) Record(ctx context.Context, value int64, opts ...metric.RecordOption) {
	opts = slices.Clone(opts)
	h.buffer.record(func() { h.Int64Histogram.Record(ctx, value, opts...) })
}

type bufferedFloat64Histogram struct {
	metric.Float64Histogram
	buffer *metricBuffer
}

func (h bufferedFloat64Histogram) Record(ctx context.Context, value float64, opts ...metric.RecordOption) {
	opts = slices.Clone(opts)
	h.buffer.record(func() { h.Float64Histogram.Record(ctx, value, opts...) })
}

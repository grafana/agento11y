package hook

import (
	"context"
	"log"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/emit"
	"github.com/grafana/agento11y/plugins/agento11y/internal/otel"
)

type recordClients struct {
	cfg         config.Config
	userID      string
	providers   *otel.Providers
	logger      *log.Logger
	dirs        map[string]*clientPair
	turns       []*turnRecord
	compactions map[string]time.Time
}

type turnRecord struct {
	frag      *fragment.Fragment
	owner     *agento11y.Client
	parentID  string
	usage     agento11y.TokenUsage
	metrics   []func()
	tools     []time.Time
	confirmed bool
}

func (r *recordClients) clients() []*agento11y.Client {
	var all []*agento11y.Client
	for _, p := range r.dirs {
		if p.normal != nil {
			all = append(all, p.normal)
		}
		if p.quiet != nil {
			all = append(all, p.quiet)
		}
	}
	return all
}

func (r *recordClients) flush(ctx context.Context, handled []handledCompaction) []handledCompaction {
	flushed := map[*agento11y.Client]bool{}
	for _, client := range r.clients() {
		if err := client.Flush(ctx); err != nil {
			r.logger.Printf("agento11y flush: %v", err)
			continue
		}
		flushed[client] = true
	}
	for _, turn := range r.turns {
		f := turn.frag
		turn.confirmed = flushed[turn.owner]
		if turn.confirmed {
			for _, record := range turn.metrics {
				record()
			}
		} else {
			markPendingRetry(f.SessionID, f.TurnID, turn.parentID, &turn.usage, r.logger)
		}
		turn.metrics = nil
	}
	confirmed := handled[:0]
	for _, c := range handled {
		if !c.sent || flushed[c.owner] {
			delete(r.compactions, c.key)
			confirmed = append(confirmed, c)
		}
	}
	return confirmed
}

func (r *recordClients) shutdown(ctx context.Context, sessionID string) {
	for _, client := range r.clients() {
		_ = client.Shutdown(ctx)
	}
	if err := r.providers.Shutdown(ctx); err != nil {
		r.logger.Printf("otel: shutdown: %v", err)
	}
	delivered := r.providers.MetricsDeliveredAt()
	if delivered.IsZero() {
		return
	}
	covered := func(at time.Time) bool { return !at.IsZero() && !at.After(delivered) }
	for _, t := range r.turns {
		if t.confirmed {
			continue
		}
		var tools []int
		for i, at := range t.tools {
			if covered(at) {
				tools = append(tools, i)
			}
		}
		if len(tools) > 0 {
			if err := fragment.MarkToolsDelivered(t.frag, tools, r.logger); err != nil {
				r.logger.Printf("save tool metrics: %v", err)
			}
		}
	}
	keys := map[string]bool{}
	for key, at := range r.compactions {
		if covered(at) {
			keys[key] = true
		}
	}
	if len(keys) > 0 {
		if err := fragment.MarkCompactionsDelivered(sessionID, keys, r.logger); err != nil {
			r.logger.Printf("save compaction metrics: %v", err)
		}
	}
}

type clientPair struct {
	config        agento11y.Config
	normal, quiet *agento11y.Client
	metrics       metricBuffer
}

func (r *recordClients) directory(cwd string) (*clientPair, error) {
	if pair := r.dirs[cwd]; pair != nil {
		return pair, nil
	}
	cfg, err := emit.ClientConfig(clientOptions(r.cfg, cwd, r.userID, r.providers, r.logger))
	if err != nil {
		return nil, err
	}
	pair := &clientPair{config: cfg}
	if cfg.Meter != nil {
		pair.config.Meter = bufferedMeter{cfg.Meter, &pair.metrics}
	}
	if cfg.MeterProvider != nil {
		pair.config.MeterProvider = bufferedMeterProvider{cfg.MeterProvider, &pair.metrics}
	}
	if r.dirs == nil {
		r.dirs = map[string]*clientPair{}
	}
	r.dirs[cwd] = pair
	return pair, nil
}

// Call the returned function after End, even if enqueue failed. The SDK
// can record metrics before it reports the error.
func (p *clientPair) forRecord(delivered bool, ended *time.Time) (*agento11y.Client, func()) {
	if delivered {
		if p.quiet == nil {
			p.quiet = agento11y.NewClient(emit.WithoutMetrics(p.config))
		}
		return p.quiet, func() {}
	}
	return p.normalClient(), func() { *ended = time.Now() }
}

func (p *clientPair) normalClient() *agento11y.Client {
	if p.normal == nil {
		p.normal = agento11y.NewClient(p.config)
	}
	return p.normal
}

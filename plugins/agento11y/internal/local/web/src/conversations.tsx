import type React from 'react';
import { Fragment, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import type { ActivityBucket, TimeBucket, TimeRangeOption, TimeSpan, TokenBucketTotals } from './formatters';
import {
  bucketActivity,
  bucketTokenUsage,
  cacheInputHitPercent,
  chartBucketMs,
  chartGrid,
  chartTooltipLeftPct,
  conversationCostByModel,
  conversationCostEstimateByModel,
  conversationTime,
  durationBetweenSeconds,
  ESTIMATED_COST_TOOLTIP,
  formatAgo,
  formatBucketLabel,
  formatCost,
  formatDuration,
  formatInteger,
  formatTokens,
  NO_VALUE,
  splitWorkspacePath,
  TIME_RANGES,
  TOKEN_SERIES,
  timeRangeOption,
  tokenBreakdownTitle,
  tokenPointTime,
  useModelPrices,
  workspaceLabel,
} from './formatters';
import type { SelectOption } from './notices';
import { ACTIVE_PILL_BG, Notice, PageHero, PageShell, PillToggle, Select, Stack, SurfaceCard } from './notices';
import type { SessionDrilldown } from './routing';
import { conversationPath, isPlainLeftClick, type OpenTarget } from './routing';
import { ConversationSearchPanel, useSearchResults } from './search';
import { HistoryImportBanner } from './settings-screen';
import { AgentCell, agentHosts, Badge, Icon, iconBtn, ModelCell } from './shell';
import type {
  ConversationMetricsAggregate,
  ConversationSummary,
  ModelPrices,
  TokenBucketKey,
  TokenChartStatus,
  TokenUsagePoint,
} from './types';

/** One bar of the activity chart: the bucket bounds plus its session count. */
interface ActivityChartBucket extends TimeBucket, ActivityBucket {}

/** One bar of the token chart: the bucket bounds plus its per-series sums. */
export interface TokenChartBucket extends TimeBucket, TokenBucketTotals {}

/** The list's sort column and direction. */
export interface ListSort {
  key: string;
  dir: 'asc' | 'desc';
}

// ============================================================
// Screen 1 — Conversations list
// ============================================================

// ChartSwitch picks which metric the single chart slot shows. It
// doubles as the chart's title: the active segment names the data.
interface ChartSwitchProps {
  value?: string;
  onChange: (value: string) => void;
}

function ChartSwitch({ value, onChange }: ChartSwitchProps) {
  const options = [
    { value: 'tokens', label: 'Tokens' },
    { value: 'activity', label: 'Sessions' },
  ];
  return <PillToggle options={options} value={value} onChange={onChange} />;
}

// ChartXLabels renders at most ~5 evenly-spaced bucket labels so the
// axis stays readable instead of becoming a wall of timestamps. Empty
// slots keep the flex columns aligned with the bars above them.
interface ChartXLabelsProps {
  data: ReadonlyArray<{ t: string }>;
  gutter?: number;
}

export function ChartXLabels({ data, gutter = 0 }: ChartXLabelsProps) {
  const step = Math.max(1, Math.ceil(data.length / 5));
  return (
    <div
      style={{
        display: 'flex',
        marginLeft: 44,
        marginRight: gutter,
        marginTop: 6,
        fontSize: 10,
        color: 'var(--fg3)',
        fontFamily: 'var(--fontFamilyMonospace)',
      }}
    >
      {data.map((d, i) => {
        const last = i === data.length - 1;
        const show = i % step === 0 || last;
        return (
          <span
            key={i}
            style={{
              flex: 1,
              textAlign: last ? 'right' : 'left',
              overflow: 'hidden',
              whiteSpace: 'nowrap',
            }}
          >
            {show ? d.t : ''}
          </span>
        );
      })}
    </div>
  );
}

// ChartYAxis renders max, midpoint, and zero labels beside a plot.
interface ChartYAxisProps {
  top: string;
  mid: string;
  height?: number;
  side?: 'left' | 'right';
  color?: string;
}

export function ChartYAxis({ top, mid, height = 130, side = 'left', color = 'var(--fg3)' }: ChartYAxisProps) {
  const label: React.CSSProperties = {
    position: 'absolute',
    left: side === 'left' ? 0 : undefined,
    right: side === 'right' ? 0 : undefined,
    width: 34,
    textAlign: side === 'left' ? 'right' : 'left',
    transform: 'translateY(-50%)',
    fontSize: 10,
    lineHeight: '10px',
    color,
    fontFamily: 'var(--fontFamilyMonospace)',
    pointerEvents: 'none',
  };
  return (
    <Fragment>
      <div style={{ ...label, top: 0 }}>{top}</div>
      <div style={{ ...label, top: height / 2 }}>{mid}</div>
      <div style={{ ...label, top: height }}>0</div>
    </Fragment>
  );
}

// ChartHoverTooltip sits above its bar in viewport coordinates.
// SurfaceCard clips overflow, so an in-card absolute tooltip gets cut
// off at the card edge and then paints under the KPI tiles. HelpTip
// uses the same fixed + z-index 80 layer; the viewer bundle has no
// react-dom shim, so this stays a fixed child instead of a portal.
interface ChartHoverTooltipProps {
  plotRef: React.RefObject<HTMLDivElement>;
  index: number;
  count: number;
  children: React.ReactNode;
}

export function ChartHoverTooltip({ plotRef, index, count, children }: ChartHoverTooltipProps) {
  const [pos, setPos] = useState<{ top: number; left: number } | null>(null);

  const update = useCallback(() => {
    const el = plotRef.current;
    if (!el) return;
    const r = el.getBoundingClientRect();
    setPos({
      top: r.top - 4,
      left: r.left + (chartTooltipLeftPct(index, count) / 100) * r.width,
    });
  }, [plotRef, index, count]);

  useLayoutEffect(() => {
    update();
    window.addEventListener('scroll', update, true);
    window.addEventListener('resize', update);
    return () => {
      window.removeEventListener('scroll', update, true);
      window.removeEventListener('resize', update);
    };
  }, [update]);

  if (!pos) return null;
  return (
    <div
      role="tooltip"
      style={{
        position: 'fixed',
        left: pos.left,
        top: pos.top,
        transform: 'translate(-50%, -100%)',
        zIndex: 80,
        background: 'var(--bg-secondary)',
        border: '1px solid var(--border-medium)',
        borderRadius: 2,
        padding: '6px 8px',
        fontFamily: 'var(--fontFamilyMonospace)',
        fontSize: 11,
        color: 'var(--fg1)',
        whiteSpace: 'nowrap',
        pointerEvents: 'none',
        boxShadow: 'var(--shadow-z2)',
      }}
    >
      {children}
    </div>
  );
}

export function ChartBucketHits({
  count,
  height,
  items,
}: {
  count: number;
  height: number;
  items: Array<{
    id: string;
    label: string;
    costStatus?: string;
    onEnter: () => void;
    onLeave: () => void;
    onActivate?: () => void;
  }>;
}) {
  return (
    <div
      className="chart-bucket-hits"
      style={{
        position: 'absolute',
        inset: 0,
        height,
        display: 'grid',
        gridTemplateColumns: `repeat(${Math.max(1, count)}, minmax(0, 1fr))`,
      }}
    >
      {items.map((item) => (
        <button
          key={item.id}
          type="button"
          className={item.onActivate ? 'chart-bucket' : 'chart-bucket chart-bucket-inert'}
          data-cost-status={item.costStatus}
          aria-label={item.label}
          onMouseDown={(event) => event.preventDefault()}
          onMouseEnter={item.onEnter}
          onMouseLeave={item.onLeave}
          onFocus={item.onEnter}
          onBlur={item.onLeave}
          onClick={item.onActivate}
          onKeyDown={
            item.onActivate
              ? (event) => {
                  if (event.key === 'Enter' || event.key === ' ') {
                    event.preventDefault();
                    item.onActivate?.();
                  }
                }
              : undefined
          }
        />
      ))}
    </div>
  );
}

interface ActivityChartProps {
  data: ActivityChartBucket[];
  bucketLabel: string;
  switcher: React.ReactNode;
  selection?: TimeSpan | null;
  onBucketClick?: (bucket: ActivityChartBucket) => void;
  accent?: string;
  /** Names the rows the bars count when they are not every match. */
  coverage?: string | null;
}

function ActivityChart({
  data,
  bucketLabel,
  switcher,
  selection,
  onBucketClick,
  accent = 'var(--brand-orange)',
  coverage = null,
}: ActivityChartProps) {
  const W = 100,
    H = 32;
  const max = Math.max(1, ...data.map((d) => d.c));
  const barW = (W / Math.max(1, data.length)) * 0.7;
  const gap = (W / Math.max(1, data.length)) * 0.3;
  const [hover, setHover] = useState<number | null>(null);
  const hovered = hover === null ? null : (data[hover] ?? null);
  const plotRef = useRef<HTMLDivElement>(null);

  return (
    <SurfaceCard
      style={{
        position: 'relative',
        padding: '16px 20px 12px',
        marginBottom: 0,
      }}
    >
      <div
        style={{
          display: 'flex',
          alignItems: 'center',
          justifyContent: 'space-between',
          marginBottom: 10,
        }}
      >
        {switcher}
        <div
          style={{
            display: 'flex',
            alignItems: 'center',
            gap: 12,
            fontSize: 11,
            color: 'var(--fg3)',
            fontFamily: 'var(--fontFamilyMonospace)',
          }}
        >
          <span
            style={{
              display: 'inline-flex',
              alignItems: 'center',
              gap: 6,
            }}
          >
            <span
              style={{
                width: 10,
                height: 10,
                background: accent,
                borderRadius: 1,
              }}
            />{' '}
            count
          </span>
          {coverage && <span data-testid="activity-coverage">{coverage}</span>}
          <span>{bucketLabel}</span>
        </div>
      </div>
      <div style={{ position: 'relative' }}>
        <ChartYAxis top={String(max)} mid={String(Math.round(max / 2))} />
        <div
          ref={plotRef}
          style={{
            marginLeft: 44,
            position: 'relative',
            borderBottom: '1px solid var(--border-medium)',
          }}
        >
          <svg
            viewBox={`0 0 ${W} ${H}`}
            preserveAspectRatio="none"
            style={{ width: '100%', height: 130, display: 'block', pointerEvents: 'none' }}
            aria-hidden="true"
          >
            {[0, 0.5].map((g) => (
              <line key={g} x1={0} x2={W} y1={H * g} y2={H * g} stroke="var(--chart-grid)" strokeWidth="0.2" />
            ))}
            {data.map((d, i) => {
              const h = (d.c / max) * H;
              const x = i * (W / data.length) + gap / 2;
              const y = H - h;
              const isHover = hover === i;
              // Midpoint containment, not overlap: the window shifts a
              // little every render (now moves), so an overlap test can
              // light up two adjacent bars.
              const isSel =
                selection && (d.start + d.end) / 2 >= selection.start && (d.start + d.end) / 2 < selection.end;
              const dim = selection && !isSel;
              return (
                <g key={i}>
                  <rect x={x - 0.4} y={0} width={barW + 0.8} height={H} fill="transparent" />
                  <rect
                    x={x}
                    y={y}
                    width={barW}
                    height={Math.max(h, 0.4)}
                    fill={isHover ? 'var(--brand-orange-text)' : accent}
                    opacity={isHover || isSel ? 1 : dim ? 0.3 : 0.85}
                  />
                </g>
              );
            })}
          </svg>
          <ChartBucketHits
            count={data.length}
            height={130}
            items={data.map((d, i) => ({
              id: String(d.start),
              label: `${d.t}: ${d.c} ${d.c === 1 ? 'session' : 'sessions'}. Filter to this time bucket.`,
              onEnter: () => setHover(i),
              onLeave: () => setHover(null),
              onActivate: onBucketClick ? () => onBucketClick(d) : undefined,
            }))}
          />
          {hover !== null && hovered && (
            <ChartHoverTooltip plotRef={plotRef} index={hover} count={data.length}>
              <span style={{ color: 'var(--fg3)' }}>{hovered.t}</span> · {hovered.c}{' '}
              {hovered.c === 1 ? 'session' : 'sessions'}
            </ChartHoverTooltip>
          )}
        </div>
        <ChartXLabels data={data} />
      </div>
    </SurfaceCard>
  );
}

// Stacked token-usage-over-time chart. Mirrors ActivityChart's frame
// but stacks the five disjoint token series per bucket, with a
// per-model filter and a click-to-toggle legend. data comes from
// bucketTokenUsage.
interface TokenChartProps {
  data: TokenChartBucket[];
  bucketLabel: string;
  grandTotal: number;
  models: string[];
  model: string;
  onModelChange: (model: string) => void;
  hidden: ReadonlySet<TokenBucketKey>;
  onToggleSeries: (key: TokenBucketKey) => void;
  switcher: React.ReactNode;
  selection?: TimeSpan | null;
  onBucketClick?: (bucket: TokenChartBucket) => void;
  status?: TokenChartStatus;
}

function tokenChartMessage(status: TokenChartStatus, empty: boolean, model: string): string | null {
  if (status === 'loading') return 'Loading token usage…';
  if (status === 'error') return 'Token usage failed to load. Session rows and totals are unaffected.';
  if (status === 'unsupported') {
    return 'This receiver does not apply session filters to token usage. Update agento11y to chart these filters.';
  }
  if (!empty) return null;
  return `No token usage ${model !== 'all' ? `for ${model} ` : ''}in this range`;
}

export function TokenChart({
  data,
  bucketLabel,
  grandTotal,
  models,
  model,
  onModelChange,
  hidden,
  onToggleSeries,
  switcher,
  selection,
  onBucketClick,
  status = 'ready',
}: TokenChartProps) {
  const W = 100,
    H = 32;
  const barW = (W / Math.max(1, data.length)) * 0.7;
  const gap = (W / Math.max(1, data.length)) * 0.3;
  const [hover, setHover] = useState<number | null>(null);
  const hovered = hover === null ? null : (data[hover] ?? null);
  const plotRef = useRef<HTMLDivElement>(null);
  // Only show legend entries for series that actually appear, so a
  // pure-Anthropic store doesn't carry an always-zero "Reasoning"
  // swatch. Fall back to the full set when there's no data at all.
  const present = TOKEN_SERIES.filter((s) => data.some((d) => d[s.key] > 0));
  const legend = present.length ? present : TOKEN_SERIES;
  // Hidden series drop out of the bars, the tooltip, and the y scale,
  // so toggling a dominant series (usually cache reads) rescales the
  // chart to show what's left.
  const visible = TOKEN_SERIES.filter((s) => !hidden.has(s.key));
  const visibleTotal = (d: TokenChartBucket) => visible.reduce((acc, s) => acc + (d[s.key] || 0), 0);
  const max = Math.max(1, ...data.map(visibleTotal));
  const empty = grandTotal === 0 || status !== 'ready';
  const message = tokenChartMessage(status, grandTotal === 0, model);

  return (
    <SurfaceCard
      style={{
        position: 'relative',
        padding: '16px 20px 12px',
        marginBottom: 0,
      }}
    >
      <div
        style={{
          display: 'flex',
          alignItems: 'center',
          justifyContent: 'space-between',
          marginBottom: 10,
          gap: 12,
          flexWrap: 'wrap',
        }}
      >
        {switcher}
        <div
          style={{
            display: 'flex',
            alignItems: 'center',
            gap: 12,
            fontSize: 11,
            color: 'var(--fg3)',
            fontFamily: 'var(--fontFamilyMonospace)',
            flexWrap: 'wrap',
          }}
        >
          {legend.map((s) => {
            const off = hidden.has(s.key);
            return (
              <button
                key={s.key}
                type="button"
                onClick={() => onToggleSeries(s.key)}
                title={off ? `Show ${s.label}` : `Hide ${s.label}`}
                style={{
                  display: 'inline-flex',
                  alignItems: 'center',
                  gap: 6,
                  background: 'transparent',
                  border: 'none',
                  padding: 0,
                  cursor: 'pointer',
                  font: 'inherit',
                  color: off ? 'var(--fg3)' : 'inherit',
                  textDecoration: off ? 'line-through' : 'none',
                }}
              >
                <span
                  style={{
                    width: 10,
                    height: 10,
                    boxSizing: 'border-box',
                    background: off ? 'transparent' : s.color,
                    border: `1px solid ${off ? 'var(--border-medium)' : s.color}`,
                    borderRadius: 1,
                  }}
                />{' '}
                {s.label}
              </button>
            );
          })}
          {models.length > 0 && (
            <Select
              value={model}
              onChange={onModelChange}
              title="Chart model (chart only; session rows and totals keep the toolbar filters)"
              prefix="Chart only"
              options={[{ value: 'all', label: 'All models' }, ...models.map((m) => ({ value: m, label: m }))]}
              trigger={{
                height: 24,
                minWidth: 108,
                padding: '0 6px',
                borderRadius: 2,
                background: 'var(--bg-primary)',
                fontSize: 11,
                fontFamily: 'var(--fontFamilyMonospace)',
              }}
              menu={{ fontFamily: 'var(--fontFamilyMonospace)' }}
            />
          )}
          <span>{bucketLabel}</span>
        </div>
      </div>
      <div style={{ position: 'relative' }}>
        {!empty && visible.length > 0 && <ChartYAxis top={formatTokens(max)} mid={formatTokens(Math.round(max / 2))} />}
        <div
          ref={plotRef}
          style={{
            marginLeft: 44,
            position: 'relative',
            borderBottom: '1px solid var(--border-medium)',
          }}
        >
          <svg
            viewBox={`0 0 ${W} ${H}`}
            preserveAspectRatio="none"
            style={{ width: '100%', height: 130, display: 'block', pointerEvents: 'none' }}
            aria-hidden="true"
          >
            {[0, 0.5].map((g) => (
              <line key={g} x1={0} x2={W} y1={H * g} y2={H * g} stroke="var(--chart-grid)" strokeWidth="0.2" />
            ))}
            {data.map((d, i) => {
              const x = i * (W / data.length) + gap / 2;
              const isHover = hover === i;
              // Midpoint containment, not overlap — see ActivityChart.
              const isSel =
                selection && (d.start + d.end) / 2 >= selection.start && (d.start + d.end) / 2 < selection.end;
              const dim = selection && !isSel;
              const barOpacity = isHover || isSel ? 1 : dim ? 0.3 : 0.85;
              let yTop = H;
              const segs: React.ReactElement[] = [];
              for (const s of status === 'ready' ? visible : []) {
                const v = d[s.key] || 0;
                if (v <= 0) continue;
                const h = (v / max) * H;
                yTop -= h;
                segs.push(
                  <rect
                    key={s.key}
                    x={x}
                    y={yTop}
                    width={barW}
                    height={Math.max(h, 0.2)}
                    fill={s.color}
                    opacity={barOpacity}
                  />,
                );
              }
              return (
                <g key={i}>
                  <rect x={x - 0.4} y={0} width={barW + 0.8} height={H} fill="transparent" />
                  {segs}
                </g>
              );
            })}
          </svg>
          <ChartBucketHits
            count={data.length}
            height={130}
            items={data.map((d, i) => ({
              id: String(d.start),
              label: `${d.t}: ${formatTokens(visibleTotal(d))} tokens${onBucketClick ? '. Filter to this time bucket.' : ''}`,
              onEnter: () => setHover(i),
              onLeave: () => setHover(null),
              onActivate: onBucketClick ? () => onBucketClick(d) : undefined,
            }))}
          />
          {message && (
            <div
              role={status === 'error' ? 'alert' : 'status'}
              style={{
                position: 'absolute',
                top: 0,
                left: 0,
                right: 0,
                height: 130,
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'center',
                fontSize: 11,
                color: 'var(--fg3)',
                fontFamily: 'var(--fontFamilyMonospace)',
                pointerEvents: 'none',
              }}
            >
              {message}
            </div>
          )}
          {hover !== null && hovered && visibleTotal(hovered) > 0 && (
            <ChartHoverTooltip plotRef={plotRef} index={hover} count={data.length}>
              <div style={{ color: 'var(--fg3)', marginBottom: 4 }}>
                {hovered.t} · {formatTokens(visibleTotal(hovered))} tok
              </div>
              {visible
                .filter((s) => hovered[s.key] > 0)
                .map((s) => (
                  <div
                    key={s.key}
                    style={{
                      display: 'flex',
                      alignItems: 'center',
                      gap: 8,
                    }}
                  >
                    <span
                      style={{
                        width: 8,
                        height: 8,
                        background: s.color,
                        borderRadius: 1,
                      }}
                    />
                    <span style={{ color: 'var(--fg2)' }}>{s.label}</span>
                    <span
                      style={{
                        marginLeft: 'auto',
                        color: 'var(--fg1)',
                      }}
                    >
                      {formatTokens(hovered[s.key])}
                    </span>
                  </div>
                ))}
            </ChartHoverTooltip>
          )}
        </div>
        <ChartXLabels data={data} />
      </div>
    </SurfaceCard>
  );
}

interface TimeRangePickerProps {
  value?: string;
  onChange: (value: string) => void;
  ranges?: TimeRangeOption[];
}

export function TimeRangePicker({ value, onChange, ranges = TIME_RANGES }: TimeRangePickerProps) {
  const [open, setOpen] = useState(false);
  // TIME_RANGES is never empty, so the last fallback always resolves.
  const selected = (ranges.find((r) => r.value === value) ||
    ranges[ranges.length - 1] ||
    TIME_RANGES[0]) as TimeRangeOption;
  return (
    <div style={{ position: 'relative', flex: '0 0 auto' }}>
      <button
        type="button"
        onClick={() => setOpen((o) => !o)}
        onBlur={(e) => {
          if (!e.currentTarget.parentElement?.contains(e.relatedTarget)) setOpen(false);
        }}
        title="Time range"
        style={{
          height: 34,
          minWidth: 166,
          padding: '0 10px',
          border: '1px solid var(--border-medium)',
          borderRadius: 2,
          background: 'var(--control-bg)',
          color: 'var(--fg1)',
          fontSize: 13,
          fontFamily: 'var(--fontFamily)',
          display: 'inline-flex',
          alignItems: 'center',
          justifyContent: 'space-between',
          gap: 10,
          cursor: 'pointer',
        }}
      >
        <span
          style={{
            display: 'inline-flex',
            alignItems: 'center',
            gap: 8,
          }}
        >
          <Icon name="clock" size={14} style={{ color: 'var(--fg3)' }} />
          {selected.label}
        </span>
        <Icon name="chevron" size={14} style={{ color: 'var(--fg3)' }} />
      </button>
      {open && (
        <div
          style={{
            position: 'absolute',
            top: 39,
            right: 0,
            zIndex: 30,
            minWidth: 190,
            padding: 4,
            border: '1px solid var(--border-strong)',
            borderRadius: 2,
            background: 'var(--bg-secondary)',
            boxShadow: 'var(--menu-shadow)',
          }}
        >
          {ranges.map((r) => {
            const active = r.value === selected.value;
            return (
              <button
                key={r.value}
                type="button"
                onMouseDown={(e) => e.preventDefault()}
                onClick={() => {
                  onChange(r.value);
                  setOpen(false);
                }}
                style={{
                  width: '100%',
                  height: 30,
                  display: 'flex',
                  alignItems: 'center',
                  justifyContent: 'space-between',
                  gap: 10,
                  padding: '0 9px',
                  border: 'none',
                  borderRadius: 5,
                  background: active ? ACTIVE_PILL_BG : 'transparent',
                  color: active ? 'var(--primary-text)' : 'var(--fg1)',
                  fontSize: 12,
                  fontFamily: 'var(--fontFamily)',
                  cursor: 'pointer',
                  textAlign: 'left',
                }}
              >
                <span>{r.label}</span>
                {active && <Icon name="check" size={12} />}
              </button>
            );
          })}
        </div>
      )}
    </div>
  );
}

export const GROUP_BY_OPTIONS: SelectOption[] = [
  { value: 'workspace', label: 'Workspace' },
  { value: 'agent', label: 'Agent' },
  { value: 'model', label: 'Model' },
  { value: 'day', label: 'Day' },
  { value: 'none', label: 'None' },
];

/** A workspace's running totals while they accumulate over a range. */
interface WorkspaceTotals {
  path: string;
  count: number;
  cost: number;
  /** False once a session in the workspace ran on a model with no price. */
  costComplete: boolean;
  tokens: number;
  dur: number;
  /** Last activity, in epoch milliseconds. */
  last: number;
}

/** One row of the workspace facet: cost is null when nothing in it could be priced. */
export interface WorkspaceAggregate extends Omit<WorkspaceTotals, 'cost'> {
  cost: number | null;
}

function workspaceAggregates(conversations: ConversationSummary[], prices: ModelPrices | null): WorkspaceAggregate[] {
  const map = new Map<string, WorkspaceTotals>();
  for (const conversation of conversations) {
    const path = conversation.workspace || '';
    let aggregate = map.get(path);
    if (!aggregate) {
      aggregate = {
        path,
        count: 0,
        cost: 0,
        costComplete: true,
        tokens: 0,
        dur: 0,
        last: 0,
      };
      map.set(path, aggregate);
    }
    aggregate.count++;
    const estimate = conversationCostEstimateByModel(conversation, prices);
    if (!estimate.complete) aggregate.costComplete = false;
    if (estimate.value != null) aggregate.cost += estimate.value;
    aggregate.tokens += conversation.total_tokens || 0;
    const duration = durationBetweenSeconds(conversation.started_at, conversation.last_activity);
    if (duration != null) aggregate.dur += duration;
    const activity = conversationTime(conversation);
    if (activity != null && activity > aggregate.last) aggregate.last = activity;
  }
  return [...map.values()]
    .map((aggregate) => ({
      ...aggregate,
      // Keep the priced sum when a workspace mixes priced and
      // unpriced sessions. Null only when nothing in it can be
      // priced, so share bars match the total cost.
      cost: aggregate.costComplete || aggregate.cost > 0 ? aggregate.cost : null,
    }))
    .sort((a, b) => b.last - a.last);
}

interface WorkspaceFacetProps {
  workspaces: WorkspaceAggregate[];
  selected?: string | null;
  onSelect: (path: string | null) => void;
  totalCount: number;
  totalCost: number | null;
  now: number;
  rangeLabel: string;
  countLabel?: string;
  fromRows?: boolean;
}

export function WorkspaceFacet({
  workspaces,
  selected,
  onSelect,
  totalCount,
  totalCost,
  now,
  rangeLabel,
  countLabel = 'workspaces',
  fromRows = false,
}: WorkspaceFacetProps) {
  const [open, setOpen] = useState(false);
  const [filter, setFilter] = useState('');
  const [cursor, setCursor] = useState(0);
  const rootRef = useRef<HTMLDivElement>(null);
  const buttonRef = useRef<HTMLButtonElement>(null);
  const inputRef = useRef<HTMLInputElement>(null);
  const listRef = useRef<HTMLDivElement>(null);
  const optionRefs = useRef(new Map<number, HTMLButtonElement>());
  const selectedPath = selected == null ? null : splitWorkspacePath(selected);
  const selectedParent = selectedPath?.dir
    ? selectedPath.dir === '/'
      ? '/'
      : `${splitWorkspacePath(selectedPath.dir).leaf}/`
    : '';
  const shown = useMemo(() => {
    const q = filter.trim().toLowerCase();
    return q ? workspaces.filter((w) => (w.path || '').toLowerCase().includes(q)) : workspaces;
  }, [workspaces, filter]);
  const selectedInRange = workspaces.some((w) => w.path === selected);
  const noMatches = filter.trim().length > 0 && shown.length === 0;
  const activeOptionId =
    cursor < 0 ? undefined : cursor === 0 ? 'workspace-facet-option-all' : `workspace-facet-option-${cursor - 1}`;

  useEffect(() => {
    setCursor((current) => (noMatches ? -1 : Math.max(0, Math.min(current, shown.length))));
  }, [shown.length, noMatches]);

  // shown.length is a trigger, not a value the body reads: the option the cursor
  // points at moves when the list is refiltered, so the scroll has to be redone.
  // biome-ignore lint/correctness/useExhaustiveDependencies: shown.length re-runs the scroll
  useEffect(() => {
    if (!open || cursor <= 0) return;
    const list = listRef.current;
    const option = optionRefs.current.get(cursor);
    if (!list || !option) return;
    const listRect = list.getBoundingClientRect();
    const optionRect = option.getBoundingClientRect();
    if (optionRect.top < listRect.top) list.scrollTop -= listRect.top - optionRect.top;
    else if (optionRect.bottom > listRect.bottom) list.scrollTop += optionRect.bottom - listRect.bottom;
  }, [open, cursor, shown.length]);

  const close = (refocus: boolean) => {
    setOpen(false);
    if (refocus && buttonRef.current) buttonRef.current.focus();
  };
  const openMenu = () => {
    const selectedIndex = workspaces.findIndex((w) => w.path === selected);
    setFilter('');
    setCursor(selectedIndex < 0 ? 0 : selectedIndex + 1);
    setOpen(true);
    setTimeout(() => inputRef.current?.focus(), 0);
  };
  const pick = (path: string | null) => {
    onSelect(path);
    close(true);
  };
  const onKeyDown = (e: React.KeyboardEvent<HTMLDivElement>) => {
    if (!open) {
      if (e.key === 'Enter' || e.key === ' ' || e.key === 'ArrowDown') {
        e.preventDefault();
        openMenu();
      }
      return;
    }
    if (e.key === 'Escape') {
      e.preventDefault();
      close(true);
      return;
    }
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      if (!noMatches) setCursor((current) => Math.min(shown.length, Math.max(0, current + 1)));
      return;
    }
    if (e.key === 'ArrowUp') {
      e.preventDefault();
      if (!noMatches) setCursor((current) => Math.max(0, current - 1));
      return;
    }
    if ((e.key === 'Home' || e.key === 'End') && e.target === inputRef.current) return;
    if (e.key === 'Home') {
      e.preventDefault();
      setCursor(noMatches ? -1 : 0);
      return;
    }
    if (e.key === 'End') {
      e.preventDefault();
      setCursor(noMatches ? -1 : shown.length);
      return;
    }
    if (e.key === 'Enter') {
      e.preventDefault();
      if (cursor < 0) return;
      if (cursor === 0) {
        pick(null);
        return;
      }
      const workspace = shown[cursor - 1];
      if (workspace) pick(workspace.path);
    }
  };

  const triggerCount = selectedPath
    ? `${formatInteger(selectedInRange ? 1 : 0)}/${formatInteger(workspaces.length)}`
    : formatInteger(workspaces.length);

  return (
    // biome-ignore lint/a11y/noStaticElementInteractions: Child controls own focus; the wrapper handles their keyboard events.
    <div
      ref={rootRef}
      role="presentation"
      style={{ position: 'relative', flex: '0 0 auto' }}
      onBlur={(e) => {
        if (!rootRef.current?.contains(e.relatedTarget)) setOpen(false);
      }}
      onKeyDown={onKeyDown}
    >
      <button
        ref={buttonRef}
        type="button"
        title="Filter by workspace"
        aria-haspopup="listbox"
        aria-expanded={open}
        onClick={() => (open ? close(false) : openMenu())}
        style={{
          height: 34,
          minWidth: 198,
          maxWidth: 360,
          padding: '0 10px',
          border: `1px solid ${selectedPath ? 'var(--primary-border)' : 'var(--border-medium)'}`,
          borderRadius: 2,
          background: 'var(--control-bg)',
          color: 'var(--fg1)',
          fontSize: 13,
          fontFamily: 'var(--fontFamily)',
          display: 'inline-flex',
          alignItems: 'center',
          justifyContent: 'space-between',
          gap: 10,
          cursor: 'pointer',
        }}
      >
        <span
          style={{
            display: 'inline-flex',
            alignItems: 'center',
            gap: 8,
            minWidth: 0,
          }}
        >
          <Icon name="box" size={14} style={{ color: 'var(--fg3)' }} />
          {selectedPath ? (
            <Fragment>
              <span
                style={{
                  color: 'var(--fg-max)',
                  whiteSpace: 'nowrap',
                }}
              >
                {selectedPath.leaf}
              </span>
              {selectedParent && (
                <span
                  style={{
                    minWidth: 0,
                    overflow: 'hidden',
                    textOverflow: 'ellipsis',
                    whiteSpace: 'nowrap',
                    color: 'var(--fg3)',
                    fontFamily: 'var(--fontFamilyMonospace)',
                    fontSize: 10.5,
                  }}
                >
                  {selectedParent}
                </span>
              )}
            </Fragment>
          ) : (
            <span style={{ whiteSpace: 'nowrap' }}>All {countLabel}</span>
          )}
        </span>
        <span
          style={{
            display: 'inline-flex',
            alignItems: 'center',
            gap: 8,
            color: 'var(--fg3)',
            fontFamily: 'var(--fontFamilyMonospace)',
            fontSize: 11,
            whiteSpace: 'nowrap',
          }}
        >
          {triggerCount}
          <Icon name="chevron" size={14} />
        </span>
      </button>
      {open && (
        <div
          style={{
            position: 'absolute',
            top: 'calc(100% + 5px)',
            left: 0,
            zIndex: 30,
            width: 420,
            padding: 6,
            border: '1px solid var(--border-strong)',
            borderRadius: 2,
            background: 'var(--bg-secondary)',
            boxShadow: 'var(--menu-shadow)',
          }}
        >
          <div
            style={{
              height: 30,
              display: 'flex',
              alignItems: 'center',
              gap: 7,
              padding: '0 9px',
              background: 'var(--panel-bg)',
              borderRadius: 2,
              color: 'var(--fg3)',
            }}
          >
            <Icon name="search" size={13} />
            <input
              ref={inputRef}
              value={filter}
              onChange={(e) => {
                const next = e.target.value;
                const q = next.trim().toLowerCase();
                setFilter(next);
                setCursor(
                  q.length === 0 ? 0 : workspaces.some((w) => (w.path || '').toLowerCase().includes(q)) ? 1 : -1,
                );
              }}
              placeholder="Filter workspaces…"
              role="combobox"
              aria-label="Filter workspaces"
              aria-autocomplete="list"
              aria-controls="workspace-facet-listbox"
              aria-expanded={open}
              aria-activedescendant={activeOptionId}
              style={{
                flex: 1,
                minWidth: 0,
                border: 'none',
                outline: 'none',
                background: 'transparent',
                color: 'var(--fg1)',
                fontFamily: 'var(--fontFamily)',
                fontSize: 12,
              }}
            />
          </div>
          <div id="workspace-facet-listbox" role="listbox" aria-label="Workspaces">
            <button
              id="workspace-facet-option-all"
              type="button"
              role="option"
              aria-selected={selected == null}
              onMouseDown={(e) => e.preventDefault()}
              onMouseEnter={() => setCursor(0)}
              onClick={() => pick(null)}
              style={{
                width: '100%',
                minHeight: 34,
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'space-between',
                gap: 12,
                padding: '7px 9px',
                border: 'none',
                borderRadius: 2,
                background: cursor === 0 ? ACTIVE_PILL_BG : 'transparent',
                color: selected == null ? 'var(--primary-text)' : 'var(--fg1)',
                cursor: 'pointer',
                fontFamily: 'var(--fontFamily)',
                fontSize: 12.5,
                textAlign: 'left',
              }}
            >
              <span>All {countLabel}</span>
              <span
                style={{
                  color: 'var(--fg3)',
                  fontFamily: 'var(--fontFamilyMonospace)',
                  fontSize: 11,
                }}
              >
                {formatInteger(totalCount)} · {formatCost(totalCost)}
              </span>
            </button>
            <div
              style={{
                height: 1,
                margin: '5px 4px',
                background: 'var(--border-weak)',
              }}
            />
            <div ref={listRef} style={{ maxHeight: 296, overflowY: 'auto' }}>
              {shown.map((w, i) => {
                const path = splitWorkspacePath(w.path);
                const active = selected === w.path;
                const shareAvailable = totalCost != null && totalCost > 0 && w.cost != null;
                const share = shareAvailable && w.cost != null && totalCost != null ? w.cost / totalCost : null;
                const pct = share == null ? null : Math.round(share * 100);
                return (
                  <button
                    key={w.path || '(unknown)'}
                    id={`workspace-facet-option-${i}`}
                    ref={(node) => {
                      if (node) optionRefs.current.set(i + 1, node);
                      else optionRefs.current.delete(i + 1);
                    }}
                    type="button"
                    role="option"
                    aria-selected={active}
                    title={w.path || '(unknown)'}
                    onMouseDown={(e) => e.preventDefault()}
                    onMouseEnter={() => setCursor(i + 1)}
                    onClick={() => pick(w.path)}
                    style={{
                      width: '100%',
                      display: 'grid',
                      gridTemplateColumns: '1fr 54px 62px 56px',
                      alignItems: 'center',
                      gap: 10,
                      padding: '7px 9px',
                      border: 'none',
                      borderRadius: 2,
                      background: cursor === i + 1 ? ACTIVE_PILL_BG : 'transparent',
                      color: active ? 'var(--primary-text)' : 'var(--fg1)',
                      cursor: 'pointer',
                      textAlign: 'left',
                    }}
                  >
                    <span
                      style={{
                        minWidth: 0,
                        display: 'flex',
                        flexDirection: 'column',
                        gap: 2,
                      }}
                    >
                      <span
                        style={{
                          overflow: 'hidden',
                          textOverflow: 'ellipsis',
                          whiteSpace: 'nowrap',
                          color: active ? 'var(--primary-text)' : 'var(--fg-max)',
                          fontFamily: 'var(--fontFamily)',
                          fontSize: 12.5,
                        }}
                      >
                        {path.leaf}
                      </span>
                      <span
                        style={{
                          overflow: 'hidden',
                          textOverflow: 'ellipsis',
                          whiteSpace: 'nowrap',
                          direction: 'rtl',
                          textAlign: 'left',
                          color: 'var(--fg3)',
                          fontFamily: 'var(--fontFamilyMonospace)',
                          fontSize: 10,
                        }}
                      >
                        {path.dir || NO_VALUE}
                      </span>
                    </span>
                    <span
                      style={{
                        color: 'var(--fg2)',
                        fontFamily: 'var(--fontFamilyMonospace)',
                        fontSize: 11,
                        textAlign: 'right',
                      }}
                    >
                      {formatInteger(w.count)}
                    </span>
                    <span
                      style={{
                        color: 'var(--fg1)',
                        fontFamily: 'var(--fontFamilyMonospace)',
                        fontSize: 11,
                        textAlign: 'right',
                      }}
                    >
                      {formatCost(w.cost)}
                    </span>
                    <span
                      style={{
                        minWidth: 0,
                        display: 'flex',
                        flexDirection: 'column',
                        gap: 4,
                        color: 'var(--fg3)',
                        fontFamily: 'var(--fontFamilyMonospace)',
                        fontSize: 10,
                        textAlign: 'right',
                      }}
                    >
                      <span>{formatAgo(w.last ? new Date(w.last).toISOString() : null, now)}</span>
                      <span
                        role="img"
                        title={pct == null ? 'Spend share unavailable' : `${pct}% of range spend`}
                        aria-label={pct == null ? 'Spend share unavailable' : `${pct}% of range spend`}
                        style={{
                          display: 'block',
                          height: 2,
                          borderRadius: 2,
                          background: 'var(--share-track)',
                          overflow: 'hidden',
                        }}
                      >
                        <span
                          style={{
                            display: 'block',
                            width: `${Math.max(0, Math.min(100, pct || 0))}%`,
                            height: '100%',
                            background: 'var(--brand-orange)',
                          }}
                        />
                      </span>
                    </span>
                  </button>
                );
              })}
              {shown.length === 0 && (
                <div
                  style={{
                    padding: '14px 9px',
                    color: 'var(--fg3)',
                    fontFamily: 'var(--fontFamilyMonospace)',
                    fontSize: 11,
                  }}
                >
                  No matching workspaces.
                </div>
              )}
            </div>
          </div>
          <div
            style={{
              display: 'flex',
              justifyContent: 'space-between',
              gap: 12,
              padding: '7px 9px 2px',
              color: 'var(--fg3)',
              fontFamily: 'var(--fontFamilyMonospace)',
              fontSize: 10.5,
            }}
          >
            <span>
              {formatInteger(workspaces.length)} {countLabel} · {rangeLabel}
              {fromRows ? ` · from the ${formatInteger(totalCount)} listed sessions` : ''}
            </span>
            <span>sessions · cost · share</span>
          </div>
        </div>
      )}
    </div>
  );
}

interface FilterBarProps {
  query: string;
  onQueryChange: (value: string) => void;
  inputRef?: React.RefObject<HTMLInputElement>;
  /** null while a text search replaces the range filters. */
  timeRange?: string | null;
  onTimeRangeChange?: ((value: string) => void) | null;
  workspaces?: WorkspaceAggregate[];
  workspace?: string | null;
  onWorkspaceChange?: (path: string | null) => void;
  workspaceSessionCount?: number;
  workspaceTotalCost?: number | null;
  now: number;
  rangeLabel: string;
  groupBy?: string;
  onGroupByChange?: (value: string) => void;
  agentFilter?: string;
  onAgentFilterChange?: (value: string) => void;
  agentOptions?: string[];
  modelFilter?: string;
  onModelFilterChange?: (value: string) => void;
  modelOptions?: string[];
  statusFilter?: string;
  onStatusFilterChange?: (value: string) => void;
  activeFilterCount?: number;
  onClearFilters?: () => void;
  onRefresh?: () => void;
  refreshing?: boolean;
  placeholder?: string;
  onInputKeyDown?: (e: React.KeyboardEvent<HTMLInputElement>) => void;
  rightAdornment?: React.ReactNode;
}

function FilterBar({
  query,
  onQueryChange,
  inputRef,
  timeRange,
  onTimeRangeChange,
  workspaces = [],
  workspace,
  onWorkspaceChange,
  workspaceSessionCount = 0,
  workspaceTotalCost = 0,
  now,
  rangeLabel,
  groupBy,
  onGroupByChange,
  agentFilter = 'all',
  onAgentFilterChange,
  agentOptions = [],
  modelFilter = 'all',
  onModelFilterChange,
  modelOptions = [],
  statusFilter = 'all',
  onStatusFilterChange,
  activeFilterCount = 0,
  onClearFilters,
  onRefresh,
  refreshing,
  placeholder = 'Filter by title, id, workspace, agent, model…',
  onInputKeyDown,
  rightAdornment,
}: FilterBarProps) {
  const showTimeRange = !!timeRange && !!onTimeRangeChange;
  const showWorkspaceFacet = !!onWorkspaceChange;
  const showGroupBy = !!onGroupByChange;
  const showAgentFilter = !!onAgentFilterChange;
  const showModelFilter = !!onModelFilterChange;
  const showStatusFilter = !!onStatusFilterChange;
  const selectStyle: React.CSSProperties = {
    height: 34,
    minWidth: 132,
    padding: '0 30px 0 11px',
    border: '1px solid var(--border-medium)',
    borderRadius: 2,
    background: 'var(--control-bg)',
    color: 'var(--fg1)',
    fontSize: 13,
    fontFamily: 'var(--fontFamily)',
  };
  return (
    <Stack direction="row" align="stretch" gap={8} style={{ marginBottom: 16, fontSize: 13, flexWrap: 'wrap' }}>
      <Stack
        direction="row"
        align="center"
        gap={8}
        style={{
          flex: '1 1 260px',
          padding: '0 11px',
          height: 34,
          border: '1px solid var(--border-medium)',
          borderRadius: 2,
          background: 'var(--control-bg)',
          color: 'var(--fg3)',
          boxShadow: 'var(--search-inset-shadow)',
        }}
      >
        <Icon name="search" size={14} />
        <input
          ref={inputRef}
          value={query}
          onChange={(e) => onQueryChange(e.target.value)}
          onKeyDown={onInputKeyDown}
          placeholder={placeholder}
          style={{
            flex: 1,
            background: 'transparent',
            border: 'none',
            outline: 'none',
            color: 'var(--fg1)',
            fontSize: 13,
            fontFamily: 'var(--fontFamily)',
          }}
        />
        {rightAdornment !== undefined ? (
          rightAdornment
        ) : (
          <span
            title="Press Command-K or Control-K to focus search"
            style={{
              fontFamily: 'var(--fontFamilyMonospace)',
              fontSize: 11,
              color: 'var(--fg3)',
              padding: '1px 6px',
              border: '1px solid var(--border-weak)',
              borderRadius: 2,
            }}
          >
            ⌘K
          </span>
        )}
      </Stack>
      {showWorkspaceFacet && (
        <WorkspaceFacet
          workspaces={workspaces}
          selected={workspace}
          onSelect={onWorkspaceChange}
          totalCount={workspaceSessionCount}
          totalCost={workspaceTotalCost}
          now={now}
          rangeLabel={rangeLabel}
          fromRows
        />
      )}
      {showTimeRange && <TimeRangePicker value={timeRange} onChange={onTimeRangeChange} />}
      {showGroupBy && (
        <Select
          value={groupBy}
          onChange={onGroupByChange}
          title="Group sessions"
          icon="sortlines"
          prefix="Group by"
          trigger={{ ...selectStyle, minWidth: 196, padding: '0 10px' }}
          options={GROUP_BY_OPTIONS}
        />
      )}
      {showAgentFilter && (
        <Select
          value={agentFilter}
          onChange={onAgentFilterChange}
          title="Filter by agent"
          trigger={selectStyle}
          options={[{ value: 'all', label: 'All agents' }, ...agentOptions.map((a) => ({ value: a, label: a }))]}
        />
      )}
      {showModelFilter && (
        <Select
          value={modelFilter}
          onChange={onModelFilterChange}
          title="Filter by model"
          trigger={{ ...selectStyle, minWidth: 150 }}
          options={[{ value: 'all', label: 'All models' }, ...modelOptions.map((m) => ({ value: m, label: m }))]}
        />
      )}
      {showStatusFilter && (
        <Select
          value={statusFilter}
          onChange={onStatusFilterChange}
          title="Filter by status"
          trigger={selectStyle}
          options={[
            { value: 'all', label: 'All status' },
            { value: 'errors', label: 'Errors' },
            { value: 'subagents', label: 'Has subagents' },
          ]}
        />
      )}
      {activeFilterCount > 0 && onClearFilters && (
        <button
          type="button"
          onClick={onClearFilters}
          style={{
            ...iconBtn,
            width: 'auto',
            height: 34,
            padding: '0 11px',
            border: '1px solid var(--border-medium)',
            borderRadius: 2,
            color: 'var(--fg2)',
            gap: 6,
            flex: '0 0 auto',
            whiteSpace: 'nowrap',
          }}
          title="Clear session filters"
          onMouseEnter={(e) => {
            e.currentTarget.style.background = 'var(--action-hover)';
            e.currentTarget.style.color = 'var(--fg1)';
          }}
          onMouseLeave={(e) => {
            e.currentTarget.style.background = 'transparent';
            e.currentTarget.style.color = 'var(--fg2)';
          }}
        >
          <Icon name="close" size={13} />
          Clear
        </button>
      )}
      <button
        type="button"
        onClick={onRefresh}
        disabled={refreshing}
        style={{
          ...iconBtn,
          height: 34,
          width: 34,
          flex: '0 0 34px',
          border: '1px solid var(--border-medium)',
          borderRadius: 2,
          opacity: refreshing ? 0.5 : 1,
          cursor: refreshing ? 'wait' : 'pointer',
        }}
        title="Refresh"
        onMouseEnter={(e) => {
          if (!refreshing) {
            e.currentTarget.style.background = 'var(--action-hover)';
            e.currentTarget.style.color = 'var(--fg1)';
          }
        }}
        onMouseLeave={(e) => {
          e.currentTarget.style.background = 'transparent';
          e.currentTarget.style.color = 'var(--fg2)';
        }}
      >
        <Icon name="refresh" size={14} />
      </button>
    </Stack>
  );
}

/** A session counts as recently active for this long after its last captured model call. */
export const RECENT_ACTIVITY_MS = 2 * 60 * 1000;
const RECENT_ACTIVITY_TITLE = 'Model call recorded in the last 2 minutes';

/**
 * The epoch milliseconds at which the session stops counting as recently
 * active, or null when it does not count at `now`. A future capture time is
 * treated as unusable rather than as fresh.
 */
function recentActivityDeadline(c: ConversationSummary, now: number): number | null {
  if (!c.last_capture_at) return null;
  const at = Date.parse(c.last_capture_at);
  if (!Number.isFinite(at) || at > now) return null;
  const deadline = at + RECENT_ACTIVITY_MS;
  return now < deadline ? deadline : null;
}

export function isRecentlyActive(c: ConversationSummary, now: number): boolean {
  return recentActivityDeadline(c, now) != null;
}

function nextRecentActivityDeadline(rows: ConversationSummary[], now: number): number | null {
  let next: number | null = null;
  for (const c of rows) {
    const deadline = recentActivityDeadline(c, now);
    if (deadline != null && (next == null || deadline < next)) next = deadline;
  }
  return next;
}

interface ConvRowProps {
  c: ConversationSummary;
  now: number;
  onOpen: (c: ConversationSummary) => void;
  prices: ModelPrices | null;
  grouped?: boolean;
  hideWorkspace?: boolean;
}

export function ConvRow({ c, now, onOpen, prices, grouped = false, hideWorkspace = false }: ConvRowProps) {
  const wallSec = durationBetweenSeconds(c.started_at, c.last_activity);
  return (
    <a
      href={conversationPath(c.id)}
      onClick={(e) => {
        if (!isPlainLeftClick(e)) return;
        e.preventDefault();
        onOpen(c);
      }}
      style={{
        display: 'grid',
        gridTemplateColumns: CONV_GRID,
        alignItems: 'center',
        gap: 16,
        padding: grouped ? '12px 16px 12px 40px' : '12px 16px',
        borderBottom: '1px solid var(--border-weak)',
        background: 'transparent',
        cursor: 'pointer',
        fontFamily: 'var(--fontFamilyMonospace)',
        fontSize: 12,
        transition: 'background 80ms ease',
        textDecoration: 'none',
        color: 'inherit',
      }}
      onMouseEnter={(e) => (e.currentTarget.style.background = 'var(--row-hover)')}
      onMouseLeave={(e) => (e.currentTarget.style.background = 'transparent')}
    >
      <span style={{ color: 'var(--fg2)' }}>{formatAgo(c.last_activity, now)}</span>
      <div
        style={{
          display: 'flex',
          flexDirection: 'column',
          gap: 2,
          minWidth: 0,
        }}
      >
        <span
          style={{
            display: 'flex',
            alignItems: 'center',
            gap: 7,
            minWidth: 0,
          }}
        >
          <span
            style={{
              fontFamily: 'var(--fontFamily)',
              color: 'var(--fg1)',
              overflow: 'hidden',
              textOverflow: 'ellipsis',
              whiteSpace: 'nowrap',
            }}
          >
            {c.title || c.id}
          </span>
          {(c.subagents ?? 0) > 0 && (
            <span
              title={`${c.subagents} subagent ${c.subagents === 1 ? 'step' : 'steps'}`}
              style={{
                flexShrink: 0,
                display: 'inline-flex',
                alignItems: 'center',
                gap: 3,
                padding: '0 6px',
                height: 16,
                borderRadius: 2,
                background: 'var(--subagent-chip-bg)',
                color: 'var(--fg2)',
                fontSize: 10,
                fontFamily: 'var(--fontFamilyMonospace)',
              }}
            >
              ⊂ {c.subagents}
            </span>
          )}
          {isRecentlyActive(c, now) && (
            <span style={{ flexShrink: 0, display: 'inline-flex' }}>
              <Badge tone="info" title={RECENT_ACTIVITY_TITLE}>
                Recently active
              </Badge>
            </span>
          )}
        </span>
        {!hideWorkspace && (
          <span
            style={{
              color: 'var(--fg3)',
              fontSize: 11,
              overflow: 'hidden',
              textOverflow: 'ellipsis',
              whiteSpace: 'nowrap',
            }}
          >
            {c.workspace ? workspaceLabel(c.workspace) : c.id}
          </span>
        )}
      </div>
      <AgentCell agents={c.agents} />
      <span style={{ color: 'var(--fg1)' }} title={ESTIMATED_COST_TOOLTIP}>
        {formatCost(conversationCostByModel(c, prices))}
      </span>
      <span
        style={{ display: 'inline-flex', alignItems: 'center', gap: 7 }}
        title={tokenBreakdownTitle(c.token_buckets)}
      >
        <span style={{ color: 'var(--fg1)' }}>{formatTokens(c.total_tokens)}</span>
        {c.status === 'err' && (
          <span
            style={{
              display: 'inline-flex',
              alignItems: 'center',
              padding: '0 6px',
              height: 16,
              borderRadius: 2,
              background: 'var(--error-transparent)',
              color: 'var(--error-text)',
              fontSize: 10,
              letterSpacing: '0.04em',
            }}
          >
            ERR
          </span>
        )}
      </span>
      <span style={{ color: 'var(--fg2)' }}>
        <span style={{ color: 'var(--fg1)' }}>{formatDuration(wallSec)}</span>
        <span style={{ color: 'var(--fg3)', padding: '0 6px' }}>·</span>
        <span style={{ color: 'var(--fg1)' }}>
          {c.calls} {c.calls === 1 ? 'call' : 'calls'}
        </span>
      </span>
      <ModelCell models={c.models} />
    </a>
  );
}

// Shared by ConvRow and its header so the columns stay aligned:
// Last activity · Conversation · Agent · Estimated cost · Tokens · Duration · Models.
// Agent shows the host launcher only (claude-code, …) — not the per-
// subagent rows, which were the noise; subagent presence is the ⊂N badge.
const CONV_GRID = '84px minmax(260px, 1.4fr) 132px 118px 96px 136px minmax(220px, 1.2fr)';
const OPEN_GROUPS = 3;

// Use the full sorted agent or model set as one key so each session appears once.
function groupKeyFor(c: ConversationSummary, groupBy: string): string {
  if (groupBy === 'workspace') return c.workspace || '';
  if (groupBy === 'agent') return agentHosts(c.agents).sort().join(' + ') || '(unknown)';
  if (groupBy === 'model') return [...new Set(c.models || [])].filter(Boolean).sort().join(' + ') || '(unknown)';
  if (groupBy === 'day') {
    const t = conversationTime(c);
    if (t == null) return '(unknown)';
    const d = new Date(t);
    return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`;
  }
  return '';
}

interface SessionGroupHeaderProps {
  groupBy: string;
  label: string;
  open?: boolean;
  onToggle: () => void;
  count: number;
  /** Recently active sessions among the group's rows. Shown only while the group is collapsed. */
  recent: number;
  cost: number | null;
  tokens: number;
  /** Last activity, in epoch milliseconds. */
  last: number;
  share: number | null;
  now: number;
}

function SessionGroupHeader({
  groupBy,
  label,
  open,
  onToggle,
  count,
  recent,
  cost,
  tokens,
  last,
  share,
  now,
}: SessionGroupHeaderProps) {
  const path = groupBy === 'workspace' ? splitWorkspacePath(label) : null;
  const pct = share == null ? null : Math.round(share * 100);
  return (
    <button
      type="button"
      aria-expanded={open}
      onClick={onToggle}
      style={{
        width: '100%',
        display: 'grid',
        gridTemplateColumns: 'minmax(0, 1fr) auto',
        alignItems: 'center',
        gap: 16,
        padding: '10px 16px',
        border: 'none',
        borderBottom: '1px solid var(--border-weak)',
        background: 'var(--group-bg)',
        color: 'inherit',
        cursor: 'pointer',
        textAlign: 'left',
        font: 'inherit',
      }}
      onMouseEnter={(e) => {
        e.currentTarget.style.background = 'var(--group-hover)';
      }}
      onMouseLeave={(e) => {
        e.currentTarget.style.background = 'var(--group-bg)';
      }}
    >
      <span
        style={{
          minWidth: 0,
          display: 'flex',
          alignItems: 'center',
          gap: 9,
          overflow: 'hidden',
        }}
      >
        <Icon name={open ? 'chevron' : 'cright'} size={13} style={{ color: 'var(--fg3)' }} />
        {path ? (
          <span
            title={label || '(unknown)'}
            style={{
              minWidth: 0,
              flex: '1 1 auto',
              display: 'inline-flex',
              alignItems: 'baseline',
              gap: 5,
              overflow: 'hidden',
              whiteSpace: 'nowrap',
            }}
          >
            <span
              style={{
                minWidth: 0,
                overflow: 'hidden',
                textOverflow: 'ellipsis',
                direction: 'rtl',
                textAlign: 'left',
                color: 'var(--fg3)',
                fontFamily: 'var(--fontFamilyMonospace)',
                fontSize: 11.5,
              }}
            >
              {path.dir}
            </span>
            <span
              style={{
                color: 'var(--fg-max)',
                fontFamily: 'var(--fontFamily)',
                fontSize: 13,
                fontWeight: 600,
              }}
            >
              {path.leaf}
            </span>
          </span>
        ) : (
          <span
            title={label || '(unknown)'}
            style={{
              minWidth: 0,
              flex: '1 1 auto',
              color: 'var(--fg-max)',
              fontFamily: 'var(--fontFamily)',
              fontSize: 13,
              fontWeight: 600,
              overflow: 'hidden',
              textOverflow: 'ellipsis',
              whiteSpace: 'nowrap',
            }}
          >
            {label}
          </span>
        )}
        <span
          style={{
            width: 120,
            height: 3,
            flex: '0 0 auto',
            borderRadius: 2,
            background: 'var(--share-track)',
            overflow: 'hidden',
          }}
        >
          <span
            style={{
              display: 'block',
              height: '100%',
              width: `${Math.max(0, Math.min(100, pct || 0))}%`,
              background: 'var(--brand-orange)',
            }}
          />
        </span>
        <span
          style={{
            color: 'var(--fg3)',
            fontFamily: 'var(--fontFamilyMonospace)',
            fontSize: 11,
            whiteSpace: 'nowrap',
          }}
        >
          {pct == null ? 'Spend share unavailable' : `${pct}% of spend`}
        </span>
      </span>
      <span
        style={{
          display: 'flex',
          alignItems: 'center',
          gap: 16,
          fontFamily: 'var(--fontFamilyMonospace)',
          fontSize: 11.5,
          whiteSpace: 'nowrap',
        }}
      >
        {!open && recent > 0 && (
          <Badge
            tone="info"
            title={`${recent} ${recent === 1 ? 'session has' : 'sessions have'} a model call in the last 2 minutes`}
          >
            {recent} recent
          </Badge>
        )}
        <span style={{ color: 'var(--fg2)' }}>
          {count} {count === 1 ? 'session' : 'sessions'}
        </span>
        <span style={{ color: 'var(--fg1)' }}>{formatCost(cost)}</span>
        <span style={{ color: 'var(--fg2)' }}>{formatTokens(tokens)}</span>
        <span style={{ color: 'var(--fg3)' }}>{formatAgo(last ? new Date(last).toISOString() : null, now)}</span>
      </span>
    </button>
  );
}

interface WorkspaceContextStripProps {
  path: string;
  count: number;
  cost: number | null;
  tokens: number;
  /** Last activity, in epoch milliseconds. */
  last: number;
  share: number | null;
  now: number;
  onClear: () => void;
}

function WorkspaceContextStrip({ path, count, cost, tokens, last, share, now, onClear }: WorkspaceContextStripProps) {
  const label = splitWorkspacePath(path);
  const pct = share == null ? null : Math.round(share * 100);
  return (
    <div
      style={{
        display: 'flex',
        alignItems: 'center',
        gap: 14,
        padding: '10px 16px',
        borderBottom: '1px solid var(--border-weak)',
        background: 'var(--group-bg)',
        color: 'var(--fg2)',
        fontFamily: 'var(--fontFamilyMonospace)',
        fontSize: 11.5,
      }}
    >
      <span
        title={path || '(unknown)'}
        style={{
          minWidth: 0,
          flex: '1 1 auto',
          display: 'inline-flex',
          alignItems: 'baseline',
          gap: 5,
          overflow: 'hidden',
          whiteSpace: 'nowrap',
        }}
      >
        <span
          style={{
            minWidth: 0,
            overflow: 'hidden',
            textOverflow: 'ellipsis',
            direction: 'rtl',
            textAlign: 'left',
            color: 'var(--fg3)',
          }}
        >
          {label.dir}
        </span>
        <span
          style={{
            flex: '0 0 auto',
            color: 'var(--fg-max)',
            fontFamily: 'var(--fontFamily)',
            fontSize: 13,
            fontWeight: 600,
          }}
        >
          {label.leaf}
        </span>
      </span>
      <span
        style={{
          width: 120,
          height: 3,
          flex: '0 0 auto',
          borderRadius: 2,
          background: 'var(--share-track)',
          overflow: 'hidden',
        }}
      >
        <span
          style={{
            display: 'block',
            width: `${Math.max(0, Math.min(100, pct || 0))}%`,
            height: '100%',
            background: 'var(--brand-orange)',
          }}
        />
      </span>
      <span style={{ color: 'var(--fg3)', whiteSpace: 'nowrap' }}>
        {pct == null ? 'Range spend unavailable' : `${pct}% of range spend`}
      </span>
      <span
        style={{
          marginLeft: 'auto',
          display: 'flex',
          alignItems: 'center',
          gap: 16,
          whiteSpace: 'nowrap',
        }}
      >
        <span style={{ color: 'var(--fg3)' }}>Range totals</span>
        <span>
          {count} {count === 1 ? 'session' : 'sessions'}
        </span>
        <span title={ESTIMATED_COST_TOOLTIP} style={{ color: 'var(--fg1)' }}>
          {formatCost(cost)}
        </span>
        <span title="Workspace tokens in the selected range">{formatTokens(tokens)}</span>
        <span style={{ color: 'var(--fg3)' }}>{formatAgo(last ? new Date(last).toISOString() : null, now)}</span>
        <button
          type="button"
          onClick={onClear}
          title="Clear workspace filter"
          style={{
            display: 'inline-flex',
            alignItems: 'center',
            gap: 5,
            padding: '1px 8px',
            border: '1px solid var(--border-medium)',
            borderRadius: 2,
            background: 'transparent',
            color: 'var(--fg2)',
            cursor: 'pointer',
            fontFamily: 'var(--fontFamilyMonospace)',
            fontSize: 11,
          }}
        >
          <Icon name="times" size={11} />
          clear
        </button>
      </span>
    </div>
  );
}

// HelpTip is an info-icon disclosure. Native `title` waits on the browser
// delay; this opens after 300ms so a pass-through does not flash it.
const HELP_TIP_DELAY_MS = 300;

interface HelpTipProps {
  text: React.ReactNode;
  ariaLabel: string;
}

/** Where the fixed tooltip sits, in viewport coordinates. */
interface HelpTipPosition {
  top: number;
  left: number;
}

function HelpTip({ text, ariaLabel }: HelpTipProps) {
  const [open, setOpen] = useState(false);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const [pos, setPos] = useState<HelpTipPosition | null>(null);

  function clearTimer() {
    if (timerRef.current != null) {
      clearTimeout(timerRef.current);
      timerRef.current = null;
    }
  }

  function hide() {
    clearTimer();
    setOpen(false);
  }

  function show() {
    clearTimer();
    const el = triggerRef.current;
    if (!el) return;
    const r = el.getBoundingClientRect();
    const width = 300;
    const left = Math.max(8, Math.min(r.left, window.innerWidth - width - 8));
    setPos({ top: r.bottom + 6, left });
    timerRef.current = setTimeout(() => setOpen(true), HELP_TIP_DELAY_MS);
  }

  useEffect(() => {
    function onScrollOrResize() {
      if (timerRef.current != null) {
        clearTimeout(timerRef.current);
        timerRef.current = null;
      }
      setOpen(false);
    }
    // Capture so an inner pane (the session list) dismisses the fixed
    // tooltip instead of leaving it at stale viewport coordinates.
    window.addEventListener('scroll', onScrollOrResize, true);
    window.addEventListener('resize', onScrollOrResize);
    return () => {
      window.removeEventListener('scroll', onScrollOrResize, true);
      window.removeEventListener('resize', onScrollOrResize);
      onScrollOrResize();
    };
  }, []);

  return (
    <button
      ref={triggerRef}
      type="button"
      aria-label={ariaLabel}
      onMouseEnter={show}
      onMouseLeave={hide}
      onFocus={show}
      onBlur={hide}
      onClick={(e) => e.stopPropagation()}
      style={{
        position: 'relative',
        display: 'inline-flex',
        color: 'inherit',
        cursor: 'help',
        background: 'transparent',
        border: 'none',
        padding: 0,
        font: 'inherit',
      }}
    >
      <Icon name="info" size={12} />
      {open && pos && (
        <span
          role="tooltip"
          style={{
            position: 'fixed',
            top: pos.top,
            left: pos.left,
            zIndex: 80,
            width: 300,
            padding: '10px 12px',
            background: 'var(--bg-secondary)',
            border: '1px solid var(--border-medium)',
            borderRadius: 2,
            boxShadow: 'var(--shadow-z2)',
            color: 'var(--fg1)',
            fontFamily: 'var(--fontFamily)',
            fontSize: 12,
            fontWeight: 400,
            lineHeight: 1.45,
            whiteSpace: 'normal',
            pointerEvents: 'none',
          }}
        >
          {text}
        </span>
      )}
    </button>
  );
}

// SortHeader is a clickable list-header cell: click sorts by the
// column, clicking again flips the direction.
interface SortHeaderProps {
  label: string;
  sortKey: string;
  sort: ListSort;
  onSort: (key: string) => void;
  tooltip?: string;
}

function SortHeader({ label, sortKey, sort, onSort, tooltip }: SortHeaderProps) {
  const active = sort.key === sortKey;
  return (
    <span
      style={{
        display: 'inline-flex',
        alignItems: 'center',
        gap: 4,
      }}
    >
      <button
        type="button"
        onClick={() => onSort(sortKey)}
        title={`Sort by ${label.toLowerCase()}`}
        style={{
          display: 'inline-flex',
          alignItems: 'center',
          gap: 4,
          background: 'transparent',
          border: 'none',
          padding: 0,
          cursor: 'pointer',
          font: 'inherit',
          textAlign: 'left',
          fontWeight: 500,
          whiteSpace: 'nowrap',
          color: active ? 'var(--fg1)' : 'inherit',
        }}
      >
        {label}
        {active && <span style={{ fontSize: 8 }}>{sort.dir === 'asc' ? '▲' : '▼'}</span>}
      </button>
      {tooltip && <HelpTip text={tooltip} ariaLabel={`${label} help`} />}
    </span>
  );
}

// KpiTile is one cell of the KPI strip: a sentence-case label, a big
// mono value (optionally tinted, with a leading status dot), an
// optional progress bar, and a sub line.
interface KpiTileProps {
  label: string;
  value: React.ReactNode;
  valueColor?: string;
  sub?: React.ReactNode;
  dot?: string;
  /** Fill percentage of the optional progress bar. */
  bar?: number;
  tooltip?: string;
}

function KpiTile({ label, value, valueColor, sub, dot, bar, tooltip }: KpiTileProps) {
  return (
    <SurfaceCard
      style={{
        padding: '14px 16px',
        display: 'flex',
        flexDirection: 'column',
        gap: 7,
        minHeight: 104,
      }}
    >
      <span
        style={{
          fontSize: 11,
          color: 'var(--fg3)',
          display: 'inline-flex',
          alignItems: 'center',
          gap: 4,
        }}
      >
        {label}
        {tooltip && <HelpTip text={tooltip} ariaLabel={`${label} help`} />}
      </span>
      <span style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
        {dot && (
          <span
            style={{
              width: 8,
              height: 8,
              borderRadius: '50%',
              background: dot,
              flexShrink: 0,
            }}
          />
        )}
        <span
          style={{
            fontFamily: 'var(--fontFamilyMonospace)',
            fontSize: 24,
            fontWeight: 500,
            lineHeight: 1,
            color: valueColor || 'var(--fg-max)',
          }}
        >
          {value}
        </span>
      </span>
      {bar != null && (
        <span
          style={{
            display: 'block',
            height: 4,
            borderRadius: 2,
            background: 'var(--progress-track)',
            overflow: 'hidden',
            marginTop: 1,
          }}
        >
          <span
            style={{
              display: 'block',
              height: '100%',
              width: `${bar}%`,
              background: 'var(--viz-green)',
            }}
          />
        </span>
      )}
      {sub != null && <span style={{ fontSize: 11, color: 'var(--fg2)' }}>{sub}</span>}
    </SurfaceCard>
  );
}

const KPI_STRIP_STYLE: React.CSSProperties = {
  display: 'grid',
  gridTemplateColumns: 'repeat(6, 1fr)',
  gap: 12,
  marginBottom: 16,
};

const KPI_LABELS = ['Sessions', 'Cost', 'Total tokens', 'Input cache hit', 'Model calls', 'Errored sessions'];

interface KpiSummary {
  conversations: number;
  conversationsSub: string;
  tokens: number;
  cost: number | null;
  costSub: string;
  models: number;
  cachePct: number | null;
  calls: number;
  avgCalls: number;
  errConvs: number;
  errPct: number;
}

interface KpiStripProps {
  kpi: KpiSummary | null;
}

function KpiStrip({ kpi }: KpiStripProps) {
  if (!kpi) {
    return (
      <div style={KPI_STRIP_STYLE}>
        {KPI_LABELS.map((label) => (
          <KpiTile key={label} label={label} value={NO_VALUE} />
        ))}
      </div>
    );
  }
  const avg = kpi.avgCalls.toFixed(1).replace(/\.0$/, '');
  return (
    <div style={KPI_STRIP_STYLE}>
      <KpiTile label="Sessions" value={kpi.conversations} sub={kpi.conversationsSub} />
      <KpiTile label="Cost" value={formatCost(kpi.cost)} sub={kpi.costSub} tooltip={ESTIMATED_COST_TOOLTIP} />
      <KpiTile
        label="Total tokens"
        value={formatTokens(kpi.tokens)}
        sub={`${kpi.models} ${kpi.models === 1 ? 'model' : 'models'}`}
      />
      <KpiTile
        label="Input cache hit"
        value={kpi.cachePct == null ? '\u2014' : `${kpi.cachePct}%`}
        bar={kpi.cachePct == null ? 0 : kpi.cachePct}
      />
      <KpiTile label="Model calls" value={kpi.calls} sub={`${avg} avg / session`} />
      <KpiTile
        label="Errored sessions"
        value={kpi.errConvs}
        valueColor={kpi.errConvs > 0 ? 'var(--error-text)' : 'var(--fg-max)'}
        dot={kpi.errConvs > 0 ? 'var(--error-text)' : undefined}
        sub={`${kpi.errPct}% of sessions`}
      />
    </div>
  );
}

/** A session group in the list: the rows plus the totals its header shows. */
interface SessionGroupTotals {
  key: string;
  rows: ConversationSummary[];
  count: number;
  cost: number;
  /** False once a session in the group ran on a model with no price. */
  costComplete: boolean;
  tokens: number;
  dur: number;
  /** Last activity, in epoch milliseconds. */
  last: number;
}

/** A finished group: cost is null when nothing in it could be priced. */
interface SessionGroup extends Omit<SessionGroupTotals, 'cost'> {
  cost: number | null;
}

/** How many groups, and how many sessions inside them, are collapsed. */
interface CollapsedGroups {
  groups: number;
  sessions: number;
}

interface ConversationsViewBaseProps {
  conversations: ConversationSummary[];
  /**
   * Parent-range rows for the activity chart while a bucket narrows
   * `conversations`. Undefined means the chart draws `conversations`.
   */
  chartConversations?: ConversationSummary[];
  workspaceFacetConversations: ConversationSummary[];
  /** Conversations the daemon holds before the list's range bounds; null from an older daemon. */
  storeCount: number | null;
  /**
   * Totals before the row limit for conversations matching the range,
   * workspace, tool filter, and facets. Null before a response for the current
   * scope or after that request fails; never derived from the returned page.
   */
  aggregate: ConversationMetricsAggregate | null;
  matchedConversations: number | null;
  metricsLoading: boolean;
  metricsError: string | null;
  unsupported?: boolean;
  tokenPoints: TokenUsagePoint[] | null;
  tokenIntervalMs: number;
  /** When the request behind tokenPoints was built; the chart grid is anchored to it. */
  tokenRequestedAt?: number | null;
  tokenStatus?: TokenChartStatus;
  loading: boolean;
  error: string | null;
  query: string;
  setQuery: (value: string) => void;
  searchInputRef?: React.RefObject<HTMLInputElement>;
  timeRange: string;
  setTimeRange: (value: string) => void;
  tokenModel: string;
  setTokenModel: (value: string) => void;
  chartMetric: string;
  setChartMetric: (value: string) => void;
  bucketSel: TimeSpan | null;
  setBucketSel: React.Dispatch<React.SetStateAction<TimeSpan | null>>;
  workspace: string | null;
  setWorkspace: (path: string | null) => void;
  groupBy: string;
  setGroupBy: (value: string) => void;
  /** Facet state lives in App because the list and metrics requests include it. */
  agentFilter: string;
  setAgentFilter: (value: string) => void;
  modelFilter: string;
  setModelFilter: (value: string) => void;
  statusFilter: string;
  setStatusFilter: (value: string) => void;
  listSort: ListSort;
  setListSort: React.Dispatch<React.SetStateAction<ListSort>>;
  onOpen: (c: OpenTarget) => void;
  onRefresh: () => void;
  refreshing: boolean;
  /** True when the receiver honoured ?paged=1 for the rows shown. */
  listPaged?: boolean;
  /** True while the receiver reported a next_cursor for the rows shown. */
  hasMoreSessions?: boolean;
  onLoadMoreSessions?: () => void;
  loadingMoreSessions?: boolean;
  loadMoreSessionsError?: string | null;
  /** True when live updates arrived while older rows were loaded and the list was held. */
  listUpdatesPending?: boolean;
  onOpenSettings: (tab: string) => void;
  /** The import state the banner renders, as useHistoryImport reports it. */
  history?: React.ComponentProps<typeof HistoryImportBanner>['history'] | null;
}

export type ConversationsViewProps = ConversationsViewBaseProps &
  ({ drilldown: SessionDrilldown; onClearDrilldown: () => void } | { drilldown?: null; onClearDrilldown?: never });

const DRILLDOWN_LABELS: Record<SessionDrilldown['kind'], string> = {
  tool: 'Tool',
  skill: 'Skill',
  branch: 'Branch',
};

function executionRangeLabel(filter: SessionDrilldown) {
  if (filter.since && filter.before) return `${filter.since} to ${filter.before}`;
  if (filter.since) return `From ${filter.since}`;
  if (filter.before) return `Before ${filter.before}`;
  return 'All time';
}

export function ConversationsView({
  conversations,
  chartConversations,
  workspaceFacetConversations,
  storeCount,
  aggregate,
  matchedConversations,
  metricsLoading,
  metricsError,
  unsupported = false,
  tokenPoints,
  tokenIntervalMs,
  tokenRequestedAt = null,
  tokenStatus = 'ready',
  loading,
  error,
  query,
  setQuery,
  searchInputRef,
  timeRange,
  setTimeRange,
  tokenModel,
  setTokenModel,
  chartMetric,
  setChartMetric,
  bucketSel: requestedBucketSel,
  setBucketSel,
  workspace,
  setWorkspace,
  groupBy,
  setGroupBy,
  agentFilter,
  setAgentFilter,
  modelFilter,
  setModelFilter,
  statusFilter,
  setStatusFilter,
  listSort,
  setListSort,
  onOpen,
  onRefresh,
  refreshing,
  listPaged = false,
  hasMoreSessions = false,
  onLoadMoreSessions,
  loadingMoreSessions = false,
  loadMoreSessionsError = null,
  listUpdatesPending = false,
  onOpenSettings,
  history,
  drilldown,
  onClearDrilldown,
}: ConversationsViewProps) {
  const now = Date.now();
  const prices = useModelPrices();
  const range = timeRangeOption(timeRange);
  const rangeLabel = drilldown ? executionRangeLabel(drilldown) : range.label;
  const bucketSel = drilldown ? null : requestedBucketSel;
  const exactWindow = useMemo(() => {
    if (!drilldown?.before) return null;
    const end = Date.parse(drilldown.before);
    const start = drilldown.since ? Date.parse(drilldown.since) : undefined;
    if (!Number.isFinite(end) || (start != null && (!Number.isFinite(start) || start >= end))) return null;
    return { start, end };
  }, [drilldown]);
  const trimmedQuery = query.trim();
  const searchActive = trimmedQuery.length > 0;
  const search = useSearchResults(query);
  const {
    phase: searchPhase,
    hits: searchHits,
    mode: searchMode,
    error: searchError,
    selectedIndex: searchSelectedIndex,
    setSelectedIndex: setSearchSelectedIndex,
    retry: retrySearch,
  } = search;
  // The server filters exact list requests by generation time. Row timestamps
  // cover the full session, so applying the range again would select another set.
  const rangeFiltered = conversations;

  // Explicit group overrides survive filters because they are keyed by group.
  // A groupBy change resets them because the keys change meaning.
  const [groupOpen, setGroupOpen] = useState<Map<string, boolean>>(() => new Map());
  // biome-ignore lint/correctness/useExhaustiveDependencies: groupBy clears the overrides
  useEffect(() => setGroupOpen(new Map()), [groupBy]);
  const toggleGroup = useCallback((key: string, open: boolean | undefined) => {
    setGroupOpen((previous) => {
      const next = new Map(previous);
      next.set(key, !open);
      return next;
    });
  }, []);
  const facetWorkspaces = useMemo(
    () => workspaceAggregates(workspaceFacetConversations, prices),
    [workspaceFacetConversations, prices],
  );
  const totalCost = useMemo(() => {
    // Sum priced model usage only. One unpriced model used to zero the
    // whole header to NO_VALUE even when other sessions had a real
    // dollar figure — the KPI tile already skips those.
    let cost = 0;
    let priced = 0;
    for (const conversation of workspaceFacetConversations) {
      const value = conversationCostByModel(conversation, prices);
      if (value == null) continue;
      cost += value;
      priced++;
    }
    return priced ? cost : null;
  }, [workspaceFacetConversations, prices]);
  // Keep an out-of-range workspace selected so the page can show its empty
  // context instead of silently returning to all workspaces.
  const activeWorkspace = workspace;
  const selectedWorkspaceRangeAggregate = useMemo(
    () =>
      activeWorkspace == null
        ? null
        : workspaceAggregates(rangeFiltered, prices).find((entry) => entry.path === activeWorkspace) || {
            path: activeWorkspace,
            count: 0,
            cost: 0,
            costComplete: true,
            tokens: 0,
            dur: 0,
            last: 0,
          },
    [activeWorkspace, rangeFiltered, prices],
  );
  const workspaces = useMemo(() => {
    if (
      activeWorkspace == null ||
      selectedWorkspaceRangeAggregate == null ||
      facetWorkspaces.some((entry) => entry.path === activeWorkspace)
    ) {
      return facetWorkspaces;
    }
    return [...facetWorkspaces, selectedWorkspaceRangeAggregate].sort((a, b) => b.last - a.last);
  }, [activeWorkspace, facetWorkspaces, selectedWorkspaceRangeAggregate]);
  // The returned page, narrowed to the range and the selected workspace. The
  // agent, model and status facets are applied by the server, so the rows
  // arrive already narrowed by those.
  const workspaceRows = useMemo(
    () =>
      activeWorkspace == null ? rangeFiltered : rangeFiltered.filter((c) => (c.workspace || '') === activeWorkspace),
    [rangeFiltered, activeWorkspace],
  );
  // A selected bucket narrows the rows on the receiver, while the charts keep
  // the parent range and highlight the bucket.
  const chartRows = useMemo(() => {
    if (!bucketSel || chartConversations == null) return workspaceRows;
    return activeWorkspace == null
      ? chartConversations
      : chartConversations.filter((c) => (c.workspace || '') === activeWorkspace);
  }, [bucketSel, chartConversations, workspaceRows, activeWorkspace]);

  // Keep the selected value when no match contains it so the control shows the
  // requested filter.
  const agentOptions = useMemo(() => {
    const set = new Set<string>();
    if (aggregate?.agent_hosts) {
      for (const agent of aggregate.agent_hosts) set.add(agent);
    } else {
      for (const conversation of workspaceRows) for (const agent of agentHosts(conversation.agents)) set.add(agent);
    }
    if (agentFilter !== 'all') set.add(agentFilter);
    return [...set].sort();
  }, [aggregate, workspaceRows, agentFilter]);

  const modelFacetOptions = useMemo(() => {
    const set = new Set<string>();
    if (aggregate?.models) {
      for (const model of aggregate.models) set.add(model);
    } else {
      for (const conversation of workspaceRows)
        for (const model of conversation.models || []) if (model) set.add(model);
    }
    if (modelFilter !== 'all') set.add(modelFilter);
    return [...set].sort();
  }, [aggregate, workspaceRows, modelFilter]);
  const activeStatusFilter = statusFilter === 'errors' || statusFilter === 'subagents' ? statusFilter : 'all';
  // A facet that matches nothing returns an empty page, so the range looks
  // empty too. The empty state has to name the facet rather than the range.
  const facetActive = agentFilter !== 'all' || modelFilter !== 'all' || activeStatusFilter !== 'all';

  const activeFilterCount =
    (activeWorkspace != null ? 1 : 0) +
    (agentFilter !== 'all' ? 1 : 0) +
    (modelFilter !== 'all' ? 1 : 0) +
    (activeStatusFilter !== 'all' ? 1 : 0);
  const clearFilters = useCallback(() => {
    setWorkspace(null);
    setAgentFilter('all');
    setModelFilter('all');
    setStatusFilter('all');
  }, [setWorkspace, setAgentFilter, setModelFilter, setStatusFilter]);
  const clearSearch = useCallback(() => {
    setQuery('');
    setTimeout(() => {
      const el = searchInputRef?.current;
      if (el) el.focus();
    }, 0);
  }, [setQuery, searchInputRef]);
  const onSearchInputKey = useCallback(
    (e: React.KeyboardEvent<HTMLInputElement>) => {
      if (e.key === 'Escape') {
        e.preventDefault();
        clearSearch();
        return;
      }
      if (!searchActive || searchHits.length === 0) return;
      if (e.key === 'ArrowDown') {
        e.preventDefault();
        setSearchSelectedIndex((i) => Math.min(searchHits.length - 1, i < 0 ? 0 : i + 1));
      } else if (e.key === 'ArrowUp') {
        e.preventDefault();
        setSearchSelectedIndex((i) => Math.max(-1, i - 1));
      } else if (e.key === 'Enter' && searchSelectedIndex >= 0) {
        e.preventDefault();
        const hit = searchHits[searchSelectedIndex];
        if (hit) onOpen(hit);
      }
    },
    [clearSearch, searchActive, searchHits, searchSelectedIndex, setSearchSelectedIndex, onOpen],
  );
  const searchRightAdornment =
    searchPhase === 'loading' ? (
      <span
        className="sigil-spin"
        style={{
          width: 14,
          height: 14,
          borderRadius: '50%',
          border: '2px solid var(--border-strong)',
          borderTopColor: 'var(--fg2)',
          display: 'inline-block',
        }}
        role="status"
        aria-label="Searching"
      />
    ) : searchActive ? (
      <button
        type="button"
        onClick={clearSearch}
        aria-label="Clear search"
        title="Clear search"
        style={{
          width: 22,
          height: 22,
          display: 'inline-flex',
          alignItems: 'center',
          justifyContent: 'center',
          background: 'transparent',
          border: 'none',
          color: 'var(--fg3)',
          cursor: 'pointer',
          borderRadius: 2,
        }}
        onMouseEnter={(e) => {
          e.currentTarget.style.background = 'var(--action-hover)';
          e.currentTarget.style.color = 'var(--fg1)';
        }}
        onMouseLeave={(e) => {
          e.currentTarget.style.background = 'transparent';
          e.currentTarget.style.color = 'var(--fg3)';
        }}
      >
        <Icon name="times" size={14} />
      </button>
    ) : (
      <span
        title="Press Command-K or Control-K to focus search"
        style={{
          fontFamily: 'var(--fontFamilyMonospace)',
          fontSize: 11,
          color: 'var(--fg3)',
          padding: '1px 6px',
          border: '1px solid var(--border-weak)',
          borderRadius: 2,
        }}
      >
        ⌘K
      </span>
    );

  // Token chart has its own model filter and follows the toolbar scope,
  // not the text query (token points carry model, not the searchable
  // conversation fields). The selection lives in App so it survives
  // navigating into a conversation and back; App resets it when the
  // scope changes, and a model missing from the points falls back to
  // "all" by derivation.
  const points = tokenPoints || [];
  const tokenUsagePoints = useMemo(
    () => points.filter((point) => TOKEN_SERIES.some((series) => point[series.key] > 0)),
    [points],
  );
  const tokenModels = useMemo(
    () =>
      Array.from(
        new Set(tokenUsagePoints.map((point) => point.model).filter((model): model is string => Boolean(model))),
      ).sort(),
    [tokenUsagePoints],
  );
  const effectiveModel = tokenModels.includes(tokenModel) ? tokenModel : 'all';
  const tokenFiltered = useMemo(
    () =>
      effectiveModel === 'all' ? tokenUsagePoints : tokenUsagePoints.filter((point) => point.model === effectiveModel),
    [tokenUsagePoints, effectiveModel],
  );
  const [hiddenSeries, setHiddenSeries] = useState<Set<TokenBucketKey>>(() => new Set());
  const toggleSeries = useCallback(
    (key: TokenBucketKey) =>
      setHiddenSeries((prev) => {
        const next = new Set(prev);
        next.has(key) ? next.delete(key) : next.add(key);
        return next;
      }),
    [],
  );
  // Outside an exact execution drilldown, both metrics share one window so
  // switching metrics does not shift the time axis. The window is snapped to
  // the token endpoint's bucket ladder, so each server point occupies one bar.
  //
  // A fixed range asks the server for the width it will draw on. Only
  // the "All" range needs the reported width as a floor: there the server
  // derives it from the whole store while the bars follow the visible
  // window, which a model facet can narrow.
  const serverIntervalMs = drilldown || range.ms == null ? tokenIntervalMs : 0;
  // The server counted [since, before) as of the request, so the grid ends
  // there too. Rendering against the current clock would shift a rolling
  // window past a bucket boundary and drop the first bar.
  const chartNow = tokenRequestedAt ?? now;
  const chartWindow = useMemo(() => {
    const times = chartRows.map(conversationTime).concat(tokenFiltered.map(tokenPointTime));
    if (!drilldown || !exactWindow) return chartGrid(times, timeRange, chartNow, serverIntervalMs);
    let start = exactWindow.start;
    if (start == null) {
      for (const value of times) {
        if (value != null && Number.isFinite(value) && (start == null || value < start)) start = value;
      }
    }
    start ??= exactWindow.end - 60 * 60 * 1000;
    const bucketMs = chartBucketMs(exactWindow.end - start, serverIntervalMs);
    const gridStart = Math.floor(start / bucketMs) * bucketMs;
    const gridEnd = Math.ceil(Math.max(exactWindow.end, gridStart + bucketMs) / bucketMs) * bucketMs;
    return {
      start: gridStart,
      end: gridEnd,
      bucketMs,
      count: Math.round((gridEnd - gridStart) / bucketMs),
    };
  }, [chartRows, tokenFiltered, timeRange, chartNow, serverIntervalMs, drilldown, exactWindow]);
  const activity = useMemo(
    () =>
      drilldown
        ? { buckets: [], bucketLabel: '' }
        : bucketActivity(chartRows, timeRange, chartNow, {
            window: chartWindow,
            count: chartWindow.count,
          }),
    [chartRows, timeRange, chartNow, chartWindow, drilldown],
  );
  const tokenUsage = useMemo(
    () =>
      bucketTokenUsage(tokenFiltered, timeRange, chartNow, {
        window: chartWindow,
        count: chartWindow.count,
      }),
    [tokenFiltered, timeRange, chartNow, chartWindow],
  );
  const effectiveChartMetric = drilldown ? 'tokens' : chartMetric;
  // Bucket drill-down from a chart bar click: the list request narrows to
  // conversations with a generation inside the picked bucket.
  const onBucketClick = useCallback(
    (b: TimeSpan) => {
      setBucketSel((sel) =>
        sel && sel.start === b.start && sel.end === b.end ? null : { start: b.start, end: b.end },
      );
    },
    [setBucketSel],
  );
  const handleSort = useCallback(
    (key: string) => {
      setListSort((s) => (s.key === key ? { key, dir: s.dir === 'desc' ? 'asc' : 'desc' } : { key, dir: 'desc' }));
    },
    [setListSort],
  );
  const sorted = useMemo(() => {
    const dir = listSort.dir === 'asc' ? 1 : -1;
    const val = (c: ConversationSummary) => {
      if (listSort.key === 'duration') {
        const d = durationBetweenSeconds(c.started_at, c.last_activity);
        return d == null ? -1 : d;
      }
      if (listSort.key === 'tokens') return c.total_tokens || 0;
      if (listSort.key === 'cost') return conversationCostByModel(c, prices) || 0;
      const t = conversationTime(c);
      return t == null ? 0 : t;
    };
    return [...workspaceRows].sort((a, b) => (val(a) - val(b)) * dir);
  }, [workspaceRows, listSort, prices]);

  const grouped = useMemo<SessionGroup[]>(() => {
    if (groupBy === 'none') return [];
    const map = new Map<string, SessionGroupTotals>();
    for (const c of sorted) {
      const key = groupKeyFor(c, groupBy);
      let group = map.get(key);
      if (!group) {
        group = {
          key,
          rows: [],
          count: 0,
          cost: 0,
          costComplete: true,
          tokens: 0,
          dur: 0,
          last: 0,
        };
        map.set(key, group);
      }
      group.rows.push(c);
      group.count++;
      const estimate = conversationCostEstimateByModel(c, prices);
      if (!estimate.complete) group.costComplete = false;
      if (estimate.value != null) group.cost += estimate.value;
      group.tokens += c.total_tokens || 0;
      const duration = durationBetweenSeconds(c.started_at, c.last_activity);
      if (duration != null) group.dur += duration;
      const time = conversationTime(c);
      if (time != null && time > group.last) group.last = time;
    }
    const direction = listSort.dir === 'asc' ? 1 : -1;
    const value = (group: SessionGroupTotals) => {
      if (listSort.key === 'cost') return group.cost;
      if (listSort.key === 'tokens') return group.tokens;
      if (listSort.key === 'duration') return group.dur;
      return group.last;
    };
    return [...map.values()]
      .filter((group) => group.rows.length > 0)
      .sort((a, b) => (value(a) - value(b)) * direction)
      .map((group) => ({
        ...group,
        cost: group.costComplete || group.cost > 0 ? group.cost : null,
      }));
  }, [sorted, groupBy, listSort, prices]);
  const groupedTotalCost = useMemo(() => {
    let cost = 0;
    let priced = 0;
    for (const group of grouped) {
      if (group.cost == null) continue;
      cost += group.cost;
      priced++;
    }
    return priced ? cost : null;
  }, [grouped]);
  // Badges expire on the render clock. One timer re-renders at the next
  // deadline, and a tab coming back into view re-renders at once because
  // browsers delay timers in hidden tabs.
  const [clockTick, setClockTick] = useState(0);
  const nextRecentDeadline = nextRecentActivityDeadline(sorted, now);
  // biome-ignore lint/correctness/useExhaustiveDependencies: each tick re-arms the timer in case it fired early
  useEffect(() => {
    if (nextRecentDeadline == null) return;
    const timer = setTimeout(() => setClockTick((tick) => tick + 1), Math.max(0, nextRecentDeadline - Date.now()));
    return () => clearTimeout(timer);
  }, [nextRecentDeadline, clockTick]);
  useEffect(() => {
    const onVisibilityChange = () => {
      if (document.visibilityState === 'visible') setClockTick((tick) => tick + 1);
    };
    document.addEventListener('visibilitychange', onVisibilityChange);
    return () => document.removeEventListener('visibilitychange', onVisibilityChange);
  }, []);

  const collapsed = useMemo<CollapsedGroups>(() => {
    if (groupBy === 'none' || (groupBy === 'workspace' && activeWorkspace != null)) return { groups: 0, sessions: 0 };
    let groups = 0;
    let sessions = 0;
    grouped.forEach((group, index) => {
      const open = groupOpen.has(group.key) ? groupOpen.get(group.key) : index < OPEN_GROUPS;
      if (open) return;
      groups++;
      sessions += group.count;
    });
    return { groups, sessions };
  }, [grouped, groupOpen, groupBy, activeWorkspace]);

  // KPI tiles use the conversation-metrics aggregate, not the returned page.
  // Tile usage is clipped to the range; list rows show each session's lifetime
  // totals. If no aggregate is available for the current scope, do not derive
  // totals from a page that may omit matching sessions.
  const kpi = useMemo<KpiSummary | null>(() => {
    if (!aggregate || matchedConversations == null) return null;
    const tot = aggregate.token_buckets;
    const tokens = tot.fresh_input + tot.cache_read + tot.cache_write + tot.output + tot.reasoning;
    const estimate = conversationCostEstimateByModel(aggregate, prices);
    const cost = estimate.value;
    const average = estimate.complete && cost != null && matchedConversations > 0 ? cost / matchedConversations : null;
    // Exclude unpriced model usage instead of counting it as free. An empty
    // range has no usage to exclude.
    const averageSub = average != null ? `${formatCost(average)} avg / session` : null;
    let costSub = averageSub ?? 'estimated';
    if (tokens > 0 && !estimate.complete) {
      costSub = averageSub ? `unpriced usage excluded · ${averageSub}` : 'unpriced usage excluded';
    }
    return {
      conversations: matchedConversations,
      conversationsSub: activeWorkspace != null ? 'in workspace' : 'active in range',
      tokens,
      cost,
      costSub,
      models: aggregate.models.length,
      cachePct: cacheInputHitPercent(tot.fresh_input, tot.cache_read, tot.cache_write),
      calls: aggregate.calls,
      avgCalls: matchedConversations ? aggregate.calls / matchedConversations : 0,
      errConvs: aggregate.errored,
      errPct: matchedConversations ? Math.round((aggregate.errored / matchedConversations) * 100) : 0,
    };
  }, [aggregate, matchedConversations, activeWorkspace, prices]);
  // The list request returns at most one page of rows, newest first, while the
  // totals cover every match. More matches than rows means the table below is
  // a sample of what the tiles count. A paging receiver discloses this in the
  // footer instead.
  const confirmedDrilldown = drilldown?.kind === 'skill' || drilldown?.kind === 'branch';
  const listUnavailable = !!error || unsupported || (confirmedDrilldown && !!metricsError);
  const sampledRows =
    !listUnavailable &&
    !listPaged &&
    !bucketSel &&
    matchedConversations != null &&
    matchedConversations > conversations.length;
  const loadedCount = workspaceRows.length;
  // A bucket's rows are not the set the parent-range totals count.
  const matchedForRows =
    !listUnavailable && !bucketSel && matchedConversations != null && matchedConversations >= loadedCount
      ? matchedConversations
      : null;
  const loadedLabel =
    matchedForRows == null
      ? `${loadedCount} ${loadedCount === 1 ? 'session' : 'sessions'} loaded`
      : `${loadedCount} of ${matchedForRows} ${matchedForRows === 1 ? 'session' : 'sessions'} loaded`;
  const rowsPartial = !listUnavailable && (hasMoreSessions || sampledRows);
  // Under a bucket the chart draws the parent range's loaded rows, which the
  // parent totals can outnumber.
  const chartPartial = bucketSel
    ? !listUnavailable && matchedConversations != null && matchedConversations > chartRows.length
    : rowsPartial;
  const chartCoverage = chartPartial
    ? `${chartRows.length} loaded ${chartRows.length === 1 ? 'session' : 'sessions'}`
    : null;

  return (
    <PageShell maxWidth={1400}>
      <PageHero
        title="Sessions"
        desc={
          searchActive
            ? 'Full-text search over prompts, responses, and tool output in all captured local sessions.'
            : 'Captured sessions, token usage, costs, and tool-call activity from local runs.'
        }
        stats={
          searchActive
            ? [
                {
                  label: 'Index',
                  value: searchMode === 'semantic' ? 'QMD' : 'FTS',
                  tone: 'var(--primary-text)',
                },
                {
                  label: 'Results',
                  value: String(searchHits.length),
                  tone: searchHits.length ? 'var(--success-text)' : 'var(--fg3)',
                },
                {
                  label: 'Status',
                  value: searchPhase === 'loading' ? 'Searching' : 'Ready',
                  tone: searchPhase === 'loading' ? 'var(--warning-text)' : undefined,
                },
              ]
            : [
                { label: 'Range', value: rangeLabel },
                {
                  label: 'Workspaces',
                  value: aggregate ? String(aggregate.workspaces) : NO_VALUE,
                },
                {
                  label: 'Agents',
                  value: aggregate ? String(aggregate.agents) : NO_VALUE,
                },
              ]
        }
      />
      {history && <HistoryImportBanner history={history} onOpenSettings={onOpenSettings} />}
      <FilterBar
        query={query}
        onQueryChange={setQuery}
        inputRef={searchInputRef}
        timeRange={searchActive || drilldown ? null : timeRange}
        onTimeRangeChange={searchActive || drilldown ? null : setTimeRange}
        workspaces={searchActive ? [] : workspaces}
        workspace={searchActive ? undefined : activeWorkspace}
        onWorkspaceChange={searchActive ? undefined : setWorkspace}
        workspaceSessionCount={workspaceFacetConversations.length}
        workspaceTotalCost={totalCost}
        now={now}
        rangeLabel={rangeLabel}
        groupBy={searchActive ? undefined : groupBy}
        onGroupByChange={searchActive ? undefined : setGroupBy}
        agentFilter={searchActive ? undefined : agentFilter}
        onAgentFilterChange={searchActive ? undefined : setAgentFilter}
        agentOptions={searchActive ? [] : agentOptions}
        modelFilter={searchActive ? undefined : modelFilter}
        onModelFilterChange={searchActive ? undefined : setModelFilter}
        modelOptions={searchActive ? [] : modelFacetOptions}
        statusFilter={searchActive ? undefined : activeStatusFilter}
        onStatusFilterChange={searchActive ? undefined : setStatusFilter}
        activeFilterCount={searchActive ? 0 : activeFilterCount}
        onClearFilters={clearFilters}
        onRefresh={onRefresh}
        refreshing={refreshing}
        placeholder="Search prompts, responses, tool output, title, agent, model…"
        onInputKeyDown={onSearchInputKey}
        rightAdornment={searchRightAdornment}
      />
      {drilldown && !searchActive && (
        <div className="session-entity-filter" role="status">
          <span>
            {DRILLDOWN_LABELS[drilldown.kind]}{' '}
            <code>{drilldown.name || (drilldown.kind === 'branch' ? '(unknown)' : '(blank)')}</code>
            {drilldown.kind === 'branch' && drilldown.repo && (
              <Fragment>
                {' · '}repo <code>{drilldown.repo}</code>
              </Fragment>
            )}
            {drilldown.workspace != null && (
              <Fragment>
                {' · '}workspace <code>{drilldown.workspace || '(unknown)'}</code>
              </Fragment>
            )}
            {drilldown.kind === 'branch' && drilldown.agent && (
              <Fragment>
                {' · '}agent <code>{drilldown.agent}</code>
              </Fragment>
            )}
            {drilldown.since && (
              <Fragment>
                {' · '}from <code>{drilldown.since}</code>
              </Fragment>
            )}
            {drilldown.before && (
              <Fragment>
                {' · '}before <code>{drilldown.before}</code>
              </Fragment>
            )}
          </span>
          {drilldown.kind === 'branch' ? (
            <span>
              Summary tiles and the token chart show in-period generation usage for sessions on this branch. List
              summaries show each session's lifetime cost, tokens, and duration.
            </span>
          ) : (
            <span>
              Summary tiles show in-period generation usage for matched sessions. List summaries show each session's
              lifetime cost, tokens, and duration. The token chart shows generation usage in the exact time range and
              workspace for sessions matching the toolbar filters, not usage attributed to the selected {drilldown.kind}
              .
            </span>
          )}
          <button type="button" onClick={onClearDrilldown}>
            Clear {drilldown.kind} filter
          </button>
        </div>
      )}
      {searchActive ? (
        <ConversationSearchPanel
          query={trimmedQuery}
          hits={searchHits}
          phase={searchPhase}
          mode={searchMode}
          error={searchError}
          selectedIndex={searchSelectedIndex}
          setSelectedIndex={setSearchSelectedIndex}
          retry={retrySearch}
          now={now}
          onOpen={onOpen}
        />
      ) : (
        <Fragment>
          {unsupported && (
            <div style={{ marginBottom: 16 }}>
              <Notice kind="info" title={`${DRILLDOWN_LABELS[drilldown?.kind ?? 'skill']} filtering unavailable`}>
                A newer daemon is required.
              </Notice>
            </div>
          )}
          {metricsError ? (
            <div style={{ marginBottom: 16 }}>
              <Notice kind="error" title="Failed to load session totals">
                {metricsError}
              </Notice>
            </div>
          ) : (
            !unsupported && (kpi || metricsLoading) && <KpiStrip kpi={kpi} />
          )}
          {sampledRows && (
            <div style={{ marginBottom: 16 }}>
              <Notice kind="info" title="Session row and total counts differ">
                Rows returned: {workspaceRows.length}. Sessions covered by totals: {matchedConversations}. Totals
                include usage only from the selected range. Each row shows lifetime cost, tokens, and duration.
              </Notice>
            </div>
          )}
          {effectiveChartMetric === 'activity' ? (
            <ActivityChart
              data={activity.buckets}
              bucketLabel={activity.bucketLabel}
              selection={bucketSel}
              onBucketClick={onBucketClick}
              coverage={chartCoverage}
              switcher={<ChartSwitch value={chartMetric} onChange={setChartMetric} />}
            />
          ) : (
            <TokenChart
              data={tokenUsage.buckets}
              bucketLabel={tokenUsage.bucketLabel}
              grandTotal={tokenUsage.grandTotal}
              models={tokenModels}
              model={effectiveModel}
              onModelChange={setTokenModel}
              hidden={hiddenSeries}
              onToggleSeries={toggleSeries}
              selection={drilldown ? null : bucketSel}
              onBucketClick={drilldown ? undefined : onBucketClick}
              status={tokenStatus}
              switcher={
                drilldown ? (
                  <span style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
                    <span style={{ color: 'var(--fg2)', fontSize: 12 }}>Tokens in exact range</span>
                    {drilldown.kind !== 'branch' && (
                      <span style={{ color: 'var(--fg3)', fontSize: 11 }}>
                        Sessions in this range and workspace that match the toolbar filters, not only sessions matching
                        the {drilldown.kind}
                      </span>
                    )}
                  </span>
                ) : (
                  <ChartSwitch value={chartMetric} onChange={setChartMetric} />
                )
              }
            />
          )}

          {bucketSel && (
            <div
              style={{
                marginTop: 10,
                display: 'flex',
                alignItems: 'center',
                gap: 10,
                fontSize: 11,
                fontFamily: 'var(--fontFamilyMonospace)',
                color: 'var(--fg2)',
              }}
            >
              <span>
                Showing {formatBucketLabel(bucketSel.start, bucketSel.end - bucketSel.start)} to{' '}
                {formatBucketLabel(bucketSel.end, bucketSel.end - bucketSel.start)}
              </span>
              <button
                type="button"
                onClick={() => setBucketSel(null)}
                style={{
                  background: 'transparent',
                  border: '1px solid var(--border-medium)',
                  borderRadius: 2,
                  color: 'var(--fg2)',
                  cursor: 'pointer',
                  fontSize: 11,
                  fontFamily: 'var(--fontFamilyMonospace)',
                  padding: '1px 8px',
                }}
              >
                ✕ clear
              </button>
            </div>
          )}

          {listUpdatesPending && (
            <div style={{ marginTop: 18 }}>
              <Notice kind="info" title="New session activity">
                The list is held while older sessions are loaded.{' '}
                <button
                  type="button"
                  onClick={onRefresh}
                  disabled={refreshing}
                  style={{
                    background: 'transparent',
                    border: 'none',
                    padding: 0,
                    cursor: refreshing ? 'wait' : 'pointer',
                    color: 'var(--fg-link)',
                    font: 'inherit',
                  }}
                >
                  Show newest sessions
                </button>
              </Notice>
            </div>
          )}

          <SurfaceCard
            style={{
              marginTop: 18,
              overflow: 'hidden',
            }}
          >
            {rowsPartial && (
              <div
                data-testid="loaded-rows-scope"
                style={{
                  padding: '8px 16px',
                  borderBottom: '1px solid var(--border-weak)',
                  fontSize: 11,
                  color: 'var(--fg3)',
                  fontFamily: 'var(--fontFamilyMonospace)',
                }}
              >
                {groupBy === 'none' ? 'Sorting covers' : 'Sorting and group totals cover'} the {loadedCount} loaded{' '}
                {loadedCount === 1 ? 'session' : 'sessions'}, not older matches.
              </div>
            )}
            <div
              style={{
                display: 'grid',
                gridTemplateColumns: CONV_GRID,
                alignItems: 'center',
                gap: 16,
                padding: '11px 16px',
                borderBottom: '1px solid var(--border-weak)',
                background: 'var(--bg-secondary)',
                fontFamily: 'var(--fontFamily)',
                fontSize: 12,
                color: 'var(--fg3)',
                fontWeight: 500,
              }}
            >
              <SortHeader label="Last activity" sortKey="last_activity" sort={listSort} onSort={handleSort} />
              <span>Session</span>
              <span>Agent</span>
              <SortHeader
                label="Cost"
                sortKey="cost"
                sort={listSort}
                onSort={handleSort}
                tooltip={ESTIMATED_COST_TOOLTIP}
              />
              <SortHeader label="Tokens" sortKey="tokens" sort={listSort} onSort={handleSort} />
              <SortHeader label="Duration" sortKey="duration" sort={listSort} onSort={handleSort} />
              <span>Models</span>
            </div>

            {!listUnavailable &&
              (!loading || (selectedWorkspaceRangeAggregate?.count ?? 0) > 0) &&
              selectedWorkspaceRangeAggregate && (
                <WorkspaceContextStrip
                  path={selectedWorkspaceRangeAggregate.path}
                  count={selectedWorkspaceRangeAggregate.count}
                  cost={selectedWorkspaceRangeAggregate.cost}
                  tokens={selectedWorkspaceRangeAggregate.tokens}
                  last={selectedWorkspaceRangeAggregate.last}
                  share={
                    totalCost != null && totalCost > 0 && selectedWorkspaceRangeAggregate.cost != null
                      ? selectedWorkspaceRangeAggregate.cost / totalCost
                      : null
                  }
                  now={now}
                  onClear={() => setWorkspace(null)}
                />
              )}

            {error && (
              <div style={{ padding: 16 }}>
                <Notice kind="error" title="Failed to load sessions">
                  {error}
                </Notice>
              </div>
            )}
            {!listUnavailable && loading && conversations.length === 0 && (
              <div
                style={{
                  padding: '32px 18px',
                  color: 'var(--fg3)',
                  fontFamily: 'var(--fontFamilyMonospace)',
                  fontSize: 12,
                }}
              >
                Loading…
              </div>
            )}
            {/* The list request is range-scoped, so an empty page does not
                            mean an empty store. storeCount comes from the response and
                            decides which notice applies; null (no response yet, or an
                            older daemon) falls back to reading the page. */}
            {!listUnavailable &&
              !loading &&
              !drilldown &&
              !bucketSel &&
              activeWorkspace == null &&
              rangeFiltered.length === 0 &&
              (storeCount === 0 || (storeCount == null && conversations.length === 0)) && (
                <div style={{ padding: 16 }}>
                  <Notice kind="info" title="No sessions yet">
                    Run an agent against this daemon with{' '}
                    <code style={{ color: 'var(--fg1)' }}>agento11y pi --local</code> or{' '}
                    <code style={{ color: 'var(--fg1)' }}>agento11y claude --local</code>. Captured generations appear
                    here as soon as the agent emits its first one.
                  </Notice>
                </div>
              )}
            {!listUnavailable &&
              !loading &&
              !drilldown &&
              !bucketSel &&
              activeWorkspace == null &&
              !facetActive &&
              rangeFiltered.length === 0 &&
              ((storeCount ?? 0) > 0 || conversations.length > 0) && (
                <div
                  style={{
                    padding: '16px 18px',
                    color: 'var(--fg2)',
                    fontSize: 12,
                  }}
                >
                  No sessions in <code style={{ color: 'var(--fg1)' }}>{range.label}</code>.
                </div>
              )}
            {!listUnavailable &&
              !loading &&
              !drilldown &&
              !bucketSel &&
              !facetActive &&
              selectedWorkspaceRangeAggregate?.count === 0 && (
                <div
                  style={{
                    padding: '16px 18px',
                    color: 'var(--fg2)',
                    fontSize: 12,
                  }}
                >
                  No sessions in this range.
                </div>
              )}
            {!listUnavailable && !loading && drilldown && conversations.length === 0 && (
              <div
                style={{
                  padding: '16px 18px',
                  color: 'var(--fg2)',
                  fontSize: 12,
                }}
              >
                No sessions match this exact {drilldown.kind}, workspace, time range, and active session filters.
                {drilldown.kind === 'branch' && (
                  <Fragment>
                    {' '}
                    <button type="button" onClick={onClearDrilldown}>
                      Show all branches
                    </button>
                  </Fragment>
                )}
              </div>
            )}
            {!listUnavailable &&
              !drilldown &&
              !bucketSel &&
              workspaceRows.length === 0 &&
              (rangeFiltered.length > 0 || facetActive) &&
              (activeWorkspace == null || facetActive || (selectedWorkspaceRangeAggregate?.count ?? 0) > 0) && (
                <div
                  style={{
                    padding: '16px 18px',
                    color: 'var(--fg2)',
                    fontSize: 12,
                  }}
                >
                  No sessions match the current filters.
                </div>
              )}
            {!listUnavailable && !loading && bucketSel && workspaceRows.length === 0 && (
              <div
                style={{
                  padding: '16px 18px',
                  color: 'var(--fg2)',
                  fontSize: 12,
                }}
              >
                No sessions in the selected bucket.
              </div>
            )}
            {groupBy === 'none'
              ? sorted.map((c) => <ConvRow key={c.id} c={c} now={now} onOpen={onOpen} prices={prices} />)
              : groupBy === 'workspace' && activeWorkspace != null
                ? sorted.map((c) => (
                    <ConvRow key={c.id} c={c} now={now} onOpen={onOpen} prices={prices} hideWorkspace />
                  ))
                : grouped.map((group, index) => {
                    const open = groupOpen.has(group.key) ? groupOpen.get(group.key) : index < OPEN_GROUPS;
                    return (
                      <Fragment key={`${groupBy}:${group.key}`}>
                        <SessionGroupHeader
                          groupBy={groupBy}
                          label={group.key}
                          open={open}
                          onToggle={() => toggleGroup(group.key, open)}
                          count={group.count}
                          recent={group.rows.filter((c) => isRecentlyActive(c, now)).length}
                          cost={group.cost}
                          tokens={group.tokens}
                          last={group.last}
                          share={
                            groupedTotalCost != null && groupedTotalCost > 0 && group.cost != null
                              ? group.cost / groupedTotalCost
                              : null
                          }
                          now={now}
                        />
                        {open &&
                          group.rows.map((c) => (
                            <ConvRow
                              key={c.id}
                              c={c}
                              now={now}
                              onOpen={onOpen}
                              prices={prices}
                              grouped
                              hideWorkspace={groupBy === 'workspace'}
                            />
                          ))}
                      </Fragment>
                    );
                  })}
            <div
              style={{
                padding: '11px 16px',
                fontSize: 11,
                color: 'var(--fg3)',
                fontFamily: 'var(--fontFamilyMonospace)',
              }}
            >
              <span>{loadedLabel}</span>
              {collapsed.groups > 0 && (
                <Fragment>
                  {' · '}
                  {collapsed.groups} collapsed{' '}
                  {groupBy === 'workspace'
                    ? collapsed.groups === 1
                      ? 'workspace'
                      : 'workspaces'
                    : `${groupBy} ${collapsed.groups === 1 ? 'group' : 'groups'}`}{' '}
                  {collapsed.groups === 1 ? 'hides' : 'hide'} {collapsed.sessions}{' '}
                  {collapsed.sessions === 1 ? 'session' : 'sessions'}
                </Fragment>
              )}
              {activeFilterCount > 0
                ? ` · ${activeFilterCount} ${activeFilterCount === 1 ? 'filter' : 'filters'} active`
                : ''}
              {hasMoreSessions && onLoadMoreSessions && (
                <Fragment>
                  {' · '}
                  <button
                    type="button"
                    onClick={onLoadMoreSessions}
                    disabled={loadingMoreSessions}
                    style={{
                      background: 'transparent',
                      border: 'none',
                      padding: 0,
                      cursor: loadingMoreSessions ? 'default' : 'pointer',
                      color: 'var(--fg-link)',
                      font: 'inherit',
                    }}
                  >
                    {loadingMoreSessions ? 'Loading older sessions…' : 'Load older sessions'}
                  </button>
                </Fragment>
              )}
            </div>
            {loadMoreSessionsError && (
              <div style={{ padding: '0 16px 12px' }}>
                <Notice kind="error" title="Failed to load older sessions">
                  {loadMoreSessionsError}
                </Notice>
              </div>
            )}
          </SurfaceCard>
        </Fragment>
      )}
    </PageShell>
  );
}

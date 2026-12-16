import type { CSSProperties, MouseEvent as ReactMouseEvent, ReactNode } from 'react';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { ChartXLabels, ChartYAxis, TimeRangePicker } from './conversations';
import { type ToolCallInput, toolCallArgPreview, toolCallsById } from './detail';
import { formatBucketLabel, formatInteger, type TimeRangeOption } from './formatters';
import { Notice, PillToggle, Stack, SurfaceCard } from './notices';
import { conversationPath, isPlainLeftClick, securityRouteActive, usePersistedState } from './routing';
import { AgentPill, Badge, type BadgeTone, Icon } from './shell';
import type {
  ConversationDetail,
  GuardAgentRow,
  GuardBucket,
  GuardDecidedBy,
  GuardEvent,
  GuardEventsResponse,
  GuardMetricsResponse,
  GuardOutcome,
  GuardOutcomeCounts,
  GuardRuleRow,
  GuardSessionGroup,
  ToolCall,
} from './types';

// ============================================================
// Security page: guard activity
// ============================================================

const MINUTE = 60_000;
const HOUR = 60 * MINUTE;
const DAY = 24 * HOUR;

// The guard log keeps 365 days, so "All" is that window.
export const GUARD_RANGES: TimeRangeOption[] = [
  { value: '24h', label: 'Last 24 hours', ms: DAY },
  { value: '7d', label: 'Last 7 days', ms: 7 * DAY },
  { value: '30d', label: 'Last 30 days', ms: 30 * DAY },
  { value: '90d', label: 'Last 90 days', ms: 90 * DAY },
  { value: 'all', label: 'All (365 days)', ms: 365 * DAY },
];
const DEFAULT_GUARD_RANGE = '7d';

export function guardBucketMs(span: number): number {
  if (span <= 3 * HOUR) return 5 * MINUTE;
  if (span <= 2 * DAY) return HOUR;
  if (span <= 62 * DAY) return DAY;
  return 7 * DAY;
}

// The bucket start for t, on the grid the server uses: floored from the epoch
// after shifting into the viewer's time zone, so day bars start at midnight.
function gridStart(t: number, bucketMs: number, offsetMs: number): number {
  return Math.floor((t + offsetMs) / bucketMs) * bucketMs - offsetMs;
}

// barLabel names the bar that starts at start. Day and week bars are named
// from the fixed-offset grid in UTC, so across a DST change a bar that starts
// at 23:00 local still carries the date of the day it holds.
export function barLabel(start: number, bucketMs: number, offsetMs: number): string {
  if (bucketMs < DAY) return formatBucketLabel(start, bucketMs);
  return new Date(start + offsetMs).toLocaleDateString([], { month: 'short', day: 'numeric', timeZone: 'UTC' });
}

const SESSION_PAGE = 6;
const RULE_PAGE = 6;
const EVENTS_LIMIT = 50;

type OutcomeFilter = 'all' | 'blocked' | 'redacted' | 'unchecked';

const OUTCOME_OPTIONS: Array<{ value: OutcomeFilter; label: string }> = [
  { value: 'all', label: 'All' },
  { value: 'blocked', label: 'Blocked' },
  { value: 'redacted', label: 'Redacted' },
  { value: 'unchecked', label: 'Unchecked' },
];

// The stored outcome values each switch position asks for.
const OUTCOME_PARAM: Record<Exclude<OutcomeFilter, 'all'>, string> = {
  blocked: 'deny,fail_closed',
  redacted: 'redact',
  unchecked: 'fail_open',
};

function isOutcomeFilter(value: string | null): value is OutcomeFilter {
  return value === 'all' || value === 'blocked' || value === 'redacted' || value === 'unchecked';
}

/** window is the start of the picked bar, in epoch ms. */
interface GuardFilters {
  window: number | null;
  agent: string | null;
  rule: string | null;
  pattern: string | null;
  outcome: OutcomeFilter;
}

const NO_FILTERS: GuardFilters = { window: null, agent: null, rule: null, pattern: null, outcome: 'all' };

function filtersFromLocation(): GuardFilters {
  if (typeof window === 'undefined' || !securityRouteActive()) return NO_FILTERS;
  const params = new URLSearchParams(window.location.search);
  const windowStart = Date.parse(params.get('window') || '');
  const outcome = params.get('outcome');
  const rule = params.get('rule') || null;
  return {
    window: Number.isFinite(windowStart) ? windowStart : null,
    agent: params.get('agent') || null,
    rule,
    pattern: rule ? params.get('pattern') || null : null,
    outcome: isOutcomeFilter(outcome) ? outcome : 'all',
  };
}

// A picked bar's length depends on the range, so a link that holds a bar
// holds its range too, and that range wins over the stored one.
function rangeFromLocation(): string | null {
  if (typeof window === 'undefined' || !securityRouteActive()) return null;
  const range = new URLSearchParams(window.location.search).get('range');
  return GUARD_RANGES.some((r) => r.value === range) ? range : null;
}

function filtersSearch(f: GuardFilters, range: string | null): string {
  const params = new URLSearchParams();
  if (range) params.set('range', range);
  if (f.window != null) params.set('window', new Date(f.window).toISOString());
  if (f.agent) params.set('agent', f.agent);
  if (f.rule) params.set('rule', f.rule);
  if (f.rule && f.pattern) params.set('pattern', f.pattern);
  if (f.outcome !== 'all') params.set('outcome', f.outcome);
  const text = params.toString();
  return text ? `?${text}` : '';
}

function anyFilter(f: GuardFilters): boolean {
  return f.window != null || !!f.agent || !!f.rule || f.outcome !== 'all';
}

// The agent, rule, pattern and outcome parameters both endpoints share.
function sharedParams(f: GuardFilters): URLSearchParams {
  const params = new URLSearchParams();
  if (f.agent) params.set('agent', f.agent);
  if (f.rule) params.set('rule', f.rule);
  if (f.rule && f.pattern) params.set('pattern', f.pattern);
  if (f.outcome !== 'all') params.set('outcome', OUTCOME_PARAM[f.outcome]);
  return params;
}

// ---------- response tolerance ----------

// A response may lack any field (some tests answer every URL with one body),
// so each one is read as optional.
function counts(value: Partial<GuardOutcomeCounts> | null | undefined): GuardOutcomeCounts {
  return {
    blocked: Number(value?.blocked) || 0,
    redacted: Number(value?.redacted) || 0,
    unchecked: Number(value?.unchecked) || 0,
  };
}

function array<T>(value: unknown): T[] {
  return Array.isArray(value) ? (value as T[]) : [];
}

function normalizeMetrics(body: Partial<GuardMetricsResponse> | null | undefined): GuardMetricsResponse {
  const totals = body?.totals;
  return {
    totals: {
      ...counts(totals),
      checks: Number(totals?.checks) || 0,
      sessions_with_block: Number(totals?.sessions_with_block) || 0,
    },
    buckets: array<GuardBucket>(body?.buckets).map((b) => ({ ...counts(b), t: String(b?.t || '') })),
    agents: array<GuardAgentRow>(body?.agents)
      .filter(Boolean)
      .map((a) => ({ ...counts(a), agent: String(a.agent || ''), checks: Number(a.checks) || 0 })),
    rules: array<GuardRuleRow>(body?.rules).filter((r) => r?.rule_id),
    decided_by: {
      local: Number(body?.decided_by?.local) || 0,
      cloud: Number(body?.decided_by?.cloud) || 0,
      none: Number(body?.decided_by?.none) || 0,
    },
    interval_seconds: Number(body?.interval_seconds) || 0,
  };
}

function normalizeGroup(g: Partial<GuardSessionGroup>): GuardSessionGroup {
  return {
    conversation_id: String(g.conversation_id || ''),
    agent: g.agent || '',
    title: g.title || '',
    started_at: g.started_at || '',
    counts: counts(g.counts),
    total_events: Number(g.total_events) || 0,
    events: array<Partial<GuardEvent>>(g.events).map((e) => ({
      ts: String(e.ts || ''),
      phase: String(e.phase || ''),
      agent: e.agent || '',
      tool_calls: array(e.tool_calls),
      outcome: (e.outcome || 'allow') as GuardOutcome,
      decided_by: (e.decided_by || 'none') as GuardDecidedBy,
      rule_id: e.rule_id || '',
      rule_title: e.rule_title || '',
      redactions: array(e.redactions),
      latency_ms: Number(e.latency_ms) || 0,
    })),
  };
}

function normalizeEvents(body: Partial<GuardEventsResponse> | null | undefined) {
  return {
    sessions: array<Partial<GuardSessionGroup>>(body?.sessions).filter(Boolean).map(normalizeGroup),
    matched_sessions: Number(body?.matched_sessions) || 0,
    matched_events: Number(body?.matched_events) || 0,
    next_cursor: typeof body?.next_cursor === 'string' ? body.next_cursor : '',
  };
}

const EMPTY_METRICS = normalizeMetrics(null);

// ---------- labels ----------

function plural(n: number, one: string, many = `${one}s`): string {
  return `${formatInteger(n)} ${n === 1 ? one : many}`;
}

function clockLabel(ts: number): string {
  return new Date(ts).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', hour12: false });
}

function dayLabel(ts: number): string {
  return new Date(ts).toLocaleDateString([], { month: 'short', day: 'numeric' });
}

function latencyLabel(ms: number): string {
  return ms > 0 ? `${formatInteger(ms)} ms` : '<1 ms';
}

function decidedLabel(event: GuardEvent): string {
  if (event.decided_by === 'local') return `Local · ${latencyLabel(event.latency_ms)}`;
  if (event.decided_by === 'cloud') return `Cloud · ${latencyLabel(event.latency_ms)}`;
  // none covers a local evaluation failure as well as a Cloud failure. Fail
  // open follows only a Cloud failure, after the local rules ran.
  if (event.outcome === 'fail_open') return 'No Cloud verdict';
  return 'No guard answered';
}

function outcomeTone(outcome: GuardOutcome): BadgeTone {
  if (outcome === 'deny' || outcome === 'fail_closed') return 'error';
  if (outcome === 'redact') return 'warning';
  return 'neutral';
}

function outcomeLabel(outcome: GuardOutcome): string {
  if (outcome === 'deny' || outcome === 'fail_closed') return 'Blocked';
  if (outcome === 'redact') return 'Redacted';
  if (outcome === 'fail_open') return 'Unchecked';
  return 'Allowed';
}

function OutcomeBadge({ outcome }: { outcome: GuardOutcome }) {
  return <Badge tone={outcomeTone(outcome)}>{outcomeLabel(outcome)}</Badge>;
}

function redactionNote(event: GuardEvent): string {
  const total = event.redactions.reduce((sum, r) => sum + (Number(r.count) || 0), 0);
  if (total === 0) return '';
  const patterns = [...new Set(event.redactions.map((r) => r.pattern_id || r.rule_id).filter(Boolean))];
  const n = `${formatInteger(total)} ${total === 1 ? 'value' : 'values'}`;
  return `${n} replaced before the call ran${patterns.length ? ` (${patterns.join(', ')})` : ''}`;
}

function eventNote(event: GuardEvent): string {
  const prompt = event.phase === 'preflight';
  if (event.outcome === 'deny') {
    return prompt ? 'Message not sent to the model.' : 'Not run. The agent was told the call was blocked.';
  }
  if (event.outcome === 'fail_closed') return 'Not run: the guard could not evaluate it.';
  if (event.outcome === 'redact') return redactionNote(event);
  if (event.outcome === 'fail_open') {
    const base = 'Allowed without a Cloud verdict because guards are set to fail open.';
    const redacted = redactionNote(event);
    return redacted ? `${base} ${redacted}.` : base;
  }
  return '';
}

// The rule label and the line under it for an event.
function eventRule(event: GuardEvent): { label: string; pack: string } {
  if (event.outcome === 'redact' || (event.outcome === 'fail_open' && event.redactions.length > 0)) {
    const patterns = [...new Set(event.redactions.map((r) => r.pattern_id).filter(Boolean))];
    return {
      label: patterns.join(', ') || event.rule_title || event.rule_id || 'Redaction',
      pack: event.rule_title || event.rule_id || '',
    };
  }
  if (!event.rule_id) return { label: 'No verdict', pack: event.decided_by === 'none' ? 'Cloud guard' : '' };
  return { label: event.rule_title || event.rule_id, pack: event.rule_title ? event.rule_id : '' };
}

// Events have no ID, so a key is built from the time and the calls, with a
// suffix for repeats.
function eventKeys(events: GuardEvent[]): Array<{ key: string; event: GuardEvent }> {
  const seen = new Map<string, number>();
  return events.map((event) => {
    const base = `${event.ts}|${event.tool_calls.map((tc) => tc.id || '').join(',')}|${event.outcome}`;
    const n = seen.get(base) || 0;
    seen.set(base, n + 1);
    return { key: n ? `${base}|${n}` : base, event };
  });
}

function ruleRowKey(r: GuardRuleRow): string {
  return `${r.rule_id}\u0000${r.pattern_id || ''}\u0000${r.outcome}`;
}

function ruleRowLabel(r: GuardRuleRow): string {
  return r.pattern_id || r.title || r.rule_id;
}

// ---------- shared styles ----------

const panelTitle: CSSProperties = { color: 'var(--fg-max)', fontSize: 13, fontWeight: 600 };
const mutedText: CSSProperties = { color: 'var(--fg3)', fontSize: 12 };
const mono: CSSProperties = { fontFamily: 'var(--fontFamilyMonospace)' };
const buttonReset: CSSProperties = {
  border: 'none',
  background: 'transparent',
  padding: 0,
  margin: 0,
  color: 'inherit',
  font: 'inherit',
  textAlign: 'left',
  cursor: 'pointer',
};
const secondaryButton: CSSProperties = {
  height: 28,
  padding: '0 10px',
  display: 'inline-flex',
  alignItems: 'center',
  gap: 6,
  border: '1px solid var(--border-medium)',
  borderRadius: 2,
  background: 'var(--control-bg)',
  color: 'var(--fg1)',
  fontSize: 12,
  fontFamily: 'var(--fontFamily)',
  cursor: 'pointer',
  whiteSpace: 'nowrap',
};
const textButton: CSSProperties = {
  ...buttonReset,
  color: 'var(--fg-link)',
  fontSize: 12,
  fontFamily: 'var(--fontFamily)',
};

function staleStyle(stale: boolean): CSSProperties {
  return stale ? { opacity: 0.5 } : {};
}

function pickedRow(on: boolean): CSSProperties {
  return {
    border: `1px solid ${on ? 'var(--brand-orange)' : 'transparent'}`,
    background: on ? 'var(--action-selected)' : 'transparent',
    borderRadius: 4,
  };
}

function PanelHeader({ title, children }: { title: string; children?: ReactNode }) {
  return (
    <div
      style={{
        display: 'flex',
        alignItems: 'center',
        justifyContent: 'space-between',
        flexWrap: 'wrap',
        gap: 12,
        padding: '11px 16px',
        borderBottom: '1px solid var(--border-weak)',
      }}
    >
      <h3 style={{ ...panelTitle, margin: 0 }}>{title}</h3>
      {children}
    </div>
  );
}

// ---------- the section ----------

interface GuardActivityProps {
  onOpenConversation?: (c: { id: string }) => void;
}

interface ConversationEntry {
  // missing: the store holds no such session. error: the fetch failed.
  status: 'loading' | 'ok' | 'missing' | 'error';
  calls?: Map<string, ToolCall>;
}

export function GuardActivity({ onOpenConversation }: GuardActivityProps) {
  const [storedRange, storeRange] = usePersistedState('sigil.local.securityRange', DEFAULT_GUARD_RANGE, (v) =>
    GUARD_RANGES.some((r) => r.value === v),
  );
  const [linkedRange, setLinkedRange] = useState(rangeFromLocation);
  const range = linkedRange ?? storedRange;
  const [filters, setFilters] = useState<GuardFilters>(filtersFromLocation);

  // The range and its bucket grid, fixed until the range changes.
  const span = useMemo(() => {
    const now = Date.now();
    const option = GUARD_RANGES.find((r) => r.value === range) || (GUARD_RANGES[1] as TimeRangeOption);
    const ms = option.ms ?? 365 * DAY;
    const bucketMs = guardBucketMs(ms);
    const offsetMs = -new Date(now).getTimezoneOffset() * MINUTE;
    return { now, bucketMs, offsetMs, since: gridStart(now - ms, bucketMs, offsetMs) };
  }, [range]);

  const setRange = (value: string) => {
    if (value === range) return;
    setLinkedRange(null);
    storeRange(value);
    // A picked bar belongs to the old grid.
    setFilters((f) => (f.window == null ? f : { ...f, window: null }));
  };

  // Mirror the filters into the /security query string, so the detail back
  // link brings them back.
  useEffect(() => {
    if (!securityRouteActive()) return;
    const { pathname, search, hash } = window.location;
    const next = filtersSearch(filters, filters.window != null || linkedRange != null ? range : null);
    if (next !== search) window.history.replaceState(window.history.state, '', `${pathname}${next}${hash}`);
  }, [filters, range, linkedRange]);

  // Both URLs end at span.now, so a refetch counts only the bars the chart draws.
  const metricsUrl = useMemo(() => {
    const params = new URLSearchParams({
      since: new Date(span.since).toISOString(),
      before: new Date(span.now).toISOString(),
      interval: String(Math.round(span.bucketMs / 1000)),
      offset: String(Math.round(span.offsetMs / 1000)),
    });
    for (const [k, v] of sharedParams(filters)) params.set(k, v);
    if (filters.window != null) {
      params.set('window_since', new Date(filters.window).toISOString());
      params.set('window_before', new Date(filters.window + span.bucketMs).toISOString());
    }
    return `/api/v1/metrics/guards?${params}`;
  }, [span, filters]);

  const eventsUrl = useMemo(() => {
    const params = new URLSearchParams();
    if (filters.window != null) {
      params.set('since', new Date(filters.window).toISOString());
      params.set('before', new Date(Math.min(filters.window + span.bucketMs, span.now)).toISOString());
    } else {
      params.set('since', new Date(span.since).toISOString());
      params.set('before', new Date(span.now).toISOString());
    }
    for (const [k, v] of sharedParams(filters)) params.set(k, v);
    params.set('limit', String(EVENTS_LIMIT));
    return `/api/v1/guards/events?${params}`;
  }, [span, filters]);

  // ---------- metrics ----------
  // Counts fetched for another range would be drawn into this range's bars.
  // Counts for another filter on this range stay, dimmed, until the new ones load.
  const [fetchedMetrics, setFetchedMetrics] = useState<{
    span: typeof span | null;
    url: string;
    body: GuardMetricsResponse;
    error: string | null;
  }>({ span: null, url: '', body: EMPTY_METRICS, error: null });
  const metricsLoaded = fetchedMetrics.url === metricsUrl;
  const metrics = fetchedMetrics.span === span ? fetchedMetrics.body : EMPTY_METRICS;
  const metricsStale = fetchedMetrics.span === span && !metricsLoaded;
  const metricsError = metricsLoaded ? fetchedMetrics.error : null;
  const metricsSeq = useRef(0);
  useEffect(() => {
    const seq = ++metricsSeq.current;
    const controller = new AbortController();
    fetch(metricsUrl, { signal: controller.signal })
      .then((r) => (r.ok ? r.json() : r.text().then((t) => Promise.reject(new Error(t || `HTTP ${r.status}`)))))
      .then((body: Partial<GuardMetricsResponse>) => {
        if (seq !== metricsSeq.current) return;
        setFetchedMetrics({ span, url: metricsUrl, body: normalizeMetrics(body), error: null });
      })
      .catch((e) => {
        if (seq !== metricsSeq.current || e?.name === 'AbortError') return;
        setFetchedMetrics({ span, url: metricsUrl, body: EMPTY_METRICS, error: String(e?.message || e) });
      });
    return () => {
      metricsSeq.current++;
      controller.abort();
    };
  }, [metricsUrl, span]);

  // ---------- session groups ----------
  const [groups, setGroups] = useState<GuardSessionGroup[]>([]);
  const [groupsUrl, setGroupsUrl] = useState('');
  const [matched, setMatched] = useState({ sessions: 0, events: 0 });
  const [nextCursor, setNextCursor] = useState('');
  const [eventsLoading, setEventsLoading] = useState(true);
  const [eventsError, setEventsError] = useState<string | null>(null);
  const [openId, setOpenId] = useState<string | null>(null);
  const [showAllSessions, setShowAllSessions] = useState(false);
  const eventsSeq = useRef(0);
  const eventsAbort = useRef<AbortController | null>(null);

  const loadEvents = useCallback(
    (cursor: string) => {
      const seq = ++eventsSeq.current;
      eventsAbort.current?.abort();
      const controller = new AbortController();
      eventsAbort.current = controller;
      setEventsLoading(true);
      const url = cursor ? `${eventsUrl}&cursor=${encodeURIComponent(cursor)}` : eventsUrl;
      fetch(url, { signal: controller.signal })
        .then((r) => (r.ok ? r.json() : r.text().then((t) => Promise.reject(new Error(t || `HTTP ${r.status}`)))))
        .then((body: Partial<GuardEventsResponse>) => {
          if (seq !== eventsSeq.current) return;
          const page = normalizeEvents(body);
          setEventsError(null);
          setEventsLoading(false);
          setNextCursor(page.next_cursor);
          setMatched({ sessions: page.matched_sessions, events: page.matched_events });
          if (cursor) {
            setGroups((prev) => {
              const seen = new Set(prev.map((g) => g.conversation_id));
              return [...prev, ...page.sessions.filter((g) => !seen.has(g.conversation_id))];
            });
            return;
          }
          setGroups(page.sessions);
          setGroupsUrl(eventsUrl);
          setShowAllSessions(false);
          setOpenId((prev) =>
            prev != null && page.sessions.some((g) => g.conversation_id === prev)
              ? prev
              : (page.sessions[0]?.conversation_id ?? null),
          );
        })
        .catch((e) => {
          if (seq !== eventsSeq.current || e?.name === 'AbortError') return;
          setEventsError(String(e?.message || e));
          setEventsLoading(false);
          // A failed first page must not leave the old filter's list and cursor behind.
          if (!cursor) {
            setGroups([]);
            setNextCursor('');
            setMatched({ sessions: 0, events: 0 });
          }
        });
    },
    [eventsUrl],
  );

  const eventsStale = groups.length > 0 && groupsUrl !== eventsUrl;

  useEffect(() => {
    loadEvents('');
    return () => {
      eventsSeq.current++;
      eventsAbort.current?.abort();
    };
  }, [loadEvents]);

  // ---------- conversations, fetched once per expanded session ----------
  const [conversations, setConversations] = useState<Record<string, ConversationEntry>>({});
  const requested = useRef(new Set<string>());
  const alive = useRef(true);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);
  useEffect(() => {
    if (!openId || requested.current.has(openId)) return;
    const id = openId;
    requested.current.add(id);
    setConversations((prev) => ({ ...prev, [id]: { status: 'loading' } }));
    fetch(`/api/v1/conversations/${encodeURIComponent(id)}`)
      .then(async (r): Promise<ConversationEntry> => {
        if (r.status === 404) return { status: 'missing' };
        if (!r.ok) throw new Error(`HTTP ${r.status}`);
        return { status: 'ok', calls: toolCallsById((await r.json()) as ConversationDetail) };
      })
      .then((entry) => {
        if (!alive.current) return;
        setConversations((prev) => ({ ...prev, [id]: entry }));
      })
      .catch(() => {
        if (!alive.current) return;
        // Opening the session again retries.
        requested.current.delete(id);
        setConversations((prev) => ({ ...prev, [id]: { status: 'error' } }));
      });
  }, [openId]);

  // ---------- filter actions ----------
  const patch = (next: Partial<GuardFilters>) => setFilters((f) => ({ ...f, ...next }));
  const clearAll = () => setFilters(NO_FILTERS);
  const pickWindow = (t: number) => patch({ window: filters.window === t ? null : t });
  const pickAgent = (agent: string) => patch({ agent: filters.agent === agent ? null : agent });
  const pickRule = (row: GuardRuleRow) => {
    const on = filters.rule === row.rule_id && (filters.pattern || '') === (row.pattern_id || '');
    patch(
      on
        ? { rule: null, pattern: null, outcome: 'all' }
        : { rule: row.rule_id, pattern: row.pattern_id || null, outcome: 'all' },
    );
  };

  const columns = useMemo(() => {
    const byStart = new Map<number, GuardOutcomeCounts>();
    for (const b of metrics.buckets) {
      const t = Date.parse(b.t);
      if (!Number.isFinite(t)) continue;
      const key = gridStart(t, span.bucketMs, span.offsetMs);
      const prev = byStart.get(key) || counts(null);
      byStart.set(key, {
        blocked: prev.blocked + b.blocked,
        redacted: prev.redacted + b.redacted,
        unchecked: prev.unchecked + b.unchecked,
      });
    }
    const out: Array<GuardOutcomeCounts & { start: number }> = [];
    for (let t = span.since; t < span.now; t += span.bucketMs) out.push({ start: t, ...counts(byStart.get(t)) });
    return out;
  }, [metrics.buckets, span]);

  const ruleChip = filters.rule
    ? filters.pattern ||
      metrics.rules.find((r) => r.rule_id === filters.rule && !r.pattern_id)?.title ||
      metrics.rules.find((r) => r.rule_id === filters.rule)?.title ||
      filters.rule
    : '';
  const windowChip =
    filters.window == null
      ? ''
      : `${span.bucketMs >= 7 * DAY ? 'Week' : span.bucketMs >= DAY ? 'Day' : 'Window'}: ${
          span.bucketMs >= 7 * DAY
            ? `from ${barLabel(filters.window, span.bucketMs, span.offsetMs)}`
            : barLabel(filters.window, span.bucketMs, span.offsetMs)
        }`;

  const scrollToPacks = () => {
    const el = document.getElementById('guard-packs');
    el?.scrollIntoView?.({ behavior: 'smooth', block: 'start' });
  };

  return (
    <section
      aria-label="Guard activity"
      style={{ display: 'flex', flexDirection: 'column', gap: 16, marginBottom: 16 }}
    >
      <Stack direction="row" align="center" justify="space-between" wrap="wrap" gap={10}>
        <Stack direction="row" align="center" wrap="wrap" gap={8} style={{ minWidth: 0 }}>
          <PillToggle
            options={OUTCOME_OPTIONS}
            value={filters.outcome}
            onChange={(v) => patch({ outcome: isOutcomeFilter(v) ? v : 'all' })}
          />
          {filters.window != null && <FilterChip label={windowChip} onClear={() => patch({ window: null })} />}
          {filters.agent && <FilterChip label={`Agent: ${filters.agent}`} onClear={() => patch({ agent: null })} />}
          {filters.rule && (
            <FilterChip label={`Rule: ${ruleChip}`} onClear={() => patch({ rule: null, pattern: null })} />
          )}
          {anyFilter(filters) && (
            <button type="button" style={textButton} onClick={clearAll}>
              Clear all
            </button>
          )}
        </Stack>
        <Stack direction="row" align="center" gap={8}>
          <TimeRangePicker value={range} onChange={setRange} ranges={GUARD_RANGES} />
          <button type="button" style={{ ...secondaryButton, height: 34 }} onClick={scrollToPacks}>
            <Icon name="shield" size={14} />
            Guard packs
          </button>
        </Stack>
      </Stack>

      {metricsError && (
        <Notice kind="error" title="Failed to load guard activity">
          {metricsError}
        </Notice>
      )}

      <div aria-busy={metricsStale} style={staleStyle(metricsStale)}>
        <GuardTotals metrics={metrics} />
      </div>

      <Stack direction="row" wrap="wrap" gap={16} align="stretch">
        <div aria-busy={metricsStale} style={{ flex: '2 1 560px', minWidth: 0, ...staleStyle(metricsStale) }}>
          <GuardOutcomeChart
            columns={columns}
            bucketMs={span.bucketMs}
            offsetMs={span.offsetMs}
            picked={filters.window}
            loading={!metricsLoaded}
            onPick={pickWindow}
          />
        </div>
        <div aria-busy={metricsStale} style={{ flex: '1 1 320px', minWidth: 0, ...staleStyle(metricsStale) }}>
          <GuardAgents
            agents={metrics.agents}
            decidedBy={metrics.decided_by}
            picked={filters.agent}
            loading={!metricsLoaded}
            onPick={pickAgent}
          />
        </div>
      </Stack>

      <Stack direction="row" wrap="wrap" gap={16} align="flex-start">
        <div aria-busy={metricsStale} style={{ flex: '1 1 400px', minWidth: 0, ...staleStyle(metricsStale) }}>
          <GuardRules
            rules={metrics.rules}
            pickedRule={filters.rule}
            pickedPattern={filters.pattern}
            loading={!metricsLoaded}
            onPick={pickRule}
          />
        </div>
        <div aria-busy={eventsStale} style={{ flex: '2 1 640px', minWidth: 0, ...staleStyle(eventsStale) }}>
          <SurfaceCard>
            <PanelHeader title="Sessions with guard activity">
              {groups.length > 0 && (
                <span style={mutedText}>
                  {plural(matched.sessions || groups.length, 'session')} ·{' '}
                  {plural(matched.events || groups.reduce((n, g) => n + g.events.length, 0), 'event')}
                </span>
              )}
            </PanelHeader>
            <div style={{ padding: '12px 16px 16px', display: 'flex', flexDirection: 'column', gap: 10 }}>
              {eventsError && (
                <Notice kind="error" title="Failed to load guard events">
                  {eventsError}
                </Notice>
              )}
              {groups.length === 0 &&
                !eventsError &&
                (eventsLoading ? (
                  <div style={mutedText}>Loading sessions…</div>
                ) : anyFilter(filters) ? (
                  <div
                    style={{
                      padding: 20,
                      border: '1px dashed var(--border-medium)',
                      borderRadius: 4,
                      display: 'flex',
                      flexDirection: 'column',
                      alignItems: 'flex-start',
                      gap: 10,
                    }}
                  >
                    <span style={{ color: 'var(--fg1)', fontSize: 13 }}>No sessions match these filters.</span>
                    <button type="button" style={secondaryButton} onClick={clearAll}>
                      Clear filters
                    </button>
                  </div>
                ) : (
                  <div style={mutedText}>No guard activity in this range.</div>
                ))}
              {groups.length > 0 && (
                <div style={{ borderTop: '1px solid var(--border-weak)' }}>
                  {(showAllSessions ? groups : groups.slice(0, SESSION_PAGE)).map((g) => (
                    <SessionGroupRow
                      key={g.conversation_id || '\u0000none'}
                      group={g}
                      open={openId === g.conversation_id}
                      onToggle={() => setOpenId((prev) => (prev === g.conversation_id ? null : g.conversation_id))}
                      conversation={conversations[g.conversation_id]}
                      onOpenConversation={onOpenConversation}
                    />
                  ))}
                </div>
              )}
              {(groups.length > SESSION_PAGE || nextCursor) && (
                <Stack direction="row" gap={14} align="center">
                  {groups.length > SESSION_PAGE && (
                    <button type="button" style={textButton} onClick={() => setShowAllSessions((v) => !v)}>
                      {showAllSessions
                        ? 'Show fewer sessions'
                        : `Show ${plural(groups.length - SESSION_PAGE, 'more session')}`}
                    </button>
                  )}
                  {nextCursor && (showAllSessions || groups.length <= SESSION_PAGE) && (
                    <button
                      type="button"
                      style={textButton}
                      disabled={eventsLoading}
                      onClick={() => {
                        setShowAllSessions(true);
                        loadEvents(nextCursor);
                      }}
                    >
                      {eventsLoading ? 'Loading…' : 'Load more'}
                    </button>
                  )}
                </Stack>
              )}
            </div>
          </SurfaceCard>
        </div>
      </Stack>

      <p style={{ ...mutedText, margin: 0, display: 'flex', alignItems: 'center', gap: 6 }}>
        <Icon name="key" size={12} />
        Verdicts are kept on this machine with rule, tool and session IDs. Matched values are never stored.
      </p>
    </section>
  );
}

function FilterChip({ label, onClear }: { label: string; onClear: () => void }) {
  return (
    <button type="button" title="Remove this filter" style={secondaryButton} onClick={onClear}>
      {label}
      <Icon name="close" size={12} style={{ color: 'var(--fg3)' }} />
    </button>
  );
}

// ---------- totals ----------

function Tile({ title, value, tone, sub }: { title: string; value: number; tone?: string; sub: string }) {
  return (
    <SurfaceCard style={{ flex: '1 1 220px', minWidth: 0, padding: '12px 16px' }}>
      <div style={{ ...mutedText, fontWeight: 600, color: 'var(--fg2)' }}>{title}</div>
      <div
        style={{
          marginTop: 6,
          fontSize: 26,
          fontWeight: 500,
          color: tone || 'var(--fg1)',
          fontVariantNumeric: 'tabular-nums',
        }}
      >
        {formatInteger(value)}
      </div>
      <div style={{ ...mutedText, marginTop: 2 }}>{sub}</div>
    </SurfaceCard>
  );
}

function GuardTotals({ metrics }: { metrics: GuardMetricsResponse }) {
  const { checks, blocked, redacted, unchecked, sessions_with_block } = metrics.totals;
  const pct = checks > 0 ? (blocked / checks) * 100 : 0;
  const pctLabel = pct === 0 || pct >= 10 ? `${Math.round(pct)}%` : `${pct.toFixed(1)}%`;
  return (
    <Stack direction="row" wrap="wrap" gap={16}>
      <Tile title="Checks" value={checks} sub="Tool calls and prompts checked" />
      <Tile
        title="Blocked"
        value={blocked}
        tone="var(--error-text)"
        sub={`${pctLabel} of checks · in ${plural(sessions_with_block, 'session')}`}
      />
      <Tile
        title="Redacted"
        value={redacted}
        tone="var(--warning-text)"
        sub="Calls and prompts rewritten before they ran"
      />
      <Tile title="Allowed unchecked" value={unchecked} sub="Fail-open: allowed without a Cloud verdict" />
    </Stack>
  );
}

// ---------- outcomes chart ----------

interface GuardOutcomeChartProps {
  columns: Array<GuardOutcomeCounts & { start: number }>;
  bucketMs: number;
  /** offsetMs is the grid's offset east of UTC, in ms. */
  offsetMs: number;
  picked: number | null;
  loading: boolean;
  onPick: (start: number) => void;
}

const BLOCKED_COLOR = 'var(--error-main)';
const REDACTED_COLOR = 'var(--warning-text)';

function chartTitle(bucketMs: number): string {
  if (bucketMs >= 7 * DAY) return 'Outcomes per week';
  if (bucketMs >= DAY) return 'Outcomes per day';
  if (bucketMs >= HOUR) return 'Outcomes per hour';
  return 'Outcomes per 5 minutes';
}

export function GuardOutcomeChart({ columns, bucketMs, offsetMs, picked, loading, onPick }: GuardOutcomeChartProps) {
  // An even top keeps the middle label an exact whole number.
  const peak = Math.max(0, ...columns.map((c) => c.blocked + c.redacted));
  const max = Math.max(2, peak + (peak % 2));
  // Only blocked and redacted are drawn, so a range of unchecked calls alone is empty.
  const empty = columns.every((c) => c.blocked + c.redacted === 0);
  return (
    <SurfaceCard className="tools-chart-panel" style={{ height: '100%' }}>
      <div className="tools-chart-header">
        <div className="tools-chart-title">{chartTitle(bucketMs)}</div>
        <ul className="tools-chart-legend" aria-label="Outcome chart legend">
          <li>
            <i style={{ background: BLOCKED_COLOR }} /> Blocked
          </li>
          <li>
            <i style={{ background: REDACTED_COLOR }} /> Redacted
          </li>
          {picked == null && <li>Click a bar to filter</li>}
        </ul>
      </div>
      <div className="tools-chart-body">
        {loading && empty ? (
          <div className="tools-chart-state">Loading guard activity…</div>
        ) : empty ? (
          <div className="tools-chart-state">No blocked or redacted calls in this range.</div>
        ) : (
          <div style={{ position: 'relative' }}>
            <ChartYAxis top={formatInteger(max)} mid={formatInteger(max / 2)} />
            <div className="tools-chart-plot">
              {columns.map((c) => {
                const on = picked === c.start;
                const label = barLabel(c.start, bucketMs, offsetMs);
                const total = c.blocked + c.redacted;
                return (
                  <button
                    type="button"
                    key={c.start}
                    className="tools-chart-column"
                    aria-pressed={on}
                    aria-label={`${label}: ${c.blocked} blocked, ${c.redacted} redacted, ${c.unchecked} unchecked`}
                    title={`${label}: ${c.blocked} blocked · ${c.redacted} redacted`}
                    onClick={() => onPick(c.start)}
                    style={{
                      border: 'none',
                      background: on ? 'var(--action-selected)' : 'transparent',
                      padding: 0,
                      margin: 0,
                      cursor: 'pointer',
                      opacity: picked == null || on ? 1 : 0.35,
                    }}
                  >
                    <span className="tools-chart-stack" style={{ height: `${(total / max) * 100}%` }}>
                      {c.blocked > 0 && (
                        <span style={{ display: 'block', minHeight: 2, flex: c.blocked, background: BLOCKED_COLOR }} />
                      )}
                      {c.redacted > 0 && (
                        <span
                          style={{ display: 'block', minHeight: 2, flex: c.redacted, background: REDACTED_COLOR }}
                        />
                      )}
                    </span>
                  </button>
                );
              })}
            </div>
            <ChartXLabels data={columns.map((c) => ({ t: barLabel(c.start, bucketMs, offsetMs) }))} />
          </div>
        )}
      </div>
    </SurfaceCard>
  );
}

// ---------- by agent ----------

interface GuardAgentsProps {
  agents: GuardAgentRow[];
  decidedBy: Record<GuardDecidedBy, number>;
  picked: string | null;
  loading: boolean;
  onPick: (agent: string) => void;
}

function GuardAgents({ agents, decidedBy, picked, loading, onPick }: GuardAgentsProps) {
  const activity = (a: GuardAgentRow) => a.blocked + a.redacted + a.unchecked;
  const rows = [...agents].sort(
    (a, b) => activity(b) - activity(a) || b.checks - a.checks || a.agent.localeCompare(b.agent),
  );
  const max = Math.max(1, ...rows.map(activity));
  return (
    <SurfaceCard style={{ height: '100%' }}>
      <PanelHeader title="By agent" />
      <div style={{ padding: '10px 12px 14px', display: 'flex', flexDirection: 'column', gap: 6 }}>
        {rows.length === 0 && (
          <div style={{ ...mutedText, padding: '4px 4px' }}>
            {loading ? 'Loading agents…' : 'No guard checks in this range.'}
          </div>
        )}
        {rows.map((a) => {
          const on = picked === a.agent;
          const parts = [`${formatInteger(a.blocked)} blocked`, `${formatInteger(a.redacted)} redacted`];
          if (a.unchecked > 0) parts.push(`${formatInteger(a.unchecked)} unchecked`);
          return (
            <button
              type="button"
              key={a.agent}
              aria-pressed={on}
              // An empty agent parameter means every agent, so these checks cannot be picked.
              disabled={!a.agent}
              onClick={() => onPick(a.agent)}
              style={{
                ...buttonReset,
                ...pickedRow(on),
                cursor: a.agent ? 'pointer' : 'default',
                display: 'flex',
                flexDirection: 'column',
                gap: 6,
                padding: 8,
              }}
            >
              <span style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 8 }}>
                {a.agent ? <AgentPill name={a.agent} /> : <span style={mutedText}>No agent name</span>}
                <span style={{ ...mutedText, fontVariantNumeric: 'tabular-nums' }}>{parts.join(' · ')}</span>
              </span>
              <span
                aria-hidden="true"
                style={{
                  display: 'flex',
                  height: 8,
                  borderRadius: 2,
                  overflow: 'hidden',
                  background: 'var(--bg-secondary)',
                }}
              >
                <span style={{ width: `${(a.blocked / max) * 100}%`, background: BLOCKED_COLOR }} />
                <span style={{ width: `${(a.redacted / max) * 100}%`, background: REDACTED_COLOR }} />
                <span style={{ width: `${(a.unchecked / max) * 100}%`, background: 'var(--border-strong)' }} />
              </span>
            </button>
          );
        })}
        {rows.length > 0 && (
          <p style={{ ...mutedText, margin: 0, padding: '4px 8px 0' }}>
            Decided locally: {formatInteger(decidedBy.local)} · by the Cloud guard: {formatInteger(decidedBy.cloud)}
            {(decidedBy.none ?? 0) > 0 && ` · by a fail mode: ${formatInteger(decidedBy.none)}`}
          </p>
        )}
      </div>
    </SurfaceCard>
  );
}

// ---------- top rules ----------

interface GuardRulesProps {
  rules: GuardRuleRow[];
  pickedRule: string | null;
  pickedPattern: string | null;
  loading: boolean;
  onPick: (row: GuardRuleRow) => void;
}

const RULE_GRID = 'minmax(0, 1fr) 84px 44px 64px';

function GuardRules({ rules, pickedRule, pickedPattern, loading, onPick }: GuardRulesProps) {
  const [showAll, setShowAll] = useState(false);
  const sorted = [...rules].sort((a, b) => b.hits - a.hits || ruleRowLabel(a).localeCompare(ruleRowLabel(b)));
  const visible = showAll ? sorted : sorted.slice(0, RULE_PAGE);
  const hidden = sorted.length - RULE_PAGE;
  return (
    <SurfaceCard>
      <PanelHeader title="Top rules" />
      <div style={{ padding: '10px 12px 14px', display: 'flex', flexDirection: 'column', gap: 4 }}>
        {sorted.length === 0 ? (
          <div style={{ ...mutedText, padding: '4px 4px' }}>
            {loading ? 'Loading rules…' : 'No rule blocked or redacted anything in this range.'}
          </div>
        ) : (
          <div
            style={{
              ...mutedText,
              display: 'grid',
              gridTemplateColumns: RULE_GRID,
              gap: 8,
              padding: '0 8px 6px',
              borderBottom: '1px solid var(--border-weak)',
            }}
          >
            <span>Rule</span>
            <span>Outcome</span>
            <span style={{ textAlign: 'right' }}>Hits</span>
            <span style={{ textAlign: 'right' }}>Sessions</span>
          </div>
        )}
        {visible.map((r) => {
          const on = pickedRule === r.rule_id && (pickedPattern || '') === (r.pattern_id || '');
          return (
            <button
              type="button"
              key={ruleRowKey(r)}
              aria-pressed={on}
              onClick={() => onPick(r)}
              style={{
                ...buttonReset,
                ...pickedRow(on),
                display: 'grid',
                gridTemplateColumns: RULE_GRID,
                gap: 8,
                alignItems: 'center',
                padding: 8,
                fontSize: 13,
                color: 'var(--fg1)',
              }}
            >
              <span style={{ display: 'flex', flexDirection: 'column', minWidth: 0 }}>
                <span style={{ ...(r.pattern_id ? mono : {}), overflowWrap: 'anywhere' }}>{ruleRowLabel(r)}</span>
                <span style={mutedText}>{r.pattern_id ? r.title || r.rule_id : r.title ? r.rule_id : ''}</span>
              </span>
              <span>
                <OutcomeBadge outcome={r.outcome} />
              </span>
              <span style={{ textAlign: 'right', fontVariantNumeric: 'tabular-nums' }}>{formatInteger(r.hits)}</span>
              <span style={{ textAlign: 'right', fontVariantNumeric: 'tabular-nums' }}>
                {formatInteger(r.sessions)}
              </span>
            </button>
          );
        })}
        {hidden > 0 && (
          <div style={{ padding: '4px 8px 0' }}>
            <button type="button" style={textButton} onClick={() => setShowAll((v) => !v)}>
              {showAll ? 'Show fewer rules' : `Show ${plural(hidden, 'more rule')}`}
            </button>
          </div>
        )}
      </div>
    </SurfaceCard>
  );
}

// ---------- sessions ----------

interface SessionGroupRowProps {
  group: GuardSessionGroup;
  open: boolean;
  onToggle: () => void;
  conversation?: ConversationEntry;
  onOpenConversation?: (c: { id: string }) => void;
}

function SessionGroupRow({ group, open, onToggle, conversation, onOpenConversation }: SessionGroupRowProps) {
  const id = group.conversation_id;
  const title = !id ? 'No session ID' : group.title || 'Untitled session';
  const firstTs = Date.parse(group.started_at || group.events[0]?.ts || '');
  const hidden = Math.max(0, group.total_events - group.events.length);
  const { blocked, redacted, unchecked } = group.counts;
  return (
    <div
      style={{
        borderBottom: '1px solid var(--border-weak)',
        background: open ? 'var(--bg-secondary)' : 'transparent',
      }}
    >
      <button
        type="button"
        aria-expanded={open}
        onClick={onToggle}
        style={{
          ...buttonReset,
          width: '100%',
          display: 'grid',
          gridTemplateColumns: '16px minmax(0, 1fr) auto',
          gap: 10,
          alignItems: 'center',
          padding: '10px 8px',
          color: 'var(--fg1)',
        }}
      >
        <Icon name={open ? 'chevron' : 'cright'} size={14} style={{ color: 'var(--fg3)' }} />
        <span style={{ display: 'flex', flexDirection: 'column', gap: 3, minWidth: 0 }}>
          <span style={{ fontSize: 13, fontWeight: 500, overflow: 'hidden', textOverflow: 'ellipsis' }}>{title}</span>
          <span style={{ ...mutedText, display: 'flex', alignItems: 'center', gap: 6, flexWrap: 'wrap' }}>
            {group.agent && <AgentPill name={group.agent} size="sm" />}
            {Number.isFinite(firstTs) && (
              <span>
                {dayLabel(firstTs)}, {clockLabel(firstTs)}
              </span>
            )}
          </span>
        </span>
        <span style={{ display: 'flex', gap: 4, flexWrap: 'wrap', justifyContent: 'flex-end' }}>
          {blocked > 0 && (
            <Badge tone="error" icon="shield">
              {formatInteger(blocked)} blocked
            </Badge>
          )}
          {redacted > 0 && (
            <Badge tone="warning" icon="key">
              {formatInteger(redacted)} redacted
            </Badge>
          )}
          {unchecked > 0 && (
            <Badge tone="neutral" icon="alert">
              {formatInteger(unchecked)} unchecked
            </Badge>
          )}
        </span>
      </button>
      {open && (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 10, padding: '0 8px 14px 34px' }}>
          {eventKeys(group.events).map(({ key, event }) => (
            <GuardEventRow key={key} event={event} conversation={id ? conversation : { status: 'missing' }} />
          ))}
          <Stack direction="row" gap={10} align="center" wrap="wrap">
            {/* A session the store does not hold has no page to open. */}
            {id && conversation?.status !== 'missing' && (
              <a
                href={conversationPath(id)}
                style={{ color: 'var(--fg-link)', fontSize: 12, fontWeight: 500 }}
                onClick={(e: ReactMouseEvent<HTMLAnchorElement>) => {
                  if (!onOpenConversation || !isPlainLeftClick(e)) return;
                  e.preventDefault();
                  onOpenConversation({ id });
                }}
              >
                Open session
              </a>
            )}
            {hidden > 0 && <span style={mutedText}>{plural(hidden, 'more guard event')} hidden by filters</span>}
          </Stack>
        </div>
      )}
    </div>
  );
}

// The input of the event's calls, from the stored conversation.
function eventInput(event: GuardEvent, conversation?: ConversationEntry): { text: string; recorded: boolean } {
  if (event.phase === 'preflight') return { text: 'Prompt not recorded', recorded: false };
  if (!conversation || conversation.status === 'loading') return { text: 'Loading input…', recorded: false };
  if (conversation.status === 'error') return { text: 'Input could not be loaded', recorded: false };
  const previews: string[] = [];
  for (const tc of event.tool_calls) {
    const call = tc.id ? conversation.calls?.get(tc.id) : undefined;
    if (!call) continue;
    const preview = toolCallArgPreview(call.input_json == null ? null : (call.input_json as ToolCallInput));
    if (preview) previews.push(preview);
  }
  return previews.length
    ? { text: previews.join('\n'), recorded: true }
    : { text: 'Input not recorded', recorded: false };
}

function GuardEventRow({ event, conversation }: { event: GuardEvent; conversation?: ConversationEntry }) {
  const ts = Date.parse(event.ts);
  const names = event.tool_calls.map((tc) => tc.name).filter(Boolean);
  const tool = event.phase === 'preflight' ? 'Prompt' : names.join(', ') || 'Tool call';
  const rule = eventRule(event);
  const input = eventInput(event, conversation);
  const note = eventNote(event);
  return (
    <div
      data-testid="guard-event"
      style={{
        display: 'flex',
        flexDirection: 'column',
        gap: 8,
        padding: 12,
        background: 'var(--bg-primary)',
        border: '1px solid var(--border-weak)',
        borderRadius: 4,
      }}
    >
      <div style={{ display: 'flex', flexWrap: 'wrap', alignItems: 'center', gap: 8 }}>
        {Number.isFinite(ts) && (
          // A session can span days, so the date is always shown.
          <span style={{ ...mutedText, fontVariantNumeric: 'tabular-nums' }}>
            {dayLabel(ts)}, {clockLabel(ts)}
          </span>
        )}
        <span style={{ ...mono, fontSize: 12, color: 'var(--fg1)' }}>{tool}</span>
        <OutcomeBadge outcome={event.outcome} />
        <span style={{ fontSize: 13, color: 'var(--fg1)' }}>{rule.label}</span>
        {rule.pack && <span style={mutedText}>{rule.pack}</span>}
        <span style={{ ...mutedText, marginLeft: 'auto' }}>{decidedLabel(event)}</span>
      </div>
      <div
        style={{
          ...mono,
          fontSize: 12,
          padding: '8px 12px',
          background: 'var(--code-block-bg)',
          border: '1px solid var(--border-weak)',
          borderRadius: 2,
          color: input.recorded ? 'var(--fg1)' : 'var(--fg3)',
          fontStyle: input.recorded ? 'normal' : 'italic',
          whiteSpace: 'pre-wrap',
          overflowWrap: 'anywhere',
        }}
      >
        {input.text}
      </div>
      {note && <span style={mutedText}>{note}</span>}
    </div>
  );
}

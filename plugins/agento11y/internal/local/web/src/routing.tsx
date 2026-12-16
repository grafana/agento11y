import type { CSSProperties, ReactNode } from 'react';
import { useCallback, useState } from 'react';
import { conversationTime } from './formatters';
import type { ConversationDetail } from './types';

// ============================================================
// Routing, storage and text helpers — the leaf module. It imports no other
// view module, so any of them can read it without an import cycle.
// ============================================================

export function conversationIDFromPath() {
  if (typeof window === 'undefined') return null;
  const prefix = '/conversations/';
  if (!window.location.pathname.startsWith(prefix)) return null;
  const raw = window.location.pathname.slice(prefix.length).replace(/\/$/, '');
  if (!raw) return null;
  try {
    return decodeURIComponent(raw);
  } catch (_) {
    return raw;
  }
}

/** The conversation fields a caller needs to open one. */
export interface OpenTarget {
  id: string;
  title?: string;
  /** The generation whose turn the detail view scrolls to. */
  generation_id?: string;
  /** Tool IDs can repeat. Count output calls from zero within this generation. */
  ordinal?: number;
  record_version?: string;
}

const CALL_SEPARATOR = '?call=';

export function conversationPath(id: string, generationID?: string, ordinal?: number, version?: string) {
  const path = `/conversations/${encodeURIComponent(id)}`;
  if (!generationID) return path;
  const call = ordinal != null && Number.isSafeInteger(ordinal) && ordinal >= 0 ? `${CALL_SEPARATOR}${ordinal}` : '';
  const record = call && version ? `&v=${encodeURIComponent(version)}` : '';
  return `${path}#${encodeURIComponent(generationID)}${call}${record}`;
}

export type ConversationView = 'transcript' | 'subagents';

export function conversationViewPath(id: string, view: ConversationView) {
  const path = `/conversations/${encodeURIComponent(id)}`;
  return view === 'subagents' ? `${path}?view=subagents` : path;
}

export function conversationViewFromLocation(): ConversationView {
  if (typeof window === 'undefined') return 'transcript';
  return new URLSearchParams(window.location.search).get('view') === 'subagents' ? 'subagents' : 'transcript';
}

export function conversationsPath(workspace: string | null = null) {
  if (workspace == null) return '/';
  return `/?workspace=${encodeURIComponent(workspace)}`;
}

export type ExecutionSessionFilters = {
  workspace: string | null;
  since?: string;
  before?: string;
} & ({ kind: 'tool'; name: string } | { kind: 'skill'; name: string });

export function executionSessionsPath(filters: ExecutionSessionFilters) {
  const params = new URLSearchParams({ [filters.kind]: filters.name });
  if (filters.workspace != null) params.set('workspace', filters.workspace);
  if (filters.since) params.set('since', filters.since);
  if (filters.before) params.set('before', filters.before);
  return `/?${params}`;
}

export function executionSessionFiltersFromLocation(): ExecutionSessionFilters | null {
  if (typeof window === 'undefined' || window.location.pathname.replace(/\/$/, '') !== '') return null;
  const params = new URLSearchParams(window.location.search);
  const kind = params.has('skill') ? 'skill' : params.has('tool') ? 'tool' : null;
  if (!kind) return null;
  return {
    kind,
    name: params.get(kind) ?? '',
    workspace: params.has('workspace') ? (params.get('workspace') ?? '') : null,
    since: params.get('since') || undefined,
    before: params.get('before') || undefined,
  };
}

// BranchSessionFilters opens the sessions behind one Analytics branch row. The
// agent and window are those of the Analytics request that produced the row,
// so a link opened later still names the same set. An empty name is the
// unknown branch. A row for a pushed branch names its repo instead of a
// workspace, because its sessions can come from any checkout.
export interface BranchSessionFilters {
  kind: 'branch';
  name: string;
  workspace: string | null;
  repo?: string;
  agent: string | null;
  since?: string;
  before?: string;
}

// workspace is the Analytics workspace scope, which a pushed branch row keeps
// because its sessions are not tied to one workspace of their own.
export type AnalyticsResultScope = Pick<BranchSessionFilters, 'agent' | 'since' | 'before'> &
  Partial<Pick<BranchSessionFilters, 'workspace'>>;

export type SessionDrilldown = ExecutionSessionFilters | BranchSessionFilters;

export function branchSessionsPath(filters: BranchSessionFilters) {
  const params = new URLSearchParams();
  if (filters.workspace != null) params.set('workspace', filters.workspace);
  if (filters.repo) params.set('repo', filters.repo);
  params.set('branch', filters.name);
  if (filters.agent) params.set('agent', filters.agent);
  if (filters.since) params.set('since', filters.since);
  if (filters.before) params.set('before', filters.before);
  return `/?${params}`;
}

export function branchSessionFiltersFromLocation(): BranchSessionFilters | null {
  if (typeof window === 'undefined' || window.location.pathname.replace(/\/$/, '') !== '') return null;
  const params = new URLSearchParams(window.location.search);
  if (!params.has('branch') || params.has('tool') || params.has('skill')) return null;
  return {
    kind: 'branch',
    name: params.get('branch') ?? '',
    workspace: params.has('workspace') ? (params.get('workspace') ?? '') : null,
    ...(params.get('repo') ? { repo: params.get('repo') ?? '' } : {}),
    agent: params.get('agent') || null,
    since: params.get('since') || undefined,
    before: params.get('before') || undefined,
  };
}

export function sessionDrilldownPath(drilldown: SessionDrilldown) {
  return drilldown.kind === 'branch' ? branchSessionsPath(drilldown) : executionSessionsPath(drilldown);
}

export function sessionDrilldownFromLocation(): SessionDrilldown | null {
  return executionSessionFiltersFromLocation() ?? branchSessionFiltersFromLocation();
}

export function workspaceFromLocation() {
  if (typeof window === 'undefined') return null;
  const params = new URLSearchParams(window.location.search);
  return params.has('workspace') ? (params.get('workspace') ?? '') : null;
}

export function conversationTargetFromHash() {
  const hash = window.location.hash.slice(1);
  const separator = hash.indexOf(CALL_SEPARATOR);
  const raw = separator < 0 ? hash : hash.slice(0, separator);
  const call = separator < 0 ? '' : hash.slice(separator + CALL_SEPARATOR.length);
  const match = /^(\d+)(?:&v=([a-f0-9]{64}))?$/.exec(call);
  const ordinal = match && Number.isSafeInteger(Number(match[1])) ? Number(match[1]) : undefined;
  let generationID = raw;
  try {
    generationID = decodeURIComponent(raw);
  } catch {}
  return { generationID, ordinal, version: match?.[2] };
}

export function generationIDFromHash() {
  return conversationTargetFromHash().generationID;
}

// settingsRouteActive reports whether the URL is the Settings tab.
export function settingsRouteActive() {
  if (typeof window === 'undefined') return false;
  return window.location.pathname.replace(/\/$/, '') === '/settings';
}

export function memoryRouteActive() {
  return typeof window !== 'undefined' && window.location.pathname.replace(/\/$/, '') === '/memory';
}

export function securityRouteActive() {
  if (typeof window === 'undefined') return false;
  return window.location.pathname.replace(/\/$/, '') === '/security';
}

export function replayRouteActive() {
  if (typeof window === 'undefined') return false;
  return window.location.pathname.replace(/\/$/, '') === '/security/replay';
}

// analyticsRouteActive reports whether the URL is the Analytics tab.
export function analyticsRouteActive() {
  if (typeof window === 'undefined') return false;
  return window.location.pathname.replace(/\/$/, '') === '/analytics';
}

export type AnalyticsTab = 'overview' | 'tools' | 'skills';

export function analyticsTabFromLocation(): AnalyticsTab {
  if (typeof window === 'undefined') return 'overview';
  const params = new URLSearchParams(window.location.search);
  if (params.get('tab') !== 'skills') return 'overview';
  return params.get('mode') === 'skills' ? 'skills' : 'tools';
}

export function analyticsPath(tab: AnalyticsTab = 'overview') {
  return tab === 'overview' ? '/analytics' : `/analytics?tab=skills&mode=${tab}`;
}

// The mouse-event fields the test reads. React's synthetic mouse events and
// the DOM's own both satisfy it.
interface ClickModifiers {
  button: number;
  metaKey: boolean;
  ctrlKey: boolean;
  shiftKey: boolean;
  altKey: boolean;
}

// Returns true for a plain primary-button click with no modifier keys.
// Lets cmd/ctrl/shift/alt/middle-click fall through to the browser so
// anchors can open in a new tab / window / background tab as expected.
export function isPlainLeftClick(e: ClickModifiers) {
  return e.button === 0 && !e.metaKey && !e.ctrlKey && !e.shiftKey && !e.altKey;
}

// The list row for a conversation the range-scoped list does not carry: it is
// derived from the detail response, so it holds only what the generations say.
interface DetailSummary {
  id: string;
  title: string;
  started_at: string | null;
  last_activity: string | null;
  calls: number;
  total_tokens: number;
  agents: string[];
  models: string[];
  status: string;
}

export function summaryFromDetail(detail: ConversationDetail | null, id: string): DetailSummary {
  const generations = detail?.generations || [];
  const agents = new Set<string>();
  const models = new Set<string>();
  let startedAt: number | null = null;
  let lastActivity: number | null = null;
  let totalTokens = 0;
  let hasError = false;

  for (const g of generations) {
    if (g.agent_name) agents.add(g.agent_name);
    if (g.model) models.add(g.model);
    totalTokens += g.total_tokens || 0;
    if (g.call_error) hasError = true;

    const start = conversationTime({ last_activity: g.started_at });
    if (start != null && (startedAt == null || start < startedAt)) startedAt = start;
    const end = conversationTime({
      last_activity: g.completed_at || g.started_at,
    });
    if (end != null && (lastActivity == null || end > lastActivity)) lastActivity = end;
  }

  return {
    id,
    title: detail?.title || id,
    started_at: startedAt == null ? null : new Date(startedAt).toISOString(),
    last_activity: lastActivity == null ? null : new Date(lastActivity).toISOString(),
    calls: generations.length,
    total_tokens: totalTokens,
    agents: Array.from(agents).sort(),
    models: Array.from(models).sort(),
    status: hasError ? 'err' : 'ok',
  };
}

// usePersistedState is useState mirrored into localStorage (string
// values only, plain values — no updater functions) so viewer
// preferences survive reloads. accept guards against stale or
// foreign stored values; storage errors (private mode, disabled)
// fall back to in-memory state.
export function usePersistedState(
  key: string,
  initial: string,
  accept: (raw: string) => boolean,
): [string, (v: string) => void] {
  const [value, setValue] = useState(() => {
    try {
      const raw = window.localStorage.getItem(key);
      return raw != null && accept(raw) ? raw : initial;
    } catch (_) {
      return initial;
    }
  });
  const set = useCallback(
    (v: string) => {
      setValue(v);
      try {
        window.localStorage.setItem(key, v);
      } catch (_) {}
    },
    [key],
  );
  return [value, set];
}

// ---------- generic UI primitives ----------

export const fieldInput: CSSProperties = {
  width: '100%',
  height: 34,
  padding: '0 10px',
  border: '1px solid var(--border-medium)',
  borderRadius: 2,
  background: 'var(--bg-canvas)',
  color: 'var(--fg1)',
  fontSize: 13,
  fontFamily: 'var(--fontFamily)',
  outline: 'none',
};
// SEARCH_DEBOUNCE_MS controls how long after the last keystroke the
// viewer waits before issuing the search request. 320ms matches the
// upper end of the design handoff's 320–340ms window: snappy enough to
// feel live, slow enough to coalesce typing into one network call.
export const SEARCH_DEBOUNCE_MS = 320;

// REFRESH_DEBOUNCE_MS is how long a burst of change events is collected
// before the conversation list and the token chart refetch.
export const REFRESH_DEBOUNCE_MS = 250;
// IMPORT_REFRESH_DEBOUNCE_MS replaces it for the list and the chart while a
// history import runs. An import appends to thousands of conversations, so
// a refresh at the normal cadence shows a list that is stale again before
// it renders. The progress banner carries the detail; the list only has to
// stay roughly current. An open conversation keeps the normal cadence: it
// is what the user is reading.
export const IMPORT_REFRESH_DEBOUNCE_MS = 2000;
// IMPORT_ACTIVE_TTL_MS is how long one import frame holds the slower
// cadence. The event stream is lossy: the daemon drops frames for a
// subscriber that falls behind, and a reconnect replays nothing. So a run
// has to expire rather than latch, or one lost terminal frame leaves the
// tab slow until a reload. A running import publishes progress every
// 250ms, so this much slack cannot expire it mid-run.
export const IMPORT_ACTIVE_TTL_MS = 10_000;

// Go's strings.ToLower maps one code point at a time. Lowercasing the whole
// string would change the width of İ and the final form of Σ.
function searchLower(text: string) {
  return text.replace(/./gsu, (char) => char.toLowerCase().slice(0, char.length));
}

// Keep the word boundary in sync with searchWordRune in search.go.
const searchWord = /[\p{L}\p{N}\p{M}\p{Co}]/u;

export function highlightTerms(text: string | null | undefined, query: string): ReactNode {
  if (!text) return text;
  const unique = new Set(
    searchLower(query)
      .split(/\p{White_Space}+/u)
      .filter(Boolean),
  );
  if (unique.size === 0) return text;
  const terms = Array.from(unique, (term) => ({ term, next: 0 }));
  const wash: CSSProperties = {
    color: 'var(--fg-max)',
    fontWeight: 500,
    background: 'var(--search-highlight-bg)',
    boxShadow: 'inset 0 -1px 0 var(--search-highlight-edge)',
    borderRadius: 2,
    padding: '0 2px',
  };
  const lower = searchLower(text);
  const ranges: { start: number; end: number }[] = [];
  let previousWord = false;
  let at = 0;
  for (const char of lower) {
    const word = searchWord.test(char);
    if (!word || !previousWord) {
      for (const entry of terms) {
        if (at < entry.next || !lower.startsWith(entry.term, at)) continue;
        entry.next = at + entry.term.length;
        const last = ranges.at(-1);
        if (last && last.end > at) last.end = Math.max(last.end, entry.next);
        else ranges.push({ start: at, end: entry.next });
      }
    }
    previousWord = word;
    at += char.length;
  }
  const parts: ReactNode[] = [];
  let cursor = 0;
  for (const { start, end } of ranges) {
    parts.push(text.slice(cursor, start));
    parts.push(
      <mark key={start} style={wash}>
        {text.slice(start, end)}
      </mark>,
    );
    cursor = end;
  }
  parts.push(text.slice(cursor));
  return parts;
}

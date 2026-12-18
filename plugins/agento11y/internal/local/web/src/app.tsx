import type { MouseEvent as ReactMouseEvent } from 'react';
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import {
  AnalyticsOverviewContent,
  type AnalyticsUnit,
  analyticsOverviewHeroStats,
  heaviestCostPageNeedsMore,
  heaviestCostRankingIsExact,
} from './analytics';
import { AnalyticsPage } from './analytics-page';
import { ConversationsView, GROUP_BY_OPTIONS } from './conversations';
import { TraceDetailView } from './detail';
import type { TimeSpan } from './formatters';
import {
  chartBucketMs,
  DEFAULT_TIME_RANGE,
  LIST_PAGE_SIZE,
  TIME_RANGES,
  TOKEN_SERIES,
  timeRangeOption,
  useModelPrices,
} from './formatters';
import { type MemorySource, useMemories } from './memory-api';
import { MemoryScreen } from './memory-screen';
import {
  type AnalyticsResultScope,
  type AnalyticsTab,
  analyticsPath,
  analyticsRouteActive,
  analyticsTabFromLocation,
  conversationIDFromPath,
  conversationPath,
  conversationsPath,
  IMPORT_ACTIVE_TTL_MS,
  IMPORT_REFRESH_DEBOUNCE_MS,
  memoryRouteActive,
  type OpenTarget,
  REFRESH_DEBOUNCE_MS,
  replayRouteActive,
  type SessionDrilldown,
  securityRouteActive,
  sessionDrilldownFromLocation,
  sessionDrilldownPath,
  settingsRouteActive,
  summaryFromDetail,
  usePersistedState,
  workspaceFromLocation,
} from './routing';
import { replayPath } from './settings-local-guards';
import {
  applyDocumentTheme,
  documentThemePreference,
  patchThemePreference,
  resolveThemePreference,
  type ThemeShortcutState,
  themeShortcutToggles,
  toggledThemePreference,
} from './settings-model';
import {
  importRunIsActive,
  SETTINGS_TAB_IDS,
  SettingsSecurityView,
  settingsPath,
  settingsTabFromLocation,
  useHistoryImport,
} from './settings-screen';
import { agentHosts, MemoryTabLabel, TopBar } from './shell';
import { activeExecutionAnalytics, SkillsToolsContent, skillsToolsHeroStats } from './skills-tools';
import type {
  BranchMergeResponse,
  BranchMetricsAggregate,
  ConfigResponse,
  ConversationDetail,
  ConversationListResponse,
  ConversationMetricsAggregate,
  ConversationMetricsResponse,
  ConversationSummary,
  ImportRun,
  SkillsToolsMetricsResponse,
  ThemePreference,
  TokenBucketKey,
  TokenChartStatus,
  TokenUsagePoint,
  TokenUsageResponse,
} from './types';

// ============================================================
// App container — fetches from the daemon and routes between views.
// ============================================================

export interface ListSort {
  key: string;
  dir: 'asc' | 'desc';
}

interface DetailReturnState {
  view?: 'analytics' | 'conversations' | 'conversation' | 'security' | 'replay' | 'memory';
  memoryCall?: string;
  memoryGeneration?: string;
  workspace?: string | null;
  returnPath?: string;
}

function settingsSectionFromLocation(): 'settings' | 'security' | 'replay' | null {
  if (settingsRouteActive()) return 'settings';
  if (securityRouteActive()) return 'security';
  if (replayRouteActive()) return 'replay';
  return null;
}

const VIEW_LABELS = {
  analytics: 'Analytics',
  conversations: 'Sessions',
  memory: 'Memory',
  replay: 'Guard Replay',
  security: 'Security',
  settings: 'Settings',
};

const ANALYTICS_LIST_SIZE = 2000;
const HEAVIEST_INITIAL_LIMIT = 64;
const HEAVIEST_MAX_RETRIES = 3;
const MAX_BRANCH_MERGES = 500;
const ALL_WORKSPACES = 'all';
const WORKSPACE_PREFIX = 'workspace:';

function decodeAnalyticsWorkspace(value: string): string | null {
  if (value === '' || value === ALL_WORKSPACES) return null;
  return value.startsWith(WORKSPACE_PREFIX) ? value.slice(WORKSPACE_PREFIX.length) : value;
}

function encodeAnalyticsWorkspace(value: string | null): string {
  return value == null ? ALL_WORKSPACES : `${WORKSPACE_PREFIX}${value}`;
}

function branchMergeKey(row: Pick<BranchMetricsAggregate, 'name' | 'repo' | 'workspace'>) {
  return `${row.repo || ''}::${row.workspace || ''}::${row.name}`;
}

function branchMergeRefs(rows: BranchMetricsAggregate[] | undefined) {
  const seen = new Set<string>();
  const refs: Array<Pick<BranchMetricsAggregate, 'name' | 'repo' | 'workspace' | 'head'>> = [];
  for (const row of rows || []) {
    const key = branchMergeKey(row);
    if (seen.has(key)) continue;
    seen.add(key);
    const ref: Pick<BranchMetricsAggregate, 'name' | 'repo' | 'workspace' | 'head'> = { name: row.name };
    if (row.repo) ref.repo = row.repo;
    if (row.workspace) ref.workspace = row.workspace;
    if (row.head) ref.head = row.head;
    refs.push(ref);
    if (refs.length >= MAX_BRANCH_MERGES) break;
  }
  return refs;
}

function applyBranchMergeStatuses(
  aggregate: ConversationMetricsAggregate | null,
  statuses: BranchMergeResponse['branches'],
): ConversationMetricsAggregate | null {
  if (!aggregate?.branch_rows) return aggregate;
  const byKey = new Map(statuses.map((row) => [branchMergeKey(row), row.merge_status]));
  return {
    ...aggregate,
    branch_rows: aggregate.branch_rows.map((row) => {
      const key = branchMergeKey(row);
      if (!byKey.has(key)) return row;
      return { ...row, merge_status: byKey.get(key) };
    }),
  };
}

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

interface SessionFacets {
  agent: string;
  model: string;
  status: string;
}

function applySessionFacets(params: URLSearchParams, facets: SessionFacets) {
  if (facets.agent !== 'all') params.set('agent', facets.agent);
  if (facets.model !== 'all') params.set('model', facets.model);
  if (facets.status === 'errors') params.set('status', 'err');
  else if (facets.status === 'subagents') params.set('subagents', '1');
}

// A branch drill-down carries the Analytics agent in its route, so the agent
// facet starts from it and a reload restores it.
function drilldownAgent(drilldown: SessionDrilldown | null): string {
  return drilldown?.kind === 'branch' && drilldown.agent ? drilldown.agent : 'all';
}

interface SessionScope {
  timeRange: string;
  sessionDrilldown: SessionDrilldown | null;
  workspace: string | null;
  facets: SessionFacets;
}

// sessionRequestParams builds the query the Sessions list and the Sessions
// totals both carry, so the tiles count the set the rows come from. One
// builder rather than two copies: a parameter added to one of them only is how
// the workspace came to reach neither.
//
// The window is the range the header names, not the chart's bucket-floored
// one, because a tile labelled 24h must not count a generation from 25 hours
// ago. Sending `before` also makes the list request exact, so a row is one
// with a generation inside the window rather than one whose last activity
// happens to be recent, which is the rule the totals already use.
function sessionRequestParams(scope: SessionScope, now: number): URLSearchParams {
  const params = new URLSearchParams({ limit: String(LIST_PAGE_SIZE) });
  if (scope.sessionDrilldown) {
    const filters = scope.sessionDrilldown;
    params.set(filters.kind, filters.name);
    if (filters.workspace != null) params.set('workspace', filters.workspace);
    if (filters.kind === 'branch' && filters.repo) params.set('repo', filters.repo);
    if (filters.since) params.set('since', filters.since);
    if (filters.before) params.set('before', filters.before);
  } else {
    const range = timeRangeOption(scope.timeRange);
    if (range.ms != null) {
      params.set('since', new Date(now - range.ms).toISOString());
      params.set('before', new Date(now).toISOString());
    }
    if (scope.workspace != null) params.set('workspace', scope.workspace);
  }
  applySessionFacets(params, scope.facets);
  return params;
}

// bucketListParams narrows the parent query to a selected chart bucket, so the
// receiver returns the bucket's sessions however deep they sit in the parent
// range. The lower bound stays inside the header range, because the chart grid
// floors its first bucket to before the range start. A rolling range can pass
// the whole bucket, which leaves an empty window rather than an inverted one.
function bucketListParams(parent: URLSearchParams, bucket: TimeSpan): URLSearchParams {
  const params = new URLSearchParams(parent);
  const parentSince = Date.parse(parent.get('since') ?? '');
  const start = Number.isFinite(parentSince) ? Math.max(bucket.start, parentSince) : bucket.start;
  params.set('since', new Date(start).toISOString());
  params.set('before', new Date(Math.max(bucket.end, start)).toISOString());
  return params;
}

// tokenRequestParams derives the chart query from the cycle's shared session
// query, so the chart reads the same bounds, workspace and facets as the rows
// and totals. The chart omits the tool or skill identity: it shows usage
// across the workspace and range, not usage attributed to one execution. A
// branch selects whole sessions, so the chart keeps it.
function tokenRequestParams(sessionParams: URLSearchParams): URLSearchParams {
  const params = new URLSearchParams(sessionParams);
  params.delete('limit');
  params.delete('tool');
  params.delete('skill');
  const since = Date.parse(params.get('since') || '');
  const before = Date.parse(params.get('before') || '');
  if (Number.isFinite(since) && Number.isFinite(before) && since < before) {
    params.set('interval', String(Math.round(chartBucketMs(before - since) / 1000)));
  }
  return params;
}

// SessionRequest is one load or refresh cycle: the query every Sessions
// request shares, the clock reading it was built from, and the scope key the
// responses belong to.
interface SessionRequest {
  params: URLSearchParams;
  now: number;
  scope: string;
}

const SESSION_FACET_PARAMS = ['agent', 'model', 'status', 'subagents'];

function sessionRequest(scope: SessionScope): SessionRequest {
  const now = Date.now();
  return { params: sessionRequestParams(scope, now), now, scope: sessionRequestParams(scope, 0).toString() };
}

// TokenChartState ties the chart's points to the request that produced them.
// requestedAt anchors the chart grid, so a render after the clock crosses a
// bucket boundary still shows the window the server counted.
interface TokenChartState {
  scope: string;
  status: TokenChartStatus;
  points: TokenUsagePoint[];
  intervalMs: number;
  requestedAt: number | null;
}

interface SessionConfirmation {
  scope: string;
  supported: boolean;
}

// SessionListPaging remembers the first page's exact query so later pages
// cover the same set. The query holds the first page's `before`, so a later
// page cannot pick up sessions that started after it.
interface SessionListPaging {
  scope: string;
  params: string;
  nextCursor: string | null;
  paged: boolean;
  /** True when later pages also extend the workspace options. */
  extendsWorkspaceOptions: boolean;
}

function appendNewConversations(prev: ConversationSummary[], page: ConversationSummary[]): ConversationSummary[] {
  const seen = new Set(prev.map((c) => c.id));
  const fresh = page.filter((c) => {
    if (seen.has(c.id)) return false;
    seen.add(c.id);
    return true;
  });
  return fresh.length > 0 ? [...prev, ...fresh] : prev;
}

// A daemon that predates a filter ignores it and answers with the unfiltered
// set, so a filtered response counts only when it echoes the exact value.
function confirmsAppliedFilters(
  body: { applied_skill?: string; applied_branch?: string; applied_repo?: string },
  params: URLSearchParams,
): boolean {
  return (
    (!params.has('skill') || body.applied_skill === params.get('skill')) &&
    (!params.has('branch') || body.applied_branch === params.get('branch')) &&
    (!params.has('repo') || body.applied_repo === params.get('repo'))
  );
}

/** One frame of the /api/v1/events stream. */
interface StreamEvent {
  conversation_id?: string;
  generation_id?: string;
  import?: ImportRun;
}

export function App() {
  // Capture the validated server stamp once. It owns the first paint and is
  // the fallback until an accepted config response arrives.
  const [initialTheme] = useState<ThemePreference>(() => documentThemePreference());
  const [settingsThemePreview, setSettingsThemePreview] = useState<ThemePreference | null>(null);
  const [shortcutTheme, setShortcutTheme] = useState<ThemePreference | null>(null);
  const [selectedID, setSelectedID] = useState(conversationIDFromPath);
  const [settingsSection, setSettingsSection] = useState(settingsSectionFromLocation);
  const [showMemory, setShowMemory] = useState(memoryRouteActive);
  const [showAnalytics, setShowAnalytics] = useState(analyticsRouteActive);
  const [analyticsTab, setAnalyticsTab] = useState<AnalyticsTab>(analyticsTabFromLocation);
  const [mcpToolsOnly, setMcpToolsOnly] = useState(false);
  const [sessionDrilldown, setSessionDrilldown] = useState<SessionDrilldown | null>(sessionDrilldownFromLocation);
  // The settings tab is part of the route, so it is owned here with the rest
  // of it: the header chip opens the Cloud tab from any view, including from
  // Settings itself, where pushState alone leaves the panel where it was.
  const [settingsTab, setSettingsTab] = useState(settingsTabFromLocation);
  const [conversations, setConversations] = useState<ConversationSummary[]>([]);
  const [workspaceFacetConversations, setWorkspaceFacetConversations] = useState<ConversationSummary[]>([]);
  const [listConfirmation, setListConfirmation] = useState<SessionConfirmation | null>(null);
  const [metricsConfirmation, setMetricsConfirmation] = useState<SessionConfirmation | null>(null);
  const [workspaceFacetScope, setWorkspaceFacetScope] = useState<string | null>(null);
  // parentRows holds the parent range's loaded rows: its first page and any
  // older pages. While a bucket narrows the list, the activity chart draws
  // these rows so it keeps the whole range.
  const [parentRows, setParentRows] = useState<{ scope: string; rows: ConversationSummary[] } | null>(null);
  // storeCount is the number of conversations the daemon holds, before
  // the list's page and range bounds. The list itself is range-scoped,
  // so only this count distinguishes an empty store from a quiet range.
  const [storeCount, setStoreCount] = useState<number | null>(null);
  const [tokenChart, setTokenChart] = useState<TokenChartState | null>(null);
  const [loadingList, setLoadingList] = useState(true);
  const [errList, setErrList] = useState<string | null>(null);
  const [listPaging, setListPagingState] = useState<SessionListPaging | null>(null);
  const listPagingRef = useRef<SessionListPaging | null>(null);
  const setListPaging = useCallback((paging: SessionListPaging | null) => {
    listPagingRef.current = paging;
    setListPagingState(paging);
  }, []);
  const [loadingMoreList, setLoadingMoreList] = useState(false);
  const [errMoreList, setErrMoreList] = useState<string | null>(null);
  // Once the reader asks for older rows, a live refresh would swap the list
  // back to the newest page under them. listHeldRef stops that, and
  // listUpdatesPending records that a refresh was skipped so the page can
  // offer one.
  const listHeldRef = useRef(false);
  const [listUpdatesPending, setListUpdatesPending] = useState(false);
  // Session headline numbers come from the conversation-metrics aggregate for
  // the full range, workspace, tool filter, and facets, not the list page.
  const [sessionAggregate, setSessionAggregate] = useState<ConversationMetricsAggregate | null>(null);
  const [sessionMatched, setSessionMatched] = useState<number | null>(null);
  const [loadingSessionMetrics, setLoadingSessionMetrics] = useState(true);
  const [errSessionMetrics, setErrSessionMetrics] = useState<string | null>(null);
  // The agent, model and status facets live here because both the list and
  // the metrics request carry them; a page-local predicate could only ever
  // narrow the rows the server already returned.
  const [agentFilter, setAgentFilter] = useState(() => drilldownAgent(sessionDrilldownFromLocation()));
  const [modelFilter, setModelFilter] = useState('all');
  const [statusFilter, setStatusFilter] = useState('all');
  const resetSessionFacets = useCallback(() => {
    setAgentFilter('all');
    setModelFilter('all');
    setStatusFilter('all');
  }, []);
  const [query, setQuery] = useState('');
  const conversationSearchRef = useRef<HTMLInputElement | null>(null);
  const [timeRange, setTimeRange] = usePersistedState('sigil.local.timeRange', DEFAULT_TIME_RANGE, (v) =>
    TIME_RANGES.some((r) => r.value === v),
  );
  const [tokenModel, setTokenModel] = useState('all');
  const [chartMetric, setChartMetric] = usePersistedState(
    'sigil.local.chartMetric',
    'tokens',
    (v) => v === 'tokens' || v === 'activity',
  );
  const [bucketSel, setBucketSel] = useState<TimeSpan | null>(null);
  const [workspace, setWorkspace] = useState<string | null>(workspaceFromLocation);
  const [groupBy, setGroupBy] = usePersistedState('sigil.local.groupBy', 'workspace', (value) =>
    GROUP_BY_OPTIONS.some((option) => option.value === value),
  );
  const [listSort, setListSort] = useState<ListSort>({
    key: 'last_activity',
    dir: 'desc',
  });
  const [analyticsUnitValue, setAnalyticsUnit] = usePersistedState(
    'sigil.local.analyticsUnit',
    'cost',
    (value) => value === 'cost' || value === 'tokens',
  );
  const analyticsUnit = analyticsUnitValue as AnalyticsUnit;
  const [analyticsRange, setAnalyticsRange] = usePersistedState('sigil.local.analyticsRange', '24h', (value) =>
    TIME_RANGES.some((range) => range.value === value),
  );
  const [analyticsWorkspaceValue, setAnalyticsWorkspaceValue] = usePersistedState(
    'sigil.local.analyticsWorkspace',
    ALL_WORKSPACES,
    () => true,
  );
  const analyticsWorkspace = decodeAnalyticsWorkspace(analyticsWorkspaceValue);
  const [analyticsAgent, setAnalyticsAgent] = usePersistedState('sigil.local.analyticsAgent', 'all', () => true);
  const [analyticsHiddenValue, setAnalyticsHiddenValue] = usePersistedState(
    'sigil.local.analyticsHiddenSeries',
    '',
    (value) =>
      value === '' ||
      value.split(',').every((key) => TOKEN_SERIES.some((series) => series.key === (key as TokenBucketKey))),
  );
  const analyticsHiddenSeries = useMemo<ReadonlySet<TokenBucketKey>>(
    () => new Set(analyticsHiddenValue.split(',').filter(Boolean) as TokenBucketKey[]),
    [analyticsHiddenValue],
  );
  const toggleAnalyticsSeries = useCallback(
    (key: TokenBucketKey) => {
      const next = new Set(analyticsHiddenSeries);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      setAnalyticsHiddenValue(
        TOKEN_SERIES.map((series) => series.key)
          .filter((series) => next.has(series))
          .join(','),
      );
    },
    [analyticsHiddenSeries, setAnalyticsHiddenValue],
  );
  const [analyticsConversations, setAnalyticsConversations] = useState<ConversationSummary[]>([]);
  const [analyticsPreviousConversations, setAnalyticsPreviousConversations] = useState<ConversationSummary[]>([]);
  const [analyticsAggregate, setAnalyticsAggregate] = useState<ConversationMetricsAggregate | null>(null);
  // The agent and window of the request behind analyticsAggregate. Branch links
  // read it rather than the controls, which can already name a newer request.
  const [analyticsResultScope, setAnalyticsResultScope] = useState<AnalyticsResultScope | null>(null);
  const [analyticsPreviousAggregate, setAnalyticsPreviousAggregate] = useState<ConversationMetricsAggregate | null>(
    null,
  );
  const [analyticsFacetConversations, setAnalyticsFacetConversations] = useState<ConversationSummary[]>([]);
  const [analyticsFacetAggregate, setAnalyticsFacetAggregate] = useState<ConversationMetricsAggregate | null>(null);
  const [analyticsAgentOptions, setAnalyticsAgentOptions] = useState<string[] | null>(null);
  const [analyticsTotalConversations, setAnalyticsTotalConversations] = useState<number | null>(null);
  const [analyticsPreviousTotalConversations, setAnalyticsPreviousTotalConversations] = useState<number | null>(null);
  const [analyticsFacetTotalConversations, setAnalyticsFacetTotalConversations] = useState<number | null>(null);
  const [analyticsHeaviestConversations, setAnalyticsHeaviestConversations] = useState<ConversationSummary[]>([]);
  const [analyticsHeaviestTotalConversations, setAnalyticsHeaviestTotalConversations] = useState<number | null>(null);
  const [analyticsHeaviestRankingExact, setAnalyticsHeaviestRankingExact] = useState(false);
  const [loadingAnalyticsHeaviest, setLoadingAnalyticsHeaviest] = useState(false);
  const [errAnalyticsHeaviest, setErrAnalyticsHeaviest] = useState<string | null>(null);
  const [analyticsTokenPoints, setAnalyticsTokenPoints] = useState<TokenUsagePoint[]>([]);
  const [analyticsTokenIntervalMs, setAnalyticsTokenIntervalMs] = useState(0);
  const [analyticsHeatmapPoints, setAnalyticsHeatmapPoints] = useState<TokenUsagePoint[]>([]);
  const [skillsTools, setSkillsTools] = useState<SkillsToolsMetricsResponse | null>(null);
  const executionMode = analyticsTab === 'skills' ? 'skills' : 'tools';
  const executionData = skillsTools?.[executionMode] ?? null;
  const [skillsToolsWindow, setSkillsToolsWindow] = useState<{ since?: string; before: string } | null>(null);
  const [loadingSkillsTools, setLoadingSkillsTools] = useState(false);
  const [errSkillsTools, setErrSkillsTools] = useState<string | null>(null);
  const [loadingAnalytics, setLoadingAnalytics] = useState(false);
  const [loadingAnalyticsTokens, setLoadingAnalyticsTokens] = useState(false);
  const [loadingAnalyticsHeatmap, setLoadingAnalyticsHeatmap] = useState(false);
  const [loadingAnalyticsMerge, setLoadingAnalyticsMerge] = useState(false);
  const [errAnalytics, setErrAnalytics] = useState<string | null>(null);
  const [errAnalyticsPrevious, setErrAnalyticsPrevious] = useState<string | null>(null);
  const [errAnalyticsFacets, setErrAnalyticsFacets] = useState<string | null>(null);
  const [errAnalyticsAgents, setErrAnalyticsAgents] = useState<string | null>(null);
  const [errAnalyticsTokens, setErrAnalyticsTokens] = useState<string | null>(null);
  const [errAnalyticsHeatmap, setErrAnalyticsHeatmap] = useState<string | null>(null);
  const [errAnalyticsMerge, setErrAnalyticsMerge] = useState<string | null>(null);
  const analyticsModelPrices = useModelPrices(showAnalytics && analyticsTab === 'overview');

  const [detail, setDetail] = useState<ConversationDetail | null>(null);
  const [loadingDetail, setLoadingDetail] = useState(false);
  const [errDetail, setErrDetail] = useState<string | null>(null);
  const detailSeqRef = useRef(0);
  // Sequence of the latest explicit open or invalidation, and of the newest
  // detail body applied. Requests older than the open are stale.
  const detailOpenSeqRef = useRef(0);
  const detailAppliedSeqRef = useRef(0);
  // Import-run state arrives on the SSE stream as its own event kind, not
  // as a refetch hint: an import writes thousands of generations, and the
  // counters are what the user watches while it runs.
  const [importEvent, setImportEvent] = useState<ImportRun | null>(null);
  const history = useHistoryImport(importEvent);

  // config.env moves under an open viewer: a second tab, `agento11y login`,
  // a hand edit. The header chip is a privacy disclosure, so it re-reads
  // rather than freezing at mount. SettingsSecurityView hydrates from the same
  // response and writes back through applyConfig, so one poll serves both.
  //
  // Every request and every save takes the next sequence number and applies
  // its result only while it is still the latest, so neither a poll that left
  // before a save nor a poll stalled past the 30s interval can reinstate an
  // older posture. The .catch is guarded for the same reason: a superseded
  // request that fails afterwards must not drop the chip to Unknown.
  const [config, setConfig] = useState<ConfigResponse | null>(null);
  const [configErr, setConfigErr] = useState<string | null>(null);
  const configSeqRef = useRef(0);
  const configWriteSeqRef = useRef(0);
  const settingsWritingRef = useRef(false);
  const beginConfigWrite = useCallback(() => {
    configSeqRef.current++;
    configWriteSeqRef.current++;
    settingsWritingRef.current = true;
    setShortcutTheme(null);
    return () => {
      configSeqRef.current++;
      settingsWritingRef.current = false;
    };
  }, []);
  const themeSaveQueueRef = useRef<Promise<ConfigResponse | null>>(Promise.resolve(null));
  const themeSaveSeqRef = useRef(0);
  const applyConfig = useCallback((body: ConfigResponse) => {
    configSeqRef.current++;
    setConfig(body);
    setConfigErr(null);
  }, []);
  const loadConfig = useCallback(() => {
    const seq = ++configSeqRef.current;
    fetch('/api/v1/config')
      .then((r) => (r.ok ? r.json() : r.text().then((t) => Promise.reject(new Error(t || `HTTP ${r.status}`)))))
      .then((body: ConfigResponse) => {
        if (configSeqRef.current !== seq) return;
        setConfig(body);
        setConfigErr(null);
      })
      .catch((e) => {
        if (configSeqRef.current !== seq) return;
        setConfigErr(String(e.message || e));
      });
  }, []);
  useEffect(() => {
    loadConfig();
    const id = setInterval(loadConfig, 30_000);
    return () => {
      clearInterval(id);
      configSeqRef.current++;
      configWriteSeqRef.current++;
    };
  }, [loadConfig]);

  const memory = useMemories(config);
  const labs = config?.labs === true;
  useEffect(() => {
    if (!showMemory || !config || memory.enabled) return;
    window.history.replaceState({}, '', labs ? settingsPath('labs') : conversationsPath());
    setShowMemory(false);
    if (!labs) return;
    setSettingsSection('settings');
    setSettingsTab('labs');
  }, [showMemory, config, memory.enabled, labs]);
  useEffect(() => {
    if (!config || labs || settingsTab !== 'labs') return;
    if (settingsSection === 'settings') window.history.replaceState(window.history.state, '', settingsPath('cloud'));
    setSettingsTab('cloud');
  }, [config, labs, settingsTab, settingsSection]);

  const view = showMemory
    ? 'memory'
    : (settingsSection ?? (showAnalytics ? 'analytics' : selectedID ? 'conversation' : 'conversations'));
  const detailReturnState = window.history.state as DetailReturnState | null;
  const visitingReplayCall = view === 'conversation' && detailReturnState?.view === 'replay';
  const mountedSection = visitingReplayCall ? 'replay' : settingsSection;
  const selected = selectedID
    ? conversations.find((c) => c.id === selectedID) || summaryFromDetail(detail, selectedID)
    : null;
  const selectedTheme = resolveThemePreference(shortcutTheme, config?.settings?.theme, initialTheme);
  const effectiveTheme = resolveThemePreference(
    view === 'settings' ? settingsThemePreview : null,
    selectedTheme,
    initialTheme,
  );
  useLayoutEffect(() => {
    applyDocumentTheme(effectiveTheme);
  }, [effectiveTheme]);
  const toggleTheme = useCallback(() => {
    if (!config || settingsWritingRef.current) return;
    const next = toggledThemePreference(
      documentThemePreference(),
      document.documentElement.getAttribute('data-system-theme'),
    );
    setShortcutTheme(next);
    const seq = ++themeSaveSeqRef.current;
    const writeSeq = configWriteSeqRef.current;
    themeSaveQueueRef.current = themeSaveQueueRef.current
      .catch(() => null)
      .then(async () => {
        // Theme PATCH returns the full config. A later guard or config write makes
        // that response and queued theme writes stale.
        if (configWriteSeqRef.current !== writeSeq) return null;
        const configSeq = ++configSeqRef.current;
        try {
          const body = await patchThemePreference(next);
          if (configWriteSeqRef.current !== writeSeq) return null;
          if (configSeqRef.current === configSeq) applyConfig(body);
          return body;
        } catch {
          return null;
        } finally {
          if (configWriteSeqRef.current === writeSeq && themeSaveSeqRef.current === seq) setShortcutTheme(null);
        }
      });
  }, [applyConfig, config]);

  // Entering a drill-down drops selections made for the previous set.
  const resetForDrilldown = useCallback(
    (drilldown: SessionDrilldown) => {
      resetSessionFacets();
      setAgentFilter(drilldownAgent(drilldown));
      setQuery('');
      setBucketSel(null);
      setTokenModel('all');
    },
    [resetSessionFacets],
  );
  // A branch route names its agent, so the agent facet and the URL change
  // together and a reload or Back restores the selection. The route comes
  // from the URL: a workspace change in the same event may have just left it.
  const changeAgentFilter = useCallback((value: string) => {
    setAgentFilter(value);
    const current = sessionDrilldownFromLocation();
    if (current?.kind !== 'branch') return;
    const next = { ...current, agent: value === 'all' ? null : value };
    window.history.replaceState(window.history.state, '', sessionDrilldownPath(next));
    setSessionDrilldown(next);
  }, []);

  // Changing the time range invalidates a bucket drill-down: the
  // bucket boundaries belong to the old window.
  const changeTimeRange = useCallback(
    (v: string) => {
      if (sessionDrilldown) {
        window.history.pushState({}, '', conversationsPath(workspace));
        setSessionDrilldown(null);
      }
      setBucketSel(null);
      setTimeRange(v);
    },
    [setTimeRange, sessionDrilldown, workspace],
  );
  const clearSessionDrilldown = useCallback(() => {
    window.history.pushState({}, '', conversationsPath(workspace));
    setSessionDrilldown(null);
  }, [workspace]);

  const pageTitle =
    view === 'conversations'
      ? 'agento11y · local'
      : view === 'conversation'
        ? `${selected?.title || selectedID} · agento11y local`
        : `${VIEW_LABELS[view]} · agento11y local`;
  useEffect(() => {
    document.title = pageTitle;
  }, [pageTitle]);

  // Opening Settings or Security re-reads config.env: the form hydrates from the polled
  // response, which is otherwise up to 30s old, and the panel it picks
  // depends on whether a connection is saved.
  useEffect(() => {
    if (settingsSection || showMemory) loadConfig();
  }, [settingsSection, showMemory, loadConfig]);

  // fetchList is driven from four sources (mount, a range change, an SSE
  // flush, the 60s backstop), so a slower older response could otherwise
  // overwrite a newer one. Each call captures a monotonically increasing
  // sequence number and only applies its result if it is still the
  // latest.
  //
  // reset drops the current page before the request goes out. The page is
  // range-scoped, so once the range changes it covers a window the header
  // no longer names, and a wider range would keep showing the narrower
  // page as if it were the whole answer. A refresh in place (SSE flush,
  // backstop, the refresh button) keeps the rows and swaps them when the
  // response lands.
  // Exclude refresh timestamps from the scope key so refreshes keep visible data.
  // Scope changes hide stale data before effects run.
  const sessionScope = useMemo<SessionScope>(
    () => ({
      timeRange,
      sessionDrilldown,
      workspace,
      facets: { agent: agentFilter, model: modelFilter, status: statusFilter },
    }),
    [timeRange, sessionDrilldown, workspace, agentFilter, modelFilter, statusFilter],
  );
  const sessionScopeKey = sessionRequestParams(sessionScope, 0).toString();
  // The view ignores a bucket under a drill-down, which keeps the window it
  // was opened with.
  const listBucket = sessionDrilldown ? null : bucketSel;
  // The bucket narrows the list scope only. The totals and the token chart
  // stay on the parent range.
  const listScopeKey = listBucket ? `${sessionScopeKey}&bucket=${listBucket.start}-${listBucket.end}` : sessionScopeKey;
  // Skill and branch drill-downs show data only once both the list and the
  // totals confirm the filter for the current request.
  const confirmedScope = sessionDrilldown?.kind === 'skill' || sessionDrilldown?.kind === 'branch';
  // A failed chart request leaves the list in place, but a chart response that
  // does not confirm the branch comes from a receiver without branch filtering.
  const tokenScopeRejected =
    sessionDrilldown?.kind === 'branch' && tokenChart?.scope === sessionScopeKey && tokenChart.status === 'unsupported';
  const sessionScopeConfirmed =
    !confirmedScope ||
    (!tokenScopeRejected &&
      listConfirmation?.scope === listScopeKey &&
      listConfirmation.supported &&
      metricsConfirmation?.scope === sessionScopeKey &&
      metricsConfirmation.supported);
  const sessionRowsVisible = sessionScopeConfirmed && listConfirmation?.scope === listScopeKey;
  const sessionMetricsVisible = sessionScopeConfirmed && metricsConfirmation?.scope === sessionScopeKey;
  const sessionScopeUnsupported =
    confirmedScope &&
    ((listConfirmation?.scope === listScopeKey && !listConfirmation.supported) ||
      (metricsConfirmation?.scope === sessionScopeKey && !metricsConfirmation.supported) ||
      tokenScopeRejected);
  const sessionVerificationPending = !errList && !errSessionMetrics && !sessionScopeUnsupported;
  const listSeqRef = useRef(0);
  // listScopeSeqRef sequences fetchList calls alone. The workspace-option and
  // bucket-parent requests check it, so an older page loaded meanwhile does
  // not drop their rows.
  const listScopeSeqRef = useRef(0);
  // listMoreSeqRef sequences older-page requests. A first-page request bumps
  // it too, so a pending older page never appends to rows it did not extend.
  const listMoreSeqRef = useRef(0);
  // workspaceOptionsScopeRef keeps the workspace options through a bucket
  // change, which does not change the parent range they cover.
  const workspaceOptionsScopeRef = useRef<string | null>(null);
  const fetchList = useCallback(
    (parentParams: URLSearchParams, reset = false) => {
      const seq = ++listSeqRef.current;
      const scopeSeq = ++listScopeSeqRef.current;
      listMoreSeqRef.current++;
      listHeldRef.current = false;
      setListUpdatesPending(false);
      setLoadingList(true);
      setErrList(null);
      setLoadingMoreList(false);
      setErrMoreList(null);
      if (reset) {
        setConversations([]);
        setListConfirmation(null);
        setListPaging(null);
        if (workspaceOptionsScopeRef.current !== sessionScopeKey) {
          setWorkspaceFacetConversations([]);
          setWorkspaceFacetScope(null);
        }
      }
      const optionsKept = workspaceOptionsScopeRef.current === sessionScopeKey;
      workspaceOptionsScopeRef.current = sessionScopeKey;
      const params = listBucket ? bucketListParams(parentParams, listBucket) : parentParams;
      // The workspace options and the activity chart cover the parent range,
      // so a bucket costs one more first-page request for them.
      const listIsWorkspaceOptions = !listBucket && !parentParams.has('workspace');
      if (listBucket) {
        const parentPageParams = new URLSearchParams(parentParams);
        parentPageParams.set('paged', '1');
        void fetch(`/api/v1/conversations?${parentPageParams}`)
          .then((r) => (r.ok ? r.json() : r.text().then((t) => Promise.reject(new Error(t || `HTTP ${r.status}`)))))
          .then((body: ConversationListResponse) => {
            if (listScopeSeqRef.current !== scopeSeq || !confirmsAppliedFilters(body, parentParams)) return;
            // While the receiver reports more rows, older rows already loaded
            // for this range stay after the fresh first page, so a bucket does
            // not drop them from the chart or the workspace options. A
            // complete first page holds every match and replaces them.
            const rows = body.conversations || [];
            const more = body.paged === true && !!body.next_cursor;
            setParentRows((prev) => ({
              scope: sessionScopeKey,
              rows: more && prev?.scope === sessionScopeKey ? appendNewConversations(rows, prev.rows) : rows,
            }));
            if (!parentParams.has('workspace')) {
              setWorkspaceFacetConversations((prev) =>
                more && optionsKept ? appendNewConversations(rows, prev) : rows,
              );
              setWorkspaceFacetScope(sessionScopeKey);
            }
          })
          .catch(() => undefined);
      }
      if (parentParams.has('workspace')) {
        const facetParams = new URLSearchParams(parentParams);
        facetParams.delete('workspace');
        // Another workspace leaves the branch, so its options span all branches.
        facetParams.delete('branch');
        facetParams.delete('repo');
        void fetch(`/api/v1/conversations?${facetParams}`)
          .then((r) => (r.ok ? r.json() : r.text().then((t) => Promise.reject(new Error(t || `HTTP ${r.status}`)))))
          .then((body: ConversationListResponse) => {
            if (listScopeSeqRef.current !== scopeSeq) return;
            const supported = confirmsAppliedFilters(body, facetParams);
            setWorkspaceFacetConversations(supported ? body.conversations || [] : []);
            setWorkspaceFacetScope(supported ? sessionScopeKey : null);
          })
          .catch(() => undefined);
      }
      const pageParams = new URLSearchParams(params);
      pageParams.set('paged', '1');
      return fetch(`/api/v1/conversations?${pageParams}`)
        .then((r) => (r.ok ? r.json() : r.text().then((t) => Promise.reject(new Error(t || `HTTP ${r.status}`)))))
        .then((body: ConversationListResponse) => {
          if (listSeqRef.current !== seq) return;
          const supported = confirmsAppliedFilters(body, params);
          setListConfirmation({ scope: listScopeKey, supported });
          if (!supported) {
            setConversations([]);
            setStoreCount(null);
            setListPaging(null);
            return;
          }
          const rows = body.conversations || [];
          setConversations(rows);
          const paged = body.paged === true;
          setListPaging({
            scope: listScopeKey,
            params: pageParams.toString(),
            nextCursor: paged && body.next_cursor ? body.next_cursor : null,
            paged,
            extendsWorkspaceOptions: listIsWorkspaceOptions,
          });
          if (!listBucket) setParentRows({ scope: sessionScopeKey, rows });
          if (listIsWorkspaceOptions) {
            setWorkspaceFacetConversations(rows);
            setWorkspaceFacetScope(sessionScopeKey);
          }
          setStoreCount(Number.isFinite(body.total_conversations) ? body.total_conversations : null);
        })
        .catch((e) => {
          if (listSeqRef.current !== seq) return;
          if (params.has('skill') || params.has('branch')) setListConfirmation(null);
          setErrList(String(e.message || e));
        })
        .finally(() => {
          if (listSeqRef.current !== seq) return;
          setLoadingList(false);
        });
    },
    [sessionScopeKey, listBucket, listScopeKey, setListPaging],
  );

  // loadMoreList appends the page after the saved cursor. It starts a new list
  // sequence, so a first-page refresh already in flight cannot replace the
  // rows it extends. A failure keeps the rows and the cursor for a retry, and
  // releases the hold if no older page was loaded before.
  const loadMoreList = useCallback(() => {
    const paging = listPagingRef.current;
    if (!paging?.nextCursor || paging.scope !== listScopeKey) return;
    const base = ++listSeqRef.current;
    const seq = ++listMoreSeqRef.current;
    const wasHeld = listHeldRef.current;
    listHeldRef.current = true;
    setLoadingList(false);
    setLoadingMoreList(true);
    setErrMoreList(null);
    const params = new URLSearchParams(paging.params);
    params.set('cursor', paging.nextCursor);
    const current = () => listSeqRef.current === base && listMoreSeqRef.current === seq;
    return fetch(`/api/v1/conversations?${params}`)
      .then((r) => (r.ok ? r.json() : r.text().then((t) => Promise.reject(new Error(t || `HTTP ${r.status}`)))))
      .then((body: ConversationListResponse) => {
        if (!current()) return;
        if (!confirmsAppliedFilters(body, params)) throw new Error('The receiver did not apply the session filter.');
        const rows = body.conversations || [];
        setConversations((prev) => appendNewConversations(prev, rows));
        // A bucket list's scope names its bucket, so only the parent list
        // extends the parent rows.
        setParentRows((prev) =>
          prev?.scope === paging.scope ? { ...prev, rows: appendNewConversations(prev.rows, rows) } : prev,
        );
        if (paging.extendsWorkspaceOptions) {
          setWorkspaceFacetConversations((prev) => appendNewConversations(prev, rows));
        }
        if (Number.isFinite(body.total_conversations)) setStoreCount(body.total_conversations);
        setListPaging({
          ...paging,
          nextCursor: body.paged === true && body.next_cursor ? body.next_cursor : null,
        });
      })
      .catch((e) => {
        if (!current()) return;
        setErrMoreList(String(e.message || e));
        if (!wasHeld) listHeldRef.current = false;
      })
      .finally(() => {
        if (!current()) return;
        setLoadingMoreList(false);
      });
  }, [listScopeKey, setListPaging]);

  // fetchSessionMetrics is what makes the Sessions headline numbers exact:
  // the response's aggregate and matched_conversations are computed over
  // every conversation matching the request, before its row limit. It carries
  // the same scope as fetchList, so the tiles count every conversation the
  // list request selected, including the ones its page could not hold.
  const sessionMetricsSeqRef = useRef(0);
  const fetchSessionMetrics = useCallback(
    (params: URLSearchParams, reset = false) => {
      const seq = ++sessionMetricsSeqRef.current;
      setLoadingSessionMetrics(true);
      setErrSessionMetrics(null);
      if (reset) {
        setSessionAggregate(null);
        setSessionMatched(null);
        setMetricsConfirmation(null);
      }
      return fetch(`/api/v1/metrics/conversations?${params}`)
        .then((r) => (r.ok ? r.json() : r.text().then((t) => Promise.reject(new Error(t || `HTTP ${r.status}`)))))
        .then((body: ConversationMetricsResponse) => {
          if (sessionMetricsSeqRef.current !== seq) return;
          const supported = confirmsAppliedFilters(body, params);
          setMetricsConfirmation({ scope: sessionScopeKey, supported });
          if (!supported) {
            setSessionAggregate(null);
            setSessionMatched(null);
            return;
          }
          setSessionAggregate(body.aggregate || null);
          setSessionMatched(Number.isFinite(body.matched_conversations) ? body.matched_conversations : null);
        })
        .catch((e) => {
          if (sessionMetricsSeqRef.current !== seq) return;
          setSessionAggregate(null);
          setSessionMatched(null);
          setMetricsConfirmation(null);
          setErrSessionMetrics(String(e.message || e));
        })
        .finally(() => {
          if (sessionMetricsSeqRef.current !== seq) return;
          setLoadingSessionMetrics(false);
        });
    },
    [sessionScopeKey],
  );

  // Token points back the usage chart. The server aggregates them per
  // bucket and model over the requested range, so the payload follows
  // the number of bars, not the number of generations. A failure leaves the
  // list and totals in place.
  //
  // This runs from mount, an SSE flush, the 60s backstop and every scope
  // change. Only the latest request may fill the chart or report a failure,
  // and the points render only while their scope is the active one.
  const tokenSeqRef = useRef(0);
  const fetchTokens = useCallback((request: SessionRequest, reset = false) => {
    const seq = ++tokenSeqRef.current;
    // A scope change invalidates the points and the interval they were
    // aggregated on. A refresh in the same scope keeps them until the
    // response replaces them.
    setTokenChart((prev) =>
      reset || prev?.scope !== request.scope
        ? { scope: request.scope, status: 'loading', points: [], intervalMs: 0, requestedAt: null }
        : prev,
    );
    const params = tokenRequestParams(request.params);
    const query = params.toString();
    return fetch(`/api/v1/metrics/tokens${query ? `?${query}` : ''}`)
      .then((r) => (r.ok ? r.json() : Promise.reject(new Error(`HTTP ${r.status}`))))
      .then((body: TokenUsageResponse) => {
        if (tokenSeqRef.current !== seq) return;
        // An older receiver ignores the session filters or the branch and
        // returns the whole workspace, which would read as the filtered usage.
        const unverified =
          (body?.session_facets_applied !== true && SESSION_FACET_PARAMS.some((key) => request.params.has(key))) ||
          !confirmsAppliedFilters(body ?? {}, params);
        // The chart never draws a bar finer than the width the server
        // aggregated on, so read it back instead of assuming the
        // requested one ("All" requests none).
        const seconds = Number(body?.interval_seconds);
        setTokenChart({
          scope: request.scope,
          status: unverified ? 'unsupported' : 'ready',
          points: unverified ? [] : body?.points || [],
          intervalMs: Number.isFinite(seconds) && seconds > 0 ? seconds * 1000 : 0,
          requestedAt: request.now,
        });
      })
      .catch(() => {
        if (tokenSeqRef.current !== seq) return;
        // A failed refresh keeps the points it would have replaced.
        setTokenChart((prev) =>
          prev?.scope === request.scope && prev.status === 'ready'
            ? prev
            : { scope: request.scope, status: 'error', points: [], intervalMs: 0, requestedAt: null },
        );
      });
  }, []);
  const tokenChartVisible = tokenChart?.scope === sessionScopeKey ? tokenChart : null;

  const analyticsSeqRef = useRef(0);
  const analyticsAgentOptionsScopeRef = useRef('');
  const readJSON = useCallback(
    <T,>(response: Response): Promise<T> =>
      response.ok
        ? response.json()
        : response.text().then((text) => Promise.reject(new Error(text || `HTTP ${response.status}`))),
    [],
  );
  const analyticsHeaviestSeqRef = useRef(0);
  const analyticsHeaviestScopeRef = useRef('');
  const fetchAnalyticsHeaviest = useCallback(
    async (reset = false, now = Date.now()) => {
      const seq = ++analyticsHeaviestSeqRef.current;
      setLoadingAnalyticsHeaviest(true);
      setErrAnalyticsHeaviest(null);
      setAnalyticsHeaviestTotalConversations(null);
      setAnalyticsHeaviestRankingExact(false);
      const scope = JSON.stringify([analyticsRange, analyticsWorkspace, analyticsAgent]);
      if (reset && analyticsHeaviestScopeRef.current !== scope) {
        setAnalyticsHeaviestConversations([]);
      }
      analyticsHeaviestScopeRef.current = scope;

      const range = timeRangeOption(analyticsRange);
      const params = new URLSearchParams({
        before: new Date(now).toISOString(),
        order: 'tokens',
      });
      if (range.ms != null) params.set('since', new Date(now - range.ms).toISOString());
      if (analyticsWorkspace != null) params.set('workspace', analyticsWorkspace);
      if (analyticsAgent !== 'all') params.set('agent', analyticsAgent);

      let limit = HEAVIEST_INITIAL_LIMIT;
      try {
        for (let attempt = 0; attempt <= HEAVIEST_MAX_RETRIES; attempt++) {
          params.set('limit', String(limit));
          const body = await fetch(`/api/v1/metrics/conversations?${params}`).then((response) =>
            readJSON<ConversationMetricsResponse>(response),
          );
          if (analyticsHeaviestSeqRef.current !== seq) return;
          const rows = body.conversations || [];
          const reported = Number(body.matched_conversations);
          const matched = Number.isFinite(reported) ? Math.max(rows.length, Math.trunc(reported)) : rows.length;
          const needsMore = heaviestCostPageNeedsMore(rows, matched, analyticsModelPrices);
          if (!needsMore || attempt === HEAVIEST_MAX_RETRIES) {
            setAnalyticsHeaviestConversations(rows);
            setAnalyticsHeaviestTotalConversations(matched);
            setAnalyticsHeaviestRankingExact(heaviestCostRankingIsExact(rows, matched, analyticsModelPrices));
            return;
          }
          const nextLimit =
            attempt + 1 === HEAVIEST_MAX_RETRIES ? matched : Math.min(matched, Math.max(limit + 1, limit * 8));
          if (nextLimit <= limit) {
            setAnalyticsHeaviestConversations(rows);
            setAnalyticsHeaviestTotalConversations(matched);
            setAnalyticsHeaviestRankingExact(false);
            return;
          }
          limit = nextLimit;
        }
      } catch (error) {
        if (analyticsHeaviestSeqRef.current !== seq) return;
        setErrAnalyticsHeaviest(errorMessage(error));
      } finally {
        if (analyticsHeaviestSeqRef.current === seq) setLoadingAnalyticsHeaviest(false);
      }
    },
    [analyticsModelPrices, analyticsRange, analyticsWorkspace, analyticsAgent, readJSON],
  );

  const analyticsMergeSeqRef = useRef(0);
  const fetchAnalyticsMerge = useCallback(
    (rows: BranchMetricsAggregate[] | undefined, seq: number) => {
      if (analyticsMergeSeqRef.current !== seq) return;
      const refs = branchMergeRefs(rows);
      if (refs.length === 0) {
        setLoadingAnalyticsMerge(false);
        return;
      }
      fetch('/api/v1/metrics/branch-merges', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ branches: refs }),
      })
        .then((response) => readJSON<BranchMergeResponse>(response))
        .then((body) => {
          if (analyticsMergeSeqRef.current !== seq) return;
          setAnalyticsAggregate((current) => applyBranchMergeStatuses(current, body.branches || []));
        })
        .catch((error) => {
          if (analyticsMergeSeqRef.current !== seq) return;
          setErrAnalyticsMerge(errorMessage(error));
        })
        .finally(() => {
          if (analyticsMergeSeqRef.current !== seq) return;
          setLoadingAnalyticsMerge(false);
        });
    },
    [readJSON],
  );

  const fetchAnalytics = useCallback(
    (reset = false, now = Date.now()) => {
      const seq = ++analyticsSeqRef.current;
      const mergeSeq = ++analyticsMergeSeqRef.current;
      setLoadingAnalytics(true);
      setLoadingAnalyticsTokens(true);
      setLoadingAnalyticsMerge(true);
      setErrAnalytics(null);
      setErrAnalyticsPrevious(null);
      setErrAnalyticsFacets(null);
      setErrAnalyticsAgents(null);
      setErrAnalyticsTokens(null);
      setErrAnalyticsMerge(null);
      const agentOptionsScope = JSON.stringify([analyticsRange, analyticsWorkspace]);
      if (analyticsAgentOptionsScopeRef.current !== agentOptionsScope) setAnalyticsAgentOptions(null);
      analyticsAgentOptionsScopeRef.current = agentOptionsScope;
      if (reset) {
        setAnalyticsConversations([]);
        setAnalyticsPreviousConversations([]);
        setAnalyticsAggregate(null);
        setAnalyticsResultScope(null);
        setAnalyticsPreviousAggregate(null);
        setAnalyticsFacetConversations([]);
        setAnalyticsFacetAggregate(null);
        setAnalyticsTotalConversations(null);
        setAnalyticsPreviousTotalConversations(null);
        setAnalyticsFacetTotalConversations(null);
        setAnalyticsTokenPoints([]);
        setAnalyticsTokenIntervalMs(0);
      }

      const range = timeRangeOption(analyticsRange);
      const before = new Date(now).toISOString();
      const currentParams = new URLSearchParams({
        limit: String(ANALYTICS_LIST_SIZE),
        before,
      });
      const previousParams = new URLSearchParams({ limit: String(ANALYTICS_LIST_SIZE) });
      const tokenParams = new URLSearchParams({ before });
      if (range.ms != null) {
        const currentStart = now - range.ms;
        currentParams.set('since', new Date(currentStart).toISOString());
        previousParams.set('since', new Date(currentStart - range.ms).toISOString());
        previousParams.set('before', new Date(currentStart).toISOString());
        tokenParams.set('since', new Date(currentStart).toISOString());
        tokenParams.set('interval', String(Math.round(chartBucketMs(range.ms) / 1000)));
      }
      if (analyticsWorkspace != null) {
        currentParams.set('workspace', analyticsWorkspace);
        previousParams.set('workspace', analyticsWorkspace);
        tokenParams.set('workspace', analyticsWorkspace);
      }
      if (analyticsAgent !== 'all') {
        currentParams.set('agent', analyticsAgent);
        previousParams.set('agent', analyticsAgent);
        tokenParams.set('agent', analyticsAgent);
      }
      // The workspace facet lists every workspace under the current agent, so
      // it carries the agent filter and drops only the workspace one, as the
      // Sessions page does. Copying the params before the agent was set left
      // the dropdown counting all agents while the KPIs beside it did not.
      const facetParams = new URLSearchParams(currentParams);
      facetParams.delete('workspace');
      const facetActive = analyticsWorkspace != null || analyticsAgent !== 'all';
      const agentParams = new URLSearchParams(currentParams);
      agentParams.delete('agent');

      const currentRequest = fetch(`/api/v1/metrics/conversations?${currentParams}`).then((response) =>
        readJSON<ConversationMetricsResponse>(response),
      );
      const agentRequest =
        analyticsAgent === 'all'
          ? currentRequest
          : fetch(`/api/v1/metrics/conversations?${agentParams}`).then((response) =>
              readJSON<ConversationMetricsResponse>(response),
            );
      const previousRequest =
        range.ms == null
          ? Promise.resolve<ConversationMetricsResponse | null>(null)
          : fetch(`/api/v1/metrics/conversations?${previousParams}`).then((response) =>
              readJSON<ConversationMetricsResponse>(response),
            );
      const facetRequest = !facetActive
        ? Promise.resolve<ConversationMetricsResponse | null>(null)
        : fetch(`/api/v1/metrics/conversations?${facetParams}`).then((response) =>
            readJSON<ConversationMetricsResponse>(response),
          );
      const tokenRequest = fetch(`/api/v1/metrics/tokens?${tokenParams}`).then((response) =>
        readJSON<TokenUsageResponse>(response),
      );

      const settle = <T,>(request: Promise<T>, apply: (value: T) => void, reject: (reason: unknown) => void) =>
        request.then(
          (value) => {
            if (analyticsSeqRef.current === seq) apply(value);
          },
          (reason) => {
            if (analyticsSeqRef.current === seq) reject(reason);
          },
        );
      const requests = [
        settle(
          currentRequest,
          (value) => {
            setAnalyticsConversations(value.conversations || []);
            setAnalyticsAggregate(value.aggregate || null);
            setAnalyticsResultScope({
              agent: analyticsAgent === 'all' ? null : analyticsAgent,
              workspace: currentParams.has('workspace') ? (currentParams.get('workspace') ?? '') : null,
              since: currentParams.get('since') ?? undefined,
              before,
            });
            setAnalyticsTotalConversations(
              Number.isFinite(value.matched_conversations) ? value.matched_conversations : null,
            );
            fetchAnalyticsMerge(value.aggregate?.branch_rows, mergeSeq);
            if (!facetActive) {
              setAnalyticsFacetConversations(value.conversations || []);
              setAnalyticsFacetAggregate(value.aggregate || null);
              setAnalyticsFacetTotalConversations(
                Number.isFinite(value.matched_conversations) ? value.matched_conversations : null,
              );
            }
          },
          (reason) => {
            setErrAnalytics(errorMessage(reason));
            if (analyticsMergeSeqRef.current === mergeSeq) setLoadingAnalyticsMerge(false);
          },
        ),
        settle(
          agentRequest,
          (value) => {
            setAnalyticsAgentOptions(
              value.aggregate?.agent_hosts ??
                [...new Set((value.conversations || []).flatMap((row) => agentHosts(row.agents)))].sort(),
            );
          },
          (reason) => {
            if (analyticsAgent !== 'all') setErrAnalyticsAgents(errorMessage(reason));
          },
        ),
        settle(
          previousRequest,
          (value) => {
            setAnalyticsPreviousConversations(value?.conversations || []);
            setAnalyticsPreviousAggregate(value?.aggregate || null);
            setAnalyticsPreviousTotalConversations(
              value && Number.isFinite(value.matched_conversations) ? value.matched_conversations : null,
            );
          },
          (reason) => setErrAnalyticsPrevious(errorMessage(reason)),
        ),
        settle(
          facetRequest,
          (value) => {
            if (!value) return;
            setAnalyticsFacetConversations(value.conversations || []);
            setAnalyticsFacetAggregate(value.aggregate || null);
            setAnalyticsFacetTotalConversations(
              Number.isFinite(value.matched_conversations) ? value.matched_conversations : null,
            );
          },
          (reason) => setErrAnalyticsFacets(errorMessage(reason)),
        ),
        settle(
          tokenRequest,
          (value) => {
            setAnalyticsTokenPoints(value.points || []);
            const seconds = Number(value.interval_seconds);
            setAnalyticsTokenIntervalMs(Number.isFinite(seconds) && seconds > 0 ? seconds * 1000 : 0);
            setLoadingAnalyticsTokens(false);
          },
          (reason) => {
            setErrAnalyticsTokens(errorMessage(reason));
            setLoadingAnalyticsTokens(false);
          },
        ),
      ];
      return Promise.all(requests).finally(() => {
        if (analyticsSeqRef.current !== seq) return;
        setLoadingAnalytics(false);
      });
    },
    [analyticsRange, analyticsWorkspace, analyticsAgent, fetchAnalyticsMerge, readJSON],
  );

  const skillsToolsSeqRef = useRef(0);
  const fetchSkillsTools = useCallback(
    (reset = false) => {
      const seq = ++skillsToolsSeqRef.current;
      setLoadingSkillsTools(true);
      setErrSkillsTools(null);
      if (reset) {
        setSkillsTools(null);
        setSkillsToolsWindow(null);
      }
      const now = Date.now();
      const range = timeRangeOption(analyticsRange);
      const before = new Date(now).toISOString();
      const since = range.ms == null ? undefined : new Date(now - range.ms).toISOString();
      const params = new URLSearchParams({ before });
      if (since) {
        params.set('since', since);
        params.set('interval', String(Math.round(chartBucketMs(range.ms || 0) / 1000)));
      }
      if (analyticsWorkspace != null) params.set('workspace', analyticsWorkspace);
      return fetch(`/api/v1/metrics/skills-tools?${params}`)
        .then((response) => readJSON<SkillsToolsMetricsResponse>(response))
        .then((body) => {
          if (skillsToolsSeqRef.current !== seq) return;
          setSkillsTools(body);
          setSkillsToolsWindow({ since, before });
        })
        .catch((error) => {
          if (skillsToolsSeqRef.current !== seq) return;
          const status = errorMessage(error);
          setErrSkillsTools(status.includes('404') ? 'A newer daemon is required.' : status);
        })
        .finally(() => {
          if (skillsToolsSeqRef.current !== seq) return;
          setLoadingSkillsTools(false);
        });
    },
    [analyticsRange, analyticsWorkspace, readJSON],
  );

  const analyticsHeatmapSeqRef = useRef(0);
  const fetchAnalyticsHeatmap = useCallback(
    (reset = false) => {
      const seq = ++analyticsHeatmapSeqRef.current;
      setLoadingAnalyticsHeatmap(true);
      setErrAnalyticsHeatmap(null);
      if (reset) setAnalyticsHeatmapPoints([]);
      const now = Date.now();
      const params = new URLSearchParams({
        since: new Date(now - 7 * 24 * 60 * 60 * 1000).toISOString(),
        before: new Date(now).toISOString(),
        interval: '900',
      });
      if (analyticsWorkspace != null) params.set('workspace', analyticsWorkspace);
      if (analyticsAgent !== 'all') params.set('agent', analyticsAgent);
      return fetch(`/api/v1/metrics/tokens?${params}`)
        .then((response) => readJSON<TokenUsageResponse>(response))
        .then((body) => {
          if (analyticsHeatmapSeqRef.current !== seq) return;
          setAnalyticsHeatmapPoints(body.points || []);
        })
        .catch((error) => {
          if (analyticsHeatmapSeqRef.current !== seq) return;
          setErrAnalyticsHeatmap(String(error.message || error));
        })
        .finally(() => {
          if (analyticsHeatmapSeqRef.current !== seq) return;
          setLoadingAnalyticsHeatmap(false);
        });
    },
    [analyticsWorkspace, analyticsAgent, readJSON],
  );

  const analyticsRefreshInFlightRef = useRef(false);
  const analyticsRefreshDirtyRef = useRef(false);
  const refreshAnalyticsRef = useRef<() => void>(() => {});
  const refreshAnalytics = useCallback(() => {
    if (analyticsRefreshInFlightRef.current) {
      analyticsRefreshDirtyRef.current = true;
      return;
    }
    analyticsRefreshInFlightRef.current = true;
    const now = Date.now();
    const request =
      analyticsTab !== 'overview'
        ? fetchSkillsTools()
        : Promise.all([fetchAnalytics(false, now), fetchAnalyticsHeaviest(false, now), fetchAnalyticsHeatmap()]);
    Promise.resolve(request).finally(() => {
      analyticsRefreshInFlightRef.current = false;
      if (!analyticsRefreshDirtyRef.current) return;
      analyticsRefreshDirtyRef.current = false;
      refreshAnalyticsRef.current();
    });
  }, [analyticsTab, fetchAnalytics, fetchAnalyticsHeaviest, fetchAnalyticsHeatmap, fetchSkillsTools]);

  // refreshAll keeps one refresh cycle in flight. An event arriving while
  // a cycle runs marks at most one follow-up refresh as due instead of
  // starting a second cycle. Without that, a slow response lets one
  // request per debounce window pile up until the browser's
  // six-connection limit stops them, and each one is a full-store read.
  const refreshInFlightRef = useRef(false);
  const refreshDirtyRef = useRef(false);
  const refreshDirtyLiveRef = useRef(false);
  // The follow-up runs through refreshAllRef rather than through the
  // captured refreshAll: a range change during the cycle replaces the
  // callback, and the follow-up has to request the range the header now
  // names. The effect below fills the ref on the first render, before any
  // response can land.
  //
  // A held list (see listHeldRef) is left out of automatic cycles. The chart
  // and totals still refresh. Only a live event marks the held list as out of
  // date; the 60s backstop has seen no change.
  const refreshAllRef = useRef<((opts?: { live?: boolean }) => void) | null>(null);
  const refreshAll = useCallback(
    (opts?: { live?: boolean }) => {
      if (opts?.live && listHeldRef.current) setListUpdatesPending(true);
      if (refreshInFlightRef.current) {
        refreshDirtyRef.current = true;
        if (opts?.live) refreshDirtyLiveRef.current = true;
        return;
      }
      refreshInFlightRef.current = true;
      const request = sessionRequest(sessionScope);
      let list: Promise<void> | undefined;
      if (!listHeldRef.current) list = fetchList(request.params);
      Promise.all([list, fetchTokens(request), fetchSessionMetrics(request.params)]).finally(() => {
        refreshInFlightRef.current = false;
        if (!refreshDirtyRef.current) return;
        refreshDirtyRef.current = false;
        const live = refreshDirtyLiveRef.current;
        refreshDirtyLiveRef.current = false;
        refreshAllRef.current?.({ live });
      });
    },
    [sessionScope, fetchList, fetchTokens, fetchSessionMetrics],
  );
  // refreshSessions is the reader's own refresh: it releases a held list, so
  // the cycle, or the follow-up of one already in flight, restarts at the
  // newest page.
  const refreshSessions = useCallback(() => {
    listHeldRef.current = false;
    setListUpdatesPending(false);
    refreshAll();
  }, [refreshAll]);

  // One load sends the list, token and totals requests with one query built
  // from one clock reading, so all three count the same [since, before)
  // window. A scope change resets the rows and the chart. Entering Sessions
  // reloads all three without the reset, because the totals are armed only
  // while the Sessions view is active: Analytics uses separate totals. An SSE
  // flush can still update Sessions metrics while a conversation is open; the
  // 60-second list backstop cannot. Entering Sessions keeps a held list, as an
  // automatic refresh does.
  //
  // A bucket narrows only the list, so a bucket change in the same view
  // reloads the list alone and the chart and totals keep the parent range.
  const conversationsActive = view === 'conversations';
  const loadedSessionScopeRef = useRef<string | null>(null);
  const loadedListScopeRef = useRef<string | null>(null);
  const loadedConversationsActiveRef = useRef<boolean | null>(null);
  useEffect(() => {
    const scopeChanged = loadedSessionScopeRef.current !== sessionScopeKey;
    const listScopeChanged = loadedListScopeRef.current !== listScopeKey;
    const activeChanged = loadedConversationsActiveRef.current !== conversationsActive;
    loadedSessionScopeRef.current = sessionScopeKey;
    loadedListScopeRef.current = listScopeKey;
    loadedConversationsActiveRef.current = conversationsActive;
    if (listScopeChanged && !scopeChanged && !activeChanged) {
      fetchList(sessionRequest(sessionScope).params, true);
      return;
    }
    if (!scopeChanged && !conversationsActive) return;
    // The chart's model selector inspects one scope; a new scope starts
    // from all models.
    if (scopeChanged) setTokenModel('all');
    const request = sessionRequest(sessionScope);
    if (scopeChanged || listScopeChanged || !listHeldRef.current) {
      fetchList(request.params, scopeChanged || listScopeChanged);
    }
    fetchTokens(request, scopeChanged);
    if (conversationsActive) fetchSessionMetrics(request.params, true);
  }, [sessionScope, sessionScopeKey, listScopeKey, conversationsActive, fetchList, fetchTokens, fetchSessionMetrics]);

  // fetchDetailCore is the shared fetch body for both an explicit
  // open (quiet=false: shows a spinner and clears stale content) and
  // a live-update refresh (quiet=true: updates in place, keeps the
  // current view and scroll on success, swallows transient errors).
  //
  // Responses can arrive out of order. A body applies only if it is newer
  // than the last applied one and not older than the latest open, so after
  // A -> B -> A an answer for the first A cannot replace the second, while
  // overlapping refreshes still apply as they arrive. The success path
  // clears any prior error so a recovered live refresh doesn't stay hidden
  // behind a stale error banner.
  //
  // A failure shows only while no body has arrived since the latest open,
  // whichever request failed. Once content is on screen, failures are
  // swallowed; the next event retries and the current view stays as-is
  // instead of flashing an error banner over good content. The 60s
  // backstop only refreshes the list, so a missed detail event only
  // recovers on another targeted event or when the user reopens the
  // conversation.
  const fetchDetailCore = useCallback((id: string, quiet: boolean) => {
    const seq = ++detailSeqRef.current;
    if (!quiet) {
      detailOpenSeqRef.current = seq;
      setLoadingDetail(true);
      setErrDetail(null);
      setDetail(null);
    }
    const current = () => seq >= detailOpenSeqRef.current && selectedIDRef.current === id;
    return fetch(`/api/v1/conversations/${encodeURIComponent(id)}`)
      .then((r) => {
        if (r.status === 404) throw new Error('Session not found in the local store.');
        if (!r.ok) return r.text().then((t) => Promise.reject(new Error(t || `HTTP ${r.status}`)));
        return r.json();
      })
      .then((body: ConversationDetail) => {
        if (!current() || seq <= detailAppliedSeqRef.current) return;
        detailAppliedSeqRef.current = seq;
        setDetail(body);
        setErrDetail(null);
        setLoadingDetail(false);
      })
      .catch((e) => {
        if (!current() || detailAppliedSeqRef.current >= detailOpenSeqRef.current) return;
        setErrDetail(String(e.message || e));
        setLoadingDetail(false);
      });
  }, []);
  const fetchDetail = useCallback((id: string) => fetchDetailCore(id, false), [fetchDetailCore]);
  const quietRefreshDetail = useCallback((id: string) => fetchDetailCore(id, true), [fetchDetailCore]);

  useEffect(() => {
    if (view !== 'analytics' || analyticsTab !== 'overview') return;
    const now = Date.now();
    fetchAnalytics(true, now);
    fetchAnalyticsHeaviest(true, now);
  }, [view, analyticsTab, fetchAnalytics, fetchAnalyticsHeaviest]);

  useEffect(() => {
    if (view === 'analytics' && analyticsTab === 'overview') fetchAnalyticsHeatmap(true);
  }, [view, analyticsTab, fetchAnalyticsHeatmap]);

  const executionAnalyticsActive = view === 'analytics' && analyticsTab !== 'overview';
  useEffect(() => {
    if (executionAnalyticsActive) fetchSkillsTools(true);
  }, [executionAnalyticsActive, fetchSkillsTools]);

  useEffect(() => {
    const onPopState = () => {
      const nextSelectedID = conversationIDFromPath();
      const nextSection = settingsSectionFromLocation();
      const nextAnalytics = analyticsRouteActive();
      const nextMemory = memoryRouteActive();
      setShowMemory(nextMemory);
      if (!nextSelectedID && !nextSection && !nextAnalytics && !nextMemory && view !== 'conversations') {
        resetSessionFacets();
      }
      if (nextSelectedID && nextSelectedID === selectedIDRef.current && window.history.state?.memoryCall) {
        fetchDetail(nextSelectedID);
      }
      setSelectedID(nextSelectedID);
      setSettingsSection(nextSection);
      setShowAnalytics(nextAnalytics);
      setSettingsTab(settingsTabFromLocation());
      setAnalyticsTab(analyticsTabFromLocation());
      const filters = sessionDrilldownFromLocation();
      if (filters) resetForDrilldown(filters);
      setSessionDrilldown(filters);
      setWorkspace(workspaceFromLocation());
    };
    window.addEventListener('popstate', onPopState);
    return () => window.removeEventListener('popstate', onPopState);
  }, [resetSessionFacets, resetForDrilldown, view, fetchDetail]);

  useEffect(() => {
    if (!selectedID) {
      setDetail(null);
      setErrDetail(null);
      setLoadingDetail(false);
      return;
    }
    fetchDetail(selectedID);
    return () => {
      detailOpenSeqRef.current = ++detailSeqRef.current;
    };
  }, [selectedID, fetchDetail]);

  // Live updates from the daemon. One persistent SSE connection per
  // viewer; the server pushes {conversation_id, generation_id}
  // whenever a new generation is recorded so the list (and an open matching
  // conversation) refresh within ~1s without polling. Refs hold the
  // latest callbacks so the effect mounts once and doesn't drop the
  // connection on every render.
  const quietRefreshDetailRef = useRef(quietRefreshDetail);
  const selectedIDRef = useRef(selectedID);
  const viewRef = useRef(view);
  // importActiveUntilRef holds the instant the import cadence lapses. The
  // SSE handler is mounted once and cannot read the state the banner
  // renders from, so it tracks the run itself. It is a deadline rather
  // than a flag, see IMPORT_ACTIVE_TTL_MS.
  const importActiveUntilRef = useRef(0);
  useEffect(() => {
    refreshAllRef.current = refreshAll;
  }, [refreshAll]);
  useEffect(() => {
    quietRefreshDetailRef.current = quietRefreshDetail;
  }, [quietRefreshDetail]);
  useEffect(() => {
    refreshAnalyticsRef.current = refreshAnalytics;
  }, [refreshAnalytics]);
  useEffect(() => {
    selectedIDRef.current = selectedID;
  }, [selectedID]);
  useEffect(() => {
    viewRef.current = view;
  }, [view]);

  useEffect(() => {
    // Browsers without EventSource (vanishingly rare on modern
    // desktop browsers, but possible in some embedded webviews)
    // fall back to the 60s backstop refresh below instead of
    // throwing on the constructor.
    if (typeof EventSource === 'undefined') return;
    // Debounce so a burst export (one frame per generation) does
    // not trigger one refresh per frame. We only need one list
    // refresh per burst, plus one detail refresh if any event in
    // the burst targets the open conversation. The two are armed
    // separately because an import slows the list down and the open
    // conversation keeps the normal cadence.
    let listTimer: ReturnType<typeof setTimeout> | null = null;
    let detailTimer: ReturnType<typeof setTimeout> | null = null;
    // onConversations reports whether a data-backed screen is rendered.
    // Elsewhere the SSE connection itself is cheap to leave running.
    const onConversations = () => {
      const v = viewRef.current;
      return v === 'conversations' || v === 'conversation' || v === 'analytics';
    };
    const importActive = () => importActiveUntilRef.current > Date.now();
    const flushList = () => {
      listTimer = null;
      // Returning to Sessions keeps a held list, so an event on any screen
      // marks it out of date.
      if (listHeldRef.current) setListUpdatesPending(true);
      if (!onConversations()) return;
      if (viewRef.current === 'analytics') refreshAnalyticsRef.current();
      else refreshAllRef.current?.({ live: true });
    };
    const flushDetail = () => {
      detailTimer = null;
      const openID = selectedIDRef.current;
      if (!openID || !onConversations()) return;
      quietRefreshDetailRef.current(openID);
    };
    const es = new EventSource('/api/v1/events');
    es.onmessage = (e) => {
      let ev: StreamEvent = {};
      try {
        ev = JSON.parse(e.data || '{}') as StreamEvent;
      } catch (_) {
        /* ignore */
      }
      if (ev?.import) {
        // Import events carry state rather than naming a conversation, so
        // they are applied directly and skip the refetch debounce.
        const active = importRunIsActive(ev.import);
        importActiveUntilRef.current = active ? Date.now() + IMPORT_ACTIVE_TTL_MS : 0;
        setImportEvent(ev.import);
        // A finished run may be followed by no further change event, and
        // the list is then as stale as the import left it. Arm one refresh
        // on any frame reporting a terminal status; the timer guard folds
        // the several a run's last updates produce into one.
        if (!active && listTimer === null) {
          listTimer = setTimeout(flushList, REFRESH_DEBOUNCE_MS);
        }
        return;
      }
      const openID = selectedIDRef.current;
      if (openID && ev && ev.conversation_id === openID && detailTimer === null) {
        detailTimer = setTimeout(flushDetail, REFRESH_DEBOUNCE_MS);
      }
      if (listTimer === null) {
        listTimer = setTimeout(flushList, importActive() ? IMPORT_REFRESH_DEBOUNCE_MS : REFRESH_DEBOUNCE_MS);
      }
    };
    // EventSource auto-reconnects on transport errors, so a daemon
    // restart or proxy blip heals without an explicit handler.
    // Cleanup closes the stream.
    return () => {
      if (listTimer !== null) clearTimeout(listTimer);
      if (detailTimer !== null) clearTimeout(detailTimer);
      es.close();
    };
  }, []);

  // Safety-net backstop: in case SSE stalls (a reverse proxy that
  // buffers, a dropped event whose burst leaves the list out of
  // date, an environment where EventSource is unavailable), refetch
  // the list at a low rate. Detail view is intentionally not on the
  // backstop — opening a step shouldn't move under the user except
  // when a live event names it. As a consequence, a dropped detail
  // event for the currently-open conversation only recovers when
  // another targeted event arrives or the user reopens it.
  useEffect(() => {
    if (view !== 'conversations' && view !== 'analytics') return;
    const id = setInterval(() => {
      if (view === 'analytics') refreshAnalyticsRef.current();
      else refreshAllRef.current?.();
    }, 60_000);
    return () => clearInterval(id);
  }, [view]);

  const openConv = (c: OpenTarget & { tool_call_id?: string }) => {
    setShowMemory(false);
    const returnState: DetailReturnState = {
      view: view === 'settings' ? 'conversations' : view,
      workspace: view === 'conversations' ? workspace : null,
      returnPath: `${window.location.pathname}${window.location.search}${window.location.hash}`,
      ...(c.tool_call_id ? { memoryCall: c.tool_call_id, memoryGeneration: c.generation_id } : {}),
    };
    window.history.pushState(returnState, '', conversationPath(c.id, c.generation_id, c.ordinal, c.record_version));
    setSettingsSection(null);
    setShowAnalytics(false);
    setSelectedID(c.id);
    if (selectedID === c.id) fetchDetail(c.id);
  };
  const openMemorySource = (source: MemorySource) =>
    openConv({ id: source.conversation_id, generation_id: source.generation_id, tool_call_id: source.tool_call_id });
  const goConversations = () => {
    setShowMemory(false);
    window.history.pushState({}, '', conversationsPath());
    resetSessionFacets();
    setSettingsSection(null);
    setShowAnalytics(false);
    setSelectedID(null);
    setWorkspace(null);
    setSessionDrilldown(null);
  };
  const detailOrigin = detailReturnState?.view ?? 'conversations';
  const returnWorkspace = detailReturnState?.workspace ?? null;
  const detailBackHref =
    detailReturnState?.returnPath ||
    {
      analytics: analyticsPath('overview'),
      security: '/security',
      replay: replayPath(),
      memory: '/memory',
      conversation: conversationsPath(returnWorkspace),
      conversations: conversationsPath(returnWorkspace),
    }[detailOrigin];
  const backFromDetail = () => {
    if (detailOrigin === 'memory' || detailOrigin === 'conversation') {
      window.history.back();
      return;
    }
    window.history.pushState({}, '', detailBackHref);
    setSelectedID(null);
    if (detailOrigin === 'security' || detailOrigin === 'replay') {
      setShowAnalytics(false);
      setSettingsSection(detailOrigin);
      return;
    }
    if (detailOrigin === 'analytics') {
      setAnalyticsTab(analyticsTabFromLocation());
      setShowAnalytics(true);
      return;
    }
    resetSessionFacets();
    setShowAnalytics(false);
    const filters = sessionDrilldownFromLocation();
    setWorkspace(filters ? filters.workspace : returnWorkspace);
    setSessionDrilldown(filters);
    if (filters) resetForDrilldown(filters);
  };
  const goAnalytics = () => {
    setShowMemory(false);
    window.history.pushState({}, '', analyticsPath('overview'));
    setSettingsSection(null);
    setShowAnalytics(true);
    setAnalyticsTab('overview');
    setSelectedID(null);
  };
  const selectAnalyticsTab = (tab: AnalyticsTab) => {
    window.history.pushState({}, '', analyticsPath(tab));
    setAnalyticsTab(tab);
  };
  const openSessionDrilldown = (filters: SessionDrilldown) => {
    window.history.pushState({}, '', sessionDrilldownPath(filters));
    resetForDrilldown(filters);
    setTimeRange(analyticsRange);
    setSettingsSection(null);
    setShowAnalytics(false);
    setSelectedID(null);
    setWorkspace(filters.workspace);
    setSessionDrilldown(filters);
  };
  const openAnalyticsBucket = (span: TimeSpan) => {
    window.history.pushState({}, '', conversationsPath(analyticsWorkspace));
    resetSessionFacets();
    setAgentFilter(analyticsAgent);
    setTimeRange(analyticsRange);
    setWorkspace(analyticsWorkspace);
    setBucketSel(span);
    setSettingsSection(null);
    setShowAnalytics(false);
    setSelectedID(null);
    setSessionDrilldown(null);
  };
  const openAnalyticsWorkspace = (path: string) => {
    window.history.pushState({}, '', conversationsPath(path));
    resetSessionFacets();
    setAgentFilter(analyticsAgent);
    setTimeRange(analyticsRange);
    setWorkspace(path);
    setBucketSel(null);
    setSettingsSection(null);
    setShowAnalytics(false);
    setSelectedID(null);
    setSessionDrilldown(null);
  };
  // A branch belongs to its workspace, so another workspace leaves the branch
  // drill-down. Tool and skill drill-downs keep their filter in the new one.
  const selectConversationWorkspace = (path: string | null) => {
    const filters =
      sessionDrilldown && sessionDrilldown.kind !== 'branch' ? { ...sessionDrilldown, workspace: path } : null;
    window.history.pushState({}, '', filters ? sessionDrilldownPath(filters) : conversationsPath(path));
    setWorkspace(path);
    setSessionDrilldown(filters);
    if (filters) resetForDrilldown(filters);
  };
  const goMemory = (search = '', focusID = '') => {
    if (view === 'memory' && !search && !focusID) return;
    window.history.pushState({ search, focusID }, '', '/memory');
    setSettingsSection(null);
    setShowAnalytics(false);
    setSelectedID(null);
    setShowMemory(true);
  };
  const goSecurity = () => {
    setShowMemory(false);
    // A bare /security would drop the filters the page mirrors into the query.
    if (view === 'security' && securityRouteActive()) return;
    window.history.pushState({}, '', '/security');
    setSelectedID(null);
    setShowAnalytics(false);
    setSettingsSection('security');
  };
  const goReplay = (pack?: string) => {
    window.history.pushState({}, '', replayPath(pack));
    setSettingsSection('replay');
  };
  // goSettings is also the nav tab's onClick, which passes an event, so
  // anything that is not a tab id opens the Cloud tab.
  const goSettings = (tab?: string | ReactMouseEvent<HTMLAnchorElement>) => {
    setShowMemory(false);
    const next = typeof tab === 'string' && SETTINGS_TAB_IDS.has(tab) ? tab : 'cloud';
    window.history.pushState({}, '', settingsPath(next));
    setSelectedID(null);
    setShowAnalytics(false);
    setSettingsSection('settings');
    setSettingsTab(next);
  };
  const selectSettingsTab = (tab: string) => {
    if (!SETTINGS_TAB_IDS.has(tab)) return;
    window.history.pushState({}, '', settingsPath(tab));
    setSettingsTab(tab);
  };
  const focusConversationSearch = useCallback(() => {
    const focus = () => {
      const el = conversationSearchRef.current;
      if (!el) return;
      el.focus();
      if (typeof el.select === 'function') el.select();
    };
    if (viewRef.current !== 'conversations') {
      setShowMemory(false);
      window.history.pushState({}, '', conversationsPath());
      resetSessionFacets();
      setSelectedID(null);
      setSettingsSection(null);
      setShowAnalytics(false);
      setWorkspace(null);
      setSessionDrilldown(null);
      setTimeout(focus, 0);
      return;
    }
    focus();
  }, [resetSessionFacets]);
  const themeShortcutRef = useRef<ThemeShortcutState>({ prefix: '', at: 0 });
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      // A modal dialog owns the keyboard, even when focus has fallen back to
      // the page: Cmd+K would navigate away from the session under review.
      if (document.querySelector('dialog[open]')) {
        themeShortcutRef.current.prefix = '';
        return;
      }
      if (themeShortcutToggles(e, themeShortcutRef.current)) {
        if (mountedSection && settingsThemePreview !== null) return;
        e.preventDefault();
        toggleTheme();
        return;
      }
      if ((e.metaKey || e.ctrlKey) && !e.shiftKey && !e.altKey && String(e.key).toLowerCase() === 'k') {
        e.preventDefault();
        focusConversationSearch();
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [focusConversationSearch, mountedSection, settingsThemePreview, toggleTheme]);

  const tabs = [
    {
      key: 'conversations',
      label: 'Sessions',
      href: '/',
      onClick: goConversations,
    },
    {
      key: 'analytics',
      label: 'Analytics',
      href: analyticsPath('overview'),
      onClick: goAnalytics,
    },
    {
      key: 'security',
      label: 'Security',
      href: '/security',
      onClick: goSecurity,
    },
    ...(memory.enabled
      ? [
          {
            key: 'memory',
            label: <MemoryTabLabel pending={memory.error ? 0 : (memory.data?.pending ?? 0)} />,
            href: '/memory',
            onClick: () => goMemory(),
          },
        ]
      : []),
    {
      key: 'settings',
      label: 'Settings',
      href: '/settings',
      onClick: goSettings,
    },
  ];
  const activeTab = view === 'replay' ? 'security' : view === 'conversation' ? 'conversations' : view;

  return (
    <div
      style={{
        minHeight: '100vh',
        display: 'flex',
        flexDirection: 'column',
      }}
    >
      {/* A failed poll drops the chip to Unknown rather than leaving it
              asserting a posture the daemon can no longer confirm. */}
      <TopBar tabs={tabs} activeTab={activeTab} config={configErr ? null : config} onOpenSettings={goSettings} />
      <div
        style={{
          flex: 1,
          display: 'flex',
          flexDirection: 'column',
          minHeight: 0,
        }}
      >
        {view === 'memory' &&
          (memory.enabled ? (
            <MemoryScreen
              autoApprove={config?.settings.memoryAutoApprove === true}
              data={memory.data}
              error={memory.error}
              refresh={memory.refresh}
              search={window.history.state?.search || ''}
              focusID={window.history.state?.focusID || ''}
              onOpenSource={openMemorySource}
              onLabs={() => goSettings('labs')}
            />
          ) : configErr ? (
            <div role="alert">
              Could not load Memory settings.{' '}
              <button type="button" onClick={loadConfig}>
                Retry
              </button>
            </div>
          ) : (
            <div role="status">Loading Memory…</div>
          ))}
        <SettingsSecurityView
          activeSection={mountedSection}
          visitingReplayCall={visitingReplayCall}
          onOpenSecurity={goSecurity}
          onOpenReplay={goReplay}
          onOpenConversation={openConv}
          history={history}
          config={config}
          configError={configErr}
          memoryCounts={memory.error ? null : memory.data}
          activeSettingsTab={settingsTab}
          onSelectTab={selectSettingsTab}
          onConfig={applyConfig}
          onConfigWriteStart={beginConfigWrite}
          onThemePreview={setSettingsThemePreview}
        />
        {view === 'analytics' && (
          <AnalyticsPage
            stats={
              analyticsTab === 'overview'
                ? analyticsOverviewHeroStats({
                    conversations: analyticsConversations,
                    aggregate: analyticsAggregate,
                    totalConversations: analyticsTotalConversations,
                  })
                : skillsToolsHeroStats(
                    activeExecutionAnalytics(executionData, executionMode, mcpToolsOnly),
                    executionMode,
                  )
            }
            tabs={{ active: analyticsTab, onSelect: selectAnalyticsTab }}
            style={analyticsTab !== 'overview' ? { paddingBottom: 40 } : undefined}
          >
            {analyticsTab === 'overview' ? (
              <AnalyticsOverviewContent
                conversations={analyticsConversations}
                previousConversations={analyticsPreviousConversations}
                heaviestConversations={analyticsHeaviestConversations}
                heaviestTotalConversations={analyticsHeaviestTotalConversations}
                heaviestRankingExact={analyticsHeaviestRankingExact}
                heaviestLoading={loadingAnalyticsHeaviest}
                heaviestError={errAnalyticsHeaviest}
                aggregate={analyticsAggregate}
                previousAggregate={analyticsPreviousAggregate}
                facetConversations={analyticsFacetConversations}
                facetAggregate={analyticsFacetAggregate}
                totalConversations={analyticsTotalConversations}
                previousTotalConversations={analyticsPreviousTotalConversations}
                facetTotalConversations={analyticsFacetTotalConversations}
                tokenPoints={analyticsTokenPoints}
                tokenIntervalMs={analyticsTokenIntervalMs}
                heatmapPoints={analyticsHeatmapPoints}
                loading={loadingAnalytics}
                tokenLoading={loadingAnalyticsTokens}
                heatmapLoading={loadingAnalyticsHeatmap}
                error={errAnalytics}
                previousError={errAnalyticsPrevious}
                facetError={errAnalyticsFacets}
                agentOptionsError={errAnalyticsAgents}
                tokenError={errAnalyticsTokens}
                heatmapError={errAnalyticsHeatmap}
                mergeLoading={loadingAnalyticsMerge}
                mergeError={errAnalyticsMerge}
                unit={analyticsUnit}
                prices={analyticsModelPrices}
                onUnitChange={setAnalyticsUnit}
                timeRange={analyticsRange}
                onTimeRangeChange={setAnalyticsRange}
                workspace={analyticsWorkspace}
                onWorkspaceChange={(path) => setAnalyticsWorkspaceValue(encodeAnalyticsWorkspace(path))}
                agent={analyticsAgent}
                agentOptions={analyticsAgentOptions}
                onAgentChange={setAnalyticsAgent}
                hiddenSeries={analyticsHiddenSeries}
                onToggleSeries={toggleAnalyticsSeries}
                onRefresh={refreshAnalytics}
                refreshing={loadingAnalytics || loadingAnalyticsHeaviest || loadingAnalyticsHeatmap}
                onOpenConversation={openConv}
                onOpenWorkspace={openAnalyticsWorkspace}
                resultScope={analyticsResultScope}
                onOpenBranch={openSessionDrilldown}
                onOpenBucket={openAnalyticsBucket}
              />
            ) : (
              <SkillsToolsContent
                mode={executionMode}
                data={executionData}
                unsupported={executionMode === 'skills' && skillsTools != null && skillsTools.skills == null}
                loading={loadingSkillsTools}
                error={errSkillsTools}
                timeRange={analyticsRange}
                onTimeRangeChange={setAnalyticsRange}
                workspace={analyticsWorkspace}
                onWorkspaceChange={(path) => setAnalyticsWorkspaceValue(encodeAnalyticsWorkspace(path))}
                window={skillsToolsWindow}
                onRefresh={refreshAnalytics}
                refreshing={loadingSkillsTools}
                onOpenSessions={openSessionDrilldown}
                mcpToolsOnly={mcpToolsOnly}
                onMcpToolsOnlyChange={setMcpToolsOnly}
              />
            )}
          </AnalyticsPage>
        )}
        {view === 'conversations' && (
          <ConversationsView
            conversations={sessionRowsVisible ? conversations : []}
            chartConversations={
              !listBucket
                ? undefined
                : sessionRowsVisible && parentRows?.scope === sessionScopeKey
                  ? parentRows.rows
                  : []
            }
            workspaceFacetConversations={
              sessionRowsVisible && workspaceFacetScope === sessionScopeKey ? workspaceFacetConversations : []
            }
            storeCount={sessionRowsVisible ? storeCount : null}
            aggregate={sessionMetricsVisible ? sessionAggregate : null}
            matchedConversations={sessionMetricsVisible ? sessionMatched : null}
            metricsLoading={loadingSessionMetrics || (!sessionMetricsVisible && sessionVerificationPending)}
            unsupported={sessionScopeUnsupported}
            metricsError={errSessionMetrics}
            tokenPoints={tokenChartVisible?.points ?? []}
            tokenIntervalMs={tokenChartVisible?.intervalMs ?? 0}
            tokenRequestedAt={tokenChartVisible?.requestedAt ?? null}
            tokenStatus={tokenChartVisible?.status ?? 'loading'}
            loading={loadingList || (!sessionRowsVisible && sessionVerificationPending)}
            error={errList}
            query={query}
            setQuery={setQuery}
            searchInputRef={conversationSearchRef}
            timeRange={timeRange}
            setTimeRange={changeTimeRange}
            tokenModel={tokenModel}
            setTokenModel={setTokenModel}
            chartMetric={chartMetric}
            setChartMetric={setChartMetric}
            bucketSel={bucketSel}
            setBucketSel={setBucketSel}
            workspace={workspace}
            setWorkspace={selectConversationWorkspace}
            groupBy={groupBy}
            setGroupBy={setGroupBy}
            agentFilter={agentFilter}
            setAgentFilter={changeAgentFilter}
            modelFilter={modelFilter}
            setModelFilter={setModelFilter}
            statusFilter={statusFilter}
            setStatusFilter={setStatusFilter}
            listSort={listSort}
            setListSort={setListSort}
            onOpen={openConv}
            onRefresh={refreshSessions}
            refreshing={loadingList}
            listUpdatesPending={sessionRowsVisible && listUpdatesPending}
            listPaged={sessionRowsVisible && listPaging?.scope === listScopeKey && listPaging.paged}
            hasMoreSessions={sessionRowsVisible && listPaging?.scope === listScopeKey && listPaging.nextCursor != null}
            onLoadMoreSessions={loadMoreList}
            loadingMoreSessions={loadingMoreList}
            loadMoreSessionsError={errMoreList}
            onOpenSettings={goSettings}
            history={history}
            {...(sessionDrilldown
              ? { drilldown: sessionDrilldown, onClearDrilldown: clearSessionDrilldown }
              : { drilldown: null })}
          />
        )}
        {view === 'conversation' && selected && (
          <TraceDetailView
            conv={selected}
            detail={detail}
            loading={loadingDetail}
            error={errDetail}
            memory={
              memory.enabled
                ? {
                    notes: memory.error ? undefined : memory.data?.notes,
                    error: memory.error,
                    refresh: memory.refresh,
                    open: goMemory,
                    source: openMemorySource,
                  }
                : undefined
            }
            backHref={detailBackHref}
            backLabel={detailOrigin === 'conversation' ? 'session' : VIEW_LABELS[detailOrigin]}
            onBack={backFromDetail}
          />
        )}
      </div>
    </div>
  );
}

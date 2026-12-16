import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { useState } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  AnalyticsChart,
  type AnalyticsUnit,
  AnalyticsView,
  type AnalyticsViewProps,
  heaviestCostPageNeedsMore,
  heaviestCostRankingIsExact,
} from '../internal/local/web/src/analytics';
import { App } from '../internal/local/web/src/app';
import {
  type BranchSessionFilters,
  branchSessionFiltersFromLocation,
  branchSessionsPath,
  conversationsPath,
  executionSessionFiltersFromLocation,
  workspaceFromLocation,
} from '../internal/local/web/src/routing';
import type {
  ConversationMetricsAggregate,
  ConversationSummary,
  ModelPrices,
  TokenBuckets,
  TokenUsagePoint,
} from '../internal/local/web/src/types';

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const NOW = Date.parse('2026-04-12T12:00:00Z');
const EMPTY: TokenBuckets = { fresh_input: 0, cache_read: 0, cache_write: 0, output: 0, reasoning: 0 };
const PRICES: ModelPrices = {
  'costly-model': { input: 10, output: 20, cache_read: 1, cache_write: 12.5 },
  'efficient-model': { input: 1, output: 2, cache_read: 0.1, cache_write: 1.25 },
};

function conversation(overrides: Partial<ConversationSummary> = {}): ConversationSummary {
  const buckets = overrides.token_buckets || { ...EMPTY, fresh_input: 100_000 };
  return {
    id: 'session-costly',
    title: 'Costly but compact',
    started_at: '2026-04-12T10:00:00Z',
    last_activity: '2026-04-12T11:00:00Z',
    calls: 8,
    input_tokens: buckets.fresh_input + buckets.cache_read + buckets.cache_write,
    output_tokens: buckets.output,
    total_tokens: Object.values(buckets).reduce((sum, value) => sum + value, 0),
    token_buckets: buckets,
    token_buckets_by_model: { 'costly-model': buckets },
    agents: ['pi'],
    models: ['costly-model'],
    status: 'ok',
    workspace: '/worktrees/costly',
    ...overrides,
  };
}

function efficientConversation(overrides: Partial<ConversationSummary> = {}): ConversationSummary {
  const buckets = overrides.token_buckets || { ...EMPTY, fresh_input: 200_000 };
  return conversation({
    id: 'session-efficient',
    title: 'Large but efficient',
    started_at: '2026-04-12T09:00:00Z',
    last_activity: '2026-04-12T10:30:00Z',
    calls: 3,
    input_tokens: buckets.fresh_input + buckets.cache_read + buckets.cache_write,
    output_tokens: buckets.output,
    total_tokens: Object.values(buckets).reduce((sum, value) => sum + value, 0),
    token_buckets_by_model: { 'efficient-model': buckets },
    models: ['efficient-model'],
    workspace: '/worktrees/efficient',
    ...overrides,
    token_buckets: buckets,
  });
}

function bundledConversation(id: string, tokens: number, model: string): ConversationSummary {
  const buckets = { ...EMPTY, fresh_input: tokens };
  return conversation({
    id,
    title: id,
    input_tokens: tokens,
    total_tokens: tokens,
    token_buckets: buckets,
    token_buckets_by_model: { [model]: buckets },
    models: [model],
  });
}

function point(overrides: Partial<TokenUsagePoint> = {}): TokenUsagePoint {
  return {
    t: '2026-04-12T11:00:00Z',
    model: 'costly-model',
    calls: 1,
    fresh_input: 100_000,
    cache_read: 50_000,
    cache_write: 25_000,
    output: 10_000,
    reasoning: 5_000,
    ...overrides,
  };
}

function viewProps(overrides: Partial<AnalyticsViewProps> = {}): AnalyticsViewProps {
  const conversations = [conversation(), efficientConversation()];
  return {
    conversations,
    previousConversations: [],
    facetConversations: conversations,
    totalConversations: conversations.length,
    previousTotalConversations: 0,
    facetTotalConversations: conversations.length,
    tokenPoints: [
      point(),
      point({ t: '2026-04-12T10:30:00Z', model: 'efficient-model', fresh_input: 200_000, cache_read: 0 }),
    ],
    tokenIntervalMs: 3_600_000,
    heatmapPoints: [point()],
    loading: false,
    tokenLoading: false,
    heatmapLoading: false,
    error: null,
    previousError: null,
    facetError: null,
    tokenError: null,
    heatmapError: null,
    unit: 'cost',
    onUnitChange: vi.fn(),
    timeRange: '24h',
    onTimeRangeChange: vi.fn(),
    workspace: null,
    onWorkspaceChange: vi.fn(),
    agent: 'all',
    onAgentChange: vi.fn(),
    hiddenSeries: new Set(),
    onToggleSeries: vi.fn(),
    onRefresh: vi.fn(),
    refreshing: false,
    onOpenConversation: vi.fn(),
    onOpenWorkspace: vi.fn(),
    resultScope: null,
    onOpenBranch: vi.fn(),
    onOpenBucket: vi.fn(),
    now: NOW,
    prices: PRICES,
    ...overrides,
  };
}

function ControlledAnalytics({ onChange }: { onChange: (unit: AnalyticsUnit) => void }) {
  const [unit, setUnit] = useState<AnalyticsUnit>('cost');
  return (
    <AnalyticsView
      {...viewProps()}
      unit={unit}
      onUnitChange={(next) => {
        onChange(next);
        setUnit(next);
      }}
    />
  );
}

function firstAttribute(selector: string, attribute: string): string | null {
  return document.querySelector(selector)?.getAttribute(attribute) || null;
}

function kpiCard(label: string): HTMLElement {
  const card = screen.getByText(label).parentElement?.parentElement;
  if (!card) throw new Error(`missing ${label} KPI card`);
  return card;
}

describe('analytics workspace routing', () => {
  it('keeps All and the unknown workspace as separate routes', () => {
    expect(conversationsPath()).toBe('/');
    expect(conversationsPath('')).toBe('/?workspace=');
    expect(conversationsPath('/work/a')).toBe('/?workspace=%2Fwork%2Fa');

    window.history.replaceState({}, '', '/');
    expect(workspaceFromLocation()).toBeNull();
    window.history.replaceState({}, '', '/?workspace=');
    expect(workspaceFromLocation()).toBe('');
    window.history.replaceState({}, '', '/?workspace=%2Fwork%2Fa');
    expect(workspaceFromLocation()).toBe('/work/a');
  });
});

describe('analytics branch routing', () => {
  it.each<BranchSessionFilters>([
    {
      kind: 'branch',
      name: 'fix/queue',
      workspace: '/repo',
      agent: 'pi',
      since: '2026-04-11T12:00:00.000Z',
      before: '2026-04-12T12:00:00.000Z',
    },
    { kind: 'branch', name: '', workspace: '', agent: null, before: '2026-04-12T12:00:00.000Z' },
    {
      kind: 'branch',
      name: 'feat/a&b=c?#雪 +',
      workspace: '/w s/a&b',
      agent: null,
      before: '2026-04-12T12:00:00.000Z',
    },
  ])('round-trips the branch route %#', (filters) => {
    const path = branchSessionsPath(filters);
    window.history.replaceState({}, '', path);
    expect(branchSessionFiltersFromLocation()).toEqual(filters);
    expect(executionSessionFiltersFromLocation()).toBeNull();
    expect(workspaceFromLocation()).toBe(filters.workspace);
  });

  it('keeps the unknown branch and the unknown workspace as present empty values', () => {
    expect(
      branchSessionsPath({ kind: 'branch', name: '', workspace: '', agent: null, before: '2026-04-12T12:00:00.000Z' }),
    ).toBe('/?workspace=&branch=&before=2026-04-12T12%3A00%3A00.000Z');
    window.history.replaceState({}, '', '/?workspace=%2Frepo');
    expect(branchSessionFiltersFromLocation()).toBeNull();
  });
});

describe('App analytics branch links', () => {
  const FIX: BranchSessionFilters = { kind: 'branch', name: 'fix/queue', workspace: '/repo', agent: 'pi' };
  const branchSession = conversation({ id: 'session-fix', workspace: '/repo', branch: 'fix/queue' });
  const branchAggregate: ConversationMetricsAggregate = {
    calls: branchSession.calls,
    errored: 0,
    agents: 1,
    agent_hosts: ['pi'],
    workspaces: 1,
    token_buckets: branchSession.token_buckets,
    token_buckets_by_model: branchSession.token_buckets_by_model || {},
    models: branchSession.models,
    branch_rows: [
      {
        name: 'fix/queue',
        workspace: '/repo',
        sessions: 1,
        token_buckets: branchSession.token_buckets,
        token_buckets_by_model: branchSession.token_buckets_by_model || {},
        duration_seconds: 60,
        last_activity: branchSession.last_activity,
      },
    ],
  };

  function setup() {
    let clock = Date.parse('2026-04-12T12:00:00Z');
    vi.spyOn(Date, 'now').mockImplementation(() => clock);
    const stored = new Map([
      ['sigil.local.analyticsRange', '24h'],
      ['sigil.local.analyticsAgent', 'pi'],
    ]);
    vi.stubGlobal('localStorage', {
      getItem: (key: string) => stored.get(key) ?? null,
      setItem: (key: string, value: string) => stored.set(key, value),
      removeItem: (key: string) => stored.delete(key),
    });
    const response = (body: unknown): Response =>
      ({ ok: true, status: 200, json: () => Promise.resolve(body), text: () => Promise.resolve('') }) as Response;
    const held: Array<() => void> = [];
    let holdAnalytics = false;
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://local');
      const echo = url.searchParams.has('branch') ? { applied_branch: url.searchParams.get('branch') } : {};
      let body: unknown = {};
      if (url.pathname === '/api/v1/metrics/conversations') {
        body = { conversations: [branchSession], matched_conversations: 1, aggregate: branchAggregate, ...echo };
      } else if (url.pathname === '/api/v1/conversations') {
        body = { conversations: [branchSession], total_conversations: 3, ...echo };
      } else if (url.pathname === '/api/v1/metrics/tokens') {
        body = { points: [], interval_seconds: 3600, ...echo };
      }
      if (holdAnalytics && url.pathname.startsWith('/api/v1/metrics/') && !url.searchParams.has('branch')) {
        return new Promise<Response>((resolve) => held.push(() => resolve(response(body))));
      }
      return Promise.resolve(response(body));
    });
    vi.stubGlobal('fetch', fetchMock);
    return {
      fetchMock,
      advance: (ms: number) => {
        clock += ms;
      },
      hold: () => {
        holdAnalytics = true;
      },
      release: () => {
        holdAnalytics = false;
        for (const resolve of held.splice(0)) resolve();
      },
      latest: (pathname: string) =>
        fetchMock.mock.calls
          .map(([input]) => new URL(String(input), 'http://local'))
          .filter((url) => url.pathname === pathname)
          .at(-1),
    };
  }

  function currentAnalyticsRequest(fetchMock: ReturnType<typeof setup>['fetchMock'], index = -1) {
    const requests = fetchMock.mock.calls
      .map(([input]) => new URL(String(input), 'http://local'))
      .filter(
        (url) =>
          url.pathname === '/api/v1/metrics/conversations' &&
          !url.searchParams.has('order') &&
          url.searchParams.get('agent') === 'pi' &&
          url.searchParams.get('limit') === '2000' &&
          Date.parse(url.searchParams.get('since') || '') + 24 * 60 * 60 * 1000 ===
            Date.parse(url.searchParams.get('before') || ''),
      );
    const request = requests.at(index);
    if (!request) throw new Error('missing current Analytics request');
    return request;
  }

  async function branchLink() {
    return waitFor(() => {
      const link = document.querySelector<HTMLAnchorElement>('a[data-branch-row="/repo::fix/queue"]');
      if (!link) throw new Error('missing branch row');
      return link;
    });
  }

  // The App loads the overview again when model prices arrive. That second
  // load disables Refresh and clears the rows. Wait for it to end, or it can
  // drop a click or move the request window later in a test.
  async function settledOverview(fetchMock: ReturnType<typeof setup>['fetchMock']) {
    await waitFor(() => {
      const heaviest = fetchMock.mock.calls.filter(
        ([input]) => new URL(String(input), 'http://local').searchParams.get('order') === 'tokens',
      );
      expect(heaviest).toHaveLength(2);
      expect((screen.getByRole('button', { name: 'Refresh analytics' }) as HTMLButtonElement).disabled).toBe(false);
    });
    return branchLink();
  }

  function expectSessionRequests(stub: ReturnType<typeof setup>, filters: BranchSessionFilters) {
    for (const endpoint of ['/api/v1/conversations', '/api/v1/metrics/conversations', '/api/v1/metrics/tokens']) {
      const request = stub.latest(endpoint);
      expect(request?.searchParams.get('branch'), endpoint).toBe(filters.name);
      expect(request?.searchParams.get('workspace'), endpoint).toBe(filters.workspace);
      expect(request?.searchParams.get('agent'), endpoint).toBe(filters.agent);
      expect(request?.searchParams.get('since'), endpoint).toBe(filters.since);
      expect(request?.searchParams.get('before'), endpoint).toBe(filters.before);
    }
  }

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('opens the same sessions from a click and from a later new tab', async () => {
    window.history.replaceState({}, '', '/analytics');
    const stub = setup();
    render(<App />);
    const link = await settledOverview(stub.fetchMock);
    const analytics = currentAnalyticsRequest(stub.fetchMock);
    const expected: BranchSessionFilters = {
      ...FIX,
      since: analytics.searchParams.get('since') ?? undefined,
      before: analytics.searchParams.get('before') ?? undefined,
    };
    const href = branchSessionsPath(expected);
    expect(link.getAttribute('href')).toBe(href);

    stub.advance(5 * 60 * 1000);
    fireEvent.click(link, { button: 0 });
    expect(screen.queryByRole('heading', { name: 'Analytics' })).toBeNull();
    expect(`${window.location.pathname}${window.location.search}`).toBe(href);
    expect(await screen.findByRole('button', { name: 'Clear branch filter' })).toBeTruthy();
    await waitFor(() => expectSessionRequests(stub, expected));

    cleanup();
    stub.fetchMock.mockClear();
    stub.advance(60 * 60 * 1000);
    window.history.replaceState({}, '', href);
    render(<App />);
    expect(await screen.findByRole('button', { name: 'Clear branch filter' })).toBeTruthy();
    await waitFor(() => expectSessionRequests(stub, expected));
  });

  it('keeps the last successful request on a row while a refresh is pending', async () => {
    window.history.replaceState({}, '', '/analytics');
    const stub = setup();
    render(<App />);
    await settledOverview(stub.fetchMock);
    const settled = currentAnalyticsRequest(stub.fetchMock);
    const expected = branchSessionsPath({
      ...FIX,
      since: settled.searchParams.get('since') ?? undefined,
      before: settled.searchParams.get('before') ?? undefined,
    });

    stub.hold();
    stub.advance(10 * 60 * 1000);
    fireEvent.click(screen.getByRole('button', { name: 'Refresh analytics' }));
    await waitFor(() => expect(currentAnalyticsRequest(stub.fetchMock)).not.toEqual(settled));
    const link = await branchLink();
    expect(link.getAttribute('href')).toBe(expected);

    stub.release();
    await waitFor(() => {
      const refreshed = currentAnalyticsRequest(stub.fetchMock);
      const href = document.querySelector('a[data-branch-row="/repo::fix/queue"]')?.getAttribute('href');
      expect(href).toBe(
        branchSessionsPath({
          ...FIX,
          since: refreshed.searchParams.get('since') ?? undefined,
          before: refreshed.searchParams.get('before') ?? undefined,
        }),
      );
      expect(href).not.toBe(expected);
    });
  });
});

describe('App analytics loading', () => {
  it.each([
    { workspace: null, aggregate: true, failOptions: false },
    { workspace: '/worktrees/costly', aggregate: true, failOptions: false },
    { workspace: '', aggregate: true, failOptions: false },
    { workspace: '/worktrees/costly', aggregate: false, failOptions: false },
    { workspace: '/worktrees/costly', aggregate: true, failOptions: true },
  ])('keeps other agents available after selecting an agent: %j', async ({ workspace, aggregate, failOptions }) => {
    window.history.replaceState({}, '', '/analytics');
    const stored = new Map([
      ['sigil.local.analyticsRange', '24h'],
      ['sigil.local.analyticsWorkspace', workspace == null ? 'all' : `workspace:${workspace}`],
    ]);
    vi.stubGlobal('localStorage', {
      getItem: (key: string) => stored.get(key) ?? null,
      setItem: (key: string, value: string) => stored.set(key, value),
      removeItem: (key: string) => stored.delete(key),
    });
    const now = Date.now();
    const lastActivity = new Date(now - 60 * 60 * 1000).toISOString();
    const rows = [
      conversation({ last_activity: lastActivity, workspace: workspace ?? '/worktrees/costly' }),
      efficientConversation({
        agents: ['claude-code'],
        last_activity: lastActivity,
        workspace: workspace ?? '/worktrees/costly',
      }),
      conversation({ id: 'outside-workspace', agents: ['codex'], workspace: '/outside', last_activity: lastActivity }),
      conversation({
        id: 'outside-range',
        agents: ['cursor'],
        workspace: workspace ?? '/worktrees/costly',
        last_activity: new Date(now - 48 * 60 * 60 * 1000).toISOString(),
      }),
    ];
    const expectedOptions = ['All agents', 'claude-code', ...(workspace == null ? ['codex'] : []), 'pi'];
    let rejectOptions = false;
    const response = (body: unknown) => ({ ok: true, status: 200, json: () => Promise.resolve(body) }) as Response;
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://local');
      if (url.pathname === '/api/v1/metrics/conversations') {
        const agent = url.searchParams.get('agent');
        if (rejectOptions && agent == null) return Promise.reject(new Error('agent lookup failed'));
        const selectedWorkspace = url.searchParams.get('workspace');
        const since = Date.parse(url.searchParams.get('since') || '');
        const before = Date.parse(url.searchParams.get('before') || '');
        const conversations = rows.filter(
          (row) =>
            (agent == null || row.agents.includes(agent)) &&
            (selectedWorkspace == null || row.workspace === selectedWorkspace) &&
            Date.parse(row.last_activity) >= since &&
            Date.parse(row.last_activity) < before,
        );
        return Promise.resolve(
          response({
            conversations,
            matched_conversations: conversations.length,
            aggregate: aggregate
              ? {
                  calls: conversations.reduce((sum, row) => sum + row.calls, 0),
                  errored: 0,
                  agents: conversations.length,
                  agent_hosts: conversations.flatMap((row) => row.agents),
                  workspaces: conversations.length,
                  token_buckets: { ...EMPTY },
                  token_buckets_by_model: {},
                  models: [],
                }
              : undefined,
          }),
        );
      }
      return Promise.resolve(response({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App />);

    await waitFor(() =>
      expect((screen.getByRole('button', { name: 'Refresh analytics' }) as HTMLButtonElement).disabled).toBe(false),
    );
    fireEvent.click(screen.getByTitle('Filter by agent'));
    expect(screen.getAllByRole('option').map((option) => option.textContent)).toEqual(expectedOptions);
    const beforeSelection = fetchMock.mock.calls.length;
    rejectOptions = failOptions;
    fireEvent.click(screen.getByRole('option', { name: 'pi' }));
    await waitFor(() => {
      expect(fetchMock.mock.calls.some(([input]) => String(input).includes('agent=pi'))).toBe(true);
      expect((screen.getByRole('button', { name: 'Refresh analytics' }) as HTMLButtonElement).disabled).toBe(false);
    });
    fireEvent.click(screen.getByTitle('Filter by agent'));
    expect(screen.getAllByRole('option').map((option) => option.textContent)).toEqual(expectedOptions);
    expect(kpiCard('Model calls').textContent).toContain('8');
    expect(screen.queryByText('Agent options did not refresh') != null).toBe(failOptions);
    const metricRequests = fetchMock.mock.calls
      .slice(beforeSelection)
      .map(([input]) => new URL(String(input), 'http://local'))
      .filter((url) => url.pathname === '/api/v1/metrics/conversations' && !url.searchParams.has('order'));
    const currentRequest = metricRequests.find((url) => url.searchParams.get('agent') === 'pi');
    const optionsRequest = metricRequests.find((url) => !url.searchParams.has('agent'));
    expect(optionsRequest?.searchParams.get('workspace')).toBe(workspace);
    expect(optionsRequest?.searchParams.get('since')).toBe(currentRequest?.searchParams.get('since'));
    expect(optionsRequest?.searchParams.get('before')).toBe(currentRequest?.searchParams.get('before'));
    fireEvent.click(screen.getByRole('option', { name: 'claude-code' }));
    await waitFor(() => {
      expect(fetchMock.mock.calls.some(([input]) => String(input).includes('agent=claude-code'))).toBe(true);
      expect((screen.getByRole('button', { name: 'Refresh analytics' }) as HTMLButtonElement).disabled).toBe(false);
    });
    expect(kpiCard('Model calls').textContent).toContain('3');
  });

  it.each([
    ['/analytics?tab=skills', 'Tools'],
    ['/analytics?tab=skills&mode=tools', 'Tools'],
    ['/analytics?tab=skills&mode=skills', 'Skills'],
  ])('restores the Analytics tab from the shared parser on detail return to %s', async (returnPath, label) => {
    window.history.replaceState({ view: 'analytics', returnPath }, '', '/conversations/session-costly');
    const stored = new Map<string, string>();
    vi.stubGlobal('localStorage', {
      getItem: (key: string) => stored.get(key) ?? null,
      setItem: (key: string, value: string) => stored.set(key, value),
    });
    const response = (body: unknown) => ({ ok: true, status: 200, json: () => Promise.resolve(body) }) as Response;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        if (String(input) === '/api/v1/conversations/session-costly') {
          return Promise.resolve(response({ id: 'session-costly', generations: [] }));
        }
        return Promise.resolve(response({}));
      }),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole('link', { name: 'Back to Analytics' }));
    expect(`${window.location.pathname}${window.location.search}`).toBe(returnPath);
    expect(screen.getByRole('link', { name: label }).getAttribute('aria-current')).toBe('page');
    await waitFor(() => expect(screen.queryByText(/Loading .*calls…/)).toBeNull());
  });

  it('renders analytics and returns from a session', async () => {
    window.history.replaceState({}, '', '/analytics');
    const stored = new Map<string, string>();
    vi.stubGlobal('localStorage', {
      getItem: (key: string) => stored.get(key) ?? null,
      setItem: (key: string, value: string) => stored.set(key, value),
      removeItem: (key: string) => stored.delete(key),
    });
    const response = (body: unknown): Response =>
      ({
        ok: true,
        status: 200,
        json: () => Promise.resolve(body),
        text: () => Promise.resolve(''),
      }) as Response;
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = String(input);
      if (url.startsWith('/api/v1/metrics/conversations?')) {
        return Promise.resolve(response({ conversations: [conversation()], matched_conversations: 1 }));
      }
      if (url.startsWith('/api/v1/metrics/tokens')) {
        return Promise.resolve(response({ points: [point()], interval_seconds: 3600 }));
      }
      if (url.startsWith('/api/v1/conversations?')) {
        return Promise.resolve(response({ conversations: [], total_conversations: 0 }));
      }
      if (url === '/api/v1/conversations/session-costly') {
        return Promise.resolve(response({ id: 'session-costly', generations: [] }));
      }
      if (url === '/api/v1/config') return Promise.resolve(response({}));
      return Promise.resolve(response({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App />);

    await waitFor(() => expect(document.querySelector('a[data-session-id="session-costly"]')).toBeTruthy());
    expect(fetchMock.mock.calls.some(([url]) => String(url).includes('interval=900'))).toBe(true);
    expect(
      fetchMock.mock.calls.some(([url]) => {
        const parsed = new URL(String(url), 'http://local');
        return parsed.pathname === '/api/v1/metrics/conversations' && parsed.searchParams.get('order') === 'tokens';
      }),
    ).toBe(true);
    const metricRequests = fetchMock.mock.calls
      .map(([url]) => new URL(String(url), 'http://local'))
      .filter((url) => url.pathname === '/api/v1/metrics/conversations');
    expect(metricRequests.every((url) => url.searchParams.get('merge_status') == null)).toBe(true);
    expect(
      metricRequests
        .filter((url) => url.searchParams.get('order') === 'tokens')
        .every((url) => url.searchParams.get('merge_status') == null),
    ).toBe(true);
    expect(fetchMock.mock.calls.some(([url]) => String(url).startsWith('/api/v1/metrics/tools?'))).toBe(false);
    expect(fetchMock.mock.calls.some(([url]) => String(url).startsWith('/api/v1/metrics/skills-tools?'))).toBe(false);

    const session = document.querySelector<HTMLAnchorElement>('a[data-session-id="session-costly"]');
    if (!session) throw new Error('missing analytics session link');
    fireEvent.click(session);
    const back = await screen.findByRole('link', { name: 'Back to Analytics' });
    expect(window.location.pathname).toBe('/conversations/session-costly');

    fireEvent.click(back);
    expect(window.location.pathname).toBe('/analytics');
    expect(screen.getByRole('heading', { name: 'Analytics' })).toBeTruthy();
  });

  it.each([
    [
      'workspace row',
      () => document.querySelector<HTMLElement>('a[href="/?workspace=%2Fworktrees%2Fcostly"]'),
      (urls: URL[]) => urls.filter((url) => url.searchParams.get('paged') === '1').at(-1),
    ],
    // A bucket narrows the list to its own bounds. The parent-range request,
    // the widest one, is the one that shares the totals' scope.
    [
      'chart bucket',
      () => screen.queryAllByRole('button', { name: /Open this time bucket/ })[0] ?? null,
      (urls: URL[]) => {
        const width = (url: URL) =>
          Date.parse(url.searchParams.get('before') ?? '') - Date.parse(url.searchParams.get('since') ?? '');
        return urls.reduce<URL | undefined>(
          (widest, url) => (!widest || width(url) >= width(widest) ? url : widest),
          undefined,
        );
      },
    ],
  ])('carries the Analytics agent into the Sessions drill-down from a %s', async (_name, findTarget, scopedList) => {
    window.history.replaceState({}, '', '/analytics');
    const stored = new Map([['sigil.local.analyticsAgent', 'pi']]);
    vi.stubGlobal('localStorage', {
      getItem: (key: string) => stored.get(key) ?? null,
      setItem: (key: string, value: string) => stored.set(key, value),
      removeItem: (key: string) => stored.delete(key),
    });
    const response = (body: unknown): Response =>
      ({
        ok: true,
        status: 200,
        json: () => Promise.resolve(body),
        text: () => Promise.resolve(''),
      }) as Response;
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://local');
      if (url.pathname === '/api/v1/metrics/conversations') {
        return Promise.resolve(response({ conversations: [conversation()], matched_conversations: 1 }));
      }
      if (url.pathname === '/api/v1/metrics/tokens') {
        const t = new Date(Date.now() - 60 * 60 * 1000).toISOString();
        return Promise.resolve(response({ points: [point({ t })], interval_seconds: 3600 }));
      }
      if (url.pathname === '/api/v1/conversations') {
        return Promise.resolve(response({ conversations: [], total_conversations: 0 }));
      }
      return Promise.resolve(response({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App />);

    const before = fetchMock.mock.calls.length;
    // The overview remounts once model prices load, so a target found earlier
    // can be detached by the time it is clicked.
    await waitFor(() => {
      const target = findTarget();
      if (!target) throw new Error('missing drill-down target');
      fireEvent.click(target, { button: 0 });
      expect(screen.queryByRole('heading', { name: 'Analytics' })).toBeNull();
    });

    await waitFor(() => {
      const listRequests = fetchMock.mock.calls
        .slice(before)
        .map(([input]) => new URL(String(input), 'http://local'))
        .filter((url) => url.pathname === '/api/v1/conversations');
      expect(listRequests.length).toBeGreaterThan(0);
      expect(listRequests.map((url) => url.searchParams.get('agent'))).toEqual(listRequests.map(() => 'pi'));
    });
    await waitFor(() => {
      const [list, totals, tokens] = [
        '/api/v1/conversations',
        '/api/v1/metrics/conversations',
        '/api/v1/metrics/tokens',
      ].map((pathname) => {
        const urls = fetchMock.mock.calls
          .slice(before)
          .map(([input]) => new URL(String(input), 'http://local'))
          .filter((url) => url.pathname === pathname);
        return (pathname === '/api/v1/conversations' ? scopedList(urls) : urls.at(-1))?.searchParams;
      });
      expect(list && totals && tokens).toBeTruthy();
      for (const key of ['since', 'before', 'workspace', 'agent']) {
        expect(totals?.get(key), key).toBe(list?.get(key));
        expect(tokens?.get(key), key).toBe(list?.get(key));
      }
      expect(tokens?.get('agent')).toBe('pi');
    });
  });

  it('opens a Cost over time bucket whose only session is past the first Sessions page', async () => {
    window.history.replaceState({}, '', '/analytics');
    // The tokens unit names each bucket's tokens, which do not depend on the
    // price catalog that an earlier test may have cached.
    const stored = new Map<string, string>([['sigil.local.analyticsUnit', 'tokens']]);
    vi.stubGlobal('localStorage', {
      getItem: (key: string) => stored.get(key) ?? null,
      setItem: (key: string, value: string) => stored.set(key, value),
      removeItem: (key: string) => stored.delete(key),
    });
    const response = (body: unknown): Response =>
      ({
        ok: true,
        status: 200,
        json: () => Promise.resolve(body),
        text: () => Promise.resolve(''),
      }) as Response;
    const HOUR = 60 * 60 * 1000;
    const recentAt = new Date(Date.now() - HOUR).toISOString();
    const oldAt = new Date(Date.now() - 6 * HOUR).toISOString();
    const recent = conversation({ id: 'recent', started_at: recentAt, last_activity: recentAt });
    const old = conversation({ id: 'old', title: 'Old bucket session', started_at: oldAt, last_activity: oldAt });
    const width = (url: URL) =>
      Date.parse(url.searchParams.get('before') ?? '') - Date.parse(url.searchParams.get('since') ?? '');
    // The parent range is 24 hours. A narrower list request is a bucket request.
    const isBucket = (url: URL) => width(url) < 23 * HOUR;
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://local');
      if (url.pathname === '/api/v1/metrics/conversations') {
        return Promise.resolve(response({ conversations: [recent], matched_conversations: 201 }));
      }
      if (url.pathname === '/api/v1/metrics/tokens') {
        return Promise.resolve(
          response({
            points: [
              point({ t: recentAt, fresh_input: 100_000, cache_read: 0, cache_write: 0, output: 0, reasoning: 0 }),
              point({ t: oldAt, fresh_input: 700_000, cache_read: 0, cache_write: 0, output: 0, reasoning: 0 }),
            ],
            interval_seconds: 3600,
          }),
        );
      }
      if (url.pathname === '/api/v1/conversations') {
        if (isBucket(url)) {
          const since = Date.parse(url.searchParams.get('since') ?? '');
          const before = Date.parse(url.searchParams.get('before') ?? '');
          const rows = [recent, old].filter((c) => {
            const t = Date.parse(c.last_activity);
            return t >= since && t < before;
          });
          return Promise.resolve(response({ conversations: rows, total_conversations: 201, paged: true }));
        }
        return Promise.resolve(
          response({ conversations: [recent], total_conversations: 201, paged: true, next_cursor: 'c1' }),
        );
      }
      return Promise.resolve(response({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App />);

    // The overview remounts once model prices load, so a target found earlier
    // can be detached by the time it is clicked.
    await waitFor(() => {
      const target = screen.queryByRole('button', { name: /700k tokens.*Open this time bucket/ });
      if (!target) throw new Error('missing Cost over time bucket');
      fireEvent.click(target, { button: 0 });
      expect(screen.queryByRole('heading', { name: 'Analytics' })).toBeNull();
    });

    await waitFor(() => expect(document.querySelector('a[href="/conversations/old"]')).toBeTruthy());
    const lists = fetchMock.mock.calls
      .map(([input]) => new URL(String(input), 'http://local'))
      .filter((url) => url.pathname === '/api/v1/conversations');
    const bucket = lists.filter(isBucket);
    expect(bucket.length).toBeGreaterThan(0);
    expect(Date.parse(bucket[0]?.searchParams.get('since') ?? '')).toBeLessThanOrEqual(Date.parse(oldAt));
    expect(Date.parse(bucket[0]?.searchParams.get('before') ?? '')).toBeGreaterThan(Date.parse(oldAt));
    expect(lists.some((url) => url.searchParams.has('cursor'))).toBe(false);
    expect(document.querySelector('a[href="/conversations/recent"]')).toBeNull();
  });

  it('renders overview before git merge status returns', async () => {
    window.history.replaceState({}, '', '/analytics');
    const stored = new Map<string, string>();
    vi.stubGlobal('localStorage', {
      getItem: (key: string) => stored.get(key) ?? null,
      setItem: (key: string, value: string) => stored.set(key, value),
      removeItem: (key: string) => stored.delete(key),
    });
    const response = (body: unknown): Response =>
      ({
        ok: true,
        status: 200,
        json: () => Promise.resolve(body),
        text: () => Promise.resolve(''),
      }) as Response;
    let finishMerges: (body: unknown) => void = () => {};
    const merges = new Promise<unknown>((resolve) => {
      finishMerges = resolve;
    });
    const listed = conversation({ branch: 'feat' });
    const branchRow = {
      name: 'feat',
      workspace: '/worktrees/costly',
      sessions: 1,
      token_buckets: listed.token_buckets,
      token_buckets_by_model: listed.token_buckets_by_model || {},
      duration_seconds: 60,
      last_activity: listed.last_activity,
    };
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/api/v1/metrics/branch-merges') {
        return merges.then((body) => response(body));
      }
      if (url.startsWith('/api/v1/metrics/conversations')) {
        return Promise.resolve(
          response({
            conversations: [listed],
            matched_conversations: 1,
            aggregate: {
              calls: listed.calls,
              errored: 0,
              agents: 1,
              agent_hosts: ['pi'],
              workspaces: 1,
              token_buckets: listed.token_buckets,
              token_buckets_by_model: listed.token_buckets_by_model || {},
              models: listed.models,
              branch_rows: [branchRow],
            },
          }),
        );
      }
      if (url.startsWith('/api/v1/metrics/tokens')) {
        return Promise.resolve(response({ points: [point()], interval_seconds: 3600 }));
      }
      if (url.startsWith('/api/v1/conversations')) {
        return Promise.resolve(response({ conversations: [], total_conversations: 0 }));
      }
      if (url === '/api/v1/config') return Promise.resolve(response({}));
      return Promise.resolve(response({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App />);

    await waitFor(() => expect(screen.getByTestId('branches').textContent).toContain('feat'));
    expect(screen.getByText('Estimated spend')).toBeTruthy();
    expect(screen.getByTestId('merge-status').textContent).toContain('Checking git merge status');
    expect(document.querySelector('[data-merge-status="open"]')).toBeNull();
    expect(fetchMock.mock.calls.some(([url]) => String(url) === '/api/v1/metrics/branch-merges')).toBe(true);

    finishMerges({
      branches: [{ name: 'feat', workspace: '/worktrees/costly', merge_status: 'open' }],
    });
    await waitFor(() => expect(firstAttribute('[data-merge-status="open"]', 'data-merge-status')).toBe('open'));
  });

  it('asks merge status for a pushed branch by repo and pushed commit', async () => {
    window.history.replaceState({}, '', '/analytics');
    const stored = new Map<string, string>();
    vi.stubGlobal('localStorage', {
      getItem: (key: string) => stored.get(key) ?? null,
      setItem: (key: string, value: string) => stored.set(key, value),
      removeItem: (key: string) => stored.delete(key),
    });
    const response = (body: unknown): Response =>
      ({
        ok: true,
        status: 200,
        json: () => Promise.resolve(body),
        text: () => Promise.resolve(''),
      }) as Response;
    const listed = conversation({ branch: 'feat' });
    const head = 'a'.repeat(40);
    const row = {
      name: 'feat',
      workspace: '/src/deploy',
      sessions: 1,
      token_buckets: listed.token_buckets,
      token_buckets_by_model: listed.token_buckets_by_model || {},
      duration_seconds: 60,
      last_activity: listed.last_activity,
    };
    const fetchMock = vi.fn((input: RequestInfo | URL, _init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/v1/metrics/branch-merges') {
        return Promise.resolve(
          response({
            branches: [
              { name: 'feat', repo: 'acme/deploy', workspace: '/src/deploy', merge_status: 'merged' },
              { name: 'feat', workspace: '/src/deploy', merge_status: 'closed' },
            ],
          }),
        );
      }
      if (url.startsWith('/api/v1/metrics/conversations')) {
        return Promise.resolve(
          response({
            conversations: [listed],
            matched_conversations: 1,
            aggregate: {
              calls: listed.calls,
              errored: 0,
              agents: 1,
              agent_hosts: ['pi'],
              workspaces: 1,
              token_buckets: listed.token_buckets,
              token_buckets_by_model: listed.token_buckets_by_model || {},
              models: listed.models,
              branch_rows: [{ ...row, repo: 'acme/deploy', head }, row],
            },
          }),
        );
      }
      if (url.startsWith('/api/v1/metrics/tokens')) {
        return Promise.resolve(response({ points: [point()], interval_seconds: 3600 }));
      }
      if (url.startsWith('/api/v1/conversations')) {
        return Promise.resolve(response({ conversations: [], total_conversations: 0 }));
      }
      return Promise.resolve(response({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App />);

    await waitFor(() => {
      const rows = [...document.querySelectorAll('[data-testid="branches"] [data-branch-row]')];
      expect(rows.map((el) => el.getAttribute('data-branch-repo'))).toEqual(['acme/deploy', null]);
      expect(rows.map((el) => el.querySelector('[data-merge-status]')?.getAttribute('data-merge-status'))).toEqual([
        'merged',
        'closed',
      ]);
    });
    const request = fetchMock.mock.calls.find(([url]) => String(url) === '/api/v1/metrics/branch-merges');
    expect(JSON.parse(String(request?.[1]?.body))).toEqual({
      branches: [
        { name: 'feat', repo: 'acme/deploy', workspace: '/src/deploy', head },
        { name: 'feat', workspace: '/src/deploy' },
      ],
    });
  });

  it('grows the token-ordered page until the cost ranking is proven', async () => {
    window.history.replaceState({}, '', '/analytics');
    const stored = new Map<string, string>();
    vi.stubGlobal('localStorage', {
      getItem: (key: string) => stored.get(key) ?? null,
      setItem: (key: string, value: string) => stored.set(key, value),
      removeItem: (key: string) => stored.delete(key),
    });
    const cheap = Array.from({ length: 64 }, (_, index) =>
      bundledConversation(`cheap-${index}`, 100_000, 'claude-haiku-4-5'),
    );
    const costliest = bundledConversation('costliest-outside-newest-page', 90_000, 'claude-opus-4-8');
    const ordered = [
      ...cheap,
      costliest,
      ...Array.from({ length: 35 }, (_, index) => bundledConversation(`tail-${index}`, 1_000, 'claude-haiku-4-5')),
    ];
    const response = (body: unknown): Response =>
      ({
        ok: true,
        status: 200,
        json: () => Promise.resolve(body),
        text: () => Promise.resolve(''),
      }) as Response;
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://local');
      if (url.pathname === '/api/v1/metrics/conversations') {
        if (url.searchParams.get('order') === 'tokens') {
          const limit = Number(url.searchParams.get('limit'));
          return Promise.resolve(
            response({ conversations: ordered.slice(0, limit), matched_conversations: ordered.length }),
          );
        }
        return Promise.resolve(response({ conversations: cheap.slice(0, 1), matched_conversations: ordered.length }));
      }
      if (url.pathname === '/api/v1/metrics/tokens') {
        return Promise.resolve(response({ points: [], interval_seconds: 3600 }));
      }
      if (url.pathname === '/api/v1/conversations') {
        return Promise.resolve(response({ conversations: [], total_conversations: 0 }));
      }
      if (url.pathname === '/api.json') return Promise.resolve(response({}));
      if (url.pathname === '/api/v1/config') return Promise.resolve(response({}));
      return Promise.resolve(response({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App />);

    await waitFor(() =>
      expect(firstAttribute('[data-session-id]', 'data-session-id')).toBe('costliest-outside-newest-page'),
    );
    const metricRequests = fetchMock.mock.calls
      .map(([input]) => new URL(String(input), 'http://local'))
      .filter((url) => url.pathname === '/api/v1/metrics/conversations');
    const firstCurrentRequest = metricRequests.find((url) => url.searchParams.get('order') == null);
    const firstRankedRequest = metricRequests.find((url) => url.searchParams.get('order') === 'tokens');
    expect(firstRankedRequest?.searchParams.get('before')).toBe(firstCurrentRequest?.searchParams.get('before'));
    const rankedLimits = metricRequests
      .filter((url) => url.searchParams.get('order') === 'tokens')
      .map((url) => url.searchParams.get('limit'));
    expect(rankedLimits).toContain('64');
    expect(rankedLimits).toContain('100');
    await waitFor(() => expect(screen.getByText('top 6 of 100 by cost')).toBeTruthy());
  });

  it('does not claim an exact full-range ranking when a session has unpriced usage', async () => {
    window.history.replaceState({}, '', '/analytics');
    vi.stubGlobal('localStorage', {
      getItem: () => null,
      setItem: vi.fn(),
      removeItem: vi.fn(),
    });
    const priced = { ...EMPTY, fresh_input: 100_000 };
    const unpriced = { ...EMPTY, output: 100_000 };
    const partial = conversation({
      id: 'partially-priced',
      title: 'Partially priced',
      token_buckets: { ...EMPTY, fresh_input: 100_000, output: 100_000 },
      token_buckets_by_model: {
        'claude-haiku-4-5': priced,
        'unlisted-model': unpriced,
      },
      models: ['claude-haiku-4-5', 'unlisted-model'],
    });
    const complete = bundledConversation('fully-priced', 100_000, 'claude-opus-4-8');
    const response = (body: unknown): Response =>
      ({
        ok: true,
        status: 200,
        json: () => Promise.resolve(body),
        text: () => Promise.resolve(''),
      }) as Response;
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://local');
      if (url.pathname === '/api/v1/metrics/conversations') {
        return Promise.resolve(response({ conversations: [partial, complete], matched_conversations: 2 }));
      }
      if (url.pathname === '/api/v1/metrics/tokens') {
        return Promise.resolve(response({ points: [], interval_seconds: 3600 }));
      }
      if (url.pathname === '/api/v1/conversations') {
        return Promise.resolve(response({ conversations: [], total_conversations: 0 }));
      }
      if (url.pathname === '/api.json') return new Promise<Response>(() => {});
      return Promise.resolve(response({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App />);

    await waitFor(() => expect(screen.getByText('2 shown of 2 by cost')).toBeTruthy());
    expect(screen.queryByText('top 2 of 2 by cost')).toBeNull();
    expect(
      screen.getByText(
        /Every session in range is included, but incomplete cost estimates prevent an exact cost ranking/,
      ),
    ).toBeTruthy();
    const rankedLimits = fetchMock.mock.calls
      .map(([input]) => new URL(String(input), 'http://local'))
      .filter((url) => url.pathname === '/api/v1/metrics/conversations' && url.searchParams.get('order') === 'tokens')
      .map((url) => url.searchParams.get('limit'));
    expect(rankedLimits.length).toBeGreaterThan(0);
    expect(new Set(rankedLimits)).toEqual(new Set(['64']));
  });

  it('stops after three retries when the cost bound stays inconclusive', async () => {
    window.history.replaceState({}, '', '/analytics');
    vi.stubGlobal('localStorage', {
      getItem: () => null,
      setItem: vi.fn(),
      removeItem: vi.fn(),
    });
    const response = (body: unknown): Response =>
      ({
        ok: true,
        status: 200,
        json: () => Promise.resolve(body),
        text: () => Promise.resolve(''),
      }) as Response;
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://local');
      if (url.pathname === '/api/v1/metrics/conversations') {
        if (url.searchParams.get('order') === 'tokens') {
          const limit = Number(url.searchParams.get('limit'));
          return Promise.resolve(
            response({
              conversations: Array.from({ length: Math.min(limit, 10_000) }, (_, index) =>
                bundledConversation(`same-rate-${index}`, 100_000, 'claude-haiku-4-5'),
              ),
              matched_conversations: 100_000,
            }),
          );
        }
        return Promise.resolve(response({ conversations: [], matched_conversations: 100_000 }));
      }
      if (url.pathname === '/api/v1/metrics/tokens') {
        return Promise.resolve(response({ points: [], interval_seconds: 3600 }));
      }
      if (url.pathname === '/api/v1/conversations') {
        return Promise.resolve(response({ conversations: [], total_conversations: 0 }));
      }
      if (url.pathname === '/api.json') return new Promise<Response>(() => {});
      return Promise.resolve(response({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App />);

    await waitFor(() => expect(screen.getByText(/sessions outside this set may rank higher/)).toBeTruthy());
    const rankedLimits = fetchMock.mock.calls
      .map(([input]) => new URL(String(input), 'http://local'))
      .filter((url) => url.pathname === '/api/v1/metrics/conversations' && url.searchParams.get('order') === 'tokens')
      .map((url) => url.searchParams.get('limit'));
    const retryLimits = ['64', '512', '4096', '100000'];
    expect(rankedLimits.length).toBeGreaterThanOrEqual(retryLimits.length);
    expect(rankedLimits.every((limit, index) => limit === retryLimits[index % retryLimits.length])).toBe(true);
  });
});

describe('AnalyticsView', () => {
  it('reports the Cost/Tokens switch and re-sorts workspaces, models, and heaviest sessions', () => {
    const onChange = vi.fn();
    render(<ControlledAnalytics onChange={onChange} />);

    expect(firstAttribute('[data-model-row]', 'data-model-row')).toBe('costly-model');
    expect(firstAttribute('a[href^="/?workspace="]', 'href')).toContain('costly');
    expect(firstAttribute('[data-branch-row]', 'data-branch-row')).toBe('/worktrees/costly::');
    expect(firstAttribute('[data-session-id]', 'data-session-id')).toBe('session-costly');

    fireEvent.click(screen.getByRole('button', { name: 'Tokens' }));
    expect(onChange).toHaveBeenCalledWith('tokens');
    expect(firstAttribute('[data-model-row]', 'data-model-row')).toBe('efficient-model');
    expect(firstAttribute('a[href^="/?workspace="]', 'href')).toContain('efficient');
    expect(firstAttribute('[data-branch-row]', 'data-branch-row')).toBe('/worktrees/efficient::');
    expect(firstAttribute('[data-session-id]', 'data-session-id')).toBe('session-efficient');
  });

  it('ranks Heaviest sessions from its whole-range candidate page', () => {
    const costlyOutsidePage = conversation({
      id: 'outside-newest-page',
      title: 'Costliest outside newest page',
      token_buckets: { ...EMPTY, fresh_input: 90_000 },
      token_buckets_by_model: { 'costly-model': { ...EMPTY, fresh_input: 90_000 } },
      total_tokens: 90_000,
    });
    const ranked = [
      costlyOutsidePage,
      ...Array.from({ length: 5 }, (_, index) =>
        efficientConversation({ id: `ranked-${index}`, title: `Ranked ${index}` }),
      ),
    ];

    render(
      <AnalyticsView
        {...viewProps({
          conversations: [efficientConversation()],
          totalConversations: 3443,
          heaviestConversations: ranked,
          heaviestTotalConversations: 3443,
          heaviestRankingExact: true,
        })}
      />,
    );

    expect(firstAttribute('[data-session-id]', 'data-session-id')).toBe('outside-newest-page');
    expect(screen.getByText('top 6 of 3,443 by cost')).toBeTruthy();
    expect(screen.getByText('tokens / session · based on 1 session')).toBeTruthy();
  });

  it('refetches a token-ordered page when unseen cost can exceed sixth place', () => {
    const returned = Array.from({ length: 64 }, (_, index) =>
      efficientConversation({ id: `returned-${index}`, token_buckets: { ...EMPTY, fresh_input: 100_000 } }),
    );
    expect(heaviestCostPageNeedsMore(returned, 100, PRICES)).toBe(true);

    const proven = returned.map((row, index) =>
      index < 6
        ? conversation({ id: `high-cost-${index}`, token_buckets: { ...EMPTY, fresh_input: 1_000_000 } })
        : efficientConversation({ id: row.id, token_buckets: { ...EMPTY, fresh_input: 1 } }),
    );
    expect(heaviestCostPageNeedsMore(proven, 100, PRICES)).toBe(false);
    expect(heaviestCostRankingIsExact(proven, 100, PRICES)).toBe(true);
  });

  it('does not prove a full candidate page whose costs are incomplete', () => {
    const priced = { ...EMPTY, fresh_input: 100_000 };
    const unpriced = { ...EMPTY, output: 100_000 };
    const partial = conversation({
      token_buckets: { ...EMPTY, fresh_input: 100_000, output: 100_000 },
      token_buckets_by_model: {
        'costly-model': priced,
        'unlisted-model': unpriced,
      },
      models: ['costly-model', 'unlisted-model'],
    });

    const complete = conversation({ id: 'fully-priced' });

    expect(heaviestCostPageNeedsMore([partial, complete], 2, PRICES)).toBe(false);
    expect(heaviestCostRankingIsExact([partial, complete], 2, PRICES)).toBe(false);
  });

  it('uses the whole-range denominator when the ranked request fails', () => {
    render(
      <AnalyticsView
        {...viewProps({
          conversations: [],
          totalConversations: 3443,
          heaviestConversations: [],
          heaviestTotalConversations: null,
          heaviestRankingExact: false,
          heaviestError: 'HTTP 500',
        })}
      />,
    );

    expect(screen.getByText('0 shown of 3,443 by cost')).toBeTruthy();
    expect(screen.getByText('Failed to load ranked sessions: HTTP 500')).toBeTruthy();
  });

  it('shows a range-specific message in every data panel when the range is empty', () => {
    render(
      <AnalyticsView
        {...viewProps({
          conversations: [],
          totalConversations: 4,
          tokenPoints: [],
          heatmapPoints: [],
        })}
      />,
    );

    for (const title of [
      'Cost over time',
      'Language mix',
      'Workspaces',
      'Models',
      'Branches',
      'Merge status',
      'Sessions',
      'Heaviest sessions',
    ]) {
      const panels = screen.getAllByText(title);
      expect(
        panels.some((heading) => heading.parentElement?.parentElement?.textContent?.includes('Last 24 hours')),
      ).toBe(true);
    }
    expect(screen.getByText('No agent usage in the last 7 days.')).toBeTruthy();
  });

  it('does not treat a missing language mix as no recognized files', () => {
    render(<AnalyticsView {...viewProps()} />);

    const mix = screen.getByTestId('language-mix');
    expect(mix.textContent).toContain('Last 24 hours');
    expect(mix.textContent).not.toContain('No recognized files');
  });

  it('shows language session share and allocated cost', () => {
    const buckets = (fresh: number): TokenBuckets => ({ ...EMPTY, fresh_input: fresh });
    render(
      <AnalyticsView
        {...viewProps({
          aggregate: {
            calls: 2,
            errored: 0,
            agents: 1,
            agent_hosts: ['pi'],
            workspaces: 1,
            token_buckets: buckets(200_000),
            token_buckets_by_model: { 'costly-model': buckets(200_000) },
            models: ['costly-model'],
            language_sessions: 2,
            language_rows: [
              {
                id: 'typescript',
                name: 'TypeScript',
                sessions: 2,
                files: 3,
                token_buckets: buckets(150_000),
                token_buckets_by_model: { 'costly-model': buckets(150_000) },
              },
              {
                id: 'go',
                name: 'Go',
                sessions: 1,
                files: 1,
                token_buckets: buckets(50_000),
                token_buckets_by_model: { 'costly-model': buckets(50_000) },
              },
            ],
            language_shared: {
              id: 'shared',
              name: 'Shared / unlinked',
              sessions: 0,
              files: 0,
              token_buckets: buckets(0),
              token_buckets_by_model: {},
            },
          },
        })}
      />,
    );

    const typescript = document.querySelector('[data-language-row="typescript"]');
    const go = document.querySelector('[data-language-row="go"]');
    expect(typescript?.textContent).toContain('TypeScript');
    expect(typescript?.textContent).toContain('100%');
    expect(typescript?.textContent).toContain('$1.50');
    expect(go?.textContent).toContain('50%');
    expect(go?.textContent).toContain('$0.50');
    const mix = screen.getByTestId('language-mix');
    expect(within(mix).getByText('Share')).toBeTruthy();
    expect(within(mix).getByText('Cost')).toBeTruthy();
    expect(document.querySelector('[data-language-shared]')?.textContent).toBe('$0');
    const language = screen.getByText('Language mix');
    const merge = screen.getByText('Merge status');
    const heaviest = screen.getByText('Heaviest sessions');
    expect(heaviest.compareDocumentPosition(language) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(language.compareDocumentPosition(merge) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: /Shared \/ unlinked/ }));
    expect(screen.getByText(/Sessions with no recognized file land here in full/)).toBeTruthy();
  });

  it('switches the language mix to allocated tokens', () => {
    const buckets = (fresh: number): TokenBuckets => ({ ...EMPTY, fresh_input: fresh });
    render(
      <AnalyticsView
        {...viewProps({
          unit: 'tokens',
          aggregate: {
            calls: 1,
            errored: 0,
            agents: 1,
            agent_hosts: ['pi'],
            workspaces: 1,
            token_buckets: buckets(50_000),
            token_buckets_by_model: { 'costly-model': buckets(50_000) },
            models: ['costly-model'],
            language_sessions: 1,
            language_rows: [
              {
                id: 'go',
                name: 'Go',
                sessions: 1,
                files: 1,
                token_buckets: buckets(50_000),
                token_buckets_by_model: { 'costly-model': buckets(50_000) },
              },
            ],
            language_shared: {
              id: 'shared',
              name: 'Shared / unlinked',
              sessions: 0,
              files: 0,
              token_buckets: buckets(0),
              token_buckets_by_model: {},
            },
          },
        })}
      />,
    );

    const mix = screen.getByTestId('language-mix');
    expect(within(mix).getByText('Share')).toBeTruthy();
    expect(within(mix).getByText('Tokens')).toBeTruthy();
    expect(document.querySelector('[data-language-row="go"]')?.textContent).toContain('50k');
    expect(document.querySelector('[data-language-row="go"]')?.textContent).toContain('100%');
  });

  it('ranks branches by cost and keeps the same branch name in two workspaces apart', () => {
    render(
      <AnalyticsView
        {...viewProps({
          conversations: [
            conversation({ branch: 'main' }),
            efficientConversation({ branch: 'main' }),
            conversation({
              id: 'session-feat',
              workspace: '/worktrees/costly',
              branch: 'feat',
              token_buckets: { ...EMPTY, fresh_input: 1_000 },
              token_buckets_by_model: { 'costly-model': { ...EMPTY, fresh_input: 1_000 } },
            }),
          ],
        })}
      />,
    );

    const rows = [...document.querySelectorAll('[data-branch-row]')].map((row) => row.getAttribute('data-branch-row'));
    expect(rows).toEqual(['/worktrees/costly::main', '/worktrees/efficient::main', '/worktrees/costly::feat']);
    expect(screen.getByText('feat')).toBeTruthy();
    expect(screen.getAllByText('main')).toHaveLength(2);
  });

  it('reads branch ranking from the uncapped aggregate', () => {
    const listed = conversation({ branch: 'listed', token_buckets: { ...EMPTY, fresh_input: 1_000 } });
    render(
      <AnalyticsView
        {...viewProps({
          conversations: [listed],
          aggregate: {
            calls: 2,
            errored: 0,
            agents: 1,
            agent_hosts: ['pi'],
            workspaces: 2,
            token_buckets: { ...EMPTY, fresh_input: 400_000 },
            token_buckets_by_model: { 'costly-model': { ...EMPTY, fresh_input: 400_000 } },
            models: ['costly-model'],
            branch_rows: [
              {
                name: 'expensive',
                workspace: '/worktrees/costly',
                sessions: 1,
                token_buckets: { ...EMPTY, fresh_input: 300_000 },
                token_buckets_by_model: { 'costly-model': { ...EMPTY, fresh_input: 300_000 } },
                duration_seconds: 60,
                last_activity: listed.last_activity,
              },
              {
                name: 'listed',
                workspace: '/worktrees/costly',
                sessions: 1,
                token_buckets: { ...EMPTY, fresh_input: 1_000 },
                token_buckets_by_model: { 'costly-model': { ...EMPTY, fresh_input: 1_000 } },
                duration_seconds: 60,
                last_activity: listed.last_activity,
              },
            ],
          },
        })}
      />,
    );
    expect(firstAttribute('[data-branch-row]', 'data-branch-row')).toBe('/worktrees/costly::expensive');
  });

  it('shows git merge status from the aggregate', () => {
    const listed = conversation({ branch: 'feat' });
    render(
      <AnalyticsView
        {...viewProps({
          conversations: [listed],
          aggregate: {
            calls: 3,
            errored: 0,
            agents: 1,
            agent_hosts: ['pi'],
            workspaces: 1,
            token_buckets: listed.token_buckets,
            token_buckets_by_model: listed.token_buckets_by_model || {},
            models: listed.models,
            branch_rows: [
              {
                name: 'feat',
                workspace: '/worktrees/costly',
                sessions: 1,
                token_buckets: listed.token_buckets,
                token_buckets_by_model: listed.token_buckets_by_model || {},
                duration_seconds: 60,
                last_activity: listed.last_activity,
                merge_status: 'open',
              },
              {
                name: 'done',
                workspace: '/worktrees/costly',
                sessions: 1,
                token_buckets: { ...EMPTY, fresh_input: 10_000 },
                token_buckets_by_model: { 'costly-model': { ...EMPTY, fresh_input: 10_000 } },
                duration_seconds: 60,
                last_activity: listed.last_activity,
                merge_status: 'merged',
              },
              {
                name: 'old',
                workspace: '/worktrees/costly',
                sessions: 1,
                token_buckets: { ...EMPTY, fresh_input: 1_000 },
                token_buckets_by_model: { 'costly-model': { ...EMPTY, fresh_input: 1_000 } },
                duration_seconds: 60,
                last_activity: listed.last_activity,
                merge_status: 'closed',
              },
              {
                name: 'main',
                workspace: '/worktrees/costly',
                sessions: 1,
                token_buckets: { ...EMPTY, fresh_input: 2_000 },
                token_buckets_by_model: { 'costly-model': { ...EMPTY, fresh_input: 2_000 } },
                duration_seconds: 60,
                last_activity: listed.last_activity,
                merge_status: 'default',
              },
              {
                name: 'lost',
                workspace: '/worktrees/costly',
                sessions: 1,
                token_buckets: { ...EMPTY, fresh_input: 500 },
                token_buckets_by_model: { 'costly-model': { ...EMPTY, fresh_input: 500 } },
                duration_seconds: 60,
                last_activity: listed.last_activity,
              },
            ],
          },
        })}
      />,
    );
    expect(firstAttribute('[data-merge-status="open"]', 'data-merge-status')).toBe('open');
    expect(firstAttribute('[data-merge-status="open"]', 'title')).toBe('open');
    expect(firstAttribute('[data-merge-status="merged"]', 'title')).toBe('merged');
    expect(firstAttribute('[data-merge-status="closed"]', 'title')).toBe('closed');
    expect(document.querySelector('[data-merge-status="open"] svg')).toBeTruthy();
    expect(document.querySelector('[data-merge-status="merged"] svg')).toBeTruthy();
    expect(document.querySelector('[data-merge-status="closed"] svg')).toBeTruthy();
    expect(document.querySelector('[data-merge-status="default"] svg')).toBeTruthy();
    expect(document.querySelector('[data-merge-status="unknown"] svg')).toBeTruthy();
    expect(document.querySelector('[data-merge-status-row="default"] svg')).toBeTruthy();
    expect(document.querySelector('[data-merge-status-row="open"] svg')).toBeTruthy();
    expect(screen.getAllByTitle(/last fetch/).length).toBe(2);
    expect(
      [...document.querySelectorAll('[data-merge-status-row]')].map((row) => row.getAttribute('data-merge-status-row')),
    ).toEqual(['open', 'merged', 'default', 'closed', 'unknown']);
  });

  it('labels a pushed branch with its repo and opens its sessions by repo', () => {
    const listed = conversation({ branch: 'feat' });
    const row = {
      sessions: 1,
      token_buckets: listed.token_buckets,
      token_buckets_by_model: listed.token_buckets_by_model || {},
      duration_seconds: 60,
      last_activity: listed.last_activity,
    };
    render(
      <AnalyticsView
        {...viewProps({
          conversations: [listed],
          aggregate: {
            calls: 3,
            errored: 0,
            agents: 1,
            agent_hosts: ['pi'],
            workspaces: 1,
            token_buckets: listed.token_buckets,
            token_buckets_by_model: listed.token_buckets_by_model || {},
            models: listed.models,
            branch_rows: [
              { ...row, name: 'feat/rollout', repo: 'acme/deploy', workspace: '/src/deploy', merge_status: 'open' },
              { ...row, name: 'fix-a', repo: 'acme/elsewhere' },
            ],
          },
        })}
      />,
    );
    const pushed = document.querySelector('[data-branch-repo="acme/deploy"]') as HTMLAnchorElement;
    expect(pushed.textContent).toContain('acme/deploy');
    // Its sessions can come from any checkout, so the link names the repo
    // rather than the checkout merge status reads.
    expect(pushed.getAttribute('href')).toBe('/?repo=acme%2Fdeploy&branch=feat%2Frollout');
    expect(pushed.querySelector('[title="feat/rollout · acme/deploy · /src/deploy"]')).toBeTruthy();
    const noCheckout = document.querySelector('[data-branch-repo="acme/elsewhere"]') as HTMLAnchorElement;
    expect(noCheckout.textContent).toContain('acme/elsewhere');
    expect(noCheckout.getAttribute('href')).toBe('/?repo=acme%2Felsewhere&branch=fix-a');
  });

  it('keeps the Analytics workspace when it opens a pushed branch row', () => {
    const listed = conversation({ branch: 'feat' });
    render(
      <AnalyticsView
        {...viewProps({
          conversations: [listed],
          resultScope: { agent: null, workspace: '/src/app' },
          aggregate: {
            calls: 3,
            errored: 0,
            agents: 1,
            agent_hosts: ['pi'],
            workspaces: 1,
            token_buckets: listed.token_buckets,
            token_buckets_by_model: listed.token_buckets_by_model || {},
            models: listed.models,
            branch_rows: [
              {
                name: 'feat/rollout',
                repo: 'acme/deploy',
                workspace: '/src/deploy',
                sessions: 1,
                token_buckets: listed.token_buckets,
                token_buckets_by_model: listed.token_buckets_by_model || {},
                duration_seconds: 60,
                last_activity: listed.last_activity,
              },
            ],
          },
        })}
      />,
    );
    // The row counted only /src/app's sessions, so its link keeps that scope
    // rather than the checkout merge status reads.
    expect(document.querySelector('[data-branch-repo="acme/deploy"]')?.getAttribute('href')).toBe(
      '/?workspace=%2Fsrc%2Fapp&repo=acme%2Fdeploy&branch=feat%2Frollout',
    );
  });

  it('rolls branch spend up by git merge status', () => {
    const listed = conversation({ branch: 'feat' });
    render(
      <AnalyticsView
        {...viewProps({
          conversations: [listed],
          aggregate: {
            calls: 3,
            errored: 0,
            agents: 1,
            agent_hosts: ['pi'],
            workspaces: 1,
            token_buckets: listed.token_buckets,
            token_buckets_by_model: listed.token_buckets_by_model || {},
            models: listed.models,
            branch_rows: [
              {
                name: 'feat',
                workspace: '/worktrees/costly',
                sessions: 2,
                token_buckets: { ...EMPTY, fresh_input: 300_000 },
                token_buckets_by_model: { 'costly-model': { ...EMPTY, fresh_input: 300_000 } },
                duration_seconds: 60,
                last_activity: listed.last_activity,
                merge_status: 'open',
              },
              {
                name: 'other',
                workspace: '/worktrees/costly',
                sessions: 1,
                token_buckets: { ...EMPTY, fresh_input: 100_000 },
                token_buckets_by_model: { 'costly-model': { ...EMPTY, fresh_input: 100_000 } },
                duration_seconds: 60,
                last_activity: listed.last_activity,
                merge_status: 'open',
              },
              {
                name: 'main',
                workspace: '/worktrees/costly',
                sessions: 1,
                token_buckets: { ...EMPTY, fresh_input: 50_000 },
                token_buckets_by_model: { 'costly-model': { ...EMPTY, fresh_input: 50_000 } },
                duration_seconds: 60,
                last_activity: listed.last_activity,
                merge_status: 'default',
              },
            ],
          },
        })}
      />,
    );
    expect(
      [...document.querySelectorAll('[data-merge-status-row]')].map((row) => row.getAttribute('data-merge-status-row')),
    ).toEqual(['open', 'default']);
    expect(document.querySelector('[data-merge-status-row="open"]')?.textContent).toContain('open');
    expect(document.querySelector('[data-testid="token-mix"]')).toBeNull();
  });

  it('links branch rows to their branch and the displayed request scope', () => {
    const onOpenBranch = vi.fn();
    const onOpenWorkspace = vi.fn();
    render(
      <AnalyticsView
        {...viewProps({
          conversations: [conversation({ branch: 'feat' }), efficientConversation({ branch: '' })],
          resultScope: { agent: 'pi', since: '2026-04-11T12:00:00.000Z', before: '2026-04-12T12:00:00.000Z' },
          onOpenBranch,
          onOpenWorkspace,
        })}
      />,
    );
    const feat = document.querySelector<HTMLAnchorElement>('a[data-branch-row="/worktrees/costly::feat"]');
    const unknown = document.querySelector<HTMLAnchorElement>('a[data-branch-row="/worktrees/efficient::"]');
    const featFilters = {
      kind: 'branch',
      name: 'feat',
      workspace: '/worktrees/costly',
      agent: 'pi',
      since: '2026-04-11T12:00:00.000Z',
      before: '2026-04-12T12:00:00.000Z',
    } as const;
    expect(feat?.getAttribute('href')).toBe(branchSessionsPath(featFilters));
    expect(unknown?.getAttribute('href')).toBe(
      branchSessionsPath({ ...featFilters, name: '', workspace: '/worktrees/efficient' }),
    );
    if (!feat) throw new Error('missing feat row');
    fireEvent.click(feat, { button: 0, ctrlKey: true });
    expect(onOpenBranch).not.toHaveBeenCalled();
    fireEvent.click(feat, { button: 0 });
    expect(onOpenBranch).toHaveBeenCalledWith(featFilters);
    expect(onOpenWorkspace).not.toHaveBeenCalled();
  });

  it('keeps branch tables visible while git merge status is still loading', () => {
    const listed = conversation({ branch: 'feat' });
    render(
      <AnalyticsView
        {...viewProps({
          conversations: [listed],
          mergeLoading: true,
          aggregate: {
            calls: 1,
            errored: 0,
            agents: 1,
            agent_hosts: ['pi'],
            workspaces: 1,
            token_buckets: listed.token_buckets,
            token_buckets_by_model: listed.token_buckets_by_model || {},
            models: listed.models,
            branch_rows: [
              {
                name: 'feat',
                workspace: '/worktrees/costly',
                sessions: 1,
                token_buckets: listed.token_buckets,
                token_buckets_by_model: listed.token_buckets_by_model || {},
                duration_seconds: 60,
                last_activity: listed.last_activity,
              },
            ],
          },
        })}
      />,
    );
    expect(screen.getByTestId('branches').textContent).toContain('feat');
    expect(screen.getByTestId('branches').textContent).toContain('checking git');
    expect(firstAttribute('[data-merge-status="loading"]', 'title')).toBe('Checking git');
    expect(screen.getByTestId('merge-status').textContent).toContain('Checking git merge status');
    expect(document.querySelector('[data-merge-status-row]')).toBeNull();
  });

  it('discloses current and previous range coverage', () => {
    render(
      <AnalyticsView
        {...viewProps({
          totalConversations: 19,
          previousConversations: [conversation({ id: 'previous' })],
          previousTotalConversations: 7,
        })}
      />,
    );
    expect(screen.getByText('tokens / session · based on 2 sessions')).toBeTruthy();
    expect(screen.getByText(/Session distribution is based on 2 of 19 sessions in range/)).toBeTruthy();
    expect(screen.getByText(/Token charts and trends cover all generations in range/)).toBeTruthy();
    expect(screen.getByText(/Previous-period comparisons are unavailable: 1 of 7 sessions returned/)).toBeTruthy();
    expect(screen.queryByText(/vs previous period$/)).toBeNull();
  });

  it('uses uncapped aggregates for KPI totals and comparisons', () => {
    const aggregate: ConversationMetricsAggregate = {
      calls: 12,
      errored: 1,
      agents: 2,
      agent_hosts: ['claude-code', 'pi'],
      workspaces: 3,
      token_buckets: { ...EMPTY, fresh_input: 200_000, cache_read: 100_000 },
      token_buckets_by_model: {
        'costly-model': { ...EMPTY, fresh_input: 100_000 },
        unknown: { ...EMPTY, fresh_input: 100_000, cache_read: 100_000 },
      },
      models: ['costly-model', 'unknown'],
      workspace_rows: [
        {
          path: '/aggregate-only',
          sessions: 1,
          token_buckets: { ...EMPTY, fresh_input: 300_000 },
          token_buckets_by_model: { 'costly-model': { ...EMPTY, fresh_input: 300_000 } },
          duration_seconds: 600,
          last_activity: '2026-04-12T11:30:00Z',
        },
        {
          path: '/worktrees/costly',
          sessions: 1,
          token_buckets: { ...EMPTY, fresh_input: 100_000 },
          token_buckets_by_model: { 'costly-model': { ...EMPTY, fresh_input: 100_000 } },
          duration_seconds: 3_600,
          last_activity: '2026-04-12T11:00:00Z',
        },
        {
          path: '',
          sessions: 1,
          token_buckets: { ...EMPTY },
          token_buckets_by_model: {},
          duration_seconds: 0,
          last_activity: '2026-04-12T10:00:00Z',
        },
      ],
    };
    const previousAggregate: ConversationMetricsAggregate = {
      calls: 6,
      errored: 0,
      agents: 1,
      agent_hosts: ['pi'],
      workspaces: 1,
      token_buckets: { ...EMPTY, fresh_input: 50_000, cache_read: 50_000 },
      token_buckets_by_model: { 'costly-model': { ...EMPTY, fresh_input: 50_000, cache_read: 50_000 } },
      models: ['costly-model'],
    };
    render(
      <AnalyticsView
        {...viewProps({
          conversations: [conversation()],
          previousConversations: [conversation({ id: 'previous' })],
          aggregate,
          previousAggregate,
          facetAggregate: aggregate,
          totalConversations: 3,
          previousTotalConversations: 2,
          facetTotalConversations: 3,
        })}
      />,
    );

    const hero = screen.getByRole('heading', { name: 'Analytics' }).parentElement?.parentElement;
    expect(hero?.textContent).toContain('Sessions3');
    expect(hero?.textContent).toContain('Workspaces3');
    expect(hero?.textContent).toContain('Agents2');
    expect(screen.getByText('≥$1')).toBeTruthy();
    expect(screen.getByText('Partial estimate; unpriced usage is excluded.')).toBeTruthy();
    expect(kpiCard('Total tokens').textContent).toContain('300k');
    expect(kpiCard('Total tokens').textContent).toContain('100k avg / session');
    expect(kpiCard('Total tokens').textContent).toContain('2 models');
    expect(kpiCard('Input cache hit').textContent).toContain('33%');
    expect(kpiCard('Input cache hit').textContent).toContain('100k cache reads');
    expect(kpiCard('Model calls').textContent).toContain('12');
    expect(kpiCard('Model calls').textContent).toContain('4 avg / session');
    expect(kpiCard('Model calls').textContent).toContain('1 errored session');
    expect(document.querySelector('[data-model-row="unknown"]')).toBeTruthy();
    const aggregateOnly = document.querySelector<HTMLAnchorElement>('a[href="/?workspace=%2Faggregate-only"]');
    expect(aggregateOnly?.textContent).toContain('aggregate-only');
    expect(screen.getByTitle('Filter by workspace').textContent).toContain('3');
    expect(screen.queryByText(/Workspace options are incomplete/)).toBeNull();
    expect(
      screen.getByText(
        /KPI totals, model totals, language mix, token charts, and trends cover all generations in range/,
      ),
    ).toBeTruthy();
    expect(screen.getAllByText(/vs previous period$/)).toHaveLength(3);
  });

  it('refreshes without passing the click event into the fetch callback', () => {
    const onRefresh = vi.fn();
    render(<AnalyticsView {...viewProps({ onRefresh })} />);

    fireEvent.click(screen.getByRole('button', { name: 'Refresh analytics' }));
    expect(onRefresh).toHaveBeenCalledOnce();
    expect(onRefresh.mock.calls[0]).toEqual([]);
  });

  it('puts measure controls before filters and omits the duplicate range stat', () => {
    render(<AnalyticsView {...viewProps()} />);

    const hero = screen.getByRole('heading', { name: 'Analytics' }).parentElement?.parentElement;
    expect(hero?.textContent).not.toContain('Range');
    expect((hero?.lastElementChild as HTMLElement).style.flexWrap).toBe('wrap');

    const measure = screen.getByRole('group', { name: 'Measure in' });
    const refresh = screen.getByRole('button', { name: 'Refresh analytics' });
    const workspace = screen.getByTitle('Filter by workspace');
    const range = screen.getByTitle('Time range');
    expect(measure.compareDocumentPosition(workspace) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(workspace.compareDocumentPosition(range) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(range.compareDocumentPosition(refresh) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it('offers last 30 days between 7 and 90 days', () => {
    render(<AnalyticsView {...viewProps()} />);

    fireEvent.click(screen.getByTitle('Time range'));
    const seven = screen.getByRole('button', { name: 'Last 7 days' });
    const thirty = screen.getByRole('button', { name: 'Last 30 days' });
    const ninety = screen.getByRole('button', { name: 'Last 90 days' });
    expect(seven.compareDocumentPosition(thirty) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(thirty.compareDocumentPosition(ninety) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it('keeps the Overview workspace copy unchanged', () => {
    render(<AnalyticsView {...viewProps()} />);

    fireEvent.click(screen.getByTitle('Filter by workspace'));
    expect(screen.getByRole('option', { name: /^All workspaces \d/ })).toBeTruthy();
    expect(screen.queryByText(/workspaces with tool calls/)).toBeNull();
  });

  it('keeps session rows as real anchors and intercepts only plain clicks', () => {
    const onOpenConversation = vi.fn();
    render(<AnalyticsView {...viewProps({ onOpenConversation })} />);
    const link = document.querySelector<HTMLAnchorElement>('a[data-session-id="session-costly"]');
    expect(link?.getAttribute('href')).toBe('/conversations/session-costly');

    if (!link) throw new Error('missing heaviest-session link');
    fireEvent.click(link, { button: 0 });
    expect(onOpenConversation).toHaveBeenCalledWith({ id: 'session-costly' });

    onOpenConversation.mockClear();
    document.addEventListener('click', (event) => event.preventDefault(), { once: true });
    fireEvent.click(link, { button: 0, metaKey: true });
    expect(onOpenConversation).not.toHaveBeenCalled();
  });

  it('keeps the unknown workspace distinct in workspace links', () => {
    render(<AnalyticsView {...viewProps({ conversations: [conversation({ workspace: '' })] })} />);
    expect(document.querySelector('a[href="/?workspace="]')).toBeTruthy();
  });

  it('reads every workspace facet option from the uncapped aggregate', () => {
    const selected = conversation({ workspace: '/outside/page' });
    render(
      <AnalyticsView
        {...viewProps({
          conversations: [selected],
          aggregate: {
            calls: 1,
            errored: 0,
            agents: 1,
            agent_hosts: selected.agents,
            workspaces: 1,
            token_buckets: selected.token_buckets,
            token_buckets_by_model: selected.token_buckets_by_model || {},
            models: selected.models,
            workspace_rows: [
              {
                path: '/outside/page',
                sessions: 1,
                token_buckets: selected.token_buckets,
                token_buckets_by_model: selected.token_buckets_by_model || {},
                duration_seconds: 3_600,
                last_activity: selected.last_activity,
              },
            ],
          },
          facetAggregate: {
            calls: 19,
            errored: 0,
            agents: 1,
            agent_hosts: selected.agents,
            workspaces: 3,
            token_buckets: selected.token_buckets,
            token_buckets_by_model: selected.token_buckets_by_model || {},
            models: selected.models,
            workspace_rows: ['/worktrees/costly', '/worktrees/efficient', '/outside/page'].map((path) => ({
              path,
              sessions: path === '/outside/page' ? 1 : 9,
              token_buckets: { ...EMPTY },
              token_buckets_by_model: {},
              duration_seconds: 0,
              last_activity: selected.last_activity,
            })),
          },
          totalConversations: 1,
          workspace: '/outside/page',
          facetTotalConversations: 19,
        })}
      />,
    );
    expect(screen.queryByText(/Workspace options are incomplete/)).toBeNull();
    const workspaceFilter = screen.getByTitle('Filter by workspace');
    expect(workspaceFilter.textContent).toContain('1/3');
    fireEvent.click(workspaceFilter);
    expect(screen.queryByText(/listed sessions/)).toBeNull();
  });

  it.each([
    { agentOptions: undefined, agent: 'all', expected: ['All agents', 'pi'] },
    { agentOptions: ['pi', 'claude-code'], agent: 'pi', expected: ['All agents', 'claude-code', 'pi'] },
    { agentOptions: [], agent: 'all', expected: ['All agents'] },
    { agentOptions: [], agent: 'codex', expected: ['All agents', 'codex'] },
  ])('lists workspace-scoped agent options: %j', ({ agentOptions, agent, expected }) => {
    const selected = conversation();
    const aggregate = (hosts: string[]): ConversationMetricsAggregate => ({
      calls: 1,
      errored: 0,
      agents: hosts.length,
      agent_hosts: hosts,
      workspaces: 1,
      token_buckets: selected.token_buckets,
      token_buckets_by_model: selected.token_buckets_by_model || {},
      models: selected.models,
    });
    render(
      <AnalyticsView
        {...viewProps({
          conversations: [selected],
          aggregate: aggregate(['pi']),
          facetAggregate: aggregate(['codex', 'pi']),
          workspace: '/worktrees/costly',
          agentOptions,
          agent,
        })}
      />,
    );
    fireEvent.click(screen.getByTitle('Filter by agent'));
    expect(screen.getAllByRole('option').map((option) => option.textContent)).toEqual(expected);
  });

  it('labels capped workspace fallback options as incomplete', () => {
    render(
      <AnalyticsView
        {...viewProps({
          facetConversations: [conversation(), efficientConversation()],
          facetAggregate: null,
          facetTotalConversations: 3443,
        })}
      />,
    );

    expect(screen.getByText('Options cover 2 of 3,443 sessions in range.')).toBeTruthy();
    fireEvent.click(screen.getByTitle('Filter by workspace'));
    expect(screen.getByRole('option', { name: /All workspaces 3,443/ })).toBeTruthy();
  });

  it('draws the model-call trend from generation points, including calls without tokens', () => {
    const emptyPoint = { ...EMPTY, model: 'costly-model' };
    render(
      <AnalyticsView
        {...viewProps({
          conversations: [conversation({ calls: 7 })],
          totalConversations: 1,
          tokenPoints: [
            point({ ...emptyPoint, t: new Date(NOW - 18 * 60 * 60 * 1000).toISOString(), calls: 2 }),
            point({ ...emptyPoint, t: new Date(NOW - 6 * 60 * 60 * 1000).toISOString(), calls: 5 }),
          ],
          tokenIntervalMs: 12 * 60 * 60 * 1000,
        })}
      />,
    );

    const bars = kpiCard('Model calls').querySelectorAll<HTMLElement>('[data-spark-key]');
    expect(bars).toHaveLength(2);
    expect([...bars].map((bar) => bar.style.height)).toEqual(['40%', '100%']);
  });

  it('builds usage trends from generation points', () => {
    const early = NOW - 20 * 60 * 60 * 1000;
    render(
      <AnalyticsView
        {...viewProps({
          conversations: [conversation()],
          totalConversations: 1,
          tokenPoints: [point({ t: new Date(early).toISOString() })],
          tokenIntervalMs: 12 * 60 * 60 * 1000,
        })}
      />,
    );
    const costBar = document.querySelector('[data-spark-key][data-cost-status="complete"]');
    expect(Number(costBar?.getAttribute('data-spark-key'))).toBeLessThan(NOW - 10 * 60 * 60 * 1000);
    const sparkKeys = new Set(
      [...document.querySelectorAll('[data-spark-key]')].map((element) => element.getAttribute('data-spark-key')),
    );
    expect(sparkKeys.size).toBe(2);
  });

  it('states the comparison period on KPI deltas', () => {
    const current = conversation({ token_buckets: { ...EMPTY, fresh_input: 49, cache_read: 51 } });
    const previous = conversation({
      id: 'previous-costly',
      token_buckets: { ...EMPTY, fresh_input: 50, cache_read: 50 },
    });
    render(
      <AnalyticsView
        {...viewProps({
          conversations: [current],
          totalConversations: 1,
          previousConversations: [previous],
          previousTotalConversations: 1,
        })}
      />,
    );
    expect(screen.getAllByText(/vs previous period$/).length).toBeGreaterThanOrEqual(3);
    expect(screen.getByText('+1 pt vs previous period')).toBeTruthy();
  });

  it('labels model rates and session-shape boundaries precisely', () => {
    const exact = conversation({
      id: 'exact-10m',
      token_buckets: { ...EMPTY, fresh_input: 10_000_000 },
      token_buckets_by_model: { 'costly-model': { ...EMPTY, fresh_input: 10_000_000 } },
    });
    render(<AnalyticsView {...viewProps({ conversations: [exact] })} />);
    expect(screen.getByText('estimated blended cost per 1M tokens')).toBeTruthy();
    expect(screen.getByText('Estimated model cost divided by all recorded tokens.')).toBeTruthy();
    expect(document.querySelector('[data-shape-bucket="over-10m"]')?.getAttribute('data-shape-count')).toBe('1');
  });

  it('exposes browser-local heatmap values to keyboard users', () => {
    const heatPoint = point();
    const { rerender } = render(<AnalyticsView {...viewProps({ unit: 'tokens', heatmapPoints: [heatPoint] })} />);
    const date = new Date(heatPoint.t);
    const days = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'];
    const label = `${days[date.getDay()]} ${String(date.getHours()).padStart(2, '0')}:00 local`;
    const cell = screen.getByRole('button', { name: `${label}, 190k tokens` });
    expect(cell.getAttribute('title')).toBe(`${label} · 190k tokens`);
    cell.focus();
    expect(document.activeElement).toBe(cell);
    fireEvent.focus(cell);
    expect(screen.getByText(`${label} · 190k tokens`)).toBeTruthy();
    expect(screen.getByText('Usage')).toBeTruthy();
    expect(screen.getByText('last 7 days · browser-local time')).toBeTruthy();

    rerender(<AnalyticsView {...viewProps({ unit: 'cost', heatmapPoints: [heatPoint] })} />);
    const costCell = screen.getByRole('button', { name: `${label}, $1.66` });
    expect(costCell.getAttribute('aria-pressed')).toBe('true');
    expect(screen.getByText(`${label} · $1.66`)).toBeTruthy();
    expect(screen.queryByText(`${label} · 190k tokens`)).toBeNull();
  });

  it('shows heatmap loading and source-specific failures', () => {
    const { rerender } = render(
      <AnalyticsView
        {...viewProps({
          heatmapPoints: [],
          heatmapLoading: true,
        })}
      />,
    );
    expect(screen.getByText('Loading agent usage…')).toBeTruthy();

    rerender(<AnalyticsView {...viewProps({ heatmapPoints: [], heatmapError: 'HTTP 500', tokenError: 'HTTP 503' })} />);
    expect(screen.getByText('Failed to load agent usage: HTTP 500')).toBeTruthy();
    expect(screen.getByText('Token usage did not refresh')).toBeTruthy();
    expect(screen.getByText('HTTP 503')).toBeTruthy();
  });

  it('marks unpriced cost as unknown instead of zero', () => {
    const unknownPoint = point({ model: 'unknown' });
    const unknownConversation = conversation({
      models: ['unknown'],
      token_buckets_by_model: { unknown: unknownPoint },
    });
    render(
      <AnalyticsView
        {...viewProps({
          conversations: [unknownConversation],
          tokenPoints: [unknownPoint],
          heatmapPoints: [unknownPoint],
          prices: {},
        })}
      />,
    );
    const date = new Date(unknownPoint.t);
    const days = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'];
    const label = `${days[date.getDay()]} ${String(date.getHours()).padStart(2, '0')}:00 local`;
    const unknownCell = screen.getByRole('button', { name: `${label}, —` });
    expect(unknownCell.getAttribute('data-cost-status')).toBe('unknown');
    expect(document.querySelector('g[data-cost-status="unknown"]')).toBeTruthy();
    expect(document.querySelector('[data-bar-unit="cost"]')).toBeNull();
    expect(screen.getByText('No priced model usage in this range.')).toBeTruthy();
  });

  it('keeps exact non-cost deltas when spend is incomplete', () => {
    const current = conversation({
      token_buckets_by_model: {
        'costly-model': { ...EMPTY, fresh_input: 50_000 },
        unknown: { ...EMPTY, fresh_input: 50_000 },
      },
    });
    const previous = conversation({
      id: 'previous',
      calls: 4,
      token_buckets: { ...EMPTY, fresh_input: 50_000 },
      token_buckets_by_model: { unknown: { ...EMPTY, fresh_input: 50_000 } },
    });
    render(
      <AnalyticsView
        {...viewProps({
          conversations: [current],
          facetConversations: [current],
          totalConversations: 1,
          previousConversations: [previous],
          previousTotalConversations: 1,
        })}
      />,
    );
    expect(screen.getAllByText(/vs previous period$/)).toHaveLength(3);
    expect(screen.getByText('Partial estimate; unpriced usage is excluded.')).toBeTruthy();
  });

  it('marks mixed priced and unpriced cost as a partial estimate', () => {
    const mixed = conversation({
      token_buckets_by_model: {
        'costly-model': { ...EMPTY, fresh_input: 100_000 },
        unknown: { ...EMPTY, fresh_input: 100_000 },
      },
    });
    render(<AnalyticsView {...viewProps({ conversations: [mixed] })} />);
    expect(screen.getAllByText(/≥/).length).toBeGreaterThan(0);
    expect(screen.getByText('Partial estimate; unpriced usage is excluded.')).toBeTruthy();
  });
});

describe('AnalyticsChart', () => {
  function renderChart(unit: AnalyticsUnit, overrides: Partial<React.ComponentProps<typeof AnalyticsChart>> = {}) {
    const onOpenBucket = vi.fn();
    render(
      <AnalyticsChart
        points={[point()]}
        tokenIntervalMs={3_600_000}
        unit={unit}
        timeRange="24h"
        hiddenSeries={new Set()}
        onToggleSeries={vi.fn()}
        onOpenBucket={onOpenBucket}
        now={NOW}
        prices={PRICES}
        {...overrides}
      />,
    );
    return onOpenBucket;
  }

  it('switches the title and uses one cost bar or stacked TOKEN_SERIES bars', () => {
    const costRender = renderChart('cost');
    expect(screen.getAllByText('Cost over time').length).toBe(1);
    expect(document.querySelectorAll('[data-bar-unit="cost"]')).toHaveLength(1);
    expect(document.querySelector('[data-series]')).toBeNull();
    const costLine = document.querySelector('[data-secondary-series="tokens"]');
    expect(costLine?.getAttribute('vector-effect')).toBe('non-scaling-stroke');
    cleanup();

    renderChart('tokens');
    expect(screen.getAllByText('Tokens over time').length).toBe(1);
    expect(document.querySelector('[data-series="fresh_input"]')).toBeTruthy();
    expect(document.querySelector('[data-series="cache_read"]')).toBeTruthy();
    expect(document.querySelector('[data-series="cache_write"]')).toBeTruthy();
    expect(document.querySelector('[data-series="output"]')).toBeTruthy();
    expect(document.querySelector('[data-series="reasoning"]')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Input' }).getAttribute('aria-pressed')).toBe('true');
    expect(document.querySelector('[data-secondary-series="cost"]')?.getAttribute('vector-effect')).toBe(
      'non-scaling-stroke',
    );
    expect(costRender).not.toHaveBeenCalled();
  });

  it('omits partial cost from the secondary line', () => {
    renderChart('tokens', {
      points: [point(), point({ model: 'unknown', fresh_input: 20_000 })],
    });
    const partial = document.querySelector('g[data-cost-status="partial"]');
    const partialX = partial?.getAttribute('data-line-x');
    const linePoints = [...document.querySelectorAll('[data-secondary-series="cost"]')]
      .flatMap((line) => (line.getAttribute('points') || '').split(' '))
      .filter(Boolean);
    expect(partialX).toBeTruthy();
    expect(linePoints.some((pointValue) => pointValue.startsWith(`${partialX},`))).toBe(false);
    expect(screen.getByText('Estimated cost · partial buckets omitted')).toBeTruthy();
  });

  it('labels a free model cost axis as zero', () => {
    renderChart('cost', {
      prices: { free: { input: 0, output: 0 } },
      points: [point({ model: 'free' })],
    });
    expect(screen.getAllByText('$0').length).toBeGreaterThanOrEqual(3);
    expect(screen.queryByText('<$0.01')).toBeNull();
  });

  it('keeps the first snapped bucket in a long range', () => {
    const interval = 7 * 24 * 60 * 60 * 1000;
    const start = Math.floor((NOW - 90 * 24 * 60 * 60 * 1000) / interval) * interval;
    renderChart('tokens', {
      timeRange: '90d',
      tokenIntervalMs: interval,
      points: [
        point({
          t: new Date(start).toISOString(),
          fresh_input: 321_000,
          cache_read: 0,
          cache_write: 0,
          output: 0,
          reasoning: 0,
        }),
      ],
    });
    expect(screen.getByRole('button', { name: /321k tokens.*Open this time bucket/ })).toBeTruthy();
  });

  it('ignores calls without tokens when deriving an all-range usage grid', () => {
    renderChart('tokens', { timeRange: 'all' });
    const expectedBuckets = document.querySelectorAll('g[data-line-x]').length;
    cleanup();

    renderChart('tokens', {
      timeRange: 'all',
      points: [point(), point({ ...EMPTY, calls: 1, t: '2020-01-01T00:00:00Z', model: 'old-tokenless-model' })],
    });
    expect(document.querySelectorAll('g[data-line-x]')).toHaveLength(expectedBuckets);
  });

  it.each([
    {
      name: 'complete',
      points: [point()],
      status: 'complete',
      expected: 'estimated cost $1.66',
    },
    {
      name: 'partial',
      points: [point(), point({ model: 'unknown', fresh_input: 20_000 })],
      status: 'partial',
      expected: 'estimated cost ≥$1.66; unpriced usage excluded',
    },
    {
      name: 'unknown',
      points: [point({ model: 'unknown' })],
      status: 'unknown',
      expected: 'estimated cost unavailable',
    },
  ])('shows $name cost when every token series is hidden', ({ points, status, expected }) => {
    renderChart('cost', {
      points,
      hiddenSeries: new Set(Object.keys(EMPTY) as Array<keyof TokenBuckets>),
    });
    const bucket = document.querySelector(`button[data-cost-status="${status}"]`);
    if (!bucket) throw new Error(`missing ${status} cost bucket`);

    fireEvent.mouseEnter(bucket);

    const tooltip = screen.getByRole('tooltip');
    expect(tooltip.textContent).toContain(expected);
    expect(tooltip.textContent).not.toContain('0 tok');
  });

  it('opens chart buckets with mouse and keyboard', () => {
    const onOpenBucket = renderChart('tokens');
    const bucket = screen
      .getAllByRole('button', { name: /Open this time bucket/ })
      .find((button) => button.getAttribute('aria-label')?.includes('190k'));
    if (!bucket) throw new Error('missing populated chart bucket');

    fireEvent.click(bucket);
    expect(onOpenBucket).toHaveBeenCalledTimes(1);

    fireEvent.keyDown(bucket, { key: 'Enter' });
    expect(onOpenBucket).toHaveBeenCalledTimes(2);
    expect(onOpenBucket.mock.calls[1]?.[0]).toMatchObject({ start: expect.any(Number), end: expect.any(Number) });
  });
});

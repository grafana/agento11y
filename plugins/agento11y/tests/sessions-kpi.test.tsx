import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../internal/local/web/src/app';
import { chartBucketMs, ESTIMATED_COST_TOOLTIP } from '../internal/local/web/src/formatters';
import type { ConversationSummary, ModelPrices, TokenBuckets } from '../internal/local/web/src/types';
import { aggregate, EMPTY_BUCKETS, metricsResponse, response } from './fixtures';

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  window.history.replaceState({}, '', '/');
});

const PRICES: ModelPrices = {
  'costly-model': { input: 10, output: 20, cache_read: 1, cache_write: 12.5 },
  'a-cheap': { input: 1, output: 1 },
  'z-pricey': { input: 100, output: 100 },
};

// The price catalog is fetched once per module, so the tests seed its cache
// instead of racing the models.dev request.
function stubLocalStorage(entries: [string, string][] = []) {
  const stored = new Map<string, string>([
    ['sigil.modelPrices.v1', JSON.stringify({ at: Date.now(), map: PRICES })],
    ...entries,
  ]);
  vi.stubGlobal('localStorage', {
    getItem: (key: string) => stored.get(key) ?? null,
    setItem: (key: string, value: string) => stored.set(key, value),
    removeItem: (key: string) => stored.delete(key),
  });
  return stored;
}

function conversation(overrides: Partial<ConversationSummary> = {}): ConversationSummary {
  const buckets: TokenBuckets = overrides.token_buckets || { ...EMPTY_BUCKETS, fresh_input: 100_000 };
  return {
    id: 'session-1',
    title: 'One returned row',
    started_at: new Date(Date.now() - 2 * 60 * 60 * 1000).toISOString(),
    last_activity: new Date(Date.now() - 60 * 60 * 1000).toISOString(),
    calls: 4,
    input_tokens: buckets.fresh_input,
    output_tokens: buckets.output,
    total_tokens: Object.values(buckets).reduce((sum, value) => sum + value, 0),
    token_buckets: buckets,
    token_buckets_by_model: { 'costly-model': buckets },
    agents: ['pi'],
    models: ['costly-model'],
    status: 'ok',
    workspace: '/repo',
    ...overrides,
  };
}

function kpiCard(label: string): HTMLElement {
  const card = screen
    .getAllByText(label)
    .map((node) => node.parentElement)
    .find((parent) => parent?.textContent?.startsWith(label) && parent.querySelector('span span'));
  if (!card) throw new Error(`missing ${label} KPI tile`);
  return card as HTMLElement;
}

function lastRequest(fetchMock: ReturnType<typeof vi.fn>, pathname: string): URL | undefined {
  return fetchMock.mock.calls
    .map((call) => new URL(String(call[0]), 'http://localhost'))
    .filter((url) => url.pathname === pathname)
    .at(-1);
}

describe('Sessions headline numbers', () => {
  it('uses the aggregate and the matched count, not the returned page', async () => {
    stubLocalStorage();
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = String(input);
      if (url.startsWith('/api/v1/metrics/conversations?')) {
        return Promise.resolve(
          response(
            metricsResponse({
              matched_conversations: 3441,
              aggregate: aggregate({
                calls: 6882,
                errored: 344,
                agents: 4,
                agent_hosts: ['claude-code', 'pi'],
                workspaces: 37,
                token_buckets: { ...EMPTY_BUCKETS, fresh_input: 200_000, cache_read: 100_000 },
                token_buckets_by_model: {
                  'costly-model': { ...EMPTY_BUCKETS, fresh_input: 200_000 },
                  'other-model': { ...EMPTY_BUCKETS, cache_read: 100_000 },
                },
                models: ['costly-model', 'other-model'],
              }),
            }),
          ),
        );
      }
      if (url.startsWith('/api/v1/conversations?')) {
        return Promise.resolve(response({ conversations: [conversation()], total_conversations: 9000 }));
      }
      if (url.startsWith('/api/v1/metrics/tokens')) {
        return Promise.resolve(response({ points: [], interval_seconds: 3600 }));
      }
      return Promise.resolve(response({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App />);

    await waitFor(() => expect(kpiCard('Sessions').textContent).toContain('3441'));
    expect(kpiCard('Total tokens').textContent).toContain('300k');
    expect(kpiCard('Total tokens').textContent).toContain('2 models');
    expect(kpiCard('Model calls').textContent).toContain('6882');
    expect(kpiCard('Model calls').textContent).toContain('2 avg / session');
    expect(kpiCard('Errored sessions').textContent).toContain('344');
    // 200k fresh input at $10/Mtok.
    expect(kpiCard('Cost').textContent).toContain('$2');
    expect(kpiCard('Cost').textContent).toContain('unpriced usage excluded');
    expect(kpiCard('Cost').textContent).not.toContain('avg / session');
    expect(kpiCard('Input cache hit').textContent).toContain('33%');

    fireEvent.click(screen.getByTitle('Filter by agent'));
    expect(screen.getByRole('option', { name: 'claude-code' })).toBeTruthy();
    fireEvent.click(screen.getByTitle('Filter by agent'));
    fireEvent.click(screen.getByTitle('Filter by model'));
    expect(screen.getByRole('option', { name: 'other-model' })).toBeTruthy();

    const hero = screen.getByRole('heading', { name: 'Sessions' }).parentElement?.parentElement;
    expect(hero?.textContent).toContain('Workspaces37');
    expect(hero?.textContent).toContain('Agents4');

    const sampling = screen.getByText('Session row and total counts differ').parentElement;
    expect(sampling?.textContent).toContain('Rows returned: 1.');
    expect(sampling?.textContent).toContain('Sessions covered by totals: 3441.');
    expect(sampling?.textContent).toContain('lifetime cost, tokens, and duration');
  });

  it('renders no sampling notice when the page holds every match', async () => {
    stubLocalStorage();
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = String(input);
      if (url.startsWith('/api/v1/metrics/conversations?')) {
        return Promise.resolve(response(metricsResponse({ matched_conversations: 1 })));
      }
      if (url.startsWith('/api/v1/conversations?')) {
        return Promise.resolve(response({ conversations: [conversation()], total_conversations: 1 }));
      }
      if (url.startsWith('/api/v1/metrics/tokens')) {
        return Promise.resolve(response({ points: [], interval_seconds: 3600 }));
      }
      return Promise.resolve(response({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App />);

    await waitFor(() => expect(kpiCard('Sessions').textContent).toContain('1'));
    expect(screen.queryByText('Session row and total counts differ')).toBeNull();
    // With zero usage and no model to price, the cost sublabel remains
    // "estimated" instead of reporting excluded usage.
    expect(kpiCard('Cost').textContent).toContain('estimated');
  });

  it('keeps an exact-scoped row at the rolling range boundary', async () => {
    stubLocalStorage();
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = String(input);
      if (url.startsWith('/api/v1/metrics/conversations?')) {
        return Promise.resolve(response(metricsResponse({ matched_conversations: 1 })));
      }
      if (url.startsWith('/api/v1/conversations?')) {
        const since = new URL(url, 'http://localhost').searchParams.get('since');
        if (!since) throw new Error('missing exact lower bound');
        const edge = conversation({ id: 'session-edge', title: 'Boundary session', last_activity: since });
        // Delay the response so a newly computed rolling lower bound would
        // move past the fixed since value sent with the request.
        return new Promise<Response>((resolve) =>
          setTimeout(() => resolve(response({ conversations: [edge], total_conversations: 1 })), 5),
        );
      }
      if (url.startsWith('/api/v1/metrics/tokens')) {
        return Promise.resolve(response({ points: [], interval_seconds: 3600 }));
      }
      return Promise.resolve(response({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App />);

    await waitFor(() => expect(document.querySelector('a[href="/conversations/session-edge"]')).toBeTruthy());
    expect(screen.queryByText(/No sessions in/)).toBeNull();
  });

  it('scopes workspace deep links without dropping sibling options', async () => {
    window.history.replaceState({}, '', '/?workspace=%2Frepo');
    stubLocalStorage();
    const sibling = conversation({ id: 'session-2', title: 'Sibling workspace', workspace: '/other' });
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = String(input);
      if (url.startsWith('/api/v1/metrics/conversations?')) {
        const scoped = new URL(url, 'http://localhost').searchParams.get('workspace') === '/repo';
        return Promise.resolve(response(metricsResponse({ matched_conversations: scoped ? 12 : 3441 })));
      }
      if (url.startsWith('/api/v1/conversations?')) {
        const scoped = new URL(url, 'http://localhost').searchParams.get('workspace') === '/repo';
        return Promise.resolve(
          response({ conversations: scoped ? [conversation()] : [conversation(), sibling], total_conversations: 9000 }),
        );
      }
      if (url.startsWith('/api/v1/metrics/tokens')) {
        return Promise.resolve(response({ points: [], interval_seconds: 3600 }));
      }
      return Promise.resolve(response({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App />);
    await waitFor(() => expect(kpiCard('Sessions').textContent).toContain('12'));
    expect(lastRequest(fetchMock, '/api/v1/conversations')?.searchParams.get('workspace')).toBe('/repo');
    expect(lastRequest(fetchMock, '/api/v1/metrics/conversations')?.searchParams.get('workspace')).toBe('/repo');
    expect(lastRequest(fetchMock, '/api/v1/metrics/tokens')?.searchParams.get('workspace')).toBe('/repo');

    fireEvent.click(screen.getByTitle('Filter by workspace'));
    expect(screen.getByRole('option', { name: /other/ })).toBeTruthy();
  });

  it('renders no tiles and no substitute numbers when the metrics request fails', async () => {
    stubLocalStorage();
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = String(input);
      if (url.startsWith('/api/v1/metrics/conversations?')) {
        return Promise.resolve({
          ok: false,
          status: 404,
          json: () => Promise.resolve({}),
          text: () => Promise.resolve('no such endpoint'),
        } as Response);
      }
      if (url.startsWith('/api/v1/conversations?')) {
        return Promise.resolve(response({ conversations: [conversation()], total_conversations: 1 }));
      }
      if (url.startsWith('/api/v1/metrics/tokens')) {
        return Promise.resolve(response({ points: [], interval_seconds: 3600 }));
      }
      return Promise.resolve(response({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App />);

    await screen.findByText('Failed to load session totals');
    expect(screen.getByText('no such endpoint')).toBeTruthy();
    expect(screen.queryByText('Total tokens')).toBeNull();
    expect(screen.queryByText('Input cache hit')).toBeNull();
  });

  it('shows the filter empty state when workspace and status facets match nothing', async () => {
    window.history.replaceState({}, '', '/?workspace=%2Frepo');
    stubLocalStorage();
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = String(input);
      if (url.startsWith('/api/v1/metrics/conversations?')) {
        const matched = new URL(url, 'http://localhost').searchParams.has('subagents') ? 92 : 3441;
        return Promise.resolve(
          response(metricsResponse({ matched_conversations: matched, aggregate: aggregate({ calls: matched }) })),
        );
      }
      if (url.startsWith('/api/v1/conversations?')) {
        const facetted = new URL(url, 'http://localhost').searchParams.has('subagents');
        return Promise.resolve(
          response({ conversations: facetted ? [] : [conversation()], total_conversations: 9000 }),
        );
      }
      if (url.startsWith('/api/v1/metrics/tokens')) {
        return Promise.resolve(response({ points: [], interval_seconds: 3600 }));
      }
      return Promise.resolve(response({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App />);
    await waitFor(() => expect(kpiCard('Sessions').textContent).toContain('3441'));

    fireEvent.click(screen.getByTitle('Filter by status'));
    fireEvent.click(screen.getByRole('option', { name: 'Has subagents' }));

    await waitFor(() => expect(kpiCard('Sessions').textContent).toContain('92'));
    expect(lastRequest(fetchMock, '/api/v1/conversations')?.searchParams.get('workspace')).toBe('/repo');
    expect(lastRequest(fetchMock, '/api/v1/conversations')?.searchParams.get('subagents')).toBe('1');
    expect(lastRequest(fetchMock, '/api/v1/metrics/conversations')?.searchParams.get('workspace')).toBe('/repo');
    expect(lastRequest(fetchMock, '/api/v1/metrics/conversations')?.searchParams.get('subagents')).toBe('1');
    expect(screen.getByText('No sessions match the current filters.')).toBeTruthy();
    expect(screen.queryByText('No sessions in this range.')).toBeNull();
  });
});

describe('Sessions per-model cost', () => {
  it('prices a mixed-model session per model in the row and in the workspace totals', async () => {
    stubLocalStorage();
    const empty = { ...EMPTY_BUCKETS };
    const mixed = conversation({
      id: 'mixed',
      models: ['a-cheap', 'z-pricey'],
      token_buckets: { ...empty, fresh_input: 2e6 },
      token_buckets_by_model: {
        'a-cheap': { ...empty, fresh_input: 1e6 },
        'z-pricey': { ...empty, fresh_input: 1e6 },
      },
    });
    const single = conversation({
      id: 'single',
      workspace: '/other',
      models: ['costly-model'],
      token_buckets: { ...empty, fresh_input: 5e6 },
      token_buckets_by_model: { 'costly-model': { ...empty, fresh_input: 5e6 } },
    });
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = String(input);
      if (url.startsWith('/api/v1/metrics/conversations?')) {
        return Promise.resolve(response(metricsResponse({ matched_conversations: 2 })));
      }
      if (url.startsWith('/api/v1/conversations?')) {
        return Promise.resolve(response({ conversations: [mixed, single], total_conversations: 2 }));
      }
      if (url.startsWith('/api/v1/metrics/tokens')) {
        return Promise.resolve(response({ points: [], interval_seconds: 3600 }));
      }
      return Promise.resolve(response({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App />);

    // $101, not the $2 that pricing 2M tokens at the alphabetically first
    // model would give.
    const costCells = await waitFor(() => {
      const cells = screen.getAllByTitle(ESTIMATED_COST_TOOLTIP);
      expect(cells.length).toBeGreaterThan(0);
      return cells;
    });
    expect(costCells.map((cell) => cell.textContent)).toContain('$101');

    // The cost sort key reads the same per-model figure, so the mixed-model
    // session outranks a $50 one it would lose to at models[0] rates.
    fireEvent.click(screen.getByTitle('Sort by cost'));
    await waitFor(() =>
      expect(
        [...document.querySelectorAll('a[href^="/conversations/"]')].map((row) => row.getAttribute('href')),
      ).toEqual(['/conversations/mixed', '/conversations/single']),
    );

    fireEvent.click(screen.getByTitle('Group sessions'));
    fireEvent.click(screen.getByRole('option', { name: 'Workspace' }));
    const groupHeader = await waitFor(() => {
      const header = screen
        .getAllByTitle('/repo')
        .map((node) => node.closest('button[aria-expanded]'))
        .find((node) => node != null);
      expect(header).toBeTruthy();
      return header as HTMLElement;
    });
    expect(groupHeader.textContent).toContain('$101');

    fireEvent.click(screen.getByTitle('Filter by workspace'));
    expect(screen.getByRole('option', { name: /All workspaces/ }).textContent).toContain('$151');
    expect(screen.getByRole('option', { name: /repo/ }).textContent).toContain('$101');
  });
});

const SESSION_ENDPOINTS = ['/api/v1/conversations', '/api/v1/metrics/conversations', '/api/v1/metrics/tokens'];
const DAY_MS = 24 * 60 * 60 * 1000;

function requestsAfter(fetchMock: ReturnType<typeof vi.fn>, start: number, pathname: string): URL[] {
  return fetchMock.mock.calls
    .slice(start)
    .map((call) => new URL(String(call[0]), 'http://localhost'))
    .filter((url) => url.pathname === pathname);
}

type TokenHandler = (url: URL) => Promise<Response>;

// scopedFetch answers the three Sessions requests. The token handler can hold
// a response back to test ordering.
function scopedFetch(tokens?: TokenHandler) {
  return vi.fn((input: RequestInfo | URL) => {
    const url = new URL(String(input), 'http://localhost');
    if (url.pathname === '/api/v1/metrics/conversations') {
      return Promise.resolve(
        response(
          metricsResponse({
            matched_conversations: 1,
            aggregate: aggregate({ agent_hosts: ['codex', 'pi'], models: ['costly-model', 'other-model'] }),
          }),
        ),
      );
    }
    if (url.pathname === '/api/v1/conversations') {
      return Promise.resolve(response({ conversations: [conversation()], total_conversations: 1 }));
    }
    if (url.pathname === '/api/v1/metrics/tokens') {
      if (tokens) return tokens(url);
      return Promise.resolve(response({ points: [], interval_seconds: 3600, session_facets_applied: true }));
    }
    return Promise.resolve(response({}));
  });
}

// Facet options come from the totals of the current scope, so they return
// only after the previous choice's totals land.
async function chooseOption(title: string, option: string) {
  await waitFor(() => {
    if (!screen.queryByRole('option', { name: option })) fireEvent.click(screen.getByTitle(title));
    expect(screen.getByRole('option', { name: option })).toBeTruthy();
  });
  fireEvent.click(screen.getByRole('option', { name: option }));
}

describe('Sessions request scope', () => {
  it('sends one window and filter set to the list, totals and chart on refresh', async () => {
    stubLocalStorage([['sigil.local.timeRange', '24h']]);
    const fetchMock = scopedFetch();
    vi.stubGlobal('fetch', fetchMock);

    render(<App />);
    await waitFor(() => expect(kpiCard('Sessions').textContent).toContain('1'));
    await chooseOption('Filter by agent', 'pi');
    await chooseOption('Filter by model', 'costly-model');
    await chooseOption('Filter by status', 'Has subagents');
    await waitFor(() =>
      expect(lastRequest(fetchMock, '/api/v1/metrics/tokens')?.searchParams.get('subagents')).toBe('1'),
    );
    await waitFor(() => expect((screen.getByTitle('Refresh') as HTMLButtonElement).disabled).toBe(false));

    const start = fetchMock.mock.calls.length;
    fireEvent.click(screen.getByTitle('Refresh'));
    await waitFor(() => {
      for (const endpoint of SESSION_ENDPOINTS) expect(requestsAfter(fetchMock, start, endpoint)).toHaveLength(1);
    });
    const sent = (endpoint: string) =>
      requestsAfter(fetchMock, start, endpoint)[0]?.searchParams ?? new URLSearchParams('missing=1');
    const list = sent('/api/v1/conversations');
    const totals = sent('/api/v1/metrics/conversations');
    const tokens = sent('/api/v1/metrics/tokens');
    for (const key of ['since', 'before', 'agent', 'model', 'subagents', 'workspace']) {
      expect(totals.get(key), key).toBe(list.get(key));
      expect(tokens.get(key), key).toBe(list.get(key));
    }
    expect(list.get('agent')).toBe('pi');
    expect(list.get('model')).toBe('costly-model');
    expect(Date.parse(list.get('before') || '') - Date.parse(list.get('since') || '')).toBe(DAY_MS);
    expect(tokens.has('limit')).toBe(false);
    expect(tokens.get('interval')).toBe(String(chartBucketMs(DAY_MS) / 1000));
  });

  it('sends the unknown workspace without time bounds over All time', async () => {
    window.history.replaceState({}, '', '/?workspace=');
    stubLocalStorage([['sigil.local.timeRange', 'all']]);
    const fetchMock = scopedFetch();
    vi.stubGlobal('fetch', fetchMock);

    render(<App />);
    await waitFor(() => {
      for (const endpoint of SESSION_ENDPOINTS) expect(lastRequest(fetchMock, endpoint)).toBeTruthy();
    });
    for (const endpoint of SESSION_ENDPOINTS) {
      const params = lastRequest(fetchMock, endpoint)?.searchParams as URLSearchParams;
      expect(params.get('workspace'), endpoint).toBe('');
      expect(params.has('since'), endpoint).toBe(false);
      expect(params.has('before'), endpoint).toBe(false);
    }
    expect(lastRequest(fetchMock, '/api/v1/metrics/tokens')?.searchParams.has('interval')).toBe(false);
  });
});

interface Deferred {
  url: URL;
  resolve: (body: unknown) => void;
  fail: () => void;
}

// deferredTokens holds every token response until the test settles it.
function deferredTokens() {
  const pending: Deferred[] = [];
  const handler: TokenHandler = (url) =>
    new Promise<Response>((resolve) => {
      pending.push({
        url,
        resolve: (body) => resolve(response(body)),
        fail: () => resolve({ ok: false, status: 500, text: () => Promise.resolve('boom') } as Response),
      });
    });
  return { pending, handler };
}

function tokenPoint(t: number, freshInput: number) {
  return { t: new Date(t).toISOString(), calls: 1, ...EMPTY_BUCKETS, fresh_input: freshInput };
}

// tokenBars lists the chart buckets that hold usage, by accessible label.
function tokenBars(): string[] {
  return screen
    .queryAllByRole('button', { name: / tokens/ })
    .map((bar) => bar.getAttribute('aria-label') || '')
    .filter((label) => !label.includes(': 0 tokens'));
}

describe('Sessions token chart currency', () => {
  it('hides the previous scope at once and ignores late responses', async () => {
    stubLocalStorage([['sigil.local.timeRange', '24h']]);
    const tokens = deferredTokens();
    vi.stubGlobal('fetch', scopedFetch(tokens.handler));
    const hourAgo = Date.now() - 60 * 60 * 1000;

    render(<App />);
    await waitFor(() => expect(tokens.pending).toHaveLength(1));
    tokens.pending[0]?.resolve({
      points: [tokenPoint(hourAgo, 7_000)],
      interval_seconds: 3600,
      session_facets_applied: true,
    });
    await waitFor(() => expect(tokenBars().join()).toContain('7k tokens'));

    await chooseOption('Filter by status', 'Has subagents');
    expect(tokenBars()).toEqual([]);
    await waitFor(() => expect(tokens.pending).toHaveLength(2));
    await chooseOption('Filter by agent', 'pi');
    await waitFor(() => expect(tokens.pending).toHaveLength(3));
    expect(tokens.pending[2]?.url.searchParams.get('agent')).toBe('pi');
    expect(tokens.pending[2]?.url.searchParams.get('subagents')).toBe('1');

    tokens.pending[2]?.resolve({
      points: [tokenPoint(hourAgo, 300)],
      interval_seconds: 3600,
      session_facets_applied: true,
    });
    await waitFor(() => expect(tokenBars().join()).toContain('300 tokens'));
    tokens.pending[1]?.resolve({
      points: [tokenPoint(hourAgo, 9_000)],
      interval_seconds: 3600,
      session_facets_applied: true,
    });
    tokens.pending[0]?.fail();
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(tokenBars().join()).toContain('300 tokens');
    expect(tokenBars().join()).not.toContain('9k tokens');
  });

  it('drops filtered bars on Clear until the unfiltered response arrives', async () => {
    stubLocalStorage([['sigil.local.timeRange', '24h']]);
    const tokens = deferredTokens();
    vi.stubGlobal('fetch', scopedFetch(tokens.handler));
    const hourAgo = Date.now() - 60 * 60 * 1000;

    render(<App />);
    await waitFor(() => expect(tokens.pending).toHaveLength(1));
    tokens.pending[0]?.resolve({
      points: [tokenPoint(hourAgo, 68_400)],
      interval_seconds: 3600,
      session_facets_applied: true,
    });
    await waitFor(() => expect(tokenBars().join()).toContain('68.4k tokens'));
    await chooseOption('Filter by status', 'Errors');
    await waitFor(() => expect(tokens.pending).toHaveLength(2));
    expect(tokens.pending[1]?.url.searchParams.get('status')).toBe('err');
    tokens.pending[1]?.resolve({
      points: [tokenPoint(hourAgo, 5_100)],
      interval_seconds: 3600,
      session_facets_applied: true,
    });
    await waitFor(() => expect(tokenBars().join()).toContain('5.1k tokens'));

    fireEvent.click(screen.getByTitle('Clear session filters'));
    expect(tokenBars()).toEqual([]);
    await waitFor(() => expect(tokens.pending).toHaveLength(3));
    expect(tokens.pending[2]?.url.searchParams.has('status')).toBe(false);
    tokens.pending[2]?.resolve({
      points: [tokenPoint(hourAgo, 68_400)],
      interval_seconds: 3600,
      session_facets_applied: true,
    });
    await waitFor(() => expect(tokenBars().join()).toContain('68.4k tokens'));
  });

  it('keeps the first requested bucket when the response renders after a bucket boundary', async () => {
    stubLocalStorage([['sigil.local.timeRange', '1h']]);
    const bucketMs = chartBucketMs(60 * 60 * 1000);
    // One second before a bucket boundary, so the response lands after it.
    let clock = Math.ceil(Date.now() / bucketMs) * bucketMs + 10 * bucketMs - 1_000;
    vi.spyOn(Date, 'now').mockImplementation(() => clock);
    try {
      const tokens = deferredTokens();
      vi.stubGlobal('fetch', scopedFetch(tokens.handler));

      render(<App />);
      await waitFor(() => expect(tokens.pending).toHaveLength(1));
      const since = Date.parse(tokens.pending[0]?.url.searchParams.get('since') || '');
      expect(since).toBe(clock - 60 * 60 * 1000);
      const firstBucket = Math.floor(since / bucketMs) * bucketMs;
      clock += 2_000;
      tokens.pending[0]?.resolve({
        points: [tokenPoint(firstBucket, 4_200)],
        interval_seconds: bucketMs / 1000,
        session_facets_applied: true,
      });
      await waitFor(() => expect(tokenBars().join()).toContain('4.2k tokens'));
    } finally {
      vi.restoreAllMocks();
    }
  });
});

describe('Sessions token chart states', () => {
  const hourAgo = () => Date.now() - 60 * 60 * 1000;

  it('shows loading, then an empty chart for a confirmed empty response', async () => {
    stubLocalStorage([['sigil.local.timeRange', '24h']]);
    const tokens = deferredTokens();
    vi.stubGlobal('fetch', scopedFetch(tokens.handler));

    render(<App />);
    expect(await screen.findByText('Loading token usage…')).toBeTruthy();
    tokens.pending[0]?.resolve({ points: [], interval_seconds: 3600, session_facets_applied: true });
    expect(await screen.findByText('No token usage in this range')).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('shows a chart error and keeps the list and totals when the token request fails', async () => {
    stubLocalStorage([['sigil.local.timeRange', '24h']]);
    const tokens = deferredTokens();
    vi.stubGlobal('fetch', scopedFetch(tokens.handler));

    render(<App />);
    await waitFor(() => expect(tokens.pending).toHaveLength(1));
    tokens.pending[0]?.fail();
    expect((await screen.findByRole('alert')).textContent).toContain('Token usage failed to load');
    expect(screen.queryByText(/No token usage/)).toBeNull();
    await waitFor(() => expect(kpiCard('Sessions').textContent).toContain('1'));
    expect(screen.getByText('One returned row')).toBeTruthy();
  });

  it('hides a filtered chart the receiver did not confirm, but keeps an unfiltered one', async () => {
    stubLocalStorage([['sigil.local.timeRange', '24h']]);
    const tokens = deferredTokens();
    vi.stubGlobal('fetch', scopedFetch(tokens.handler));

    render(<App />);
    await waitFor(() => expect(tokens.pending).toHaveLength(1));
    // An older receiver omits session_facets_applied.
    tokens.pending[0]?.resolve({ points: [tokenPoint(hourAgo(), 7_000)], interval_seconds: 3600 });
    await waitFor(() => expect(tokenBars().join()).toContain('7k tokens'));

    await chooseOption('Filter by status', 'Errors');
    await waitFor(() => expect(tokens.pending).toHaveLength(2));
    tokens.pending[1]?.resolve({ points: [tokenPoint(hourAgo(), 7_000)], interval_seconds: 3600 });
    expect(await screen.findByText(/does not apply session filters to token usage/)).toBeTruthy();
    expect(tokenBars()).toEqual([]);
    expect(screen.getByText('One returned row')).toBeTruthy();
  });

  it('keeps the chart model and legend local and resets the model on a toolbar change', async () => {
    stubLocalStorage([['sigil.local.timeRange', '24h']]);
    const body = {
      points: [
        { ...tokenPoint(hourAgo(), 7_000), model: 'costly-model' },
        { ...tokenPoint(hourAgo(), 300), model: 'other-model' },
      ],
      interval_seconds: 3600,
      session_facets_applied: true,
    };
    const fetchMock = scopedFetch(() => Promise.resolve(response(body)));
    vi.stubGlobal('fetch', fetchMock);

    render(<App />);
    await waitFor(() => expect(tokenBars().join()).toContain('7.3k tokens'));
    await waitFor(() => expect(kpiCard('Sessions').textContent).toContain('1'));
    const chartModel = () => screen.getByTitle(/^Chart model/);
    expect(chartModel().textContent).toContain('Chart only');

    const start = fetchMock.mock.calls.length;
    fireEvent.click(chartModel());
    fireEvent.click(screen.getByRole('option', { name: 'other-model' }));
    expect(tokenBars().join()).toContain('300 tokens');
    fireEvent.click(screen.getByTitle('Hide Input'));
    expect(screen.getByTitle('Show Input')).toBeTruthy();
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(fetchMock.mock.calls.slice(start)).toEqual([]);
    expect(screen.getByText('One returned row')).toBeTruthy();
    expect(lastRequest(fetchMock, '/api/v1/conversations')?.searchParams.has('model')).toBe(false);

    await chooseOption('Filter by agent', 'pi');
    await waitFor(() => expect(lastRequest(fetchMock, '/api/v1/metrics/tokens')?.searchParams.get('agent')).toBe('pi'));
    await waitFor(() => expect(chartModel().textContent).toContain('All models'));
    // The legend toggle is a view preference, not part of the scope.
    expect(screen.getByTitle('Show Input')).toBeTruthy();
  });
});

class FakeEventSource {
  static last: FakeEventSource | null = null;
  onmessage: ((event: { data: string }) => void) | null = null;
  constructor() {
    FakeEventSource.last = this;
  }
  close() {}
}

// Serves the current rows on every list request, narrowed by the status facet
// the way the daemon would, so a test can change what the next refresh returns.
function serveRows(rows: () => ConversationSummary[]) {
  const fetchMock = vi.fn((input: RequestInfo | URL) => {
    const url = new URL(String(input), 'http://localhost');
    const params = url.searchParams;
    const matching = rows().filter(
      (row) =>
        (!params.has('subagents') || (row.subagents ?? 0) > 0) &&
        (params.get('status') !== 'err' || row.status === 'err'),
    );
    if (url.pathname === '/api/v1/metrics/conversations') {
      return Promise.resolve(response(metricsResponse({ matched_conversations: matching.length })));
    }
    if (url.pathname === '/api/v1/conversations') {
      return Promise.resolve(response({ conversations: matching, total_conversations: rows().length }));
    }
    if (url.pathname === '/api/v1/metrics/tokens') {
      return Promise.resolve(response({ points: [], interval_seconds: 3600 }));
    }
    return Promise.resolve(response({}));
  });
  vi.stubGlobal('fetch', fetchMock);
  vi.stubGlobal('EventSource', FakeEventSource);
  return fetchMock;
}

function listRequests(fetchMock: ReturnType<typeof vi.fn>): number {
  return fetchMock.mock.calls.filter(
    (call) => new URL(String(call[0]), 'http://localhost').pathname === '/api/v1/conversations',
  ).length;
}

function rowOrder(): (string | null)[] {
  return [...document.querySelectorAll('a[href^="/conversations/"]')].map((row) => row.getAttribute('href'));
}

function row(id: string): HTMLElement {
  const link = document.querySelector(`a[href="/conversations/${id}"]`);
  if (!link) throw new Error(`missing row ${id}`);
  return link as HTMLElement;
}

function groupHeader(workspace: string): HTMLElement {
  const header = screen
    .getAllByTitle(workspace)
    .map((node) => node.closest('button[aria-expanded]'))
    .find((node) => node != null);
  if (!header) throw new Error(`missing group ${workspace}`);
  return header as HTMLElement;
}

function ago(ms: number): string {
  return new Date(Date.now() - ms).toISOString();
}

let visibility: DocumentVisibilityState = 'visible';

function setVisibility(state: DocumentVisibilityState) {
  visibility = state;
  act(() => {
    document.dispatchEvent(new Event('visibilitychange'));
  });
}

describe('Sessions activity indicators', () => {
  beforeEach(() => {
    visibility = 'visible';
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => visibility });
  });

  afterEach(() => {
    vi.useRealTimers();
    FakeEventSource.last = null;
  });

  it('marks a recent low-cost session in cost order beside its error and subagents', async () => {
    stubLocalStorage([['sigil.local.groupBy', 'none']]);
    const empty = { ...EMPTY_BUCKETS };
    const costly = conversation({
      id: 'costly',
      last_activity: ago(30_000),
      last_capture_at: ago(10 * 60_000),
      token_buckets: { ...empty, fresh_input: 5e6 },
      token_buckets_by_model: { 'costly-model': { ...empty, fresh_input: 5e6 } },
    });
    const cheap = conversation({
      id: 'cheap',
      last_activity: ago(20_000),
      last_capture_at: ago(20_000),
      status: 'err',
      subagents: 2,
      token_buckets: { ...empty, fresh_input: 1e3 },
      token_buckets_by_model: { 'costly-model': { ...empty, fresh_input: 1e3 } },
    });
    serveRows(() => [cheap, costly]);

    render(<App />);
    await waitFor(() => expect(rowOrder()).toEqual(['/conversations/cheap', '/conversations/costly']));
    fireEvent.click(screen.getByTitle('Sort by cost'));
    await waitFor(() => expect(rowOrder()).toEqual(['/conversations/costly', '/conversations/cheap']));

    expect(within(row('cheap')).getByText('Recently active')).toBeTruthy();
    expect(within(row('cheap')).getByText('ERR')).toBeTruthy();
    expect(within(row('cheap')).getByTitle('2 subagent steps')).toBeTruthy();
    expect(within(row('costly')).queryByText('Recently active')).toBeNull();
  });

  it('counts only recent sessions that pass the filter on a collapsed group', async () => {
    stubLocalStorage([['sigil.local.groupBy', 'workspace']]);
    const rows = [
      conversation({ id: 'recent-subagents', last_capture_at: ago(10_000), subagents: 1 }),
      conversation({ id: 'recent-plain', last_capture_at: ago(20_000) }),
      conversation({ id: 'recent-future', last_capture_at: new Date(Date.now() + 60_000).toISOString() }),
      conversation({ id: 'old-error', last_capture_at: ago(5 * 60_000), subagents: 1, status: 'err' }),
    ];
    serveRows(() => rows);

    render(<App />);
    await waitFor(() => expect(rowOrder()).toHaveLength(4));
    const header = () => groupHeader('/repo');
    // An open group leaves the indicator to its rows.
    expect(header().textContent).not.toContain('recent');

    fireEvent.click(header());
    await waitFor(() => expect(header().getAttribute('aria-expanded')).toBe('false'));
    expect(header().textContent).toContain('2 recent');
    expect(header().textContent).toContain('4 sessions');

    fireEvent.click(screen.getByTitle('Filter by status'));
    fireEvent.click(screen.getByRole('option', { name: 'Has subagents' }));
    await waitFor(() => expect(header().textContent).toContain('2 sessions'));
    expect(header().textContent).toContain('1 recent');

    fireEvent.click(screen.getByTitle('Filter by status'));
    fireEvent.click(screen.getByRole('option', { name: 'Errors' }));
    await waitFor(() => expect(header().textContent).toContain('1 session'));
    expect(header().textContent).not.toContain('recent');
  });

  it('keeps the badge until a refreshed deadline and then drops it without a request', async () => {
    vi.useFakeTimers();
    const start = Date.parse('2026-05-21T10:00:00Z');
    vi.setSystemTime(start);
    stubLocalStorage([['sigil.local.groupBy', 'none']]);
    const active = conversation({
      id: 'active',
      last_activity: new Date(start - 30_500).toISOString(),
      last_capture_at: new Date(start - 30_500).toISOString(),
    });
    const quiet = conversation({ id: 'quiet', last_activity: new Date(start - 600_000).toISOString() });
    let rows = [active, quiet];
    const fetchMock = serveRows(() => rows);
    const advance = (ms: number) => act(async () => vi.advanceTimersByTimeAsync(ms));
    const badge = () => within(row('active')).queryByText('Recently active');

    await act(async () => {
      render(<App />);
    });
    await advance(0);
    expect(rowOrder()).toEqual(['/conversations/active', '/conversations/quiet']);
    expect(badge()).toBeTruthy();

    // Another call arrives 10s in, before the first deadline at +89.5s.
    await advance(10_000);
    const capturedAt = new Date(start + 10_000).toISOString();
    rows = [{ ...active, last_activity: capturedAt, last_capture_at: capturedAt }, quiet];
    const before = listRequests(fetchMock);
    act(() => {
      FakeEventSource.last?.onmessage?.({ data: JSON.stringify({ conversation_id: 'active', generation_id: 'g2' }) });
    });
    await advance(250);
    expect(listRequests(fetchMock)).toBeGreaterThan(before);

    await advance(start + 89_500 - Date.now());
    expect(badge()).toBeTruthy();
    await advance(start + 129_999 - Date.now());
    expect(badge()).toBeTruthy();

    const requests = listRequests(fetchMock);
    await advance(1);
    expect(badge()).toBeNull();
    expect(listRequests(fetchMock)).toBe(requests);
    expect(rowOrder()).toEqual(['/conversations/active', '/conversations/quiet']);
  });

  it('clears an expired count from a collapsed group when the tab becomes visible', async () => {
    vi.useFakeTimers();
    const start = Date.parse('2026-05-21T10:00:00Z');
    vi.setSystemTime(start);
    stubLocalStorage([['sigil.local.groupBy', 'workspace']]);
    const capturedAt = new Date(start - 100_000).toISOString();
    const fetchMock = serveRows(() => [
      conversation({ id: 'active', last_activity: capturedAt, last_capture_at: capturedAt }),
    ]);

    await act(async () => {
      render(<App />);
    });
    await act(async () => vi.advanceTimersByTimeAsync(0));
    fireEvent.click(groupHeader('/repo'));
    expect(groupHeader('/repo').getAttribute('aria-expanded')).toBe('false');
    expect(groupHeader('/repo').textContent).toContain('1 recent');

    // A hidden tab can hold its timers past the deadline.
    setVisibility('hidden');
    const requests = listRequests(fetchMock);
    vi.setSystemTime(start + 30_000);
    expect(groupHeader('/repo').textContent).toContain('1 recent');

    setVisibility('visible');
    expect(groupHeader('/repo').textContent).not.toContain('recent');
    expect(listRequests(fetchMock)).toBe(requests);
  });
});

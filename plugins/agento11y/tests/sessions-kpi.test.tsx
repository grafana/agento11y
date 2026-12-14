import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { App } from '../internal/local/web/src/app';
import { ESTIMATED_COST_TOOLTIP } from '../internal/local/web/src/formatters';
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

describe('Sessions older pages', () => {
  function rowIDs(): string[] {
    return [...document.querySelectorAll('a[href^="/conversations/"]')].map(
      (row) => row.getAttribute('href')?.replace('/conversations/', '') ?? '',
    );
  }

  function listRequests(fetchMock: ReturnType<typeof vi.fn>): URL[] {
    return fetchMock.mock.calls
      .map((call) => new URL(String(call[0]), 'http://localhost'))
      .filter((url) => url.pathname === '/api/v1/conversations');
  }

  function failure(status: number, body: string): Response {
    return { ok: false, status, json: () => Promise.resolve({}), text: () => Promise.resolve(body) } as Response;
  }

  // Each later id is older, so the table's last-activity sort keeps page order.
  let rowAge = 0;
  const rows = (...ids: string[]) =>
    ids.map((id) =>
      conversation({
        id,
        title: `Session ${id}`,
        last_activity: new Date(Date.now() - 60_000 * (10 + Number(id.replace(/\D/g, '') || ++rowAge))).toISOString(),
      }),
    );

  // stubSessions answers list requests with list(url), detail requests with
  // an empty session, and the metrics request with two agent options.
  function stubSessions(list: (url: URL) => Response | Promise<Response>, matched = 3) {
    stubLocalStorage();
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://localhost');
      if (url.pathname === '/api/v1/metrics/conversations') {
        return Promise.resolve(
          response(
            metricsResponse({
              matched_conversations: matched,
              aggregate: aggregate({ agents: 2, agent_hosts: ['claude-code', 'pi'] }),
            }),
          ),
        );
      }
      if (url.pathname === '/api/v1/conversations') return Promise.resolve(list(url));
      if (url.pathname.startsWith('/api/v1/conversations/')) {
        const id = decodeURIComponent(url.pathname.slice('/api/v1/conversations/'.length));
        return Promise.resolve(response({ id, title: `Session ${id}`, generations: [] }));
      }
      if (url.pathname === '/api/v1/metrics/tokens') {
        return Promise.resolve(response({ points: [], interval_seconds: 3600 }));
      }
      return Promise.resolve(response({}));
    });
    vi.stubGlobal('fetch', fetchMock);
    return fetchMock;
  }

  it('requests the next page with the first page query and appends each session once', async () => {
    const fetchMock = stubSessions((url) => {
      if (url.searchParams.get('cursor') === 'c1') {
        return response({ conversations: rows('s2', 's3'), total_conversations: 3, paged: true });
      }
      return response({ conversations: rows('s1', 's2'), total_conversations: 3, paged: true, next_cursor: 'c1' });
    });

    render(<App />);
    await waitFor(() => expect(rowIDs()).toEqual(['s1', 's2']));
    const [first] = listRequests(fetchMock);
    expect(first?.searchParams.get('paged')).toBe('1');
    expect(first?.searchParams.has('cursor')).toBe(false);

    fireEvent.click(screen.getByRole('button', { name: 'Load older sessions' }));
    await waitFor(() => expect(rowIDs()).toEqual(['s1', 's2', 's3']));
    const second = listRequests(fetchMock).at(-1);
    const expected = new URLSearchParams(first?.searchParams);
    expected.set('cursor', 'c1');
    expect(second?.searchParams.toString()).toBe(expected.toString());
    expect(screen.queryByRole('button', { name: 'Load older sessions' })).toBeNull();
  });

  it('keeps the loaded rows and the cursor after a failed page', async () => {
    let fail = true;
    const fetchMock = stubSessions((url) => {
      if (url.searchParams.get('cursor') === 'c1') {
        if (fail) return failure(500, 'store unavailable');
        return response({ conversations: rows('s3'), total_conversations: 3, paged: true });
      }
      return response({ conversations: rows('s1', 's2'), total_conversations: 3, paged: true, next_cursor: 'c1' });
    });

    render(<App />);
    await waitFor(() => expect(rowIDs()).toEqual(['s1', 's2']));
    fireEvent.click(screen.getByRole('button', { name: 'Load older sessions' }));
    await screen.findByText('Failed to load older sessions');
    expect(screen.getByText('store unavailable')).toBeTruthy();
    expect(rowIDs()).toEqual(['s1', 's2']);

    fail = false;
    fireEvent.click(screen.getByRole('button', { name: 'Load older sessions' }));
    await waitFor(() => expect(rowIDs()).toEqual(['s1', 's2', 's3']));
    expect(listRequests(fetchMock).filter((url) => url.searchParams.get('cursor') === 'c1')).toHaveLength(2);
    expect(screen.queryByText('Failed to load older sessions')).toBeNull();
  });

  it('drops an older page that lands after the agent filter changes', async () => {
    let releaseLate: (value: Response) => void = () => undefined;
    stubSessions((url) => {
      if (url.searchParams.get('agent') === 'claude-code') {
        return response({ conversations: rows('cc1'), total_conversations: 3, paged: true });
      }
      if (url.searchParams.get('cursor') === 'c1') {
        return new Promise<Response>((resolve) => {
          releaseLate = resolve;
        });
      }
      return response({ conversations: rows('s1', 's2'), total_conversations: 3, paged: true, next_cursor: 'c1' });
    });

    render(<App />);
    await waitFor(() => expect(rowIDs()).toEqual(['s1', 's2']));
    fireEvent.click(screen.getByRole('button', { name: 'Load older sessions' }));
    await screen.findByRole('button', { name: 'Loading older sessions…' });

    fireEvent.click(screen.getByTitle('Filter by agent'));
    fireEvent.click(screen.getByRole('option', { name: 'claude-code' }));
    await waitFor(() => expect(rowIDs()).toEqual(['cc1']));

    releaseLate(response({ conversations: rows('late'), total_conversations: 3, paged: true, next_cursor: 'c2' }));
    await new Promise((resolve) => setTimeout(resolve, 10));
    expect(rowIDs()).toEqual(['cc1']);
    expect(screen.queryByRole('button', { name: /older sessions/ })).toBeNull();
  });

  it('shows no load button for a receiver that ignores paged', async () => {
    stubSessions(() => response({ conversations: rows('s1'), total_conversations: 3, next_cursor: 'ignored' }));

    render(<App />);
    await waitFor(() => expect(rowIDs()).toEqual(['s1']));
    expect(screen.queryByRole('button', { name: 'Load older sessions' })).toBeNull();
    expect(screen.getByText('Session row and total counts differ')).toBeTruthy();
    expect(screen.getByText('1 of 3 sessions loaded')).toBeTruthy();
  });

  it('keeps sibling workspace options when an older page loads before them', async () => {
    window.history.replaceState({}, '', '/?workspace=%2Frepo');
    let releaseFacet: (value: Response) => void = () => undefined;
    stubSessions((url) => {
      if (!url.searchParams.has('workspace')) {
        return new Promise<Response>((resolve) => {
          releaseFacet = resolve;
        });
      }
      if (url.searchParams.get('cursor') === 'c1') {
        return response({ conversations: rows('s3'), total_conversations: 3, paged: true });
      }
      return response({ conversations: rows('s1', 's2'), total_conversations: 3, paged: true, next_cursor: 'c1' });
    });

    render(<App />);
    await waitFor(() => expect(rowIDs()).toEqual(['s1', 's2']));
    fireEvent.click(screen.getByRole('button', { name: 'Load older sessions' }));
    await waitFor(() => expect(rowIDs()).toEqual(['s1', 's2', 's3']));

    act(() =>
      releaseFacet(
        response({
          conversations: [...rows('s1'), conversation({ id: 'o1', title: 'Sibling', workspace: '/other' })],
          total_conversations: 9,
        }),
      ),
    );
    fireEvent.click(screen.getByTitle('Filter by workspace'));
    await screen.findByRole('option', { name: /other/ });
  });

  it('says how many sessions are loaded and what the loaded rows cover', async () => {
    const ids = Array.from({ length: 201 }, (_, index) => `s${index + 1}`);
    stubSessions((url) => {
      if (url.searchParams.get('cursor') === 'c1') {
        return response({ conversations: rows(...ids.slice(200)), total_conversations: 201, paged: true });
      }
      return response({
        conversations: rows(...ids.slice(0, 200)),
        total_conversations: 201,
        paged: true,
        next_cursor: 'c1',
      });
    }, 201);

    render(<App />);
    await screen.findByText('200 of 201 sessions loaded');
    expect(screen.getByTestId('loaded-rows-scope').textContent).toBe(
      'Sorting and group totals cover the 200 loaded sessions, not older matches.',
    );
    fireEvent.click(screen.getByRole('button', { name: 'Sessions', pressed: false }));
    expect(screen.getByTestId('activity-coverage').textContent).toBe('200 loaded sessions');
    expect(screen.queryByText('Session row and total counts differ')).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: 'Load older sessions' }));
    await screen.findByText('201 of 201 sessions loaded');
    expect(new Set(rowIDs()).size).toBe(201);
    expect(screen.queryByRole('button', { name: 'Load older sessions' })).toBeNull();
    expect(screen.queryByTestId('loaded-rows-scope')).toBeNull();
    expect(screen.queryByTestId('activity-coverage')).toBeNull();
  });
});

describe('Sessions live refresh with older pages', () => {
  class FakeEventSource {
    static last: FakeEventSource | null = null;
    onmessage: ((event: { data: string }) => void) | null = null;
    constructor() {
      FakeEventSource.last = this;
    }
    close() {}
  }

  afterEach(() => {
    FakeEventSource.last = null;
  });

  function live(conversationID: string) {
    act(() => {
      FakeEventSource.last?.onmessage?.({ data: JSON.stringify({ conversation_id: conversationID }) });
    });
  }

  function rowIDs(): string[] {
    return [...document.querySelectorAll('a[href^="/conversations/"]')].map(
      (row) => row.getAttribute('href')?.replace('/conversations/', '') ?? '',
    );
  }

  function row(id: string, minutesAgo: number) {
    return conversation({
      id,
      title: `Session ${id}`,
      last_activity: new Date(Date.now() - minutesAgo * 60_000).toISOString(),
    });
  }

  // The newest page gains s0 once `grown` is set.
  function stubLiveSessions() {
    stubLocalStorage();
    const state = { grown: false };
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://localhost');
      if (url.pathname === '/api/v1/metrics/conversations') {
        return Promise.resolve(response(metricsResponse({ matched_conversations: 3 })));
      }
      if (url.pathname === '/api/v1/conversations') {
        if (url.searchParams.get('cursor') === 'c1') {
          return Promise.resolve(response({ conversations: [row('s3', 30)], total_conversations: 3, paged: true }));
        }
        const first = [row('s1', 10), row('s2', 20)];
        return Promise.resolve(
          response({
            conversations: state.grown ? [row('s0', 1), ...first] : first,
            total_conversations: 3,
            paged: true,
            next_cursor: 'c1',
          }),
        );
      }
      if (url.pathname.startsWith('/api/v1/conversations/')) {
        const id = decodeURIComponent(url.pathname.slice('/api/v1/conversations/'.length));
        return Promise.resolve(response({ id, title: `Session ${id}`, generations: [] }));
      }
      if (url.pathname === '/api/v1/metrics/tokens') {
        return Promise.resolve(response({ points: [], interval_seconds: 3600 }));
      }
      return Promise.resolve(response({}));
    });
    vi.stubGlobal('fetch', fetchMock);
    vi.stubGlobal('EventSource', FakeEventSource);
    return { fetchMock, state };
  }

  const firstPageRequests = (fetchMock: ReturnType<typeof vi.fn>) =>
    fetchMock.mock.calls
      .map((call) => new URL(String(call[0]), 'http://localhost'))
      .filter((url) => url.pathname === '/api/v1/conversations' && !url.searchParams.has('cursor')).length;

  it('refetches the newest page on a live event before older rows load', async () => {
    const { fetchMock, state } = stubLiveSessions();
    render(<App />);
    await waitFor(() => expect(rowIDs()).toEqual(['s1', 's2']));
    const before = firstPageRequests(fetchMock);

    state.grown = true;
    live('s0');
    await waitFor(() => expect(rowIDs()).toEqual(['s0', 's1', 's2']));
    expect(firstPageRequests(fetchMock)).toBe(before + 1);
    expect(screen.queryByText('New session activity')).toBeNull();
  });

  it('holds loaded rows on a live event and restarts at the newest page on request', async () => {
    const { fetchMock, state } = stubLiveSessions();
    render(<App />);
    await waitFor(() => expect(rowIDs()).toEqual(['s1', 's2']));
    fireEvent.click(screen.getByRole('button', { name: 'Load older sessions' }));
    await waitFor(() => expect(rowIDs()).toEqual(['s1', 's2', 's3']));
    const before = firstPageRequests(fetchMock);
    const metricsBefore = fetchMock.mock.calls.filter(([input]) =>
      String(input).startsWith('/api/v1/metrics/conversations?'),
    ).length;

    state.grown = true;
    live('s0');
    await screen.findByText('New session activity');
    expect(rowIDs()).toEqual(['s1', 's2', 's3']);
    expect(firstPageRequests(fetchMock)).toBe(before);
    // The totals keep refreshing while the rows are held.
    expect(
      fetchMock.mock.calls.filter(([input]) => String(input).startsWith('/api/v1/metrics/conversations?')).length,
    ).toBeGreaterThan(metricsBefore);

    fireEvent.click(screen.getByRole('button', { name: 'Show newest sessions' }));
    await waitFor(() => expect(rowIDs()).toEqual(['s0', 's1', 's2']));
    expect(screen.queryByText('New session activity')).toBeNull();
    expect(screen.getByRole('button', { name: 'Load older sessions' })).toBeTruthy();
  });

  it('does not mark held rows out of date from the backstop alone', async () => {
    const intervalSpy = vi.spyOn(globalThis, 'setInterval');
    try {
      const { fetchMock } = stubLiveSessions();
      render(<App />);
      await waitFor(() => expect(rowIDs()).toEqual(['s1', 's2']));
      fireEvent.click(screen.getByRole('button', { name: 'Load older sessions' }));
      await waitFor(() => expect(rowIDs()).toEqual(['s1', 's2', 's3']));
      const before = firstPageRequests(fetchMock);

      const backstop = intervalSpy.mock.calls.filter((call) => call[1] === 60_000).at(-1)?.[0];
      if (typeof backstop !== 'function') throw new Error('missing 60s backstop');
      act(() => backstop());
      await new Promise((resolve) => setTimeout(resolve, 10));
      expect(screen.queryByText('New session activity')).toBeNull();
      expect(firstPageRequests(fetchMock)).toBe(before);
      expect(rowIDs()).toEqual(['s1', 's2', 's3']);
    } finally {
      intervalSpy.mockRestore();
    }
  });

  it('still refreshes an open session from live events after older rows load', async () => {
    const { fetchMock } = stubLiveSessions();
    render(<App />);
    await waitFor(() => expect(rowIDs()).toEqual(['s1', 's2']));
    fireEvent.click(screen.getByRole('button', { name: 'Load older sessions' }));
    await waitFor(() => expect(rowIDs()).toEqual(['s1', 's2', 's3']));

    const link = document.querySelector<HTMLAnchorElement>('a[href="/conversations/s3"]');
    if (!link) throw new Error('missing older session link');
    fireEvent.click(link, { button: 0 });
    const detailRequests = () =>
      fetchMock.mock.calls.filter(([input]) => String(input) === '/api/v1/conversations/s3').length;
    await waitFor(() => expect(detailRequests()).toBe(1));

    live('s3');
    await waitFor(() => expect(detailRequests()).toBe(2));
  });
});

describe('Sessions chart buckets', () => {
  const DAY = 24 * 60 * 60 * 1000;
  const recentAt = new Date(Date.now() - 60 * 60 * 1000).toISOString();
  const midAt = new Date(Date.now() - 30 * DAY).toISOString();
  const oldAt = new Date(Date.now() - 60 * DAY).toISOString();

  function rowIDs(): string[] {
    return [...document.querySelectorAll('a[href^="/conversations/"]')].map(
      (row) => row.getAttribute('href')?.replace('/conversations/', '') ?? '',
    );
  }

  function requests(fetchMock: ReturnType<typeof vi.fn>, pathname: string): URL[] {
    return fetchMock.mock.calls
      .map((call) => new URL(String(call[0]), 'http://localhost'))
      .filter((url) => url.pathname === pathname);
  }

  function width(url: URL): number {
    return Date.parse(url.searchParams.get('before') ?? '') - Date.parse(url.searchParams.get('since') ?? '');
  }

  // The parent range is 90 days. A narrower list request is a bucket request.
  const isBucket = (url: URL) => width(url) < 89 * DAY;

  // The parent's first page holds the recent and mid sessions and reports more
  // rows. The old session is reachable only through its bucket.
  function stubBuckets() {
    stubLocalStorage();
    const recent = conversation({
      id: 'recent',
      title: 'Recent session',
      started_at: recentAt,
      last_activity: recentAt,
    });
    const mid = conversation({ id: 'mid', title: 'Mid session', started_at: midAt, last_activity: midAt });
    const old = conversation({ id: 'old', title: 'Old session', started_at: oldAt, last_activity: oldAt });
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://localhost');
      if (url.pathname === '/api/v1/metrics/conversations') {
        return Promise.resolve(response(metricsResponse({ matched_conversations: 201 })));
      }
      if (url.pathname === '/api/v1/conversations') {
        if (isBucket(url)) {
          const since = Date.parse(url.searchParams.get('since') ?? '');
          const before = Date.parse(url.searchParams.get('before') ?? '');
          const rows = [recent, mid, old].filter((c) => {
            const t = Date.parse(c.last_activity);
            return t >= since && t < before;
          });
          return Promise.resolve(response({ conversations: rows, total_conversations: 201, paged: true }));
        }
        return Promise.resolve(
          response({ conversations: [recent, mid], total_conversations: 201, paged: true, next_cursor: 'c1' }),
        );
      }
      if (url.pathname === '/api/v1/metrics/tokens') {
        return Promise.resolve(
          response({
            points: [
              { t: recentAt, model: 'costly-model', calls: 1, ...EMPTY_BUCKETS, fresh_input: 100_000 },
              { t: oldAt, model: 'costly-model', calls: 1, ...EMPTY_BUCKETS, fresh_input: 700_000 },
            ],
            interval_seconds: 3600,
          }),
        );
      }
      return Promise.resolve(response({}));
    });
    vi.stubGlobal('fetch', fetchMock);
    return fetchMock;
  }

  it('asks the receiver for a token bucket whose session is past the first page', async () => {
    const fetchMock = stubBuckets();
    render(<App />);
    await waitFor(() => expect(rowIDs()).toEqual(['recent', 'mid']));
    const metricsBefore = requests(fetchMock, '/api/v1/metrics/conversations').length;
    const tokensBefore = requests(fetchMock, '/api/v1/metrics/tokens').length;

    fireEvent.click(screen.getByRole('button', { name: /700k tokens\. Filter to this time bucket/ }));
    await waitFor(() => expect(rowIDs()).toEqual(['old']));
    expect(screen.getByText('1 session loaded')).toBeTruthy();

    const bucket = requests(fetchMock, '/api/v1/conversations').filter(isBucket);
    expect(bucket).toHaveLength(1);
    const since = Date.parse(bucket[0]?.searchParams.get('since') ?? '');
    const before = Date.parse(bucket[0]?.searchParams.get('before') ?? '');
    expect(since).toBeLessThanOrEqual(Date.parse(oldAt));
    expect(before).toBeGreaterThan(Date.parse(oldAt));
    expect(bucket[0]?.searchParams.get('paged')).toBe('1');
    expect(requests(fetchMock, '/api/v1/conversations').some((url) => url.searchParams.has('cursor'))).toBe(false);
    // The totals and the token chart stay on the parent range.
    expect(requests(fetchMock, '/api/v1/metrics/conversations')).toHaveLength(metricsBefore);
    expect(requests(fetchMock, '/api/v1/metrics/tokens')).toHaveLength(tokensBefore);
    expect(kpiCard('Sessions').textContent).toContain('201');
    expect(screen.getByRole('button', { name: /100k tokens\. Filter to this time bucket/ })).toBeTruthy();
    expect(screen.queryByText('Session row and total counts differ')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Load older sessions' })).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: '✕ clear' }));
    await waitFor(() => expect(rowIDs()).toEqual(['recent', 'mid']));
    expect(screen.getByText('2 of 201 sessions loaded')).toBeTruthy();
    const last = requests(fetchMock, '/api/v1/conversations').at(-1);
    expect(last && isBucket(last)).toBe(false);
    expect(last?.searchParams.has('cursor')).toBe(false);
    expect(screen.getByRole('button', { name: 'Load older sessions' })).toBeTruthy();
  });

  it('asks the receiver for an activity bucket and keeps the chart on the parent range', async () => {
    const fetchMock = stubBuckets();
    render(<App />);
    await waitFor(() => expect(rowIDs()).toEqual(['recent', 'mid']));
    fireEvent.click(screen.getByRole('button', { name: 'Sessions', pressed: false }));

    const sessionBars = () => screen.getAllByRole('button', { name: /: 1 session\. Filter to this time bucket/ });
    expect(sessionBars()).toHaveLength(2);
    fireEvent.click(sessionBars().at(-1) as HTMLElement);
    await waitFor(() => expect(requests(fetchMock, '/api/v1/conversations').filter(isBucket)).toHaveLength(1));
    const bucket = requests(fetchMock, '/api/v1/conversations').filter(isBucket)[0];
    expect(Date.parse(bucket?.searchParams.get('since') ?? '')).toBeLessThanOrEqual(Date.parse(recentAt));
    expect(Date.parse(bucket?.searchParams.get('before') ?? '')).toBeGreaterThan(Date.parse(recentAt));
    await waitFor(() => expect(rowIDs()).toEqual(['recent']));
    // The bars still count the parent range's rows after the list narrows.
    expect(sessionBars()).toHaveLength(2);
  });

  it('names the bucket when it holds no sessions', async () => {
    stubBuckets();
    render(<App />);
    await waitFor(() => expect(rowIDs()).toEqual(['recent', 'mid']));
    const empty = screen
      .getAllByRole('button', { name: /: 0 tokens\. Filter to this time bucket/ })
      .at(-2) as HTMLElement;
    fireEvent.click(empty);
    await screen.findByText('No sessions in the selected bucket.');
    expect(rowIDs()).toEqual([]);
    expect(screen.queryByText(/No sessions in .*Last/)).toBeNull();
  });
});

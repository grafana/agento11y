import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../internal/local/web/src/app';
import { chartBucketMs, ESTIMATED_COST_TOOLTIP } from '../internal/local/web/src/formatters';
import {
  type BranchSessionFilters,
  branchSessionFiltersFromLocation,
  branchSessionsPath,
} from '../internal/local/web/src/routing';
import type { ConversationSummary, HistoryOffer, ModelPrices, TokenBuckets } from '../internal/local/web/src/types';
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

interface ListBody {
  conversations: ConversationSummary[];
  total_conversations: number;
}

// list answers each list request. A function result lets a test hold the
// request open or fail it.
function stubSessionsFetch(list: () => ListBody | Promise<Response>, offers: HistoryOffer[] = []) {
  const fetchMock = vi.fn((input: RequestInfo | URL) => {
    const url = String(input);
    if (url.startsWith('/api/v1/metrics/conversations?')) {
      return Promise.resolve(response(metricsResponse()));
    }
    if (url.startsWith('/api/v1/conversations?')) {
      const body = list();
      return body instanceof Promise ? body : Promise.resolve(response(body));
    }
    if (url.startsWith('/api/v1/metrics/tokens')) {
      return Promise.resolve(response({ points: [], interval_seconds: 3600 }));
    }
    if (url.startsWith('/api/v1/search?')) return Promise.resolve(response({ hits: [], mode: 'fts' }));
    if (url === '/api/v1/history/offer') return Promise.resolve(response({ offers }));
    if (url === '/api/v1/history/agents') return Promise.resolve(response({ agents: [] }));
    return Promise.resolve(response({}));
  });
  vi.stubGlobal('fetch', fetchMock);
  return fetchMock;
}

const NOTICE = 'No sessions yet';
const EMPTY_STORE: ListBody = { conversations: [], total_conversations: 0 };

function follows(first: Node, second: Node) {
  return (first.compareDocumentPosition(second) & Node.DOCUMENT_POSITION_FOLLOWING) !== 0;
}

function searchInput() {
  return screen.getByPlaceholderText(/Search prompts, responses/);
}

describe('Sessions first-launch notice', () => {
  afterEach(() => {
    FakeEventSource.last = null;
  });

  it('shows the launch commands once, above the filters, metrics and chart', async () => {
    stubLocalStorage();
    stubSessionsFetch(() => EMPTY_STORE);

    render(<App />);

    const notice = await screen.findByText(NOTICE);
    expect(screen.getAllByText(NOTICE)).toHaveLength(1);
    const card = notice.parentElement as HTMLElement;
    expect(card.textContent).toContain('agento11y pi --local');
    expect(card.textContent).toContain('agento11y claude --local');
    await waitFor(() => kpiCard('Total tokens'));
    expect(follows(notice, searchInput())).toBe(true);
    expect(follows(notice, kpiCard('Total tokens'))).toBe(true);
    expect(follows(notice, screen.getByRole('button', { name: 'Tokens', pressed: true }))).toBe(true);
    expect(follows(notice, screen.getByText('Last activity'))).toBe(true);
  });

  it('places a history import offer above the launch commands', async () => {
    stubLocalStorage();
    const offer: HistoryOffer = {
      agent: 'claude-code',
      display_name: 'Claude Code',
      sessions: 3,
      turns: 12,
      approx_turns: false,
      show: true,
    };
    stubSessionsFetch(() => EMPTY_STORE, [offer]);

    render(<App />);

    const banner = await screen.findByText('Existing history');
    const notice = await screen.findByText(NOTICE);
    expect(follows(banner, notice)).toBe(true);
    expect(follows(notice, searchInput())).toBe(true);
  });

  it('replaces the notice with the first session when it arrives', async () => {
    stubLocalStorage();
    vi.stubGlobal('EventSource', FakeEventSource);
    let body = EMPTY_STORE;
    stubSessionsFetch(() => body);

    render(<App />);
    await screen.findByText(NOTICE);

    body = { conversations: [conversation({ id: 'first', title: 'First session' })], total_conversations: 1 };
    act(() => {
      FakeEventSource.last?.onmessage?.({ data: JSON.stringify({ conversation_id: 'first', generation_id: 'g-1' }) });
    });

    await waitFor(() => expect(document.querySelector('a[href="/conversations/first"]')).toBeTruthy());
    expect(screen.queryByText(NOTICE)).toBeNull();
  });

  it('shows the range empty state, not the notice, when a stored session is out of range', async () => {
    stubLocalStorage();
    stubSessionsFetch(() => ({ conversations: [], total_conversations: 5 }));

    render(<App />);

    await screen.findByText(/No sessions in/);
    expect(screen.queryByText(NOTICE)).toBeNull();
  });

  it('hides the notice while a status filter or a search is active on an empty store', async () => {
    stubLocalStorage();
    stubSessionsFetch(() => EMPTY_STORE);

    render(<App />);
    await screen.findByText(NOTICE);

    fireEvent.click(screen.getByTitle('Filter by status'));
    fireEvent.click(screen.getByRole('option', { name: 'Has subagents' }));
    await screen.findByText('No sessions match the current filters.');
    expect(screen.queryByText(NOTICE)).toBeNull();

    fireEvent.click(screen.getByTitle('Filter by status'));
    fireEvent.click(screen.getByRole('option', { name: 'All status' }));
    await screen.findByText(NOTICE);

    fireEvent.change(searchInput(), { target: { value: 'hello' } });
    await waitFor(() => expect(screen.queryByText(NOTICE)).toBeNull());

    fireEvent.change(searchInput(), { target: { value: '' } });
    await screen.findByText(NOTICE);
  });

  it('shows loading, then the list error, without the notice', async () => {
    stubLocalStorage();
    let fail: (error: Error) => void = () => undefined;
    const pending = new Promise<Response>((_, reject) => {
      fail = reject;
    });
    stubSessionsFetch(() => pending);

    render(<App />);

    await screen.findByText('Loading…');
    expect(screen.queryByText(NOTICE)).toBeNull();

    await act(async () => fail(new Error('daemon unreachable')));
    await screen.findByText('Failed to load sessions');
    expect(screen.queryByText(NOTICE)).toBeNull();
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

describe('Sessions branch drill-down', () => {
  const FIX: BranchSessionFilters = {
    kind: 'branch',
    name: 'fix/queue',
    workspace: '/repo',
    agent: 'pi',
    since: '2026-04-11T12:00:00.000Z',
    before: '2026-04-12T12:00:00.000Z',
  };
  const SEARCH = 'Search prompts, responses, tool output, title, agent, model…';

  function stubBranchSessions({ echoRepo = true } = {}) {
    stubLocalStorage([['sigil.local.groupBy', 'none']]);
    const listed = conversation({ id: 'session-fix', title: 'Queue fix session', branch: 'fix/queue' });
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://localhost');
      const echo = {
        ...(url.searchParams.has('branch') ? { applied_branch: url.searchParams.get('branch') } : {}),
        ...(echoRepo && url.searchParams.has('repo') ? { applied_repo: url.searchParams.get('repo') } : {}),
      };
      if (url.pathname === '/api/v1/conversations')
        return Promise.resolve(response({ conversations: [listed], total_conversations: 1, ...echo }));
      if (url.pathname === '/api/v1/metrics/conversations')
        return Promise.resolve(
          response({
            ...metricsResponse({
              matched_conversations: 1,
              aggregate: aggregate({ agent_hosts: ['pi', 'codex'], models: ['costly-model', 'other-model'] }),
            }),
            ...echo,
          }),
        );
      if (url.pathname === '/api/v1/metrics/tokens')
        return Promise.resolve(response({ points: [], interval_seconds: 3600, session_facets_applied: true, ...echo }));
      if (url.pathname === '/api/v1/conversations/session-fix')
        return Promise.resolve(response({ id: listed.id, generations: [] }));
      return Promise.resolve(response({}));
    });
    vi.stubGlobal('fetch', fetchMock);
    return fetchMock;
  }

  async function expectScope(
    fetchMock: ReturnType<typeof stubBranchSessions>,
    scope: { branch: string | null; workspace: string | null; agent: string | null; since?: string; before?: string },
  ) {
    await waitFor(() => {
      for (const endpoint of SESSION_ENDPOINTS) {
        const request = lastRequest(fetchMock, endpoint);
        expect(request?.searchParams.get('branch') ?? null, endpoint).toBe(scope.branch);
        expect(request?.searchParams.get('workspace') ?? null, endpoint).toBe(scope.workspace);
        expect(request?.searchParams.get('agent') ?? null, endpoint).toBe(scope.agent);
        if (scope.since) expect(request?.searchParams.get('since'), endpoint).toBe(scope.since);
        if (scope.before) expect(request?.searchParams.get('before'), endpoint).toBe(scope.before);
      }
    });
  }

  const fixScope = { branch: 'fix/queue', workspace: '/repo', agent: 'pi', since: FIX.since, before: FIX.before };

  function banner() {
    const clear = screen.getByRole('button', { name: 'Clear branch filter' });
    return clear.closest('.session-entity-filter')?.textContent ?? '';
  }

  it('shows the branch scope and restores it after a session, a reload, and history navigation', async () => {
    const path = branchSessionsPath(FIX);
    window.history.replaceState({}, '', path);
    const fetchMock = stubBranchSessions();
    render(<App />);
    expect(await screen.findByRole('link', { name: /Queue fix session/ })).toBeTruthy();
    expect(banner()).toContain('Branch fix/queue');
    expect(banner()).toContain('workspace /repo');
    expect(banner()).toContain('agent pi');
    expect(banner()).toContain(`from ${FIX.since}`);
    expect(banner()).toContain(`before ${FIX.before}`);
    expect(screen.getByText(/token chart show in-period generation usage for sessions on this branch/)).toBeTruthy();
    await expectScope(fetchMock, fixScope);

    fireEvent.click(screen.getByRole('link', { name: /Queue fix session/ }));
    const back = await screen.findByRole('link', { name: 'Back to Sessions' });
    expect(back.getAttribute('href')).toBe(path);
    fetchMock.mockClear();
    fireEvent.click(back);
    expect(branchSessionFiltersFromLocation()).toEqual(FIX);
    expect(await screen.findByRole('link', { name: /Queue fix session/ })).toBeTruthy();
    expect(banner()).toContain('Branch fix/queue');
    await expectScope(fetchMock, fixScope);

    cleanup();
    fetchMock.mockClear();
    render(<App />);
    expect(await screen.findByRole('link', { name: /Queue fix session/ })).toBeTruthy();
    await expectScope(fetchMock, fixScope);

    act(() => {
      window.history.pushState({}, '', '/');
      window.dispatchEvent(new PopStateEvent('popstate'));
    });
    expect(screen.queryByRole('button', { name: 'Clear branch filter' })).toBeNull();
    fireEvent.click(await screen.findByTitle('Filter by model'));
    fireEvent.click(screen.getByRole('option', { name: 'other-model' }));
    await waitFor(() =>
      expect(lastRequest(fetchMock, '/api/v1/conversations')?.searchParams.get('model')).toBe('other-model'),
    );
    fireEvent.change(screen.getByPlaceholderText(SEARCH), { target: { value: 'stale search' } });
    act(() => {
      window.history.back();
    });
    await waitFor(() => expect(window.location.search).toBe(new URL(path, 'http://localhost').search));
    act(() => {
      window.dispatchEvent(new PopStateEvent('popstate'));
    });
    expect((screen.getByPlaceholderText(SEARCH) as HTMLInputElement).value).toBe('');
    expect(banner()).toContain('Branch fix/queue');
    await expectScope(fetchMock, fixScope);
    expect(lastRequest(fetchMock, '/api/v1/conversations')?.searchParams.has('model')).toBe(false);
  });

  it('opens a pushed branch row by repo, from any checkout', async () => {
    const pushed: BranchSessionFilters = { ...FIX, workspace: null, repo: 'acme/deploy' };
    window.history.replaceState({}, '', branchSessionsPath(pushed));
    expect(branchSessionFiltersFromLocation()).toEqual(pushed);
    const fetchMock = stubBranchSessions();
    render(<App />);
    expect(await screen.findByRole('link', { name: /Queue fix session/ })).toBeTruthy();
    expect(banner()).toContain('Branch fix/queue · repo acme/deploy');
    expect(banner()).not.toContain('workspace');
    await expectScope(fetchMock, { ...fixScope, workspace: null });
    for (const endpoint of SESSION_ENDPOINTS) {
      expect(lastRequest(fetchMock, endpoint)?.searchParams.get('repo'), endpoint).toBe('acme/deploy');
    }
  });

  it('reports branch filtering unavailable when a receiver ignores the repo', async () => {
    window.history.replaceState({}, '', branchSessionsPath({ ...FIX, workspace: null, repo: 'acme/deploy' }));
    stubBranchSessions({ echoRepo: false });
    render(<App />);
    expect(await screen.findByText('Branch filtering unavailable')).toBeTruthy();
    expect(screen.queryByRole('link', { name: /Queue fix session/ })).toBeNull();
  });

  it('keeps the agent in the route when the agent facet changes', async () => {
    window.history.replaceState({}, '', branchSessionsPath(FIX));
    const fetchMock = stubBranchSessions();
    render(<App />);
    await screen.findByRole('link', { name: /Queue fix session/ });
    fireEvent.click(screen.getByTitle('Filter by agent'));
    fireEvent.click(screen.getByRole('option', { name: 'codex' }));
    expect(branchSessionFiltersFromLocation()).toEqual({ ...FIX, agent: 'codex' });
    await expectScope(fetchMock, { ...fixScope, agent: 'codex' });
    expect(banner()).toContain('agent codex');
  });

  it('clears the branch but keeps the workspace and agent', async () => {
    window.history.replaceState({}, '', branchSessionsPath(FIX));
    const fetchMock = stubBranchSessions();
    render(<App />);
    await screen.findByRole('link', { name: /Queue fix session/ });
    fireEvent.click(screen.getByRole('button', { name: 'Clear branch filter' }));
    expect(`${window.location.pathname}${window.location.search}`).toBe('/?workspace=%2Frepo');
    expect(screen.queryByRole('button', { name: 'Clear branch filter' })).toBeNull();
    await expectScope(fetchMock, { branch: null, workspace: '/repo', agent: 'pi' });
  });

  it('drops the branch when another workspace is selected', async () => {
    window.history.replaceState({}, '', branchSessionsPath(FIX));
    const fetchMock = stubBranchSessions();
    render(<App />);
    await screen.findByRole('link', { name: /Queue fix session/ });
    fireEvent.click(screen.getByTitle('Filter by workspace'));
    fireEvent.click(screen.getByRole('option', { name: /All workspaces/ }));
    expect(`${window.location.pathname}${window.location.search}`).toBe('/');
    expect(branchSessionFiltersFromLocation()).toBeNull();
    expect(screen.queryByRole('button', { name: 'Clear branch filter' })).toBeNull();
    await expectScope(fetchMock, { branch: null, workspace: null, agent: 'pi' });
  });

  it('leaves the branch when the session filters are cleared', async () => {
    window.history.replaceState({}, '', branchSessionsPath(FIX));
    const fetchMock = stubBranchSessions();
    render(<App />);
    await screen.findByRole('link', { name: /Queue fix session/ });
    fireEvent.click(screen.getByTitle('Clear session filters'));
    expect(`${window.location.pathname}${window.location.search}`).toBe('/');
    expect(screen.queryByRole('button', { name: 'Clear branch filter' })).toBeNull();
    await expectScope(fetchMock, { branch: null, workspace: null, agent: null });
  });
});

describe('Sessions branch confirmation', () => {
  const FIX: BranchSessionFilters = {
    kind: 'branch',
    name: 'fix/queue',
    workspace: '/repo',
    agent: 'pi',
    since: '2026-04-11T12:00:00.000Z',
    before: '2026-04-12T12:00:00.000Z',
  };
  const ROW = conversation({ id: 'session-fix', title: 'Queue fix session', branch: 'fix/queue' });
  const TOKENS_AT = '2026-04-12T11:00:00.000Z';

  type Pending = { url: URL; resolve: (body: unknown) => void; reject: (reason: Error) => void };

  // Holds every Sessions request until the test answers it.
  function deferBranchSessions(filters: BranchSessionFilters = FIX) {
    window.history.replaceState({}, '', branchSessionsPath(filters));
    stubLocalStorage([['sigil.local.groupBy', 'none']]);
    const pending: Pending[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = new URL(String(input), 'http://localhost');
        if (url.pathname.startsWith('/api/v1/conversations') || url.pathname.startsWith('/api/v1/metrics/')) {
          return new Promise<Response>((resolve, reject) =>
            pending.push({ url, resolve: (body) => resolve(response(body)), reject }),
          );
        }
        return Promise.resolve(response({}));
      }),
    );
    render(<App />);
    return pending;
  }

  function bodyFor(url: URL, rows: ConversationSummary[], echo: Record<string, unknown>) {
    if (url.pathname === '/api/v1/conversations') return { conversations: rows, total_conversations: 3, ...echo };
    if (url.pathname === '/api/v1/metrics/conversations')
      return {
        ...metricsResponse({ matched_conversations: rows.length, aggregate: aggregate({ calls: 98765 }) }),
        ...echo,
      };
    return {
      points: [{ t: TOKENS_AT, model: 'costly-model', buckets: { ...EMPTY_BUCKETS, fresh_input: 4321 } }],
      interval_seconds: 3600,
      session_facets_applied: true,
      ...echo,
    };
  }

  async function answer(
    requests: Pending[],
    rows: ConversationSummary[],
    echo: (url: URL) => Record<string, unknown> = (url) => ({ applied_branch: url.searchParams.get('branch') }),
  ) {
    await act(async () => {
      for (const request of requests.splice(0)) request.resolve(bodyFor(request.url, rows, echo(request.url)));
    });
  }

  function expectHidden() {
    expect(screen.queryByRole('link', { name: /Queue fix session/ })).toBeNull();
    expect(screen.queryByText('98765')).toBeNull();
    expect(screen.queryByText(/No sessions match this exact/)).toBeNull();
  }

  it('shows rows and totals once all three endpoints confirm the branch', async () => {
    const pending = deferBranchSessions();
    await waitFor(() => expect(pending.length).toBeGreaterThanOrEqual(3));
    // The workspace option list is the one request without a workspace, and it
    // spans all branches because picking another workspace leaves the branch.
    for (const request of pending)
      expect(request.url.searchParams.get('branch')).toBe(
        request.url.searchParams.has('workspace') ? 'fix/queue' : null,
      );
    await answer(pending, [ROW]);
    expect(screen.getByRole('link', { name: /Queue fix session/ })).toBeTruthy();
    expect(screen.getByText('98765')).toBeTruthy();
    expect(screen.queryByText('Branch filtering unavailable')).toBeNull();
  });

  it.each(
    [
      ['missing', {}],
      ['null', { applied_branch: null }],
      ['wrong case', { applied_branch: 'Fix/Queue' }],
      ['other branch', { applied_branch: 'main' }],
    ].flatMap(([label, echo]) =>
      ['/api/v1/conversations', '/api/v1/metrics/conversations', '/api/v1/metrics/tokens'].map((endpoint) => ({
        label,
        echo: echo as Record<string, unknown>,
        endpoint,
      })),
    ),
  )('reports branch filtering unavailable for a $label echo from $endpoint', async ({ echo, endpoint }) => {
    const pending = deferBranchSessions();
    await waitFor(() => expect(pending.length).toBeGreaterThanOrEqual(3));
    await answer(pending, [ROW], (url) =>
      url.pathname === endpoint && url.searchParams.has('branch')
        ? echo
        : { applied_branch: url.searchParams.get('branch') },
    );
    expect(screen.getByText('Branch filtering unavailable')).toBeTruthy();
    expect(screen.getByText('A newer daemon is required.')).toBeTruthy();
    expectHidden();
    expect(screen.queryByText(/Failed to load session/)).toBeNull();
  });

  it('shows a filtered empty state with a way out when the branch matches nothing', async () => {
    const pending = deferBranchSessions();
    await waitFor(() => expect(pending.length).toBeGreaterThanOrEqual(3));
    await answer(pending, []);
    expect(screen.getByText(/No sessions match this exact branch/)).toBeTruthy();
    expect(screen.queryByText('Branch filtering unavailable')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Show all branches' }));
    expect(`${window.location.pathname}${window.location.search}`).toBe('/?workspace=%2Frepo');
    expect(screen.queryByRole('button', { name: 'Clear branch filter' })).toBeNull();
  });

  it('keeps a request error distinct from no matches', async () => {
    const pending = deferBranchSessions();
    await waitFor(() => expect(pending.length).toBeGreaterThanOrEqual(3));
    await act(async () => {
      for (const request of pending.splice(0)) {
        if (request.url.pathname === '/api/v1/conversations' && request.url.searchParams.has('workspace'))
          request.reject(new Error('offline'));
        else request.resolve(bodyFor(request.url, [], { applied_branch: request.url.searchParams.get('branch') }));
      }
    });
    expect(screen.getByText('Failed to load sessions')).toBeTruthy();
    expect(screen.getByText('offline')).toBeTruthy();
    expect(screen.queryByText(/No sessions match this exact/)).toBeNull();
    expect(screen.queryByText('Branch filtering unavailable')).toBeNull();
  });

  it('keeps the current branch results when a previous branch answers late', async () => {
    const pending = deferBranchSessions({ ...FIX, name: 'main' });
    await waitFor(() => expect(pending.length).toBeGreaterThanOrEqual(3));
    const stale = pending.splice(0);
    act(() => {
      window.history.pushState({}, '', branchSessionsPath(FIX));
      window.dispatchEvent(new PopStateEvent('popstate'));
    });
    await waitFor(() =>
      expect(
        pending.filter((request) => request.url.searchParams.get('branch') === 'fix/queue').length,
      ).toBeGreaterThanOrEqual(3),
    );
    await answer(pending, [ROW]);
    expect(screen.getByRole('link', { name: /Queue fix session/ })).toBeTruthy();
    const mainRow = conversation({ id: 'session-main', title: 'Main branch session', branch: 'main' });
    await answer(stale, [mainRow]);
    expect(screen.getByRole('link', { name: /Queue fix session/ })).toBeTruthy();
    expect(screen.queryByRole('link', { name: /Main branch session/ })).toBeNull();
    expect(screen.getByText('98765')).toBeTruthy();
    expect(screen.queryByText('Branch filtering unavailable')).toBeNull();
    expect(
      screen.getByRole('button', { name: 'Clear branch filter' }).closest('.session-entity-filter')?.textContent,
    ).toContain('Branch fix/queue');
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

  // The newest page gains s0 once `grown` is set. The older page fails while
  // `olderFails` is set.
  function stubLiveSessions() {
    stubLocalStorage();
    const state = { grown: false, olderFails: false };
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://localhost');
      if (url.pathname === '/api/v1/metrics/conversations') {
        return Promise.resolve(response(metricsResponse({ matched_conversations: 3 })));
      }
      if (url.pathname === '/api/v1/conversations') {
        if (url.searchParams.get('cursor') === 'c1') {
          if (state.olderFails) {
            return Promise.resolve({
              ok: false,
              status: 500,
              json: () => Promise.resolve({}),
              text: () => Promise.resolve('store unavailable'),
            } as Response);
          }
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

  it('keeps live refresh after the first older page fails', async () => {
    const { fetchMock, state } = stubLiveSessions();
    state.olderFails = true;
    render(<App />);
    await waitFor(() => expect(rowIDs()).toEqual(['s1', 's2']));
    fireEvent.click(screen.getByRole('button', { name: 'Load older sessions' }));
    await screen.findByText('Failed to load older sessions');
    const before = firstPageRequests(fetchMock);

    state.grown = true;
    live('s0');
    await waitFor(() => expect(rowIDs()).toEqual(['s0', 's1', 's2']));
    expect(firstPageRequests(fetchMock)).toBe(before + 1);
    expect(screen.queryByText('New session activity')).toBeNull();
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

  it('keeps loaded rows when the reader returns to Sessions', async () => {
    const { fetchMock, state } = stubLiveSessions();
    render(<App />);
    await waitFor(() => expect(rowIDs()).toEqual(['s1', 's2']));
    fireEvent.click(screen.getByRole('button', { name: 'Load older sessions' }));
    await waitFor(() => expect(rowIDs()).toEqual(['s1', 's2', 's3']));
    const before = firstPageRequests(fetchMock);
    const metricsRequests = () =>
      fetchMock.mock.calls.filter(([input]) => String(input).startsWith('/api/v1/metrics/conversations?')).length;

    const link = document.querySelector<HTMLAnchorElement>('a[href="/conversations/s3"]');
    if (!link) throw new Error('missing older session link');
    fireEvent.click(link, { button: 0 });
    const metricsBefore = metricsRequests();
    fireEvent.click(await screen.findByRole('link', { name: 'Back to Sessions' }));
    await waitFor(() => expect(metricsRequests()).toBeGreaterThan(metricsBefore));
    await act(() => new Promise((resolve) => setTimeout(resolve, 10)));
    expect(rowIDs()).toEqual(['s1', 's2', 's3']);
    expect(firstPageRequests(fetchMock)).toBe(before);
    expect(screen.queryByText('New session activity')).toBeNull();

    // An event seen on another screen marks the kept rows out of date.
    fireEvent.click(screen.getByRole('link', { name: 'Analytics' }));
    await screen.findByRole('heading', { name: 'Analytics' });
    const calls = fetchMock.mock.calls.length;
    state.grown = true;
    live('s0');
    await waitFor(() => expect(fetchMock.mock.calls.length).toBeGreaterThan(calls));
    fireEvent.click(screen.getByRole('link', { name: 'Sessions' }));
    await screen.findByText('New session activity');
    expect(rowIDs()).toEqual(['s1', 's2', 's3']);
    expect(firstPageRequests(fetchMock)).toBe(before);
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
  // rows. The old session, in its own workspace, is reachable through its
  // bucket or the parent's next page. Once `complete` is set, the first page
  // holds only the recent session and reports no more rows.
  function stubBuckets(state = { complete: false }) {
    stubLocalStorage();
    const recent = conversation({
      id: 'recent',
      title: 'Recent session',
      started_at: recentAt,
      last_activity: recentAt,
    });
    const mid = conversation({ id: 'mid', title: 'Mid session', started_at: midAt, last_activity: midAt });
    const old = conversation({
      id: 'old',
      title: 'Old session',
      started_at: oldAt,
      last_activity: oldAt,
      workspace: '/archive',
    });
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
        if (url.searchParams.get('cursor') === 'c1') {
          return Promise.resolve(response({ conversations: [old], total_conversations: 201, paged: true }));
        }
        if (state.complete) {
          return Promise.resolve(response({ conversations: [recent], total_conversations: 201, paged: true }));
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

  it.each([
    { name: 'keeps older loaded rows while the parent page reports more', complete: false, bars: 3 },
    { name: 'drops loaded rows that a complete parent page no longer holds', complete: true, bars: 1 },
  ])('$name under a bucket', async ({ complete, bars }) => {
    const state = { complete: false };
    const fetchMock = stubBuckets(state);
    render(<App />);
    await waitFor(() => expect(rowIDs()).toEqual(['recent', 'mid']));
    fireEvent.click(screen.getByRole('button', { name: 'Load older sessions' }));
    await waitFor(() => expect(rowIDs()).toContain('old'));
    fireEvent.click(screen.getByRole('button', { name: 'Sessions', pressed: false }));

    const sessionBars = () => screen.getAllByRole('button', { name: /: 1 session\. Filter to this time bucket/ });
    expect(sessionBars()).toHaveLength(3);
    state.complete = complete;
    const firstPages = () =>
      requests(fetchMock, '/api/v1/conversations').filter((url) => !isBucket(url) && !url.searchParams.has('cursor'));
    const sent = firstPages().length;
    fireEvent.click(sessionBars().at(-1) as HTMLElement);
    await waitFor(() => expect(rowIDs()).toEqual(['recent']));
    // The bucket's parent request answers with the first page alone.
    await waitFor(() => expect(firstPages()).toHaveLength(sent + 1));
    await act(() => new Promise((resolve) => setTimeout(resolve, 10)));

    expect(sessionBars()).toHaveLength(bars);
    fireEvent.click(screen.getByTitle('Filter by workspace'));
    await screen.findByRole('option', { name: /repo/ });
    expect(screen.queryByRole('option', { name: /archive/ }) != null).toBe(!complete);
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

  it('sends an empty window once the rolling range passes the bucket', async () => {
    const fetchMock = stubBuckets();
    render(<App />);
    await waitFor(() => expect(rowIDs()).toEqual(['recent', 'mid']));
    fireEvent.click(screen.getByRole('button', { name: /700k tokens\. Filter to this time bucket/ }));
    await waitFor(() => expect(rowIDs()).toEqual(['old']));

    const later = Date.now() + 40 * DAY;
    const clock = vi.spyOn(Date, 'now').mockReturnValue(later);
    try {
      const sent = requests(fetchMock, '/api/v1/conversations').length;
      fireEvent.click(screen.getByTitle('Refresh'));
      await waitFor(() => expect(requests(fetchMock, '/api/v1/conversations').length).toBeGreaterThan(sent));
      const refreshed = requests(fetchMock, '/api/v1/conversations').slice(sent).filter(isBucket);
      expect(refreshed).toHaveLength(1);
      expect(Date.parse(refreshed[0]?.searchParams.get('since') ?? '')).toBe(later - 90 * DAY);
      expect(width(refreshed[0] as URL)).toBe(0);
      await screen.findByText('No sessions in the selected bucket.');
    } finally {
      clock.mockRestore();
    }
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

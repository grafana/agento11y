import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  buildTranscript,
  buildTranscriptMetrics,
  type CostBreakdown,
  MetricsPanel,
  type SessionCostEstimate,
  TraceDetailView,
} from '../internal/local/web/src/detail';
import type { ConversationDetail, Generation, ModelPrices, TokenBuckets } from '../internal/local/web/src/types';
import { EMPTY_BUCKETS, metricsResponse } from './fixtures';

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  FakeEventSource.last = null;
  window.history.replaceState({}, '', '/');
});

const T0 = Date.UTC(2026, 0, 1);

function at(seconds: number): string {
  return new Date(T0 + seconds * 1000).toISOString();
}

// A generation whose input holds only a new user message opens a turn; one
// whose input is a tool result continues the current turn.
function gen(
  id: string,
  startSec: number,
  endSec: number,
  prompt: string | null,
  overrides: Partial<Generation> = {},
): Generation {
  return {
    generation_id: id,
    agent_name: 'pi',
    model: 'model-a',
    started_at: at(startSec),
    completed_at: at(endSec),
    duration_seconds: endSec - startSec,
    input: prompt
      ? [{ role: 'user', parts: [{ kind: 'text', text: prompt }] }]
      : [{ role: 'tool', parts: [{ kind: 'tool_result', tool_result: { tool_call_id: id, content_json: 'ok' } }] }],
    output: [{ role: 'assistant', parts: [{ kind: 'text', text: `answer ${id}` }] }],
    input_tokens: 0,
    output_tokens: 0,
    total_tokens: 0,
    token_buckets: { ...EMPTY_BUCKETS },
    parent_generation_ids: [],
    ...overrides,
  };
}

function breakdown(value: number | null, overrides: Partial<CostBreakdown> = {}): CostBreakdown {
  const tokens: TokenBuckets = { fresh_input: 1000, cache_read: 2000, cache_write: 300, output: 400, reasoning: 50 };
  const costs: TokenBuckets =
    value == null
      ? { ...EMPTY_BUCKETS }
      : {
          fresh_input: value * 0.5,
          cache_read: value * 0.1,
          cache_write: value * 0.1,
          output: value * 0.2,
          reasoning: value * 0.1,
        };
  return {
    tokens,
    pricedTokens: value == null ? { ...EMPTY_BUCKETS } : { ...tokens },
    costs,
    value,
    hasUsage: true,
    complete: value != null,
    unsplitTokens: 0,
    unpricedModels: [],
    ...overrides,
  };
}

const FIXTURE_STEPS = [gen('g1', 0, 120, 'Plan the refactor'), gen('g2', 130, 140, 'Run the migration')];

function renderPanel(cost: SessionCostEstimate | null, onJump = vi.fn()) {
  const turns = buildTranscript(FIXTURE_STEPS);
  const metrics = buildTranscriptMetrics(FIXTURE_STEPS, turns);
  render(
    <MetricsPanel
      conv={{ id: 'session-1', agents: ['pi'], models: ['model-a'] }}
      steps={FIXTURE_STEPS}
      turns={turns}
      metrics={metrics}
      guardEvents={[]}
      cost={cost}
      onJump={onJump}
    />,
  );
  return { turns, onJump };
}

function fixtureCost(turnValues: Array<number | null>, top: number | null, session = breakdown(1.5)) {
  const turns = buildTranscript(FIXTURE_STEPS);
  return {
    session,
    turns: new Map(turns.map((turn, index) => [turn.startGenId, breakdown(turnValues[index] ?? null)])),
    top: top == null ? null : (turns[top] ?? null),
  };
}

describe('session cost disclosure', () => {
  it('expands the estimate into a token table in series order', () => {
    renderPanel(fixtureCost([0.2, 1.3], 1));
    const toggle = screen.getByRole('button', { name: /Estimated session cost/ });
    expect(toggle.tagName).toBe('BUTTON');
    expect(toggle.textContent).toContain('$1.50');
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
    const region = document.getElementById(toggle.getAttribute('aria-controls') || '');
    expect(region?.hidden).toBe(true);

    toggle.focus();
    expect(document.activeElement).toBe(toggle);
    fireEvent.click(toggle);
    expect(toggle.getAttribute('aria-expanded')).toBe('true');
    expect(region?.hidden).toBe(false);

    const table = screen.getByRole('table', { name: 'Estimated session cost by token type' });
    expect(
      within(table)
        .getAllByRole('columnheader')
        .map((cell) => cell.textContent),
    ).toEqual(['Token type', 'Tokens', 'Est. cost']);
    const rows = within(table)
      .getAllByRole('row')
      .slice(1)
      .map((row) => [...row.children].map((cell) => cell.textContent));
    expect(rows).toEqual([
      ['Input', '1k', '$0.75'],
      ['Cache read', '2k', '$0.15'],
      ['Cache write', '300', '$0.15'],
      ['Output', '400', '$0.30'],
      ['Reasoning', '50', '$0.15'],
      ['Total', '3.8k', '$1.50'],
    ]);
    expect(screen.getByText(/Input excludes cached tokens\. Reasoning is priced at the output rate\./)).toBeTruthy();

    fireEvent.click(toggle);
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
  });

  it('marks a partial subtotal and names what it excludes', () => {
    const session = breakdown(1.5, {
      complete: false,
      tokens: { fresh_input: 3000, cache_read: 2000, cache_write: 300, output: 400, reasoning: 50 },
      unpricedModels: ['mystery-model'],
    });
    renderPanel(fixtureCost([0.2, null], null, session));
    const toggle = screen.getByRole('button', { name: /Estimated session cost/ });
    expect(toggle.textContent).toContain('Partial');
    expect(screen.getByText(/Partial: 2k tokens from mystery-model have no known rate\./)).toBeTruthy();
    expect(screen.queryByRole('button', { name: /Most expensive turn/ })).toBeNull();
    fireEvent.click(toggle);
    const input = screen.getByRole('row', { name: /Input/ });
    expect(input.textContent).toContain('3k');
    expect(input.textContent).toContain('≥$0.75');
    expect(toggle.textContent).toContain('≥$1.50');
    expect(screen.getByRole('row', { name: /Total/ }).textContent).toContain('≥$1.50');
    expect(screen.getByText(/A ≥ marks an amount that excludes tokens without a known rate\./)).toBeTruthy();
  });

  it('shows an unavailable estimate without a disclosure when tokens have no split', () => {
    const session = breakdown(null, { tokens: { ...EMPTY_BUCKETS }, complete: false, unsplitTokens: 4200 });
    renderPanel(fixtureCost([null, null], null, session));
    expect(screen.queryByRole('button', { name: /Estimated session cost/ })).toBeNull();
    const region = screen.getByRole('region', { name: 'Estimated session cost' });
    expect(region.textContent).toContain('Estimated session cost-');
    expect(region.textContent).toContain('Unavailable: 4.2k tokens were recorded without a split by type.');
  });
});

describe('turn cost navigation', () => {
  it('jumps to the most expensive turn', () => {
    const { turns, onJump } = renderPanel(fixtureCost([0.2, 1.3], 1));
    const shortcut = screen.getByRole('button', { name: /Most expensive turn/ });
    expect(shortcut.textContent).toContain('Turn 2 · $1.30');
    fireEvent.click(shortcut);
    expect(onJump).toHaveBeenCalledWith(turns[1]?.startGenId);
  });

  it('gives each timeline row its turn, duration and estimated cost', () => {
    const { turns, onJump } = renderPanel(fixtureCost([0.2, 1.3], 1));
    const first = screen.getByRole('button', { name: 'Turn 1, 2m, estimated cost $0.20, slowest' });
    const second = screen.getByRole('button', { name: 'Turn 2, 10s, estimated cost $1.30, most expensive' });
    expect(first.textContent).toContain('$0.20');
    expect(second.textContent).toContain('$1.30');
    fireEvent.click(second);
    expect(onJump).toHaveBeenCalledWith(turns[1]?.startGenId);
  });

  it('marks partial and unavailable turns', () => {
    const cost = fixtureCost([null, null], null, breakdown(0.2, { complete: false, unpricedModels: ['x'] }));
    const [first] = buildTranscript(FIXTURE_STEPS);
    cost.turns.set(first?.startGenId ?? '', breakdown(0.2, { complete: false, unpricedModels: ['x'] }));
    renderPanel(cost);
    const partial = screen.getByRole('button', { name: 'Turn 1, 2m, partial estimated cost ≥$0.20, slowest' });
    expect(partial.textContent).toContain('≥$0.20');
    expect(screen.getByText('≥ partial cost')).toBeTruthy();
    const unavailable = screen.getByRole('button', { name: 'Turn 2, 10s, estimated cost unavailable' });
    expect(unavailable.textContent?.endsWith('-')).toBe(true);
  });

  it('shows a sub-cent partial turn as a lower bound', () => {
    const cost = fixtureCost([null, null], null, breakdown(0.0003, { complete: false, unpricedModels: ['x'] }));
    const [first] = buildTranscript(FIXTURE_STEPS);
    cost.turns.set(first?.startGenId ?? '', breakdown(0.0003, { complete: false, unpricedModels: ['x'] }));
    renderPanel(cost);
    const partial = screen.getByRole('button', { name: 'Turn 1, 2m, partial estimated cost ≥$0.0003, slowest' });
    expect(partial.textContent).toContain('≥$0.0003');
    expect(partial.textContent).not.toContain('<');
  });

  it('renders no cost row while the detail belongs to another session', () => {
    renderPanel(null);
    expect(screen.queryByRole('region', { name: 'Estimated session cost' })).toBeNull();
    expect(screen.getByRole('button', { name: 'Turn 1, 2m, estimated cost unavailable, slowest' })).toBeTruthy();
  });
});

// ---------- the detail screen, end to end ----------

const A = '01a1b6bf-e6c8-7627-a64e-26fbc210f69f';
const B = '9f3c2a10-4b7e-4d21-9c5a-0e8f6d1b2c3a';
const MODELS_DEV = 'https://models.dev/api.json';
const PRICES: ModelPrices = {
  'costly-model': { input: 10, output: 20, cache_read: 1, cache_write: 12.5 },
  'a-cheap': { input: 1, output: 1 },
  'z-pricey': { input: 100, output: 100 },
};

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (error: unknown) => void;
  const promise = new Promise<T>((done, fail) => {
    resolve = done;
    reject = fail;
  });
  return { promise, resolve, reject };
}

class FakeEventSource {
  static last: FakeEventSource | null = null;
  onmessage: ((event: { data: string }) => void) | null = null;
  constructor() {
    FakeEventSource.last = this;
  }
  close() {}
}

function usage(
  id: string,
  startSec: number,
  endSec: number,
  prompt: string | null,
  model: string,
  tokens: Partial<TokenBuckets>,
  overrides: Partial<Generation> = {},
) {
  const token_buckets = { ...EMPTY_BUCKETS, ...tokens };
  const total = Object.values(token_buckets).reduce((sum, value) => sum + value, 0);
  return gen(id, startSec, endSec, prompt, { model, token_buckets, total_tokens: total, ...overrides });
}

function session(id: string, generations: Generation[]): ConversationDetail {
  return { id, generations };
}

// An earlier cheap turn and a later pricey one: $1 + $100, the Sessions row
// figure for the same usage.
const MIXED = [
  usage('g1', 0, 600, 'Plan the refactor', 'a-cheap', { fresh_input: 1e6 }),
  usage('g2', 3600, 3620, 'Run the migration', 'z-pricey', { fresh_input: 1e6 }),
];

function stubLocalStorage(prices: ModelPrices | null) {
  const stored = new Map<string, string>();
  if (prices) stored.set('sigil.modelPrices.v1', JSON.stringify({ at: Date.now(), map: prices }));
  vi.stubGlobal('localStorage', {
    getItem: (key: string) => stored.get(key) ?? null,
    setItem: (key: string, value: string) => stored.set(key, value),
    removeItem: (key: string) => stored.delete(key),
  });
}

// Each detail request takes the next queued response; an empty queue never
// settles. models.dev answers with the given promise.
function installFetch(queues: Record<string, Promise<Response>[]>, catalog: () => Promise<Response>) {
  const fetchMock = vi.fn((input: string | URL | Request) => {
    const url = String(input);
    if (url === MODELS_DEV) return catalog();
    const prefix = '/api/v1/conversations/';
    if (url.startsWith(prefix)) {
      const id = decodeURIComponent(url.slice(prefix.length));
      return queues[id]?.shift() ?? new Promise<Response>(() => {});
    }
    if (url.startsWith('/api/v1/conversations?')) {
      return Promise.resolve(jsonResponse({ conversations: [], total_conversations: 0 }));
    }
    if (url.startsWith('/api/v1/metrics/conversations?')) return Promise.resolve(jsonResponse(metricsResponse()));
    if (url.startsWith('/api/v1/metrics/tokens'))
      return Promise.resolve(jsonResponse({ interval_seconds: 10, points: [] }));
    if (url === '/api/v1/history/agents') return Promise.resolve(jsonResponse({ agents: [] }));
    if (url === '/api/v1/history/offer') return Promise.resolve(jsonResponse({ offers: [] }));
    return Promise.resolve(jsonResponse({}));
  });
  vi.stubGlobal('fetch', fetchMock);
  vi.stubGlobal('EventSource', FakeEventSource);
  return fetchMock;
}

function requests(fetchMock: ReturnType<typeof installFetch>, url: string) {
  return fetchMock.mock.calls.filter(([input]) => String(input) === url).length;
}

// The price catalog promise lives in module state, so each test loads a
// fresh copy of the viewer to start with nothing fetched.
async function renderApp() {
  vi.resetModules();
  const { App } = await import('../internal/local/web/src/app');
  await act(async () => {
    render(<App />);
  });
}

function costRegion() {
  return screen.queryByRole('region', { name: 'Estimated session cost' });
}

function costToggle() {
  return screen.getByRole('button', { name: /^Estimated session cost/ });
}

function navigate(id: string) {
  act(() => {
    window.history.pushState({}, '', `/conversations/${id}`);
    window.dispatchEvent(new PopStateEvent('popstate'));
  });
}

describe('estimated session cost from a direct link', () => {
  beforeEach(() => {
    window.history.replaceState({}, '', `/conversations/${A}`);
  });

  it('prices the whole session per model, the same as the Sessions row', async () => {
    stubLocalStorage(PRICES);
    const fetchMock = installFetch({ [A]: [Promise.resolve(jsonResponse(session(A, MIXED)))] }, () =>
      Promise.resolve(jsonResponse({})),
    );
    await renderApp();
    await waitFor(() => expect(costToggle().textContent).toContain('$101'));
    // The detail request takes no range, so an Analytics window cannot drop the earlier turn.
    expect(requests(fetchMock, `/api/v1/conversations/${A}`)).toBe(1);
    expect(requests(fetchMock, MODELS_DEV)).toBe(0);
    expect(screen.getByRole('button', { name: 'Turn 1, 10m, estimated cost $1, slowest' })).toBeTruthy();
    expect(screen.getByRole('button', { name: /Most expensive turn/ }).textContent).toContain('Turn 2 · $100');
  });

  it('jumps to a short turn whose nested subagent makes it the most expensive', async () => {
    stubLocalStorage(PRICES);
    const steps = [
      usage('g1', 0, 600, 'Plan the refactor', 'costly-model', { fresh_input: 1e5 }),
      usage('g2', 700, 720, 'Run the migration', 'costly-model', { fresh_input: 1000 }),
      usage(
        's1',
        701,
        710,
        null,
        'costly-model',
        { output: 1e5 },
        {
          agent_name: 'pi/explore',
          parent_generation_ids: ['g2'],
        },
      ),
      usage(
        's2',
        702,
        708,
        null,
        'costly-model',
        { cache_write: 1e5 },
        {
          agent_name: 'pi/nested',
          parent_generation_ids: ['s1'],
        },
      ),
    ];
    installFetch({ [A]: [Promise.resolve(jsonResponse(session(A, steps)))] }, () => Promise.resolve(jsonResponse({})));
    const scrollTo = vi.fn();
    vi.stubGlobal('scrollTo', scrollTo);
    await renderApp();
    // Turn 1: $1. Turn 2: $0.01 + $2 + $1.25, with each subagent call counted once.
    const shortcut = await screen.findByRole('button', { name: /Most expensive turn/ });
    expect(shortcut.textContent).toContain('Turn 2 · $3.26');
    expect(costToggle().textContent).toContain('$4.26');
    expect(screen.getByRole('button', { name: 'Turn 1, 10m, estimated cost $1, slowest' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Turn 2, 20s, estimated cost $3.26, most expensive' })).toBeTruthy();

    fireEvent.click(shortcut);
    await waitFor(() => expect(document.querySelector('.sigil-step-flash')).toBeTruthy());
    const flashed = document.querySelector('.sigil-step-flash') as HTMLElement;
    expect(within(flashed).getAllByText('Run the migration').length).toBeGreaterThan(0);
    expect(scrollTo).toHaveBeenCalled();
  });

  it('starts from bundled rates and updates in place when the catalog arrives', async () => {
    stubLocalStorage(null);
    const catalog = deferred<Response>();
    const steps = [
      usage('g1', 0, 10, 'Plan the refactor', 'claude-sonnet-4-5', { fresh_input: 1e6 }),
      usage('g2', 20, 30, 'Run the migration', 'costly-model', { fresh_input: 1e6 }),
    ];
    const fetchMock = installFetch({ [A]: [Promise.resolve(jsonResponse(session(A, steps)))] }, () => catalog.promise);
    await renderApp();
    await waitFor(() => expect(costToggle().textContent).toContain('$3'));
    expect(costToggle().textContent).toContain('Partial');
    expect(costRegion()?.textContent).toContain('1M tokens from costly-model have no known rate.');
    expect(screen.queryByRole('button', { name: /Most expensive turn/ })).toBeNull();
    expect(requests(fetchMock, MODELS_DEV)).toBe(1);

    fireEvent.click(costToggle());
    expect(costToggle().getAttribute('aria-expanded')).toBe('true');
    await act(async () => {
      catalog.resolve(
        jsonResponse({
          anthropic: { models: { 'claude-sonnet-4-5': { cost: { input: 3, output: 15 } } } },
          other: { models: { 'costly-model': { cost: PRICES['costly-model'] } } },
        }),
      );
    });
    await waitFor(() => expect(costToggle().textContent).toContain('$13'));
    expect(costToggle().textContent).not.toContain('Partial');
    expect(costToggle().getAttribute('aria-expanded')).toBe('true');
    expect(screen.getByRole('button', { name: /Most expensive turn/ }).textContent).toContain('Turn 2 · $10');
  });

  it('prices bundled models offline and leaves the rest unpriced', async () => {
    stubLocalStorage(null);
    const steps = [
      usage('g1', 0, 10, 'Plan the refactor', 'claude-opus-4-1', { fresh_input: 1e6, cache_read: 1e6 }),
      usage('g2', 20, 30, 'Run the migration', 'mystery-model', { output: 2000 }),
    ];
    installFetch({ [A]: [Promise.resolve(jsonResponse(session(A, steps)))] }, () =>
      Promise.reject(new TypeError('offline')),
    );
    await renderApp();
    await waitFor(() => expect(costToggle().textContent).toContain('$5.50'));
    expect(costToggle().textContent).toContain('Partial');
    expect(screen.getByRole('button', { name: 'Turn 2, 10s, estimated cost unavailable' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: /Most expensive turn/ })).toBeNull();
    fireEvent.click(costToggle());
    expect(screen.getByRole('row', { name: /Output/ }).textContent).toBe('Output2k-');
  });

  it('shows no estimate and no shortcut for a total without token types', async () => {
    stubLocalStorage(PRICES);
    const steps = [usage('g1', 0, 10, 'Plan the refactor', 'costly-model', {}, { total_tokens: 4200 })];
    installFetch({ [A]: [Promise.resolve(jsonResponse(session(A, steps)))] }, () => Promise.resolve(jsonResponse({})));
    await renderApp();
    await waitFor(() =>
      expect(costRegion()?.textContent).toContain('4.2k tokens were recorded without a split by type.'),
    );
    expect(screen.getByText('4.2k')).toBeTruthy();
    expect(screen.queryByRole('button', { name: /^Estimated session cost/ })).toBeNull();
    expect(screen.queryByRole('button', { name: /Most expensive turn/ })).toBeNull();
  });

  it('keeps the missing-usage notice and hides the estimate when nothing was recorded', async () => {
    stubLocalStorage(PRICES);
    const steps = [usage('g1', 0, 10, 'Plan the refactor', 'costly-model', {})];
    installFetch({ [A]: [Promise.resolve(jsonResponse(session(A, steps)))] }, () => Promise.resolve(jsonResponse({})));
    await renderApp();
    await screen.findByText(/No token usage was recorded for this pi session/);
    expect(costRegion()).toBeNull();
    expect(screen.queryByRole('button', { name: /Most expensive turn/ })).toBeNull();
  });

  it('shows $0 for free usage without a shortcut', async () => {
    stubLocalStorage({ free: { input: 0, output: 0 } });
    const steps = [usage('g1', 0, 10, 'Plan the refactor', 'free', { fresh_input: 1e6 })];
    installFetch({ [A]: [Promise.resolve(jsonResponse(session(A, steps)))] }, () => Promise.resolve(jsonResponse({})));
    await renderApp();
    await waitFor(() => expect(costToggle().textContent).toContain('$0'));
    expect(screen.queryByRole('button', { name: /Most expensive turn/ })).toBeNull();
  });

  it('re-ranks turns on a live update without closing the breakdown', async () => {
    stubLocalStorage(PRICES);
    const first = [MIXED[1] as Generation];
    const live = [...first, usage('g3', 4000, 4010, 'Check the results', 'z-pricey', { fresh_input: 2e6 })];
    const fetchMock = installFetch(
      { [A]: [Promise.resolve(jsonResponse(session(A, first))), Promise.resolve(jsonResponse(session(A, live)))] },
      () => Promise.resolve(jsonResponse({})),
    );
    await renderApp();
    await waitFor(() => expect(costToggle().textContent).toContain('$100'));
    fireEvent.click(costToggle());

    act(() => {
      FakeEventSource.last?.onmessage?.({ data: JSON.stringify({ conversation_id: A, generation_id: 'g3' }) });
    });
    await waitFor(() => expect(requests(fetchMock, `/api/v1/conversations/${A}`)).toBe(2));
    await waitFor(() => expect(costToggle().textContent).toContain('$300'));
    expect(costToggle().getAttribute('aria-expanded')).toBe('true');
    expect(screen.getByRole('button', { name: /Most expensive turn/ }).textContent).toContain('Turn 2 · $200');
  });

  it('never shows the previous session estimate after a switch', async () => {
    stubLocalStorage(PRICES);
    const lateA = deferred<Response>();
    const pendingB = deferred<Response>();
    installFetch(
      {
        [A]: [Promise.resolve(jsonResponse(session(A, MIXED))), lateA.promise],
        [B]: [pendingB.promise],
      },
      () => Promise.resolve(jsonResponse({})),
    );
    await renderApp();
    await waitFor(() => expect(costToggle().textContent).toContain('$101'));

    // A live refresh for A is still in flight when B opens.
    act(() => {
      FakeEventSource.last?.onmessage?.({ data: JSON.stringify({ conversation_id: A, generation_id: 'g9' }) });
    });
    await new Promise((done) => setTimeout(done, 400));
    navigate(B);
    await waitFor(() => expect(costRegion()).toBeNull());
    await act(async () => {
      lateA.resolve(jsonResponse(session(A, MIXED)));
    });
    expect(costRegion()).toBeNull();

    await act(async () => {
      pendingB.resolve(
        jsonResponse(session(B, [usage('b1', 0, 10, 'Other work', 'costly-model', { fresh_input: 1e5 })])),
      );
    });
    await waitFor(() => expect(costToggle().textContent).toContain('$1'));
    expect(costToggle().textContent).not.toContain('$101');
  });
});

describe('estimate ownership', () => {
  it('prices only detail that belongs to the open session', async () => {
    stubLocalStorage(PRICES);
    vi.stubGlobal(
      'fetch',
      vi.fn(() => Promise.resolve(jsonResponse({}))),
    );
    const props = { loading: false, error: null, backHref: '/', backLabel: 'Sessions', onBack: () => {} };
    const { rerender } = render(
      <TraceDetailView conv={{ id: B, agents: ['pi'], models: [] }} detail={session(A, MIXED)} {...props} />,
    );
    await act(async () => {});
    expect(costRegion()).toBeNull();
    rerender(<TraceDetailView conv={{ id: A, agents: ['pi'], models: [] }} detail={session(A, MIXED)} {...props} />);
    await waitFor(() => expect(costToggle().textContent).toContain('$101'));
  });
});

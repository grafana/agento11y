import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { App } from '../internal/local/web/src/app';
import { conversationPath, replayRouteActive, securityRouteActive } from '../internal/local/web/src/routing';
import type { ReplayBaseline, ReplayRow } from '../internal/local/web/src/types';
import { guardEventsResponse, guardFixtureConversation, guardMetricsResponse, metricsResponse } from './fixtures';

const baseline: ReplayBaseline = {
  preparing: false,
  limits: { calls: 250000, readBytes: 512 << 20 },
  scope: { days: 30, before: '2026-12-16T12:00:00Z', projects: [], agents: [] },
  revision: 'original',
  enabled: false,
  coverage: {
    calls: 12476,
    sessions: 318,
    agents: [
      { id: 'a', label: 'Claude Code' },
      { id: 'b', label: 'Codex' },
    ],
    projects: [],
    unreadable: 0,
    unplaced: 0,
  },
  packs: [
    { id: 'git', title: 'Git safety', enabled: false, kind: 'deny', description: '', detail: '' },
    { id: 'secrets', title: 'Secret redaction', enabled: false, kind: 'redact', description: '', detail: '' },
  ],
  commands: {},
};

function installFetch(responses: Record<string, (init?: RequestInit) => Promise<Response>> = {}) {
  const fetchMock = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    if (responses[url]) return responses[url](init);
    let body: unknown = {};
    if (url === '/api/v1/config')
      body = { settings: { theme: 'dark', guards: 'off', tags: [] }, preview: '', path: '/tmp/config.env' };
    if (url === '/api/v1/guards') body = { enabled: false, packs: baseline.packs, rules: [] };
    if (url === '/api/v1/guards:replay') body = baseline;
    if (url.startsWith('/api/v1/conversations/'))
      body = guardFixtureConversation(url.slice('/api/v1/conversations/'.length));
    if (url.startsWith('/api/v1/conversations?')) body = { conversations: [], total_conversations: 0 };
    if (url.startsWith('/api/v1/metrics/conversations?')) body = metricsResponse();
    if (url.startsWith('/api/v1/metrics/tokens')) body = { interval_seconds: 10, points: [] };
    if (url === '/api/v1/history/agents') body = { agents: [] };
    if (url === '/api/v1/history/offer') body = { offers: [] };
    if (url.startsWith('/api/v1/metrics/guards?')) body = guardMetricsResponse();
    if (url.startsWith('/api/v1/guards/events?')) body = guardEventsResponse();
    return Promise.resolve(new Response(JSON.stringify(body), { headers: { 'Content-Type': 'application/json' } }));
  });
  vi.stubGlobal('fetch', fetchMock);
  vi.stubGlobal('EventSource', undefined);
  return fetchMock;
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  window.history.replaceState({}, '', '/');
});

describe('Security page', () => {
  it.each([
    { path: '/security', title: 'Loading security…' },
    { path: '/settings', title: 'Loading settings…' },
  ])('shows section-specific config loading at $path', async ({ path, title }) => {
    installFetch({ '/api/v1/config': () => new Promise<Response>(() => {}) });
    window.history.replaceState({}, '', path);
    render(<App />);
    expect(await screen.findByText(title)).toBeTruthy();
    expect(screen.queryByRole('switch', { name: 'Enable guards' })).toBeNull();
  });

  it.each([
    { path: '/security', title: 'Failed to load security settings' },
    { path: '/settings', title: 'Failed to load settings' },
  ])('shows section-specific config errors at $path', async ({ path, title }) => {
    installFetch({ '/api/v1/config': () => Promise.resolve(new Response('config unavailable', { status: 500 })) });
    window.history.replaceState({}, '', path);
    render(<App />);
    expect(await screen.findByText(title)).toBeTruthy();
    expect(screen.getByText('config unavailable')).toBeTruthy();
    expect(screen.queryByRole('switch', { name: 'Enable guards' })).toBeNull();
  });

  it('loads the 30-day count without waiting for config or running a comparison', async () => {
    const fetchMock = installFetch({ '/api/v1/config': () => new Promise<Response>(() => {}) });
    window.history.replaceState({}, '', '/security');
    render(<App />);
    const card = screen.getByRole('link', { name: /Test guard packs with Guard Replay/ });
    expect(card.getAttribute('href')).toBe('/security/replay');
    expect(within(card).getByText('Experimental')).toBeTruthy();
    expect(
      await within(card).findByText('12,476 recorded tool calls · 318 sessions · Claude Code, Codex'),
    ).toBeTruthy();
    const requests = fetchMock.mock.calls.filter(([url]) => url === '/api/v1/guards:replay');
    expect(requests.map(([, init]) => JSON.parse(String(init?.body)))).toEqual([{ op: 'scope' }]);
    expect(requests[0]?.[1]?.method).toBe('POST');
    const pushState = vi.spyOn(window.history, 'pushState');
    expect(fireEvent.click(card, { ctrlKey: true })).toBe(true);
    expect(pushState).not.toHaveBeenCalled();
  });

  it('keeps Guard activity, packs and the Replay link available if the count fails', async () => {
    installFetch({ '/api/v1/guards:replay': async () => new Response('busy', { status: 429 }) });
    window.history.replaceState({}, '', '/security');
    render(<App />);
    const card = await screen.findByRole('link', { name: /Test guard packs with Guard Replay/ });
    expect(await within(card).findByText(/counts are unavailable/)).toBeTruthy();
    expect(await screen.findByRole('switch', { name: 'Enable guards' })).toBeTruthy();
    expect(screen.getByRole('region', { name: 'Guard activity' })).toBeTruthy();
    fireEvent.click(card);
    expect(window.location.pathname).toBe('/security/replay');
    expect(await screen.findByRole('heading', { name: 'Guard Replay' })).toBeTruthy();
  });

  it('shows pack loading separately from config loading', async () => {
    installFetch({ '/api/v1/guards': () => new Promise<Response>(() => {}) });
    window.history.replaceState({}, '', '/security');
    render(<App />);
    expect(await screen.findByText('Loading guard packs…')).toBeTruthy();
    expect(screen.queryByText('Loading security…')).toBeNull();
    expect(screen.getByRole('switch', { name: 'Enable guards' }).hasAttribute('disabled')).toBe(true);
  });

  it('keeps guard load errors on Security', async () => {
    installFetch({ '/api/v1/guards': () => Promise.resolve(new Response('cannot read guards.toml', { status: 500 })) });
    window.history.replaceState({}, '', '/security');
    render(<App />);
    expect(await screen.findByText('cannot read guards.toml')).toBeTruthy();
    expect(screen.getByRole('heading', { name: 'Security' })).toBeTruthy();
    expect(screen.queryByText('Loading guard packs…')).toBeNull();
    expect(screen.getByRole('switch', { name: 'Enable guards' }).hasAttribute('disabled')).toBe(true);
  });

  it('preserves the rules path, setup prompt, and compilation warnings', async () => {
    installFetch({
      '/api/v1/guards': () =>
        Promise.resolve(
          new Response(
            JSON.stringify({
              path: '/tmp/guards.toml',
              packs: [],
              rules: [],
              errors: ['invalid rule expression'],
            }),
          ),
        ),
    });
    window.history.replaceState({}, '', '/security');
    render(<App />);
    expect(await screen.findByText('Some rules did not compile')).toBeTruthy();
    expect(screen.getByText('invalid rule expression')).toBeTruthy();
    expect(screen.getByText('/tmp/guards.toml')).toBeTruthy();
    expect(screen.getByText('agento11y skills show setup-local-guards')).toBeTruthy();
  });

  it('keeps the Local settings route and follows its Security link without losing edits', async () => {
    const fetchMock = installFetch();
    window.history.replaceState({}, '', '/settings?tab=local');
    render(<App />);
    await screen.findByRole('switch', { name: 'Debug logging' });
    for (const text of ['Tags', 'Appearance', 'Runtime', 'Identity (optional)'])
      expect(screen.getByText(text)).toBeTruthy();
    expect(screen.queryByRole('switch', { name: 'Enable guards' })).toBeNull();
    expect(fetchMock.mock.calls.filter(([url]) => url === '/api/v1/guards')).toHaveLength(0);
    fireEvent.click(screen.getByRole('switch', { name: 'Debug logging' }));
    fireEvent.click(within(screen.getByText(/Manage local guards in/)).getByRole('link', { name: 'Security' }));
    expect(await screen.findByRole('heading', { name: 'Security' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Save to config.env' })).toBeNull();
    await act(async () => window.history.back());
    await screen.findByRole('switch', { name: 'Debug logging' });
    expect(window.location.search).toBe('?tab=local');
    expect(screen.getByRole('switch', { name: 'Debug logging' }).getAttribute('aria-checked')).toBe('true');
    expect(screen.getByRole('button', { name: 'Save to config.env' })).toBeTruthy();
  });
});

describe('Security navigation', () => {
  it.each(['/security', '/security/'])('recognizes direct loads at %s', async (path) => {
    installFetch();
    window.history.replaceState({}, '', path);
    expect(securityRouteActive()).toBe(true);
    render(<App />);
    await waitFor(() => expect(document.title).toBe('Security · agento11y local'));
    expect(screen.getByRole('link', { name: 'Security' }).getAttribute('aria-current')).toBe('page');
    expect(await screen.findByRole('heading', { name: 'Security' })).toBeTruthy();
    expect(await screen.findByRole('switch', { name: 'Enable guards' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Save to config.env' })).toBeNull();
    expect(screen.queryByText('config.env preview')).toBeNull();
  });

  it.each([
    '/security/replay',
    '/security/replay/',
  ])('opens %s under Security without starting Guard activity', async (path) => {
    const fetchMock = installFetch();
    window.history.replaceState({}, '', `${path}?pack=git`);
    expect(replayRouteActive()).toBe(true);
    expect(securityRouteActive()).toBe(false);
    render(<App />);
    expect((await screen.findByRole<HTMLInputElement>('checkbox', { name: 'Git safety' })).checked).toBe(true);
    expect(document.title).toBe('Guard Replay · agento11y local');
    const security = screen.getAllByRole('link', { name: 'Security' });
    expect(security.some((link) => link.getAttribute('aria-current') === 'page')).toBe(true);
    expect(window.location.search).toBe('?pack=git');
    expect(fetchMock.mock.calls.some(([url]) => String(url).startsWith('/api/v1/metrics/guards'))).toBe(false);
    fireEvent.click(within(screen.getByRole('navigation', { name: 'Breadcrumb' })).getByRole('link'));
    expect(await screen.findByRole('heading', { name: 'Security' })).toBeTruthy();
    await act(async () => window.history.back());
    expect(await screen.findByRole('heading', { name: 'Guard Replay' })).toBeTruthy();
    expect(window.location.search).toBe('?pack=git');
  });

  it('keeps unsaved Settings edits, the draft and the run across a visit to a replayed call', async () => {
    const row: ReplayRow = {
      key: 'first',
      at: '2026-12-10T10:00:00Z',
      agent: 'claude-code',
      project: 'demo',
      title: 'Squash release branch',
      conversation: 's4',
      generation: 's4-gen',
      ordinal: 0,
      tool: 'Bash',
      attempt: [{ text: 'git push --force origin release/1.9' }],
      current: { outcome: 'allowed' },
      proposed: { outcome: 'blocked', rule: 'pack.git' },
      guard: 'pack.git',
      explanation: 'A force push can replace remote commits.',
    };
    const changed = { calls: 1, sessions: 1 };
    const ops: string[] = [];
    const fetchMock = installFetch({
      '/api/v1/guards:replay': async (init) => {
        const { op, draft } = JSON.parse(String(init?.body));
        ops.push(op);
        if (op === 'scope') return Response.json(baseline);
        if (op === 'detail') return Response.json({ row, frequency: changed });
        return Response.json({
          ...baseline,
          runId: 'run',
          elapsedMs: 20,
          review: draft,
          page: { rows: [row], total: 1 },
          stats: {
            current: { allowed: 12476, blocked: 0, redacted: 0, unknown: 0 },
            proposed: { allowed: 12475, blocked: 1, redacted: 0, unknown: 0 },
            changed,
            transitions: { 'allowed:blocked': 1 },
            guards: { 'pack.git': changed },
            commands: {},
            gaps: {},
          },
        });
      },
    });
    window.history.replaceState({}, '', '/settings?tab=local');
    render(<App />);
    fireEvent.click(await screen.findByRole('switch', { name: 'Debug logging' }));
    fireEvent.click(within(screen.getByText(/Manage local guards in/)).getByRole('link'));
    fireEvent.click(await screen.findByRole('link', { name: 'Try in Guard Replay: Git safety' }));
    expect(window.location.search).toBe('?pack=git');
    expect((await screen.findByRole<HTMLInputElement>('checkbox', { name: 'Git safety' })).checked).toBe(true);
    const extra = screen.getByRole<HTMLInputElement>('checkbox', { name: 'Secret redaction' });
    expect(extra.checked).toBe(false);
    fireEvent.click(extra);
    fireEvent.click(screen.getByRole('button', { name: 'Run replay' }));
    fireEvent.click(await screen.findByRole('button', { name: /Inspect call/ }));
    fireEvent.click(await screen.findByRole('link', { name: /Open conversation/ }));
    const back = await screen.findByRole('link', { name: 'Back to Guard Replay' });
    expect(back.getAttribute('href')).toBe('/security/replay?pack=git');
    expect(`${location.pathname}${location.search}${location.hash}`).toBe(conversationPath('s4', 's4-gen', 0));
    expect(screen.queryByRole('heading', { name: 'Guard Replay' })).toBeNull();
    await act(async () => window.history.back());
    expect(await screen.findByRole('heading', { name: 'Guard Replay' })).toBeTruthy();
    expect(screen.getByRole<HTMLInputElement>('checkbox', { name: 'Secret redaction' }).checked).toBe(true);
    await act(async () => window.history.forward());
    fireEvent.click(await screen.findByRole('link', { name: 'Back to Guard Replay' }));
    expect(await screen.findByRole('button', { name: 'Replay again' })).toBeTruthy();
    expect(window.location.search).toBe('?pack=git');
    expect(ops).toEqual(['scope', 'scope', 'run', 'detail']);
    fireEvent.click(screen.getByRole('link', { name: 'Settings' }));
    fireEvent.click(await screen.findByRole('button', { name: /^Local Tags/ }));
    expect(screen.getByRole('switch', { name: 'Debug logging' }).getAttribute('aria-checked')).toBe('true');
    expect(fetchMock.mock.calls.some(([, init]) => init?.method === 'PUT')).toBe(false);
  });

  it.each(['/settings', '/security/nested', '/'])('rejects unrelated routes at %s', (path) => {
    window.history.replaceState({}, '', path);
    expect(securityRouteActive()).toBe(false);
  });

  it.each(['Settings', 'Analytics', 'Sessions'])('navigates to %s and returns through history', async (name) => {
    const fetchMock = installFetch();
    window.history.replaceState({}, '', '/security');
    render(<App />);
    await waitFor(() => expect(document.title).toContain('Security'));
    fireEvent.click(screen.getByRole('link', { name }));
    await waitFor(() => expect(document.title).not.toContain('Security'));
    const reads = fetchMock.mock.calls.filter(([url]) => url === '/api/v1/config').length;
    await act(async () => window.history.back());
    await waitFor(() => expect(document.title).toBe('Security · agento11y local'));
    expect(screen.getByRole('link', { name: 'Security' }).getAttribute('aria-current')).toBe('page');
    await waitFor(() =>
      expect(fetchMock.mock.calls.filter(([url]) => url === '/api/v1/config').length).toBeGreaterThan(reads),
    );
    await act(async () => window.history.forward());
    await waitFor(() => expect(document.title).not.toContain('Security'));
    fireEvent.click(screen.getByRole('link', { name: 'Security' }));
    await waitFor(() => expect(window.location.pathname).toBe('/security'));
    expect(document.title).toBe('Security · agento11y local');
  });

  it.each([
    { ctrlKey: true },
    { metaKey: true },
    { shiftKey: true },
    { button: 1 },
  ])('preserves native modified navigation %j', async (modifiers) => {
    installFetch();
    window.history.replaceState({}, '', '/settings');
    render(<App />);
    await waitFor(() => expect(document.title).toContain('Settings'));
    const link = screen.getByRole('link', { name: 'Security' });
    expect(link.getAttribute('href')).toBe('/security');
    const pushState = vi.spyOn(window.history, 'pushState');
    expect(fireEvent.click(link, modifiers)).toBe(true);
    expect(pushState).not.toHaveBeenCalled();
    expect(document.title).toContain('Settings');
  });

  it.each([{ ctrlKey: true }, { metaKey: true }])('opens session search with %j K', async (modifier) => {
    installFetch();
    window.history.replaceState({}, '', '/security');
    render(<App />);
    await waitFor(() => expect(document.title).toContain('Security'));
    fireEvent.keyDown(window, { key: 'k', ...modifier });
    await waitFor(() => expect(window.location.pathname).toBe('/'));
    await waitFor(() => expect(document.activeElement?.tagName).toBe('INPUT'));
  });
});

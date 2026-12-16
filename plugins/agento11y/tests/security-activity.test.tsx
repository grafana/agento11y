import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../internal/local/web/src/app';
import { formatBucketLabel } from '../internal/local/web/src/formatters';
import { barLabel, GuardActivity, guardBucketMs } from '../internal/local/web/src/security-activity';
import {
  GUARD_NOW,
  guardEventsResponse,
  guardFixtureConversation,
  guardFixtureRecords,
  guardFixtureSessions,
  guardMetricsResponse,
  metricsResponse,
} from './fixtures';

const TITLES = guardFixtureSessions().map((s) => s.title);
const DAY = 24 * 60 * 60 * 1000;

function installFetch() {
  const records = guardFixtureRecords();
  const sessions = guardFixtureSessions();
  const fetchMock = vi.fn((input: RequestInfo | URL) => {
    const url = String(input);
    const { pathname } = new URL(url, 'http://local');
    let body: unknown = {};
    if (pathname === '/api/v1/metrics/guards') body = guardMetricsResponse(url, records);
    else if (pathname === '/api/v1/guards/events') body = guardEventsResponse(url, records, sessions);
    else if (pathname.startsWith('/api/v1/conversations/')) {
      const detail = guardFixtureConversation(decodeURIComponent(pathname.slice('/api/v1/conversations/'.length)));
      if (!detail) return Promise.resolve(new Response('not found', { status: 404 }));
      body = detail;
    } else if (url === '/api/v1/config')
      body = { settings: { theme: 'dark', guards: 'off', tags: [] }, preview: '', path: '/tmp/config.env' };
    else if (url === '/api/v1/guards') body = { enabled: false, packs: [], rules: [] };
    else if (url.startsWith('/api/v1/conversations?')) body = { conversations: [], total_conversations: 0 };
    else if (url.startsWith('/api/v1/metrics/conversations?')) body = metricsResponse();
    else if (url.startsWith('/api/v1/metrics/tokens')) body = { interval_seconds: 10, points: [] };
    else if (url === '/api/v1/history/agents') body = { agents: [] };
    else if (url === '/api/v1/history/offer') body = { offers: [] };
    return Promise.resolve(new Response(JSON.stringify(body), { headers: { 'Content-Type': 'application/json' } }));
  });
  vi.stubGlobal('fetch', fetchMock);
  vi.stubGlobal('EventSource', undefined);
  return fetchMock;
}

type FetchMock = ReturnType<typeof installFetch>;

// Routes requests for which override returns nothing to the installed fixtures.
function overrideFetch(fetchMock: FetchMock, override: (u: URL, url: string) => Promise<Response> | undefined) {
  const served = fetchMock.getMockImplementation();
  if (!served) throw new Error('fetch is not mocked');
  fetchMock.mockImplementation((input: RequestInfo | URL) => {
    const url = String(input);
    return override(new URL(url, 'http://local'), url) || served(input);
  });
}

function requests(fetchMock: FetchMock, path: string): URLSearchParams[] {
  return fetchMock.mock.calls
    .map(([input]) => new URL(String(input), 'http://local'))
    .filter((u) => u.pathname === path)
    .map((u) => u.searchParams);
}

function lastRequest(fetchMock: FetchMock, path: string): URLSearchParams {
  const all = requests(fetchMock, path);
  const last = all[all.length - 1];
  if (!last) throw new Error(`no request to ${path}`);
  return last;
}

function lastEvents(fetchMock: FetchMock) {
  return lastRequest(fetchMock, '/api/v1/guards/events');
}

function lastMetrics(fetchMock: FetchMock) {
  return lastRequest(fetchMock, '/api/v1/metrics/guards');
}

// The titles of the session rows on screen, in order.
function sessionTitles(): string[] {
  return Array.from(document.querySelectorAll('button[aria-expanded]')).map(
    (row) => TITLES.find((t) => row.textContent?.startsWith(t)) || row.textContent || '',
  );
}

function sessionRow(title: string): HTMLElement {
  const row = Array.from(document.querySelectorAll<HTMLElement>('button[aria-expanded]')).find((b) =>
    b.textContent?.startsWith(title),
  );
  if (!row) throw new Error(`missing session row ${title}`);
  return row;
}

function agentRow(agent: string): HTMLElement {
  return screen.getByRole('button', { name: new RegExp(`^${agent}\\s*\\d+ blocked`) });
}

function ruleRow(label: string): HTMLElement {
  return screen.getByRole('button', { name: new RegExp(`^${label}`) });
}

function outcomeButton(label: string): HTMLElement {
  return screen.getByRole('button', { name: label });
}

function dayBar(day: number): HTMLElement {
  const label = formatBucketLabel(new Date(2026, 11, day).getTime(), DAY);
  return screen.getByRole('button', { name: new RegExp(`^${label}:`) });
}

async function renderActivity(onOpenConversation = vi.fn()) {
  const fetchMock = installFetch();
  window.history.replaceState({}, '', '/security');
  render(<GuardActivity onOpenConversation={onOpenConversation} />);
  await screen.findByText('Fix flaky cache test');
  await screen.findByText('rm -rf ~/.cache/agento11y');
  return { fetchMock, onOpenConversation };
}

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['Date'] });
  vi.setSystemTime(GUARD_NOW);
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  try {
    window.localStorage.clear();
  } catch (_) {}
  window.history.replaceState({}, '', '/');
});

describe('guardBucketMs', () => {
  it.each([
    [60 * 60 * 1000, 5 * 60 * 1000],
    [3 * 60 * 60 * 1000, 5 * 60 * 1000],
    [DAY, 60 * 60 * 1000],
    [2 * DAY, 60 * 60 * 1000],
    [7 * DAY, DAY],
    [62 * DAY, DAY],
    [90 * DAY, 7 * DAY],
    [365 * DAY, 7 * DAY],
  ])('buckets a %i ms span by %i ms', (span, bucket) => {
    expect(guardBucketMs(span)).toBe(bucket);
  });
});

describe('barLabel', () => {
  it('names a day bar from the grid, so a bar that starts at 23:00 after a DST change keeps its day', () => {
    const edt = -4 * 60 * 60 * 1000;
    // 04:00Z on 7 March is 23:00 EST on the 6th, but the bar holds the 7th.
    const start = Date.UTC(2026, 2, 7, 4);
    const want = new Date(Date.UTC(2026, 2, 7)).toLocaleDateString([], {
      month: 'short',
      day: 'numeric',
      timeZone: 'UTC',
    });
    expect(barLabel(start, DAY, edt)).toBe(want);
    expect(barLabel(start, 7 * DAY, edt)).toBe(want);
  });
});

describe('Guard activity', () => {
  it('ends every refetch at the time the range was picked', async () => {
    const { fetchMock } = await renderActivity();
    vi.setSystemTime(new Date(GUARD_NOW.getTime() + DAY));
    fireEvent.click(agentRow('codex'));
    await waitFor(() => expect(lastEvents(fetchMock).get('agent')).toBe('codex'));
    expect(lastEvents(fetchMock).get('before')).toBe(GUARD_NOW.toISOString());
    await waitFor(() => expect(lastMetrics(fetchMock).get('agent')).toBe('codex'));
    expect(lastMetrics(fetchMock).get('before')).toBe(GUARD_NOW.toISOString());
    // The last bar is partial, so its sessions also end there.
    fireEvent.click(dayBar(9));
    await waitFor(() => expect(lastEvents(fetchMock).get('since')).toBe(new Date(2026, 11, 9).toISOString()));
    expect(lastEvents(fetchMock).get('before')).toBe(GUARD_NOW.toISOString());
  });

  it('drops the old list and cursor when a first page fails', async () => {
    const records = guardFixtureRecords();
    const sessions = guardFixtureSessions();
    const fetchMock = installFetch();
    fetchMock.mockImplementation((input: RequestInfo | URL) => {
      const url = String(input);
      const u = new URL(url, 'http://local');
      if (u.pathname === '/api/v1/guards/events') {
        if (u.searchParams.get('agent') === 'codex') return Promise.resolve(new Response('boom', { status: 500 }));
        u.searchParams.set('limit', '8');
        return Promise.resolve(
          new Response(JSON.stringify(guardEventsResponse(`${u.pathname}?${u.searchParams}`, records, sessions))),
        );
      }
      if (u.pathname === '/api/v1/metrics/guards')
        return Promise.resolve(new Response(JSON.stringify(guardMetricsResponse(url, records))));
      return Promise.resolve(new Response('{}'));
    });
    window.history.replaceState({}, '', '/security');
    render(<GuardActivity />);
    await screen.findByText('Fix flaky cache test');
    fireEvent.click(screen.getByRole('button', { name: 'Show 2 more sessions' }));
    expect(screen.getByRole('button', { name: 'Load more' })).toBeTruthy();

    fireEvent.click(agentRow('codex'));
    expect(await screen.findByText('boom')).toBeTruthy();
    expect(sessionTitles()).toEqual([]);
    expect(screen.queryByRole('button', { name: 'Load more' })).toBeNull();
  });

  it('drops the old counts when a metrics request fails', async () => {
    const { fetchMock } = await renderActivity();
    overrideFetch(fetchMock, (u) =>
      u.pathname === '/api/v1/metrics/guards' && u.searchParams.get('agent') === 'codex'
        ? Promise.resolve(new Response('boom', { status: 500 }))
        : undefined,
    );
    fireEvent.click(agentRow('codex'));
    expect(await screen.findByText('boom')).toBeTruthy();
    expect(screen.getByText('No guard checks in this range.')).toBeTruthy();
    expect(screen.getByText('No blocked or redacted calls in this range.')).toBeTruthy();
  });

  it('dims the old filter counts and sessions while the new ones load', async () => {
    const { fetchMock } = await renderActivity();
    const busy = () => document.querySelectorAll('[aria-busy="true"]');
    expect(busy()).toHaveLength(0);
    overrideFetch(fetchMock, (u) =>
      u.searchParams.get('agent') === 'codex' ? new Promise<Response>(() => {}) : undefined,
    );
    fireEvent.click(agentRow('codex'));
    await waitFor(() => expect(lastEvents(fetchMock).get('agent')).toBe('codex'));
    await waitFor(() => expect(lastMetrics(fetchMock).get('agent')).toBe('codex'));
    // Totals, chart, agents, rules and sessions.
    expect(busy()).toHaveLength(5);
    expect(Array.from(busy()).some((el) => el.textContent?.includes('Fix flaky cache test'))).toBe(true);

    fireEvent.click(screen.getByRole('button', { name: 'Agent: codex' }));
    await waitFor(() => expect(busy()).toHaveLength(0));
  });

  it('does not draw the old range into the new range bars while it loads', async () => {
    const { fetchMock } = await renderActivity();
    overrideFetch(fetchMock, (u) =>
      u.pathname === '/api/v1/metrics/guards' ? new Promise<Response>(() => {}) : undefined,
    );
    fireEvent.click(screen.getByTitle('Time range'));
    fireEvent.click(screen.getByRole('button', { name: 'Last 90 days' }));
    await waitFor(() => expect(lastMetrics(fetchMock).get('interval')).toBe(String(7 * 86400)));
    expect(screen.getByText('Loading guard activity…')).toBeTruthy();
    expect(screen.getByText('Loading agents…')).toBeTruthy();
    expect(screen.getByText('Loading rules…')).toBeTruthy();
  });

  it('loads the range on the local-midnight grid and opens the newest session', async () => {
    const { fetchMock } = await renderActivity();
    const metrics = lastMetrics(fetchMock);
    expect(metrics.get('since')).toBe(new Date(2026, 11, 2).toISOString());
    expect(metrics.get('interval')).toBe('86400');
    expect(metrics.get('offset')).toBe(String(-GUARD_NOW.getTimezoneOffset() * 60));
    expect(metrics.get('before')).toBe(GUARD_NOW.toISOString());
    expect(lastEvents(fetchMock).get('since')).toBe(new Date(2026, 11, 2).toISOString());
    expect(lastEvents(fetchMock).get('before')).toBe(GUARD_NOW.toISOString());

    expect(sessionTitles()).toEqual(TITLES.slice(0, 6));
    expect(sessionRow('Fix flaky cache test').getAttribute('aria-expanded')).toBe('true');
    expect(screen.getByRole('button', { name: 'Show 5 more sessions' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Show 3 more rules' })).toBeTruthy();
    expect(screen.getByText('Decided locally: 27 · by the Cloud guard: 0 · by a fail mode: 1')).toBeTruthy();
    expect(
      screen.getByText(
        'Verdicts are kept on this machine with rule, tool and session IDs. Matched values are never stored.',
      ),
    ).toBeTruthy();
  });

  it('filters by a bar and clears it with its chip', async () => {
    const { fetchMock } = await renderActivity();
    fireEvent.click(dayBar(8));
    await waitFor(() =>
      expect(sessionTitles()).toEqual(['Seed local database', 'Squash release branch', 'Debug S3 upload']),
    );
    const events = lastEvents(fetchMock);
    expect(events.get('since')).toBe(new Date(2026, 11, 8).toISOString());
    expect(events.get('before')).toBe(new Date(2026, 11, 9).toISOString());
    const metrics = lastMetrics(fetchMock);
    expect(metrics.get('since')).toBe(new Date(2026, 11, 2).toISOString());
    expect(metrics.get('window_since')).toBe(new Date(2026, 11, 8).toISOString());
    expect(metrics.get('window_before')).toBe(new Date(2026, 11, 9).toISOString());
    expect(dayBar(8).getAttribute('aria-pressed')).toBe('true');
    expect(window.location.search).toBe(`?range=7d&window=${encodeURIComponent(new Date(2026, 11, 8).toISOString())}`);

    const label = formatBucketLabel(new Date(2026, 11, 8).getTime(), DAY);
    fireEvent.click(screen.getByRole('button', { name: `Day: ${label}` }));
    await waitFor(() => expect(sessionTitles()).toEqual(TITLES.slice(0, 6)));
    expect(lastEvents(fetchMock).get('before')).toBe(GUARD_NOW.toISOString());
    expect(lastMetrics(fetchMock).has('window_since')).toBe(false);
    expect(window.location.search).toBe('');
  });

  it('filters by an agent and keeps every agent listed', async () => {
    const { fetchMock } = await renderActivity();
    fireEvent.click(agentRow('codex'));
    await waitFor(() => expect(sessionTitles()).toEqual(['Rotate staging credentials', 'Clean up workspace']));
    expect(lastEvents(fetchMock).get('agent')).toBe('codex');
    expect(lastMetrics(fetchMock).get('agent')).toBe('codex');
    await waitFor(() => expect(agentRow('codex').getAttribute('aria-pressed')).toBe('true'));
    expect(agentRow('claude-code').getAttribute('aria-pressed')).toBe('false');
    expect(agentRow('cursor').getAttribute('aria-pressed')).toBe('false');
    // The totals follow the agent: codex has two blocks.
    expect(screen.getByText(/of checks · in 2 sessions/)).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Agent: codex' }));
    await waitFor(() => expect(sessionTitles()).toEqual(TITLES.slice(0, 6)));
    expect(lastEvents(fetchMock).has('agent')).toBe(false);
  });

  it('names a custom redaction rule by its ID', async () => {
    const fetchMock = installFetch();
    const metrics = {
      rules: [{ rule_id: 'custom.keys', pattern_id: 'api_key', title: '', outcome: 'redact', hits: 1, sessions: 1 }],
    };
    overrideFetch(fetchMock, (u) =>
      u.pathname === '/api/v1/metrics/guards' ? Promise.resolve(new Response(JSON.stringify(metrics))) : undefined,
    );
    window.history.replaceState({}, '', '/security');
    render(<GuardActivity />);
    const row = await screen.findByRole('button', { name: /^api_key/ });
    expect(within(row).getByText('custom.keys')).toBeTruthy();
    expect(within(row).queryByText('Secret redaction')).toBeNull();
  });

  it('lists checks without an agent name but cannot filter by them', async () => {
    const fetchMock = installFetch();
    const metrics = {
      totals: { checks: 3, blocked: 1 },
      agents: [{ agent: '', checks: 3, blocked: 1, redacted: 0, unchecked: 0 }],
      decided_by: { local: 1 },
    };
    overrideFetch(fetchMock, (u) =>
      u.pathname === '/api/v1/metrics/guards' ? Promise.resolve(new Response(JSON.stringify(metrics))) : undefined,
    );
    window.history.replaceState({}, '', '/security');
    render(<GuardActivity />);
    const row = await screen.findByRole('button', { name: /^No agent name\s*1 blocked/ });
    expect(row.hasAttribute('disabled')).toBe(true);
    expect(screen.queryByText('No guard checks in this range.')).toBeNull();
    expect(screen.getByText('Decided locally: 1 · by the Cloud guard: 0')).toBeTruthy();
  });

  it('filters by outcome and notes the events the filter hides', async () => {
    const { fetchMock } = await renderActivity();
    fireEvent.click(outcomeButton('Unchecked'));
    await waitFor(() => expect(sessionTitles()).toEqual(['Clean up workspace']));
    expect(lastEvents(fetchMock).get('outcome')).toBe('fail_open');
    expect(lastMetrics(fetchMock).get('outcome')).toBe('fail_open');
    // The open session dropped out, so the first match opens.
    expect(sessionRow('Clean up workspace').getAttribute('aria-expanded')).toBe('true');
    expect(await screen.findByText('1 more guard event hidden by filters')).toBeTruthy();
    expect(screen.getByText('No Cloud verdict')).toBeTruthy();
    expect(await screen.findByText('make clean')).toBeTruthy();

    fireEvent.click(outcomeButton('Blocked'));
    await waitFor(() => expect(lastEvents(fetchMock).get('outcome')).toBe('deny,fail_closed'));
    await waitFor(() => expect(sessionTitles()).toContain('Fix flaky cache test'));
    expect(sessionTitles()).not.toContain('Seed local database');
  });

  it('picking a rule resets the outcome to All and sends the pattern of a redaction row', async () => {
    const { fetchMock } = await renderActivity();
    fireEvent.click(outcomeButton('Blocked'));
    await waitFor(() => expect(lastEvents(fetchMock).get('outcome')).toBe('deny,fail_closed'));
    await waitFor(() => expect(screen.queryByRole('button', { name: /^github-pat/ })).toBeNull());

    fireEvent.click(ruleRow('Destructive commands'));
    await waitFor(() =>
      expect(sessionTitles()).toEqual([
        'Fix flaky cache test',
        'Debug S3 upload',
        'Clean up workspace',
        'Tidy dotfiles',
      ]),
    );
    const events = lastEvents(fetchMock);
    expect(events.get('rule')).toBe('pack.destructive');
    expect(events.has('pattern')).toBe(false);
    expect(events.has('outcome')).toBe(false);
    expect(outcomeButton('All').getAttribute('aria-pressed')).toBe('true');
    expect(screen.getByRole('button', { name: 'Rule: Destructive commands' })).toBeTruthy();
    expect(ruleRow('Destructive commands').getAttribute('aria-pressed')).toBe('true');
    expect(await screen.findByText('1 more guard event hidden by filters')).toBeTruthy();

    fireEvent.click(await screen.findByRole('button', { name: /^github-pat/ }));
    await waitFor(() =>
      expect(sessionTitles()).toEqual(['Fix flaky cache test', 'Tidy dotfiles', 'Publish docs preview']),
    );
    expect(lastEvents(fetchMock).get('rule')).toBe('pack.secrets');
    expect(lastEvents(fetchMock).get('pattern')).toBe('github-pat');
    expect(lastMetrics(fetchMock).get('pattern')).toBe('github-pat');
    expect(screen.getByRole('button', { name: 'Rule: github-pat' })).toBeTruthy();

    // Clicking the picked rule again clears it.
    fireEvent.click(ruleRow('github-pat'));
    await waitFor(() => expect(lastEvents(fetchMock).has('rule')).toBe(false));
  });

  it('each chip clears only its own filter, and Clear all clears every filter', async () => {
    const { fetchMock } = await renderActivity();
    fireEvent.click(dayBar(9));
    fireEvent.click(agentRow('claude-code'));
    await waitFor(() => expect(lastEvents(fetchMock).get('agent')).toBe('claude-code'));
    fireEvent.click(await screen.findByRole('button', { name: /^Destructive commands/ }));
    await waitFor(() => expect(sessionTitles()).toEqual(['Fix flaky cache test']));
    const day = formatBucketLabel(new Date(2026, 11, 9).getTime(), DAY);

    fireEvent.click(screen.getByRole('button', { name: 'Agent: claude-code' }));
    await waitFor(() => expect(lastEvents(fetchMock).has('agent')).toBe(false));
    expect(lastEvents(fetchMock).get('rule')).toBe('pack.destructive');
    expect(lastEvents(fetchMock).get('since')).toBe(new Date(2026, 11, 9).toISOString());

    fireEvent.click(screen.getByRole('button', { name: 'Rule: Destructive commands' }));
    await waitFor(() => expect(lastEvents(fetchMock).has('rule')).toBe(false));
    expect(screen.getByRole('button', { name: `Day: ${day}` })).toBeTruthy();

    fireEvent.click(agentRow('codex'));
    fireEvent.click(outcomeButton('Redacted'));
    await waitFor(() => expect(lastEvents(fetchMock).get('outcome')).toBe('redact'));
    fireEvent.click(screen.getByRole('button', { name: 'Clear all' }));
    await waitFor(() => expect(sessionTitles()).toEqual(TITLES.slice(0, 6)));
    const events = lastEvents(fetchMock);
    for (const key of ['agent', 'rule', 'pattern', 'outcome']) expect(events.has(key)).toBe(false);
    expect(events.get('before')).toBe(GUARD_NOW.toISOString());
    expect(lastMetrics(fetchMock).has('window_since')).toBe(false);
    expect(screen.queryByRole('button', { name: 'Clear all' })).toBeNull();
    expect(outcomeButton('All').getAttribute('aria-pressed')).toBe('true');
  });

  it('shows the empty state and clears every filter from it', async () => {
    const { fetchMock } = await renderActivity();
    fireEvent.click(agentRow('cursor'));
    fireEvent.click(outcomeButton('Unchecked'));
    expect(await screen.findByText('No sessions match these filters.')).toBeTruthy();
    expect(sessionTitles()).toEqual([]);
    fireEvent.click(screen.getByRole('button', { name: 'Clear filters' }));
    await waitFor(() => expect(sessionTitles()).toEqual(TITLES.slice(0, 6)));
    expect(lastEvents(fetchMock).has('agent')).toBe(false);
    expect(lastEvents(fetchMock).has('outcome')).toBe(false);
    expect(sessionRow('Fix flaky cache test').getAttribute('aria-expanded')).toBe('true');
  });

  it('expands one session at a time and shows inputs from the stored conversation', async () => {
    const { fetchMock, onOpenConversation } = await renderActivity();
    const open = within(sessionRow('Fix flaky cache test').parentElement as HTMLElement);
    expect(open.getByText('rm -rf ~/.cache/agento11y')).toBeTruthy();
    expect(open.getByText('Local · 3 ms')).toBeTruthy();
    expect(open.getByText('Not run. The agent was told the call was blocked.')).toBeTruthy();
    expect(open.getByText('1 value replaced before the call ran (github-pat)')).toBeTruthy();
    expect(open.getByText(/Bearer \[REDACTED:github-pat\]/)).toBeTruthy();

    fireEvent.click(open.getByRole('link', { name: 'Open session' }));
    expect(onOpenConversation).toHaveBeenCalledWith({ id: 's1' });
    const link = open.getByRole('link', { name: 'Open session' });
    expect(link.getAttribute('href')).toBe('/conversations/s1');
    expect(fireEvent.click(link, { metaKey: true })).toBe(true);
    expect(onOpenConversation).toHaveBeenCalledTimes(1);

    fireEvent.click(sessionRow('Rotate staging credentials'));
    expect(sessionRow('Fix flaky cache test').getAttribute('aria-expanded')).toBe('false');
    expect(await screen.findByText('cat .env.staging')).toBeTruthy();
    expect(screen.getByText('Input not recorded')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Show 5 more sessions' }));
    fireEvent.click(sessionRow('Draft promotion shortlist'));
    expect(await screen.findByText('Prompt not recorded')).toBeTruthy();
    expect(screen.getByText('Prompt')).toBeTruthy();
    expect(screen.getByText('Message not sent to the model.')).toBeTruthy();
    expect(screen.getByText('Local · 4 ms')).toBeTruthy();

    // The conversation is fetched once, however often it is opened.
    fireEvent.click(sessionRow('Fix flaky cache test'));
    expect(await screen.findByText('rm -rf ~/.cache/agento11y')).toBeTruthy();
    const fetched = fetchMock.mock.calls.filter(([url]) => String(url) === '/api/v1/conversations/s1');
    expect(fetched).toHaveLength(1);
  });

  it('tells a failed session fetch from a session the store does not hold, and retries the failed one', async () => {
    const fetchMock = installFetch();
    let failures = 1;
    overrideFetch(fetchMock, (_, url) => {
      if (url === '/api/v1/conversations/s1' && failures-- > 0)
        return Promise.resolve(new Response('boom', { status: 500 }));
      if (url === '/api/v1/conversations/s2') return Promise.resolve(new Response('not found', { status: 404 }));
      return undefined;
    });
    window.history.replaceState({}, '', '/security');
    render(<GuardActivity />);
    expect(await screen.findAllByText('Input could not be loaded')).toHaveLength(2);
    const failed = within(sessionRow('Fix flaky cache test').parentElement as HTMLElement);
    expect(failed.getByRole('link', { name: 'Open session' })).toBeTruthy();

    fireEvent.click(sessionRow('Rotate staging credentials'));
    expect(await screen.findAllByText('Input not recorded')).toHaveLength(2);
    const missing = within(sessionRow('Rotate staging credentials').parentElement as HTMLElement);
    expect(missing.queryByRole('link', { name: 'Open session' })).toBeNull();

    fireEvent.click(sessionRow('Fix flaky cache test'));
    expect(await screen.findByText('rm -rf ~/.cache/agento11y')).toBeTruthy();
    const fetched = fetchMock.mock.calls.filter(([url]) => String(url) === '/api/v1/conversations/s1');
    expect(fetched).toHaveLength(2);
  });

  it('pages sessions with Show more and Load more', async () => {
    const records = guardFixtureRecords();
    const sessions = guardFixtureSessions();
    const fetchMock = installFetch();
    fetchMock.mockImplementation((input: RequestInfo | URL) => {
      const url = String(input);
      const u = new URL(url, 'http://local');
      if (u.pathname === '/api/v1/guards/events') {
        u.searchParams.set('limit', '8');
        return Promise.resolve(
          new Response(JSON.stringify(guardEventsResponse(`${u.pathname}?${u.searchParams}`, records, sessions))),
        );
      }
      if (u.pathname === '/api/v1/metrics/guards')
        return Promise.resolve(new Response(JSON.stringify(guardMetricsResponse(url, records))));
      return Promise.resolve(new Response('{}'));
    });
    window.history.replaceState({}, '', '/security');
    render(<GuardActivity />);
    await screen.findByText('Fix flaky cache test');
    fireEvent.click(screen.getByRole('button', { name: 'Show 2 more sessions' }));
    expect(sessionTitles()).toEqual(TITLES.slice(0, 8));
    fireEvent.click(screen.getByRole('button', { name: 'Load more' }));
    await waitFor(() => expect(sessionTitles()).toEqual(TITLES));
    expect(lastEvents(fetchMock).get('cursor')).toBe('8');
    expect(screen.queryByRole('button', { name: 'Load more' })).toBeNull();
  });

  it('reads its filters from the query string', async () => {
    const fetchMock = installFetch();
    window.history.replaceState({}, '', '/security?agent=cursor&outcome=redacted');
    render(<GuardActivity />);
    await waitFor(() => expect(sessionTitles()).toEqual(['Seed local database', 'Try Stripe webhook locally']));
    expect(lastEvents(fetchMock).get('agent')).toBe('cursor');
    expect(lastEvents(fetchMock).get('outcome')).toBe('redact');
    expect(outcomeButton('Redacted').getAttribute('aria-pressed')).toBe('true');
  });

  it('takes the range of a picked bar from the query string over the stored range', async () => {
    const fetchMock = installFetch();
    const stored = new Map([['sigil.local.securityRange', '24h']]);
    vi.stubGlobal('localStorage', {
      getItem: (key: string) => stored.get(key) ?? null,
      setItem: (key: string, value: string) => stored.set(key, value),
    });
    const day = new Date(2026, 11, 8).toISOString();
    window.history.replaceState({}, '', `/security?range=7d&window=${encodeURIComponent(day)}`);
    render(<GuardActivity />);
    await waitFor(() =>
      expect(sessionTitles()).toEqual(['Seed local database', 'Squash release branch', 'Debug S3 upload']),
    );
    expect(requests(fetchMock, '/api/v1/metrics/guards').map((p) => p.get('interval'))).toEqual(['86400']);
    expect(lastMetrics(fetchMock).get('window_before')).toBe(new Date(2026, 11, 9).toISOString());
    expect(lastEvents(fetchMock).get('before')).toBe(new Date(2026, 11, 9).toISOString());
    expect(dayBar(8).getAttribute('aria-pressed')).toBe('true');

    // The linked range stays after its bar is cleared, and picking a range stores it.
    fireEvent.click(screen.getByRole('button', { name: `Day: ${formatBucketLabel(Date.parse(day), DAY)}` }));
    await waitFor(() => expect(window.location.search).toBe('?range=7d'));
    expect(stored.get('sigil.local.securityRange')).toBe('24h');
    fireEvent.click(screen.getByTitle('Time range'));
    fireEvent.click(screen.getByRole('button', { name: 'Last 30 days' }));
    await waitFor(() => expect(window.location.search).toBe(''));
    expect(stored.get('sigil.local.securityRange')).toBe('30d');
  });

  it('keeps its filters across a round trip to a session', async () => {
    const fetchMock = installFetch();
    window.history.replaceState({}, '', '/security');
    render(<App />);
    await screen.findByRole('switch', { name: 'Enable guards' });
    await screen.findByText('rm -rf ~/.cache/agento11y');
    // The config load swaps SecurityView's branch without remounting the activity.
    expect(requests(fetchMock, '/api/v1/metrics/guards')).toHaveLength(1);

    fireEvent.click(agentRow('claude-code'));
    fireEvent.click(outcomeButton('Blocked'));
    await waitFor(() => expect(window.location.search).toBe('?agent=claude-code&outcome=blocked'));
    await waitFor(() => expect(sessionTitles()[0]).toBe('Fix flaky cache test'));
    fireEvent.click(within(sessionRow('Fix flaky cache test').parentElement as HTMLElement).getByText('Open session'));
    await waitFor(() => expect(window.location.pathname).toBe('/conversations/s1'));
    const back = await screen.findByRole('link', { name: 'Back to Security' });
    expect(back.getAttribute('href')).toBe('/security?agent=claude-code&outcome=blocked');

    fireEvent.click(back);
    await waitFor(() => expect(window.location.pathname).toBe('/security'));
    expect(window.location.search).toBe('?agent=claude-code&outcome=blocked');
    await waitFor(() => expect(agentRow('claude-code').getAttribute('aria-pressed')).toBe('true'));
    expect(outcomeButton('Blocked').getAttribute('aria-pressed')).toBe('true');
    expect(lastEvents(fetchMock).get('agent')).toBe('claude-code');
    expect(lastEvents(fetchMock).get('outcome')).toBe('deny,fail_closed');

    // The browser's Back button lands on the same filters.
    fireEvent.click(within(sessionRow('Fix flaky cache test').parentElement as HTMLElement).getByText('Open session'));
    await waitFor(() => expect(window.location.pathname).toBe('/conversations/s1'));
    await act(async () => window.history.back());
    await waitFor(() => expect(window.location.pathname).toBe('/security'));
    expect(window.location.search).toBe('?agent=claude-code&outcome=blocked');
    await waitFor(() => expect(agentRow('claude-code').getAttribute('aria-pressed')).toBe('true'));
  });

  it('keeps its filters when the Security tab is clicked on the Security page', async () => {
    installFetch();
    window.history.replaceState({}, '', '/security?agent=claude-code');
    render(<App />);
    await waitFor(() => expect(agentRow('claude-code').getAttribute('aria-pressed')).toBe('true'));
    const tab = screen.getAllByRole('link', { name: 'Security' }).find((a) => a.getAttribute('href') === '/security');
    if (!tab) throw new Error('missing Security tab');
    const length = window.history.length;
    fireEvent.click(tab);
    expect(window.location.search).toBe('?agent=claude-code');
    expect(window.history.length).toBe(length);
  });
});

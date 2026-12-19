import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { App } from '../internal/local/web/src/app';
import { ReplayError } from '../internal/local/web/src/guard-replay-state';
import { SecurityReplay } from '../internal/local/web/src/security-replay';
import type { ReplayBaseline, ReplayDraft, ReplayRow, ReplayRun, ReplayScope } from '../internal/local/web/src/types';
import { guardEventsResponse, guardFixtureConversation, guardMetricsResponse, metricsResponse } from './fixtures';

const scope = { days: 30, before: '2026-12-16T12:00:00Z', projects: [], agents: [] };
const baseline: ReplayBaseline = {
  scope,
  preparing: false,
  limits: { calls: 250000, readBytes: 512 << 20 },
  revision: 'initial',
  enabled: false,
  coverage: {
    calls: 49,
    sessions: 5,
    unreadable: 0,
    unplaced: 0,
    projects: [{ id: 'p', label: 'Project A' }],
    agents: [],
  },
  packs: [
    { id: 'git', title: 'Git safety', description: 'Protect local changes', enabled: false, kind: 'deny', detail: '' },
    {
      id: 'secrets',
      title: 'Secret redaction',
      description: 'Mask tokens',
      enabled: false,
      kind: 'redact',
      detail: '',
    },
  ],
  commands: {
    git: [
      { id: 'force-push', label: 'git push --force, -f', explanation: 'Replaces remote history.' },
      { id: 'reset', label: 'git reset --hard', explanation: 'Discards changes.' },
    ],
  },
};
const row: ReplayRow = {
  key: 'force',
  at: scope.before,
  agent: 'pi/child',
  title: 'Publish draft',
  tool: 'Bash',
  project: 'Project A',
  conversation: 's4',
  generation: 's4-gen',
  record_version: 'a'.repeat(64),
  ordinal: 2,
  current: { outcome: 'allowed' },
  proposed: { outcome: 'blocked', rule: 'pack.git' },
  guard: 'pack.git',
  command: 'force-push',
  explanation: 'Replaces remote history.',
  attempt: [{ text: 'git push -f', match: true }],
};

function board(draft: ReplayDraft, selection: ReplayScope): ReplayRun {
  const adjusted = draft.edits.git?.excluded?.includes('force-push');
  const calls = adjusted ? 32 : 49;
  const blocked = calls - 11;
  return {
    runId: `run-${calls}`,
    revision: 'initial',
    scope: selection,
    inputs: 'history',
    elapsedMs: 15,
    coverage: baseline.coverage,
    review: {
      ...draft,
      fingerprint: `proposal-${calls}`,
      enableMaster: true,
      existingRules: 0,
      newForwarding: false,
      forwarding: false,
      promptChange: false,
    },
    stats: {
      current: { allowed: 49, redacted: 0, blocked: 0, unknown: 0 },
      proposed: { allowed: 49 - calls, blocked, redacted: 11, unknown: 0 },
      changed: { calls, sessions: 5 },
      transitions: { 'allowed:blocked': blocked, 'allowed:redacted': 11 },
      gaps: {},
      guards: { 'pack.git': { calls: blocked, sessions: 5 }, 'pack.secrets': { calls: 11, sessions: 2 } },
      commands: { 'git:force-push': { calls: 17, sessions: 2 } },
    },
    page: {
      rows: [adjusted ? { ...row, key: 'reset', command: 'reset', attempt: [{ text: 'git reset --hard' }] } : row],
      total: calls,
      cursor: 'more',
    },
  };
}

type Request = { op: string; scope: ReplayScope; draft: ReplayDraft; search?: string; cursor?: string };
function install(override?: (body: Request) => Promise<Response> | undefined) {
  const requests: Request[] = [];
  const fetch = vi.fn(async (url: string, init: RequestInit) => {
    expect(url).toBe('/api/v1/guards:replay');
    expect(init.method).toBe('POST');
    const body = JSON.parse(String(init.body)) as Request;
    requests.push(body);
    const response = override?.(body);
    if (response) return response;
    if (body.op === 'scope') return Response.json({ ...baseline, scope: body.scope ?? scope });
    if (body.op === 'run') return Response.json(board(body.draft, body.scope));
    if (body.op === 'detail') return Response.json({ row, frequency: { calls: 17, sessions: 2 } });
    return Response.json({ rows: [], total: 0 });
  });
  vi.stubGlobal('fetch', fetch);
  window.history.replaceState({}, '', '/security/replay?pack=git');
  return requests;
}

function installApp(put?: Promise<Response>, refresh?: Promise<Response>) {
  install();
  const replay = window.fetch;
  let nextPacks: Promise<Response> | undefined;
  const requests = vi.fn(async (url: string, init?: RequestInit) => {
    if (url === '/api/v1/guards:replay') return replay(url, init);
    if (url === '/api/v1/config') return Response.json({ settings: { theme: 'dark', guards: 'off', tags: [] } });
    if (url === '/api/v1/guards' && init?.method === 'PUT' && put) {
      nextPacks = refresh;
      return put;
    }
    if (url === '/api/v1/guards') {
      const response = nextPacks;
      nextPacks = undefined;
      return response ?? Response.json({ enabled: false, packs: baseline.packs, rules: [] });
    }
    if (url.startsWith('/api/v1/metrics/guards?')) return Response.json(guardMetricsResponse());
    if (url.startsWith('/api/v1/guards/events?')) return Response.json(guardEventsResponse());
    if (url.startsWith('/api/v1/conversations/')) return Response.json(guardFixtureConversation('s4'));
    if (url.startsWith('/api/v1/conversations?')) return Response.json({ conversations: [], total_conversations: 0 });
    if (url.startsWith('/api/v1/metrics/conversations?')) return Response.json(metricsResponse());
    if (url.startsWith('/api/v1/metrics/tokens')) return Response.json({ interval_seconds: 10, points: [] });
    if (url === '/api/v1/history/agents') return Response.json({ agents: [] });
    if (url === '/api/v1/history/offer') return Response.json({ offers: [] });
    return Response.json({});
  });
  vi.stubGlobal('fetch', requests);
  vi.stubGlobal('EventSource', undefined);
  return requests;
}

function deferred() {
  let resolve!: (value: Response) => void;
  const promise = new Promise<Response>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  window.history.replaceState({}, '', '/');
});

async function firstRun() {
  fireEvent.click(await screen.findByRole('checkbox', { name: 'Secret redaction' }));
  fireEvent.click(screen.getByRole('button', { name: 'Run replay' }));
  await screen.findByText(/Replay 1 ·/);
}

function confirmApply() {
  fireEvent.click(screen.getByRole('button', { name: 'Review and apply' }));
  fireEvent.click(within(screen.getByRole('dialog')).getByRole('checkbox'));
  fireEvent.click(screen.getByRole('button', { name: 'Apply and enforce' }));
}

describe('Guard Replay', () => {
  it('polls with the original cutoff and keeps the seeded draft and edits while preparing', async () => {
    vi.useFakeTimers();
    let preparing = true;
    const requests = install(({ op }) =>
      op === 'scope' ? Promise.resolve(Response.json({ ...baseline, preparing })) : undefined,
    );
    window.history.replaceState({}, '', '/security/replay?pack=secrets');
    await act(async () => {
      render(<SecurityReplay />);
    });
    const run = screen.getByRole<HTMLButtonElement>('button', { name: 'Run replay' });
    expect(run.disabled).toBe(true);
    expect(screen.getByText(/Preparing recorded calls/)).toBeTruthy();
    expect(screen.getByRole<HTMLInputElement>('checkbox', { name: 'Secret redaction' }).checked).toBe(true);
    fireEvent.click(screen.getByRole('checkbox', { name: 'Git safety' }));
    await act(() => vi.advanceTimersByTimeAsync(3000));
    expect(run.disabled).toBe(true);
    preparing = false;
    await act(() => vi.advanceTimersByTimeAsync(3000));
    expect(run.disabled).toBe(false);
    expect(screen.queryByText(/Preparing recorded calls/)).toBeNull();
    await act(() => vi.advanceTimersByTimeAsync(6000));
    expect(requests).toEqual([{ op: 'scope' }, { op: 'scope', scope }, { op: 'scope', scope }]);
    await act(async () => {
      fireEvent.click(run);
    });
    expect(requests.at(-1)).toMatchObject({
      op: 'run',
      scope,
      draft: { enabled: true, edits: { secrets: { enabled: true }, git: { enabled: true } } },
    });
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Replay again' }).disabled).toBe(false);
  });

  it('retries transient scope failures without discarding edits or moving the cutoff', async () => {
    vi.useFakeTimers();
    const failures = [
      new Response('Busy', { status: 429 }),
      new TypeError('Network error'),
      new Response(null, { status: 503 }),
    ];
    const requests = install(({ op, scope: selected }) => {
      if (op !== 'scope') return;
      if (!selected) return Promise.resolve(Response.json({ ...baseline, preparing: true }));
      const failure = failures.shift();
      if (failure instanceof Error) return Promise.reject(failure);
      if (failure) return Promise.resolve(failure);
    });
    await act(async () => {
      render(<SecurityReplay />);
    });
    fireEvent.click(screen.getByRole('checkbox', { name: 'Secret redaction' }));
    const run = screen.getByRole<HTMLButtonElement>('button', { name: 'Run replay' });
    for (let attempt = 0; attempt < 3; attempt++) {
      await act(() => vi.advanceTimersByTimeAsync(3000));
      expect(run.disabled).toBe(true);
      expect(screen.queryByText('Reload and discard edits')).toBeNull();
    }
    await act(() => vi.advanceTimersByTimeAsync(3000));
    expect(run.disabled).toBe(false);
    expect(requests.slice(1)).toEqual(Array(4).fill({ op: 'scope', scope }));
    expect(screen.getByRole<HTMLInputElement>('checkbox', { name: 'Secret redaction' }).checked).toBe(true);
  });

  it('stops polling and shows recovery instructions when preparation fails', async () => {
    vi.useFakeTimers();
    const preparationError = 'Free up disk space and run agento11y local restart.';
    let status: Partial<ReplayBaseline> = { preparing: true };
    const requests = install(() => Promise.resolve(Response.json({ ...baseline, ...status })));
    await act(async () => {
      render(<SecurityReplay />);
    });
    fireEvent.click(screen.getByRole('checkbox', { name: 'Secret redaction' }));
    status = { preparing: true, preparationError };
    await act(() => vi.advanceTimersByTimeAsync(3000));
    expect(screen.getByText(preparationError)).toBeTruthy();
    expect(screen.queryByText(/Preparing recorded calls/)).toBeNull();
    const run = screen.getByRole<HTMLButtonElement>('button', { name: 'Run replay' });
    expect(run.disabled).toBe(true);
    await act(() => vi.advanceTimersByTimeAsync(9000));
    expect(requests).toHaveLength(2);
    expect(requests.at(-1)).toEqual({ op: 'scope', scope });
    expect(screen.getByRole<HTMLInputElement>('checkbox', { name: 'Secret redaction' }).checked).toBe(true);
  });

  it('hides the old count and limit warning while preparing a different range', async () => {
    const next = deferred();
    const initial = { ...baseline, preparing: true, limits: { ...baseline.limits, calls: 48 } };
    install(({ scope: selected }) => (selected ? next.promise : Promise.resolve(Response.json(initial))));
    render(<SecurityReplay />);
    expect(await screen.findByText(/at most 48 calls/)).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: '7 days' }));
    expect(screen.queryByText(/49 recorded tool calls/)).toBeNull();
    expect(screen.queryByText(/at most 48 calls/)).toBeNull();
    await act(async () =>
      next.resolve(
        Response.json({ ...initial, scope: { ...scope, days: 7 }, coverage: { ...baseline.coverage, calls: 10 } }),
      ),
    );
    expect(screen.getByText(/10 recorded tool calls/)).toBeTruthy();
  });

  it('uses the call limit from the selected scope', async () => {
    install(() => Promise.resolve(Response.json({ ...baseline, limits: { ...baseline.limits, calls: 48 } })));
    render(<SecurityReplay />);
    expect(await screen.findByText(/at most 48 calls/)).toBeTruthy();
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Run replay' }).disabled).toBe(true);
    expect(screen.queryByText('Run your first replay')).toBeNull();
  });

  it.each([
    '513 bytes requested, 512 allowed.',
    'Guard Replay exceeded the one-minute deadline.',
  ])('shows the server limit message: %s', async (message) => {
    install(({ op }) => (op === 'run' ? Promise.resolve(new Response(message, { status: 422 })) : undefined));
    render(<SecurityReplay />);
    fireEvent.click(await screen.findByRole('button', { name: 'Run replay' }));
    expect(await screen.findByText(message)).toBeTruthy();
  });

  it('seeds only the named pack, keeps the cutoff, and undoes the draft without a write', async () => {
    const requests = install();
    render(<SecurityReplay />);
    const git = await screen.findByRole<HTMLInputElement>('checkbox', { name: 'Git safety' });
    expect(git.checked).toBe(true);
    expect(screen.getByRole<HTMLInputElement>('checkbox', { name: 'Secret redaction' }).checked).toBe(false);
    expect(requests.map((r) => r.op)).toEqual(['scope']);
    fireEvent.click(screen.getByRole('button', { name: '90 days' }));
    await waitFor(() => expect(requests.at(-1)?.scope).toEqual({ ...scope, days: 90 }));
    fireEvent.click(screen.getByRole('button', { name: 'Undo edits' }));
    expect(git.checked).toBe(false);
    expect(screen.getByRole<HTMLInputElement>('checkbox', { name: 'Preview enabling guards' }).checked).toBe(false);
    expect(screen.getByRole('button', { name: '30 days' }).getAttribute('aria-pressed')).toBe('true');
  });

  it('keeps the pack from the entry link through a busy response but does not seed it again after Apply', async () => {
    let busy = true;
    install(() => {
      if (!busy) return;
      busy = false;
      return Promise.resolve(new Response('Busy', { status: 429 }));
    });
    render(<SecurityReplay onApply={vi.fn()} />);
    fireEvent.click(await screen.findByRole('button', { name: 'Retry' }));
    expect((await screen.findByRole<HTMLInputElement>('checkbox', { name: 'Git safety' })).checked).toBe(true);
    await firstRun();
    confirmApply();
    await screen.findByText('Guards applied');
    expect((await screen.findByRole<HTMLInputElement>('checkbox', { name: 'Git safety' })).checked).toBe(false);
  });

  it('ignores a superseded scope and a canceled comparison', async () => {
    const old = deferred();
    const late = deferred();
    const requests = install((body) =>
      body.op === 'run' ? late.promise : body.scope?.days === 90 ? old.promise : undefined,
    );
    render(<SecurityReplay />);
    fireEvent.click(await screen.findByRole('button', { name: '90 days' }));
    fireEvent.click(screen.getByRole('button', { name: '7 days' }));
    await waitFor(() =>
      expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Run replay' }).disabled).toBe(false),
    );
    await act(async () => old.resolve(Response.json({ ...baseline, coverage: { ...baseline.coverage, calls: 999 } })));
    expect(screen.queryByText(/999 recorded/)).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Run replay' }));
    expect(requests.at(-1)?.scope.days).toBe(7);
    fireEvent.click(screen.getByRole('button', { name: 'Cancel replay' }));
    await act(async () => late.resolve(Response.json(board({ enabled: true, edits: {} }, scope))));
    expect(screen.queryByText(/Replay 1 ·/)).toBeNull();
    expect(screen.getByText('Replay canceled.')).toBeTruthy();
  });

  it.each([
    { calls: 0, sessions: 0 },
    { sessions: 4 },
    { unplaced: 1 },
    { unreadable: 1 },
    { projects: [] },
    { projects: [{ id: 'p', label: 'New project' }] },
    { agents: [{ id: 'pi', label: 'Pi' }] },
  ])('requires a fresh run after coverage changes for the same scope: %o', async (change) => {
    let replaced = true;
    install(({ op, scope }) => {
      if (op !== 'scope' || !scope) return;
      const delta = scope.days === 90 ? { calls: 88 } : replaced ? change : {};
      return Promise.resolve(Response.json({ ...baseline, scope, coverage: { ...baseline.coverage, ...delta } }));
    });
    const save = vi.fn();
    render(<SecurityReplay onApply={save} />);
    await firstRun();
    const revisit = async () => {
      fireEvent.click(screen.getByRole('button', { name: '90 days' }));
      await screen.findByText(/88 recorded tool calls/);
      fireEvent.click(screen.getByRole('button', { name: '30 days' }));
      await screen.findByText(/recorded tool calls in/);
    };
    await revisit();
    expect(screen.getByText('Replay 1 is out of date')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Review and apply' }));
    const dialog = within(screen.getByRole('dialog'));
    expect(dialog.getByRole<HTMLButtonElement>('button', { name: 'Apply and enforce' }).disabled).toBe(true);
    expect(dialog.getByText('These results are out of date')).toBeTruthy();
    fireEvent.click(dialog.getByRole('button', { name: 'Cancel' }));
    replaced = false;
    await revisit();
    expect(screen.getByText('Replay 1 is out of date')).toBeTruthy();
    expect(screen.getByRole<HTMLInputElement>('checkbox', { name: 'Secret redaction' }).checked).toBe(true);
    fireEvent.click(screen.getByRole('button', { name: 'Run replay' }));
    await screen.findByText(/Replay 2 ·/);
    await revisit();
    expect(screen.getByText(/Replay 2 ·/)).toBeTruthy();
    expect(save).not.toHaveBeenCalled();
  });

  it('pages and searches the fixed run and requires a replay after expiry', async () => {
    const requests = install((body) =>
      body.search === 'expired' ? Promise.resolve(new Response('Expired', { status: 410 })) : undefined,
    );
    render(<SecurityReplay />);
    await firstRun();
    fireEvent.click(screen.getByRole('button', { name: 'Show 1 more' }));
    await waitFor(() => expect(requests.at(-1)).toMatchObject({ op: 'page', cursor: 'more', runId: 'run-49' }));
    const search = screen.getByRole('searchbox');
    fireEvent.change(search, { target: { value: 'missing' } });
    await screen.findByText('No calls match this search and filter.');
    expect(screen.getByText('49 calls would get a different decision')).toBeTruthy();
    fireEvent.change(search, { target: { value: 'expired' } });
    expect(await screen.findByText('Replay expired')).toBeTruthy();
  });

  it('shows a stale diff but never applies it, and cancel returns focus without writing', async () => {
    install();
    const save = vi.fn();
    render(<SecurityReplay onApply={save} />);
    await firstRun();
    fireEvent.click(screen.getByRole('checkbox', { name: /git push/ }));
    const review = screen.getByRole('button', { name: 'Review and apply' });
    review.focus();
    fireEvent.click(review);
    const dialog = within(screen.getByRole('dialog'));
    expect(dialog.getByText(/Excluded: git push/)).toBeTruthy();
    expect(dialog.getByRole<HTMLButtonElement>('button', { name: 'Apply and enforce' }).disabled).toBe(true);
    fireEvent.keyDown(dialog.getByRole('button', { name: 'Close' }), { key: 'Escape' });
    expect(document.activeElement).toBe(review);
    fireEvent.click(review);
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    expect(save).not.toHaveBeenCalled();
  });

  it.each(['write', 'refresh'])('reports a partial save on Security when Back interrupts the %s', async (stage) => {
    const put = deferred();
    const refresh = deferred();
    const requests = installApp(put.promise, refresh.promise);
    window.history.replaceState({}, '', '/settings?tab=local');
    render(<App />);
    fireEvent.click(await screen.findByRole('switch', { name: 'Debug logging' }));
    fireEvent.click(within(screen.getByText(/Manage local guards in/)).getByRole('link'));
    fireEvent.click(await screen.findByRole('link', { name: 'Try in Guard Replay: Git safety' }));
    await firstRun();
    confirmApply();
    const message = 'Partial save: guards.toml was saved, but guards are still off in config.env.';
    const partial = () => put.resolve(new Response(message, { status: 500 }));
    if (stage === 'refresh') await act(async () => partial());
    await act(async () => window.history.back());
    await screen.findByRole('heading', { name: 'Security' });
    if (stage === 'write') await act(async () => partial());
    const write = requests.mock.calls.findIndex(([, init]) => init?.method === 'PUT');
    const reads = requests.mock.calls.slice(write + 1);
    expect(reads.map(([url]) => url)).toEqual(expect.arrayContaining(['/api/v1/config', '/api/v1/guards']));
    const reload = reads.find(([url]) => url === '/api/v1/guards');
    expect(reload?.[1]?.signal?.aborted).toBe(stage === 'refresh');
    await act(async () => refresh.resolve(Response.json({ enabled: false, packs: baseline.packs, rules: [] })));
    expect(screen.getByText(message).closest('[hidden]')).toBeNull();
    expect(screen.queryByText('Guards applied')).toBeNull();
    await act(async () => window.history.back());
    const debug = await screen.findByRole('switch', { name: 'Debug logging' });
    expect(debug.getAttribute('aria-checked')).toBe('true');
    expect(requests.mock.calls.filter(([, init]) => init?.method === 'PUT')).toHaveLength(1);
  });

  it('finishes Apply and reports the result even outside Settings and Security', async () => {
    const put = deferred();
    const requests = installApp(put.promise);
    window.history.replaceState({}, '', '/');
    window.history.pushState({}, '', '/security/replay?pack=git');
    render(<App />);
    await firstRun();
    confirmApply();
    await act(async () => window.history.back());
    await waitFor(() => expect(document.title).toBe('agento11y · local'));
    const write = requests.mock.calls.find(([, init]) => init?.method === 'PUT');
    expect(write?.[1]?.signal?.aborted).toBe(false);
    await act(async () => put.resolve(new Response(null, { status: 204 })));
    expect(screen.getByText('Guards applied')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Dismiss' }));
    expect(screen.queryByText('Guards applied')).toBeNull();
  });

  it.each([/Review and apply/, /Inspect call/])('closes %s on Forward without losing the run', async (name) => {
    installApp();
    render(<App />);
    await firstRun();
    fireEvent.click(screen.getByRole('button', { name: /Inspect call/ }));
    fireEvent.click(await screen.findByRole('link', { name: /Open conversation/ }));
    await screen.findByRole('link', { name: 'Back to Guard Replay' });
    expect(window.location.hash).toBe(`#s4-gen?call=2&v=${row.record_version}`);
    await act(async () => window.history.back());
    fireEvent.click(await screen.findByRole('button', { name }));
    expect(document.querySelector('dialog[open]')).toBeTruthy();
    await act(async () => window.history.forward());
    await screen.findByRole('link', { name: 'Back to Guard Replay' });
    expect(document.querySelector('dialog[open]')).toBeNull();
    expect(document.activeElement?.closest('[hidden]')).toBeNull();
    await act(async () => window.history.back());
    await screen.findByRole('button', { name: 'Replay again' });
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(screen.getByRole<HTMLInputElement>('checkbox', { name: 'Secret redaction' }).checked).toBe(true);
  });

  it('requires every applicable confirmation and sends only the reviewed identity once', async () => {
    install(({ op, draft, scope }) => {
      if (op !== 'run') return;
      const run = board(draft, scope);
      Object.assign(run.review, { existingRules: 2, newForwarding: true, forwarding: true, promptChange: true });
      return Promise.resolve(Response.json(run));
    });
    let complete!: () => void;
    const save = vi.fn(
      () =>
        new Promise<void>((done) => {
          complete = done;
        }),
    );
    render(<SecurityReplay onApply={save} />);
    await firstRun();
    fireEvent.click(screen.getByRole('button', { name: 'Review and apply' }));
    const dialog = within(screen.getByRole('dialog'));
    const confirm = dialog.getByRole<HTMLButtonElement>('button', { name: 'Apply and enforce' });
    const checks = dialog.getAllByRole('checkbox');
    expect(checks).toHaveLength(4);
    for (const check of checks) {
      expect(confirm.disabled).toBe(true);
      fireEvent.click(check);
    }
    expect(confirm.disabled).toBe(false);
    fireEvent.click(confirm);
    fireEvent.click(confirm);
    expect(save).toHaveBeenCalledTimes(1);
    expect(save).toHaveBeenCalledWith({
      replay: {
        runId: 'run-49',
        revision: 'initial',
        fingerprint: 'proposal-49',
        enforce: true,
        confirmations: { enableMaster: true, existingRules: true, newForwarding: true, promptChange: true },
      },
    });
    await act(async () => complete());
    expect(await screen.findByText('Guards applied')).toBeTruthy();
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(screen.getByRole<HTMLInputElement>('checkbox', { name: 'Git safety' }).checked).toBe(false);
  });

  it.each([409, 410])('invalidates the review on HTTP %i', async (status) => {
    install();
    const save = vi.fn().mockRejectedValue(new ReplayError('Run a fresh comparison.', status));
    render(<SecurityReplay onApply={save} />);
    await firstRun();
    const review = screen.getByRole('button', { name: 'Review and apply' });
    fireEvent.click(review);
    fireEvent.click(within(screen.getByRole('dialog')).getByRole('checkbox'));
    fireEvent.click(screen.getByRole('button', { name: 'Apply and enforce' }));
    await screen.findByText('Run a fresh comparison.');
    fireEvent.click(review);
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Apply and enforce' }).disabled).toBe(true);
    expect(save).toHaveBeenCalledTimes(1);
  });

  it.each([0, 49])('refuses a run without evaluable calls (%i recorded)', async (calls) => {
    install(({ op, draft, scope }) => {
      if (op !== 'run') return;
      const run = board(draft, scope);
      run.coverage = { ...run.coverage, calls };
      run.stats.proposed.unknown = calls;
      return Promise.resolve(Response.json(run));
    });
    render(<SecurityReplay onApply={vi.fn()} />);
    await firstRun();
    fireEvent.click(screen.getByRole('button', { name: 'Review and apply' }));
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Apply and enforce' }).disabled).toBe(true);
  });

  it('shows 17 fewer blocks and 11 redactions after excluding force push from the drawer', async () => {
    const requests = install();
    render(<SecurityReplay />);
    await firstRun();
    expect(screen.getByText('49 calls would get a different decision')).toBeTruthy();
    const inspect = screen.getByRole('button', { name: /Inspect call/ });
    fireEvent.click(inspect);
    const drawer = within(await screen.findByRole('dialog'));
    fireEvent.click(await drawer.findByRole('button', { name: 'Expected' }));
    expect(drawer.getByRole('link', { name: /Open conversation/ }).getAttribute('href')).toContain(
      `#s4-gen?call=2&v=${row.record_version}`,
    );
    fireEvent.click(drawer.getByRole('button', { name: /Allow git push/ }));
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(document.activeElement).toBe(inspect);
    expect(screen.getByText('Replay 1 is out of date')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Run replay' }));
    await screen.findByText(/Replay 2 ·/);
    expect(requests.filter((r) => r.op === 'run').map((r) => r.draft.edits.git)).toEqual([
      { enabled: true },
      { enabled: true, excluded: ['force-push'] },
    ]);
    expect(screen.getByText('32 calls would get a different decision')).toBeTruthy();
    expect(screen.getByText(/17 fewer than/)).toBeTruthy();
    expect(screen.getByText('Newly redacted · 11')).toBeTruthy();
  });
});

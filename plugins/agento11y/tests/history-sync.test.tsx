import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { HistoryAutoCollectCard } from '../internal/local/web/src/settings-screen';
import type { HistoryAgent } from '../internal/local/web/src/types';

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

const AGENTS: HistoryAgent[] = [
  { id: 'claude-code', display_name: 'Claude Code', aliases: ['claude'] },
  { id: 'codex', display_name: 'Codex', aliases: [] },
];

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason: Error) => void;
  const promise = new Promise<T>((done, fail) => {
    resolve = done;
    reject = fail;
  });
  return { promise, resolve, reject };
}

function toggleSwitch() {
  return screen.getByRole('switch', { name: 'Auto-collect history' });
}

function cadenceSelect() {
  return screen.getByTitle('Auto-collect cadence');
}

function providersSelect() {
  return screen.getByTitle('Auto-collect providers');
}

describe('HistoryAutoCollectCard', () => {
  it('keeps Toggle and both Select controls disabled until initial GET succeeds', async () => {
    const initial = deferred<Response>();
    const fetchMock = vi.fn(() => initial.promise);
    vi.stubGlobal('fetch', fetchMock);

    render(<HistoryAutoCollectCard agents={AGENTS} />);

    expect(toggleSwitch().hasAttribute('disabled')).toBe(true);
    expect(cadenceSelect().hasAttribute('disabled')).toBe(true);
    expect(providersSelect().hasAttribute('disabled')).toBe(true);

    fireEvent.click(toggleSwitch());
    fireEvent.click(cadenceSelect());
    fireEvent.click(providersSelect());
    expect(fetchMock).toHaveBeenCalledTimes(1);

    await act(async () => {
      initial.resolve(jsonResponse({ enabled: false, interval: '1h0m0s', agents: 'all' }));
    });

    await waitFor(() => expect(toggleSwitch().hasAttribute('disabled')).toBe(false));
    expect(cadenceSelect().hasAttribute('disabled')).toBe(false);
    expect(providersSelect().hasAttribute('disabled')).toBe(false);
  });

  it('shows Retry on initial GET error and recovers when Retry succeeds', async () => {
    let calls = 0;
    const fetchMock = vi.fn((): Promise<Response> => {
      calls++;
      if (calls === 1) {
        return Promise.resolve(new Response('sync endpoint offline', { status: 500 }));
      }
      return Promise.resolve(
        jsonResponse({
          enabled: true,
          interval: '15m0s',
          agents: 'codex',
          last_error: 'invalid AGENTO11Y_HISTORY_SYNC_AGENTS: unknown agent',
        }),
      );
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<HistoryAutoCollectCard agents={AGENTS} />);

    expect(await screen.findByText('sync endpoint offline')).toBeTruthy();
    expect(toggleSwitch().hasAttribute('disabled')).toBe(true);
    expect(cadenceSelect().hasAttribute('disabled')).toBe(true);
    expect(providersSelect().hasAttribute('disabled')).toBe(true);

    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));

    await waitFor(() => expect(toggleSwitch().hasAttribute('disabled')).toBe(false));
    expect(toggleSwitch().getAttribute('aria-checked')).toBe('true');
    expect(screen.queryByText('sync endpoint offline')).toBeNull();
    expect(screen.getByText('invalid AGENTO11Y_HISTORY_SYNC_AGENTS: unknown agent')).toBeTruthy();
  });

  it('blocks concurrent edits while a PUT is in flight and skips polling during save', async () => {
    vi.useFakeTimers();
    const pendingPut = deferred<Response>();
    const fetchMock = vi.fn((_input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
      if (init?.method === 'PUT') return pendingPut.promise;
      return Promise.resolve(jsonResponse({ enabled: false, interval: '1h0m0s', agents: 'all' }));
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<HistoryAutoCollectCard agents={AGENTS} />);
    await act(async () => {
      await Promise.resolve();
    });
    expect(toggleSwitch().hasAttribute('disabled')).toBe(false);

    fireEvent.click(toggleSwitch());
    expect(toggleSwitch().hasAttribute('disabled')).toBe(true);
    expect(cadenceSelect().hasAttribute('disabled')).toBe(true);
    expect(providersSelect().hasAttribute('disabled')).toBe(true);

    // Second click while PUT is pending must not send a second PUT.
    fireEvent.click(toggleSwitch());
    const puts = fetchMock.mock.calls.filter(([, init]) => init?.method === 'PUT');
    expect(puts).toHaveLength(1);

    // Poll firing while saving must be skipped.
    const callsBeforePoll = fetchMock.mock.calls.length;
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30_000);
    });
    expect(fetchMock.mock.calls.length).toBe(callsBeforePoll);

    await act(async () => {
      pendingPut.resolve(
        jsonResponse({
          enabled: true,
          interval: '1h0m0s',
          agents: 'all',
          last_status: 'idle',
          last_run_at: '2026-12-10T14:55:00Z',
          next_run_at: '2026-12-10T16:00:00Z',
        }),
      );
    });

    expect(toggleSwitch().hasAttribute('disabled')).toBe(false);
    expect(toggleSwitch().getAttribute('aria-checked')).toBe('true');
    expect(screen.getByText(/Last run: idle/)).toBeTruthy();
    expect(screen.getByText(/Next run:/)).toBeTruthy();
  });

  it('saves updated settings and ignores a stale in-flight poll GET after a newer PUT', async () => {
    vi.useFakeTimers();
    const stalePoll = deferred<Response>();
    let getCount = 0;
    const fetchMock = vi.fn((_input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
      if (init?.method === 'PUT') {
        const body = JSON.parse(String(init.body)) as Partial<{ enabled: boolean; interval: string; agents: string }>;
        return Promise.resolve(jsonResponse({ enabled: false, interval: '1h0m0s', agents: 'all', ...body }));
      }
      getCount++;
      if (getCount === 1) {
        return Promise.resolve(jsonResponse({ enabled: false, interval: '1h0m0s', agents: 'all' }));
      }
      return stalePoll.promise;
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<HistoryAutoCollectCard agents={AGENTS} />);
    await act(async () => {
      await Promise.resolve();
    });
    expect(toggleSwitch().hasAttribute('disabled')).toBe(false);

    // Start a poll GET that remains pending while the user saves a PUT.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30_000);
    });
    expect(getCount).toBe(2);

    // Change cadence via Select while the stale poll GET is still unresolved.
    fireEvent.click(cadenceSelect());
    fireEvent.click(screen.getByRole('option', { name: 'Every 15 minutes' }));
    await act(async () => {
      await Promise.resolve();
    });

    const puts = fetchMock.mock.calls.filter(([, init]) => init?.method === 'PUT');
    expect(puts).toHaveLength(1);
    expect(JSON.parse(String(puts[0]?.[1]?.body))).toEqual({
      interval: '15m0s',
    });
    expect(cadenceSelect().textContent).toContain('Every 15 minutes');

    // Now resolve the stale GET with old data; it must not clobber the newer PUT.
    await act(async () => {
      stalePoll.resolve(jsonResponse({ enabled: false, interval: '6h0m0s', agents: 'codex' }));
    });
    expect(cadenceSelect().textContent).toContain('Every 15 minutes');
    expect(providersSelect().textContent).toContain('All providers');
  });
});

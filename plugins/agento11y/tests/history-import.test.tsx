import { act, cleanup, fireEvent, render, renderHook, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { localDateStartISO } from '../internal/local/web/src/history-date-picker';
import {
  type HistoryImport,
  HistoryImportBanner,
  type ImportRunView,
  SettingsHistoryTab,
  useHistoryImport,
} from '../internal/local/web/src/settings-screen';
import type { HistoryGapReport, HistoryOffer, HistoryPlan } from '../internal/local/web/src/types';

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

// The banner is the one part of the import UI a user sees without opening
// Settings, and its text is metadata only: session and turn counts, never a
// prompt or a title.

function offer(overrides: Partial<HistoryOffer> = {}): HistoryOffer {
  return {
    agent: 'claude',
    display_name: 'Claude Code',
    sessions: 12,
    turns: 480,
    approx_turns: false,
    show: true,
    ...overrides,
  };
}

function historyImport(overrides: Partial<HistoryImport> = {}): HistoryImport {
  return {
    agents: [],
    offers: [offer()],
    run: null,
    error: null,
    start: vi.fn().mockResolvedValue(null),
    cancel: vi.fn().mockResolvedValue(undefined),
    dismiss: vi.fn().mockResolvedValue(undefined),
    reloadOffers: vi.fn().mockResolvedValue(undefined),
    ...overrides,
  };
}

function run(overrides: Partial<ImportRunView> = {}): ImportRunView {
  return { run_id: 'run-1', agent: 'claude', status: 'running', ...overrides };
}

function plan(since: string, sessionCount: number): HistoryPlan {
  return {
    agent: 'claude-code',
    since,
    until: '',
    sessions: Array.from({ length: sessionCount }, (_, index) => ({
      session_id: `session-${index}`,
      title: `session-${index}`,
      workspace: '/work/repo',
      source_path: `/tmp/session-${index}.jsonl`,
      turn_count: 2,
      approx_turns: false,
      size_bytes: 100,
      started_at: '2020-01-01T00:00:00Z',
      last_activity_at: '2020-01-02T00:00:00Z',
      active: false,
    })),
    skipped: [],
    warnings: [],
  };
}

function response(body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status: 200,
    headers: { 'Content-Type': 'application/json' },
  });
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

function settingsHistory(overrides: Partial<HistoryImport> = {}): HistoryImport {
  return historyImport({
    agents: [{ id: 'claude-code', display_name: 'Claude Code', aliases: ['claude'] }],
    offers: [],
    ...overrides,
  });
}

function historyDateTrigger() {
  return screen.getByRole('button', { name: /^History start date:/ });
}

function gapReport(overrides: Partial<HistoryGapReport> = {}): HistoryGapReport {
  return {
    since: '2026-12-08T12:00:00Z',
    local_mode: 'off',
    gaps: [
      { agent: 'codex', display_name: 'Codex', sessions: 2, newest_at: '2026-12-15T10:00:00Z' },
      { agent: 'claude-code', display_name: 'Claude Code', sessions: 1, newest_at: '2026-12-14T10:00:00Z' },
    ],
    ...overrides,
  };
}

// The missed-sessions notice takes the banner's slot once no import offer is
// open: it says live capture stopped, names the likely cause, and imports only
// what was missed.
describe('HistoryImportBanner missed sessions', () => {
  afterEach(() => {
    window.localStorage.clear();
  });

  it('reports the missed sessions and the likely cause', () => {
    render(<HistoryImportBanner history={historyImport({ offers: [], gaps: gapReport() })} />);
    const text = screen.getByText(/never captured/).textContent ?? '';
    expect(text).toContain('Codex and Claude Code wrote 3 sessions this viewer never captured');
    expect(text).toContain(
      'Local mode is off: turn it on with AGENTO11Y_LOCAL=true in config.env, then import the missed ones.',
    );
  });

  it.each([
    ['unset', 'only sessions started with --local are captured: turn it on with AGENTO11Y_LOCAL=true'],
    ['on', 'Run agento11y doctor to see why capture stopped'],
  ] as const)('names the cause when local mode is %s', (mode, want) => {
    render(<HistoryImportBanner history={historyImport({ offers: [], gaps: gapReport({ local_mode: mode }) })} />);
    expect(screen.getByText(/never captured/).textContent).toContain(want);
  });

  it('imports only the missed sessions of the agents it names', () => {
    const history = historyImport({ offers: [], gaps: gapReport() });
    render(<HistoryImportBanner history={history} />);
    fireEvent.click(screen.getByRole('button', { name: 'Import' }));
    expect(history.start).toHaveBeenCalledWith('', {
      agents: ['codex', 'claude-code'],
      since: '2026-12-08T12:00:00Z',
      missed: true,
    });
  });

  it('stays hidden while an import offer is open', () => {
    render(<HistoryImportBanner history={historyImport({ gaps: gapReport() })} />);
    expect(screen.queryByText(/never captured/)).toBeNull();
    expect(screen.getByText(/wrote 12 sessions/)).toBeTruthy();
  });

  it('shows nothing without gaps', () => {
    const { container } = render(
      <HistoryImportBanner history={historyImport({ offers: [], gaps: gapReport({ gaps: [] }) })} />,
    );
    expect(container.textContent).toBe('');
  });

  // A dismissal covers the sessions the reader saw. One missed after them
  // means capture broke again, so the notice returns.
  it('stays dismissed until a newer session is missed', () => {
    const { rerender } = render(<HistoryImportBanner history={historyImport({ offers: [], gaps: gapReport() })} />);
    fireEvent.click(screen.getByRole('button', { name: 'Dismiss' }));
    expect(screen.queryByText(/never captured/)).toBeNull();

    rerender(<HistoryImportBanner history={historyImport({ offers: [], gaps: gapReport() })} />);
    expect(screen.queryByText(/never captured/)).toBeNull();

    const newer = gapReport({
      gaps: [{ agent: 'codex', display_name: 'Codex', sessions: 3, newest_at: '2026-12-15T12:00:00Z' }],
    });
    cleanup();
    render(<HistoryImportBanner history={historyImport({ offers: [], gaps: newer })} />);
    expect(screen.getByText(/never captured/).textContent).toContain('Codex wrote 3 sessions');
  });
});

describe('HistoryImportBanner', () => {
  it('reports what was found in counts only', () => {
    render(<HistoryImportBanner history={historyImport()} />);
    const text = screen.getByText(/wrote 12 sessions/).textContent ?? '';
    expect(text).toContain('Claude Code wrote 12 sessions (480 turns)');
    expect(text).toContain('sends nothing to Grafana Cloud');
  });

  // Regression: the text was cut with an ellipsis, so its end, that the import
  // sends nothing to Grafana Cloud, could not be read.
  it('wraps its text instead of cutting it', () => {
    render(<HistoryImportBanner history={historyImport()} />);
    const style = (screen.getByText(/wrote 12 sessions/) as HTMLElement).style;
    expect(style.whiteSpace).not.toBe('nowrap');
    expect(style.textOverflow).not.toBe('ellipsis');
  });

  it('marks an estimated turn count as approximate', () => {
    render(<HistoryImportBanner history={historyImport({ offers: [offer({ approx_turns: true })] })} />);
    expect(screen.getByText(/about 480 turns/)).toBeTruthy();
  });

  it('says session in the singular for one session', () => {
    render(<HistoryImportBanner history={historyImport({ offers: [offer({ sessions: 1, turns: 1 })] })} />);
    expect(screen.getByText(/wrote 1 session \(1 turn\)/)).toBeTruthy();
  });

  it('starts the import for the offered agent', () => {
    const history = historyImport();
    render(<HistoryImportBanner history={history} />);
    fireEvent.click(screen.getByRole('button', { name: 'Import' }));
    expect(history.start).toHaveBeenCalledWith('claude');
  });

  // Dismissing with no agent silences every offer, which is what "Not now"
  // means on a banner that offers every agent at once.
  it('dismisses every offer from Not now', () => {
    const history = historyImport();
    render(<HistoryImportBanner history={history} />);
    fireEvent.click(screen.getByRole('button', { name: 'Not now' }));
    expect(history.dismiss).toHaveBeenCalledWith('');
  });

  it('opens the history tab from Options', () => {
    const onOpenSettings = vi.fn();
    render(<HistoryImportBanner history={historyImport()} onOpenSettings={onOpenSettings} />);
    fireEvent.click(screen.getByRole('button', { name: 'Options' }));
    expect(onOpenSettings).toHaveBeenCalledWith('history');
  });

  it('renders nothing when no offer is worth showing', () => {
    const { container } = render(<HistoryImportBanner history={historyImport({ offers: [offer({ show: false })] })} />);
    expect(container.innerHTML).toBe('');
  });

  it('shows a dismissal failure next to the offer', () => {
    render(<HistoryImportBanner history={historyImport({ error: 'Could not dismiss the import offer: disk full' })} />);
    expect(screen.getByText(/disk full/)).toBeTruthy();
  });

  describe('while a run is active', () => {
    it('replaces the offer with progress counted in sessions', () => {
      const history = historyImport({ run: run({ sessions: 3, selected: 12 }) });
      render(<HistoryImportBanner history={history} />);
      expect(screen.queryByRole('button', { name: 'Import' })).toBeNull();
      expect(screen.getByText('3 of 12 sessions')).toBeTruthy();
    });

    // A run that has not finished discovery has no total to count against, so
    // it says what it is doing rather than reporting "0 of 0".
    it('says it is scanning before discovery has a total', () => {
      render(<HistoryImportBanner history={historyImport({ run: run({ status: 'pending' }) })} />);
      expect(screen.getByText('Scanning sessions…')).toBeTruthy();
    });

    it('cancels the run', () => {
      const history = historyImport({ run: run({ sessions: 1, selected: 4 }) });
      render(<HistoryImportBanner history={history} />);
      fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
      expect(history.cancel).toHaveBeenCalledTimes(1);
    });

    it('goes back to the offer once the run finished', () => {
      render(<HistoryImportBanner history={historyImport({ run: run({ status: 'completed', sessions: 12 }) })} />);
      expect(screen.getByRole('button', { name: 'Import' })).toBeTruthy();
    });
  });
});

describe('SettingsHistoryTab', () => {
  describe('source warnings', () => {
    const warnings = [
      '/fixtures/opencode/opencode.db: v1-to-v2 migration is not complete',
      '/fixtures/opencode/opencode-work.db: unsupported schema',
    ];
    const states = [
      {
        status: 'failed',
        selected: 0,
        imported: 0,
        error: 'no sessions selected; sources are unavailable or ineligible (see warnings)',
      },
      { status: 'completed' },
      { status: 'completed', failed: 1 },
      { status: 'running' },
      { status: 'pending' },
      { status: 'cancelled' },
    ];
    const history = (state: Partial<ImportRunView>) =>
      historyImport({
        offers: [],
        run: run({ agent: 'opencode', selected: 2, sessions: 2, imported: 4, skipped: 1, failed: 0, ...state }),
      });

    it.each(states)('shows source paths and reasons for $status imports (failed turns: $failed)', (state) => {
      render(<SettingsHistoryTab history={history({ ...state, warnings })} />);

      const list = screen.getByRole('list', { name: 'Source warnings' });
      expect(within(list).getAllByRole('listitem')).toHaveLength(warnings.length);
      for (const warning of warnings) expect(within(list).getByText(warning)).toBeTruthy();
      if (state.error) expect(screen.getByText(state.error)).toBeTruthy();
      if (state.status === 'completed') {
        expect(screen.getByText('Import finished')).toBeTruthy();
        expect(screen.getByText('4 turns imported')).toBeTruthy();
        expect(screen.getByText(`${state.failed || 0} failed`)).toBeTruthy();
      }
    });

    it.each(states)('accepts absent or empty warnings for $status imports (failed turns: $failed)', (state) => {
      const view = render(<SettingsHistoryTab history={history(state)} />);
      expect(screen.queryByText('Source warnings')).toBeNull();
      expect(screen.queryByRole('list', { name: 'Source warnings' })).toBeNull();
      if (state.error) expect(screen.getByText(state.error)).toBeTruthy();

      view.rerender(<SettingsHistoryTab history={history({ ...state, warnings: [] })} />);
      expect(screen.queryByText('Source warnings')).toBeNull();
      expect(screen.queryByRole('list', { name: 'Source warnings' })).toBeNull();
      if (state.error) expect(screen.getByText(state.error)).toBeTruthy();
    });

    it('keeps warnings visible when a running import completes with partial results', () => {
      const view = render(<SettingsHistoryTab history={history({ status: 'running', warnings })} />);
      for (const warning of warnings) expect(screen.getByText(warning)).toBeTruthy();

      view.rerender(<SettingsHistoryTab history={history({ status: 'completed', failed: 1, warnings })} />);
      expect(screen.getByText('Import finished')).toBeTruthy();
      expect(screen.getByText('4 turns imported')).toBeTruthy();
      expect(screen.getByText('1 failed')).toBeTruthy();
      for (const warning of warnings) expect(screen.getByText(warning)).toBeTruthy();

      view.rerender(<SettingsHistoryTab history={history({ run_id: 'next-run', status: 'running' })} />);
      expect(screen.queryByText('Source warnings')).toBeNull();
      for (const warning of warnings) expect(screen.queryByText(warning)).toBeNull();
    });

    it('renders warning text literally, without creating markup or source links', () => {
      const warning = '/fixtures/<script>source</script>.db: unsupported <b>schema</b>';
      const { container } = render(
        <SettingsHistoryTab history={history({ status: 'completed', warnings: [warning] })} />,
      );
      expect(screen.getByText(warning)).toBeTruthy();
      const list = screen.getByRole('list', { name: 'Source warnings' });
      expect(within(list).queryByRole('link')).toBeNull();
      expect(container.querySelector('script')).toBeNull();
      expect(list.querySelector('b')).toBeNull();
    });
  });

  it('plans with the default or selected date and imports the echoed bound', async () => {
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://localhost');
      const since = url.searchParams.get('since');
      return Promise.resolve(response(plan(since || '2020-01-10T12:00:00Z', since ? 2 : 1)));
    });
    vi.stubGlobal('fetch', fetchMock);
    const history = settingsHistory();
    render(<SettingsHistoryTab history={history} />);

    expect(await screen.findByText('1 sessions · 2 turns')).toBeTruthy();
    const initialURL = new URL(String(fetchMock.mock.calls[0]?.[0]), 'http://localhost');
    expect(initialURL.searchParams.get('agent')).toBe('claude-code');
    expect(initialURL.searchParams.has('since')).toBe(false);
    expect(historyDateTrigger().textContent).toContain('Last 90 days');
    fireEvent.click(screen.getByRole('button', { name: 'Import 1 sessions' }));
    expect(history.start).toHaveBeenNthCalledWith(1, 'claude-code', {});
    await waitFor(() => expect((historyDateTrigger() as HTMLButtonElement).disabled).toBe(false));

    fireEvent.click(historyDateTrigger());
    fireEvent.click(screen.getByRole('button', { name: 'January 15, 2020' }));

    expect(await screen.findByText('2 sessions · 4 turns')).toBeTruthy();
    const selectedURL = new URL(String(fetchMock.mock.calls[1]?.[0]), 'http://localhost');
    const selectedSince = localDateStartISO('2020-01-15');
    expect(selectedURL.searchParams.get('since')).toBe(selectedSince);

    fireEvent.click(screen.getByRole('button', { name: 'Import 2 sessions' }));
    expect(history.start).toHaveBeenNthCalledWith(2, 'claude-code', { since: selectedSince });
  });

  it('names the command that imports the selected agent into Grafana Cloud', () => {
    vi.stubGlobal('fetch', vi.fn().mockReturnValue(deferred<Response>().promise));
    render(<SettingsHistoryTab history={settingsHistory()} />);
    expect(screen.getByText('agento11y history import claude-code --no-local')).toBeTruthy();
  });

  it('waits for the effective default date before opening the calendar', async () => {
    const planned = deferred<Response>();
    vi.stubGlobal('fetch', vi.fn().mockReturnValue(planned.promise));
    render(<SettingsHistoryTab history={settingsHistory()} />);

    expect((historyDateTrigger() as HTMLButtonElement).disabled).toBe(true);
    await act(async () => planned.resolve(response(plan('2020-01-10T12:00:00Z', 1))));
    expect(await screen.findByText('1 sessions · 2 turns')).toBeTruthy();
    expect((historyDateTrigger() as HTMLButtonElement).disabled).toBe(false);
    fireEvent.click(historyDateTrigger());
    expect(screen.getByText('January 2020')).toBeTruthy();
  });

  it('does not clip the calendar at the settings card boundary', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(response(plan('2020-01-10T12:00:00Z', 1))));
    render(<SettingsHistoryTab history={settingsHistory()} />);
    expect(await screen.findByText('1 sessions · 2 turns')).toBeTruthy();

    fireEvent.click(historyDateTrigger());
    const dialog = screen.getByRole('dialog', { name: 'Choose import start date' });
    const clippingAncestors: HTMLElement[] = [];
    for (let ancestor = dialog.parentElement; ancestor; ancestor = ancestor.parentElement) {
      if (ancestor.style.overflow === 'hidden') clippingAncestors.push(ancestor);
    }
    expect(clippingAncestors).toEqual([]);
  });

  it('locks the controls while an import request starts', async () => {
    const started = deferred<{ run_id: string; status?: string }>();
    const start = vi.fn().mockReturnValue(started.promise);
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(response(plan('2020-01-10T12:00:00Z', 1))));
    render(<SettingsHistoryTab history={settingsHistory({ start })} />);
    expect(await screen.findByText('1 sessions · 2 turns')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Import 1 sessions' }));
    expect((screen.getByRole('button', { name: 'Claude Code' }) as HTMLButtonElement).disabled).toBe(true);
    expect((historyDateTrigger() as HTMLButtonElement).disabled).toBe(true);
    expect((screen.getByRole('button', { name: 'Starting…' }) as HTMLButtonElement).disabled).toBe(true);

    await act(async () => started.resolve({ run_id: 'run-1', status: 'pending' }));
    expect((screen.getByRole('button', { name: 'Import 1 sessions' }) as HTMLButtonElement).disabled).toBe(false);
  });

  it('keeps the latest plan when responses arrive out of order', async () => {
    const older = deferred<Response>();
    const current = deferred<Response>();
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(response(plan('2020-01-10T12:00:00Z', 1)))
      .mockReturnValueOnce(older.promise)
      .mockReturnValueOnce(current.promise);
    vi.stubGlobal('fetch', fetchMock);
    const history = settingsHistory();
    render(<SettingsHistoryTab history={history} />);
    expect(await screen.findByText('1 sessions · 2 turns')).toBeTruthy();

    fireEvent.click(historyDateTrigger());
    fireEvent.click(screen.getByRole('button', { name: 'January 15, 2020' }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
    expect((screen.getByRole('button', { name: 'Import 0 sessions' }) as HTMLButtonElement).disabled).toBe(true);

    fireEvent.click(historyDateTrigger());
    fireEvent.click(screen.getByRole('button', { name: 'January 16, 2020' }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(3));

    await act(async () => {
      current.resolve(response(plan('2020-01-16T08:00:00Z', 3)));
    });
    expect(await screen.findByText('3 sessions · 6 turns')).toBeTruthy();

    await act(async () => {
      older.resolve(response(plan('2020-01-15T08:00:00Z', 8)));
    });
    expect(screen.queryByText('8 sessions · 16 turns')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Import 3 sessions' }));
    expect(history.start).toHaveBeenCalledWith('claude-code', { since: '2020-01-16T08:00:00Z' });
  });

  it('locks the controls while an import is active', () => {
    const fetchMock = vi.fn().mockResolvedValue(response(plan('2020-01-10T12:00:00Z', 1)));
    vi.stubGlobal('fetch', fetchMock);
    render(<SettingsHistoryTab history={settingsHistory({ run: run({ agent: 'claude-code' }) })} />);

    expect((screen.getByRole('button', { name: 'Claude Code' }) as HTMLButtonElement).disabled).toBe(true);
    expect((historyDateTrigger() as HTMLButtonElement).disabled).toBe(true);
    expect(screen.queryByRole('button', { name: /Import \d+ sessions/ })).toBeNull();
    expect(screen.getByRole('button', { name: 'Cancel import' })).toBeTruthy();
  });

  it('refreshes the selected date after a run finishes', async () => {
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://localhost');
      return Promise.resolve(response(plan(url.searchParams.get('since') || '2020-01-10T12:00:00Z', 1)));
    });
    vi.stubGlobal('fetch', fetchMock);
    const initialHistory = settingsHistory();
    const view = render(<SettingsHistoryTab history={initialHistory} />);
    expect(await screen.findByText('1 sessions · 2 turns')).toBeTruthy();

    fireEvent.click(historyDateTrigger());
    fireEvent.click(screen.getByRole('button', { name: 'January 15, 2020' }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
    const selectedSince = localDateStartISO('2020-01-15');

    view.rerender(<SettingsHistoryTab history={settingsHistory({ run: run({ agent: 'claude-code' }) })} />);
    view.rerender(
      <SettingsHistoryTab history={settingsHistory({ run: run({ agent: 'claude-code', status: 'completed' }) })} />,
    );
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(3));
    const refreshedURL = new URL(String(fetchMock.mock.calls[2]?.[0]), 'http://localhost');
    expect(refreshedURL.searchParams.get('since')).toBe(selectedSince);
  });
});

describe('importing every agent at once', () => {
  const codex = offer({ agent: 'codex', display_name: 'Codex', sessions: 3, turns: 20, approx_turns: true });

  it('offers every agent with history in one banner', () => {
    const history = historyImport({
      offers: [offer(), codex, offer({ agent: 'pi', display_name: 'Pi', show: false })],
    });
    render(<HistoryImportBanner history={history} />);
    const text = screen.getByText(/wrote 15 sessions/).textContent ?? '';
    expect(text).toContain('Claude Code and Codex wrote 15 sessions (about 500 turns)');
    expect(text).not.toContain('Pi');

    fireEvent.click(screen.getByRole('button', { name: 'Import' }));
    expect(history.start).toHaveBeenCalledWith('', { agents: ['claude', 'codex'] });
  });

  it('names the agent being imported and its place in the run', () => {
    const history = historyImport({
      run: run({
        agent: '',
        current_agent: 'codex',
        selected: 15,
        sessions: 13,
        agents: [
          {
            agent: 'claude',
            display_name: 'Claude Code',
            selected: 12,
            sessions: 12,
            imported: 480,
            skipped: 0,
            failed: 0,
          },
          { agent: 'codex', display_name: 'Codex', selected: 3, sessions: 1, imported: 4, skipped: 0, failed: 0 },
          { agent: 'pi', display_name: 'Pi', selected: 0, sessions: 0, imported: 0, skipped: 0, failed: 0 },
        ],
      }),
    });
    render(<HistoryImportBanner history={history} />);
    expect(screen.getByText('Importing Codex (2 of 2)')).toBeTruthy();
    expect(screen.getByText('13 of 15 sessions')).toBeTruthy();
  });

  function allAgentsPlan(): HistoryPlan {
    return {
      ...plan('2020-01-10T12:00:00Z', 3),
      agent: '',
      agents: [
        { agent: 'claude-code', display_name: 'Claude Code', sessions: 2, turns: 4, approx_turns: false },
        { agent: 'codex', display_name: 'Codex', sessions: 1, turns: 2, approx_turns: false },
        { agent: 'pi', display_name: 'Pi', sessions: 0, turns: 0, approx_turns: false },
      ],
    };
  }

  function multiAgentHistory(overrides: Partial<HistoryImport> = {}): HistoryImport {
    return settingsHistory({
      agents: [
        { id: 'claude-code', display_name: 'Claude Code', aliases: ['claude'] },
        { id: 'codex', display_name: 'Codex', aliases: [] },
        { id: 'pi', display_name: 'Pi', aliases: [] },
      ],
      ...overrides,
    });
  }

  it('starts the Settings tab on every agent and imports them all', async () => {
    const fetchMock = vi.fn().mockResolvedValue(response(allAgentsPlan()));
    vi.stubGlobal('fetch', fetchMock);
    const history = multiAgentHistory();
    render(<SettingsHistoryTab history={history} />);

    expect(await screen.findByText('3 sessions · 6 turns')).toBeTruthy();
    const url = new URL(String(fetchMock.mock.calls[0]?.[0]), 'http://localhost');
    expect(url.searchParams.has('agent')).toBe(false);
    expect(screen.getByRole('button', { name: 'All agents' })).toBeTruthy();
    expect(screen.getByText('agento11y history import --no-local')).toBeTruthy();

    const byAgent = screen.getByRole('list', { name: 'Sessions by agent' });
    const rows = within(byAgent)
      .getAllByRole('listitem')
      .map((li) => li.textContent);
    expect(rows).toEqual(['Claude Code · 2 sessions · 4 turns', 'Codex · 1 sessions · 2 turns', 'Pi · nothing found']);

    fireEvent.click(screen.getByRole('button', { name: 'Import 3 sessions' }));
    expect(history.start).toHaveBeenCalledWith('', {});
  });

  it('tells an agent whose sources could not be read from one with no history', async () => {
    const warning = 'codex: discovery failed: permission denied';
    const body = allAgentsPlan();
    body.warnings = [warning];
    body.agents = (body.agents || []).map((a) =>
      a.agent === 'codex' ? { ...a, sessions: 0, turns: 0, warnings: [warning] } : a,
    );
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(response(body)));
    render(<SettingsHistoryTab history={multiAgentHistory()} />);

    const byAgent = await screen.findByRole('list', { name: 'Sessions by agent' });
    const rows = within(byAgent)
      .getAllByRole('listitem')
      .map((li) => li.textContent);
    expect(rows).toContain('Codex · could not be read (see warnings)');
    expect(rows).toContain('Pi · nothing found');
    const warnings = screen.getByRole('list', { name: 'Scan warnings' });
    expect(within(warnings).getByText(warning)).toBeTruthy();
  });

  it('keeps a single registered agent selected by name', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(response(plan('2020-01-10T12:00:00Z', 1))));
    render(<SettingsHistoryTab history={settingsHistory()} />);
    expect(await screen.findByText('1 sessions · 2 turns')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'All agents' })).toBeNull();
    expect(screen.queryByRole('list', { name: 'Sessions by agent' })).toBeNull();
  });

  it('breaks a finished run down by agent', () => {
    vi.stubGlobal('fetch', vi.fn().mockReturnValue(deferred<Response>().promise));
    const history = multiAgentHistory({
      run: run({
        agent: '',
        status: 'completed',
        selected: 3,
        sessions: 3,
        imported: 5,
        skipped: 1,
        agents: [
          {
            agent: 'claude-code',
            display_name: 'Claude Code',
            selected: 2,
            sessions: 2,
            imported: 4,
            skipped: 0,
            failed: 0,
          },
          { agent: 'codex', display_name: 'Codex', selected: 1, sessions: 1, imported: 1, skipped: 1, failed: 0 },
          { agent: 'pi', display_name: 'Pi', selected: 0, sessions: 0, imported: 0, skipped: 0, failed: 0 },
        ],
      }),
    });
    render(<SettingsHistoryTab history={history} />);
    const list = screen.getByRole('list', { name: 'Import by agent' });
    const rows = within(list)
      .getAllByRole('listitem')
      .map((li) => li.textContent);
    expect(rows).toEqual([
      'Claude Code: 4 imported · 0 already imported · 0 failed',
      'Codex: 1 imported · 1 already imported · 0 failed',
    ]);
  });
});

describe('useHistoryImport', () => {
  // A run over several agents answers each agent's offer as that agent
  // finishes, so a run that stops early has still changed the offers.
  it.each(['completed', 'cancelled', 'failed'])('reloads the offers once a run is %s', async (status) => {
    const fetchMock = vi.fn((input: RequestInfo | URL) =>
      Promise.resolve(response(String(input).includes('/offer') ? { offers: [] } : { agents: [] })),
    );
    vi.stubGlobal('fetch', fetchMock);
    const offerCalls = () => fetchMock.mock.calls.filter(([input]) => String(input).includes('/offer')).length;

    const view = renderHook(({ live }) => useHistoryImport(live), {
      initialProps: { live: null as ImportRunView | null },
    });
    await waitFor(() => expect(offerCalls()).toBe(1));

    view.rerender({ live: run({ status: 'running' }) });
    await act(async () => {});
    expect(offerCalls()).toBe(1);

    view.rerender({ live: run({ status }) });
    await waitFor(() => expect(offerCalls()).toBe(2));
  });

  // An import changes what the store holds, so the gaps are checked again
  // once it stops.
  it('loads the gaps and reloads them once a run stops', async () => {
    const fetchMock = vi.fn((input: RequestInfo | URL) =>
      Promise.resolve(
        response(
          String(input).includes('/gaps') ? gapReport() : String(input).includes('/offer') ? { offers: [] } : {},
        ),
      ),
    );
    vi.stubGlobal('fetch', fetchMock);
    const gapCalls = () => fetchMock.mock.calls.filter(([input]) => String(input).includes('/gaps')).length;

    const view = renderHook(({ live }) => useHistoryImport(live), {
      initialProps: { live: null as ImportRunView | null },
    });
    await waitFor(() => expect(view.result.current.gaps?.gaps).toHaveLength(2));
    expect(gapCalls()).toBe(1);

    view.rerender({ live: run({ status: 'completed' }) });
    await waitFor(() => expect(gapCalls()).toBe(2));
  });

  it('hides the gaps when the check fails', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) =>
        Promise.resolve(
          String(input).includes('/gaps')
            ? new Response('boom', { status: 500 })
            : response(String(input).includes('/offer') ? { offers: [] } : { agents: [] }),
        ),
      ),
    );
    const view = renderHook(() => useHistoryImport(null));
    await act(async () => {});
    expect(view.result.current.gaps).toBeNull();
  });
});

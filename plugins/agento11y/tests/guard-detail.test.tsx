import { act, cleanup, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { App } from '../internal/local/web/src/app';
import { conversationPath, generationIDFromHash, replayRouteActive } from '../internal/local/web/src/routing';
import type {
  ConversationDetail,
  Generation,
  GuardEvent,
  GuardEventsResponse,
  Part,
} from '../internal/local/web/src/types';

function response(body: unknown, status = 200): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: () => Promise.resolve(body),
    text: () => Promise.resolve(''),
  } as Response;
}

const BUCKETS = { fresh_input: 0, cache_read: 0, cache_write: 0, output: 0, reasoning: 0 };

function conversationDetail(): ConversationDetail {
  return {
    id: 'c1',
    title: 'Fix flaky cache test',
    generations: [
      {
        generation_id: 'g1',
        agent_name: 'claude-code',
        model: 'claude-sonnet-4',
        started_at: '2026-12-09T11:31:00Z',
        completed_at: '2026-12-09T11:31:04Z',
        duration_seconds: 4,
        input_tokens: 10,
        output_tokens: 5,
        total_tokens: 15,
        token_buckets: BUCKETS,
        input: [{ role: 'user', parts: [{ kind: 'text', text: 'Clear the cache and rerun the test.' }] }],
        output: [
          {
            role: 'assistant',
            parts: [
              {
                kind: 'tool_call',
                tool_call: { id: 'toolu_1', name: 'Bash', input_json: { command: 'rm -rf /tmp/x' } },
              },
            ],
          },
        ],
      },
    ],
  };
}

function guardEvent(overrides: Partial<GuardEvent> = {}): GuardEvent {
  return {
    ts: '2026-12-09T11:31:03Z',
    phase: 'postflight',
    agent: 'claude-code',
    tool_calls: [{ id: 'toolu_1', name: 'Bash' }],
    outcome: 'deny',
    decided_by: 'local',
    rule_id: 'pack.destructive',
    rule_title: 'Destructive commands',
    redactions: [],
    latency_ms: 3,
    ...overrides,
  };
}

function eventsPage(events: GuardEvent[]): GuardEventsResponse {
  return {
    sessions: [
      {
        conversation_id: 'c1',
        agent: 'claude-code',
        title: 'Fix flaky cache test',
        counts: { blocked: events.length, redacted: 0, unchecked: 0 },
        total_events: events.length,
        events,
      },
    ],
    matched_sessions: 1,
    matched_events: events.length,
  };
}

function installFetch(guards: () => Response, detail = conversationDetail()) {
  const fetchMock = vi.fn((input: RequestInfo | URL) => {
    const url = new URL(String(input), 'http://local');
    if (url.pathname === '/api/v1/conversations/c1') return Promise.resolve(response(detail));
    if (url.pathname === '/api/v1/guards/events') return Promise.resolve(guards());
    if (url.pathname === '/api/v1/conversations') return Promise.resolve(response({ conversations: [] }));
    return Promise.resolve(response({}));
  });
  vi.stubGlobal('fetch', fetchMock);
  vi.stubGlobal('EventSource', undefined);
  return fetchMock;
}

function guardRequests(fetchMock: ReturnType<typeof installFetch>): URL[] {
  return fetchMock.mock.calls
    .map(([url]) => new URL(String(url), 'http://local'))
    .filter((url) => url.pathname === '/api/v1/guards/events');
}

function header(): HTMLElement {
  const back = screen.getByRole('link', { name: 'Back to Sessions' });
  if (!back.parentElement) throw new Error('missing detail header');
  return back.parentElement;
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  window.history.replaceState({}, '', '/');
});

function call(command: string, id = 'reused'): Part {
  return { kind: 'tool_call', tool_call: { id, name: 'Bash', input_json: { command } } };
}

function openCall(generationID: string, ordinal: number, ...steps: Partial<Generation>[]) {
  const detail = conversationDetail();
  const base = detail.generations[0];
  if (!base) throw new Error('missing fixture generation');
  detail.generations = steps.map((step) => ({ ...base, ...step }));
  installFetch(() => response({ sessions: [] }), detail);
  vi.stubGlobal('scrollTo', vi.fn());
  window.history.replaceState({}, '', conversationPath(detail.id, generationID, ordinal));
  render(<App />);
}

async function expectFocusedCall(command: string) {
  const button = (await screen.findByText(command)).closest('button');
  expect(button).toBeTruthy();
  await waitFor(() => expect(document.activeElement).toBe(button));
  expect(window.scrollTo).toHaveBeenCalled();
}

describe('Guard Replay links', () => {
  it.each(['/security/', '/security/replay/other', '/security/replay//'])('does not match replay at %s', (path) => {
    window.history.replaceState({}, '', path);
    expect(replayRouteActive()).toBe(false);
  });

  it('omits the ordinal without a generation or a valid output position', () => {
    expect(conversationPath('c1', '', 0)).toBe('/conversations/c1');
    expect(conversationPath('c1', undefined, 0)).toBe('/conversations/c1');
    for (const ordinal of [-1, 0.5, Number.NaN, Number.MAX_SAFE_INTEGER + 1]) {
      expect(conversationPath('c1', 'g1', ordinal)).toBe('/conversations/c1#g1');
    }
  });

  it('opens the matching work group and follows a new ordinal in the same generation', async () => {
    const id = 'g/1#part?call=90';
    openCall(id, 0, {
      generation_id: id,
      input: [{ role: 'assistant', parts: [call('echo history')] }],
      output: [
        {
          role: 'assistant',
          parts: [call('echo first', ''), ...Array.from({ length: 40 }, (_, i) => call(`echo ${i}`))],
        },
        { role: 'assistant', parts: [{ kind: 'text', text: 'Next batch' }, call('echo last')] },
      ],
    });
    expect(generationIDFromHash()).toBe(id);
    await expectFocusedCall('echo first');
    act(() => {
      window.history.replaceState({}, '', conversationPath('c1', id, 41));
      window.dispatchEvent(new HashChangeEvent('hashchange'));
    });
    await expectFocusedCall('echo last');
  });

  it('expands nested subagent runs to focus a repeated call ID in the requested generation', async () => {
    openCall(
      'child-2',
      1,
      { output: [{ role: 'assistant', parts: [call('echo parent')] }] },
      {
        generation_id: 'child',
        parent_generation_ids: ['g1'],
        agent_name: 'claude-code/reviewer',
        output: [{ role: 'assistant', parts: [call('echo reviewer'), call('echo other')] }],
      },
      {
        generation_id: 'child-2',
        parent_generation_ids: ['child'],
        agent_name: 'claude-code/reviewer/check',
        output: [{ role: 'assistant', parts: [call('echo before'), call('echo target')] }],
      },
    );
    await expectFocusedCall('echo target');
    expect(screen.getByText('echo reviewer')).toBeTruthy();
  });

  it.each([true, false])('checks the record version before focusing a call (replaced: %s)', async (replaced) => {
    const detail = conversationDetail();
    const version = 'a'.repeat(64);
    for (const gen of detail.generations) gen.record_version = replaced ? 'b'.repeat(64) : version;
    installFetch(() => response({ sessions: [] }), detail);
    vi.stubGlobal('scrollTo', vi.fn());
    window.history.replaceState({}, '', conversationPath(detail.id, 'g1', 0, version));
    render(<App />);
    const command = await screen.findByText('rm -rf /tmp/x');
    if (replaced) {
      await waitFor(() => expect(command.closest('section.sigil-step-flash')).toBeTruthy());
      expect(document.activeElement).not.toBe(command.closest('button'));
    } else {
      await expectFocusedCall('rm -rf /tmp/x');
    }
  });

  it('falls back to the turn when the call no longer exists', async () => {
    openCall('g1', 17, {});
    const command = await screen.findByText('rm -rf /tmp/x');
    await waitFor(() => expect(command.closest('section.sigil-step-flash')).toBeTruthy());
    expect(document.activeElement).not.toBe(command.closest('button'));
  });
});

describe('Session detail guard verdicts', () => {
  it('shows a blocked verdict on the matching tool call and in the header', async () => {
    const fetchMock = installFetch(() => response(eventsPage([guardEvent()])));
    window.history.replaceState({}, '', '/conversations/c1');
    render(<App />);

    expect(await screen.findByText('Blocked · Destructive commands')).toBeTruthy();
    expect(screen.getByText('Local guard · 3 ms')).toBeTruthy();
    expect(screen.getByText('Not run. The agent was told the call was blocked.')).toBeTruthy();
    expect(within(header()).getByText('1 blocked')).toBeTruthy();
    expect(within(header()).queryByText(/redacted/)).toBeNull();
    expect(screen.queryByText('GUARDS')).toBeNull();

    const requests = guardRequests(fetchMock);
    expect(requests.length).toBeGreaterThan(0);
    expect(requests[0]?.searchParams.get('conversation_id')).toBe('c1');
    expect(requests[0]?.searchParams.get('since')).toBe('2026-12-08T00:00:00Z');
  });

  it('lists a preflight event in the Guards panel', async () => {
    installFetch(() =>
      response(eventsPage([guardEvent({ phase: 'preflight', tool_calls: [], decided_by: 'cloud', latency_ms: 0 })])),
    );
    window.history.replaceState({}, '', '/conversations/c1');
    render(<App />);

    expect(await screen.findByText('Prompt not recorded')).toBeTruthy();
    expect(screen.getByText('GUARDS')).toBeTruthy();
    expect(screen.getByText(/Cloud guard · <1 ms/)).toBeTruthy();
    expect(within(header()).getByText('1 blocked')).toBeTruthy();
    expect(screen.queryByText('Local guard · 3 ms')).toBeNull();
  });

  it('shows a redaction count on the tool call', async () => {
    installFetch(() =>
      response(
        eventsPage([
          guardEvent({
            outcome: 'redact',
            rule_id: 'pack.secrets',
            rule_title: 'Secret redaction',
            redactions: [{ rule_id: 'pack.secrets', pattern_id: 'github-pat', count: 2 }],
            latency_ms: 1,
          }),
        ]),
      ),
    );
    window.history.replaceState({}, '', '/conversations/c1');
    render(<App />);

    expect(await screen.findByText('Redacted · Secret redaction')).toBeTruthy();
    expect(screen.getByText('2 values replaced before the call ran.')).toBeTruthy();
    expect(within(header()).getByText('1 redacted')).toBeTruthy();
  });

  it('says Cloud gave no verdict on a fail-open call that local rules redacted', async () => {
    installFetch(() =>
      response(
        eventsPage([
          guardEvent({
            outcome: 'fail_open',
            decided_by: 'none',
            rule_id: 'pack.secrets',
            rule_title: 'Secret redaction',
            redactions: [{ rule_id: 'pack.secrets', pattern_id: 'github-pat', count: 1 }],
          }),
        ]),
      ),
    );
    window.history.replaceState({}, '', '/conversations/c1');
    render(<App />);

    expect(await screen.findByText('Unchecked · Secret redaction')).toBeTruthy();
    expect(screen.getByText('No Cloud verdict')).toBeTruthy();
    expect(screen.queryByText('No guard answered')).toBeNull();
    expect(
      screen.getByText(
        'The Cloud guard gave no verdict and guards are set to fail open, so the call ran. 1 value replaced before the call ran.',
      ),
    ).toBeTruthy();
  });

  it('keeps every verdict for a tool call that was checked twice', async () => {
    installFetch(() =>
      response(
        eventsPage([
          guardEvent({
            ts: '2026-12-09T11:31:02Z',
            outcome: 'redact',
            rule_id: 'pack.secrets',
            rule_title: 'Secret redaction',
            redactions: [{ rule_id: 'pack.secrets', pattern_id: 'github-pat', count: 1 }],
            latency_ms: 1,
          }),
          guardEvent({ decided_by: 'cloud', rule_id: 'prod-deploy-approval', rule_title: '' }),
        ]),
      ),
    );
    window.history.replaceState({}, '', '/conversations/c1');
    render(<App />);

    expect(await screen.findByText('Redacted · Secret redaction')).toBeTruthy();
    expect(screen.getAllByText('Blocked · prod-deploy-approval').length).toBeGreaterThan(0);
    expect(screen.getByText('Local guard · 1 ms')).toBeTruthy();
    expect(screen.getByText('Cloud guard · 3 ms')).toBeTruthy();
    expect(screen.getByText('1 value replaced before the call ran.')).toBeTruthy();
    expect(within(header()).getByText('1 blocked')).toBeTruthy();
    expect(within(header()).getByText('1 redacted')).toBeTruthy();
    expect(screen.queryByText('GUARDS')).toBeNull();
  });

  it('shows no verdicts when the events fetch fails', async () => {
    const fetchMock = installFetch(() => response('guard events: boom', 500));
    window.history.replaceState({}, '', '/conversations/c1');
    render(<App />);

    await screen.findByText('rm -rf /tmp/x');
    await waitFor(() => expect(guardRequests(fetchMock).length).toBeGreaterThan(0));
    await act(() => new Promise((resolve) => setTimeout(resolve, 0)));
    expect(screen.queryByText(/Blocked ·/)).toBeNull();
    expect(screen.queryByText(/blocked$/)).toBeNull();
    expect(screen.queryByText('GUARDS')).toBeNull();
  });
});

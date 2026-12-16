import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { App } from '../internal/local/web/src/app';
import type { Generation, ToolCall, ToolResult } from '../internal/local/web/src/types';
import { EMPTY_BUCKETS, guardEventsResponse, memoryReceiver } from './fixtures';

const API = '/api/v1/memories';
const FIND = 'mcp__agento11y__memory_find';
const BILLING = '/home/dev/projects/billing';
const CHILD = `${BILLING}/api`;
const DIAGNOSTIC = 'error[E217]: seal mismatch';
const COMMAND = 'ACME_RESEAL=1 tools/acme-check';
const SESSION = 'conv_billing_vat';
const GENERATION = `gen_${SESSION}`;
const LOOKUP = { id: 'call_find_01', name: FIND, input_json: { error: DIAGNOSTIC } };

function bash(id: string, command: string): ToolCall {
  return { id, name: 'Bash', input_json: { command } };
}

function result(call: ToolCall, content: string, failed = false): ToolResult {
  return { tool_call_id: call.id, name: call.name, content, is_error: failed };
}

function step(
  index: number,
  calls: ToolCall[],
  results: ToolResult[],
  overrides: Partial<Generation> = {},
): Generation {
  return {
    generation_id: `g${index}`,
    agent_name: 'claude-code',
    cwd: BILLING,
    started_at: new Date(Date.UTC(2026, 11, 9, 12, 0, index)).toISOString(),
    completed_at: new Date(Date.UTC(2026, 11, 9, 12, 0, index + 1)).toISOString(),
    duration_seconds: 1,
    input_tokens: 1,
    output_tokens: 1,
    total_tokens: 2,
    token_buckets: EMPTY_BUCKETS,
    input: [{ role: 'tool', parts: results.map((tool_result) => ({ kind: 'tool_result', tool_result })) }],
    output: [{ role: 'assistant', parts: calls.map((tool_call) => ({ kind: 'tool_call', tool_call })) }],
    ...overrides,
  };
}

function lookupStep(calls: ToolCall[], results: ToolResult[]) {
  return step(1, calls, results, { agent_name: 'codex', generation_id: GENERATION, cwd: CHILD });
}

function sealNote(receiver: ReturnType<typeof memoryReceiver>) {
  const note = receiver.notes.find(({ id }) => id === 'mem_03');
  if (!note) throw new Error('Missing E217 fixture');
  return note;
}

async function openSession(generations: Generation[], receiver = memoryReceiver(), id = 'repair') {
  const handle = receiver.handle;
  receiver.handle = (path, init) => {
    if (path === `/api/v1/conversations/${id}`) return Response.json({ id, title: 'Fix CI', generations });
    const response = handle?.(path, init);
    if (response || path !== `${API}:scope`) return response;
    const source = JSON.parse(String(init.body));
    const directory = generations.find((gen) => gen.generation_id === source.generation_id)?.cwd;
    return Response.json({ directory });
  };
  const fetchMock = vi.fn(receiver.fetch);
  vi.stubGlobal('fetch', fetchMock);
  vi.stubGlobal('EventSource', undefined);
  window.history.replaceState({}, '', `/conversations/${id}`);
  await act(async () => {
    render(<App />);
  });
  return () =>
    fetchMock.mock.calls.flatMap(([input, init]) =>
      String(input).startsWith(API) && init?.method === 'POST' ? [[input, JSON.parse(String(init.body))]] : [],
    );
}

async function click(element: HTMLElement) {
  await act(async () => {
    fireEvent.click(element);
  });
}

function button(name: string | RegExp) {
  return screen.getByRole('button', { name });
}

function noRetrieval() {
  expect(screen.queryByText('Fix from memory')).toBeNull();
  expect(screen.queryByRole('button', { name: /\d+ fix(?:es)? from memory/i })).toBeNull();
  const panel = within(screen.getByRole('complementary'));
  expect(panel.queryByText(/\d+ retrieved/)).toBeNull();
  expect(panel.queryByText(/E217 seal mismatch/)).toBeNull();
}

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  window.history.replaceState({}, '', '/');
});

describe('Save a fix from a session', () => {
  it('uses the nearest earlier failure in the same run and saves edits against the call, not the result generation', async () => {
    const old = bash('old', 'make lint');
    const failed = bash('failed', 'make ci');
    const other = bash('other', 'make integration');
    const selected = bash('reseal', COMMAND);
    const later = bash('later', 'make test');
    const receiver = memoryReceiver();
    const problem = 'E217 after updating invoice fixtures';
    const fix = 'Reseal the fixtures, then run make ci.';
    let reject = true;
    receiver.handle = (path, init) => {
      if (path !== API || init.method !== 'POST') return;
      if (reject) return new Response('remove secrets and email addresses', { status: 400 });
      const note = sealNote(receiver);
      const saved = {
        ...note,
        id: 'new',
        problem,
        fix,
        directory: CHILD,
        source: { ...note.source, conversation_id: 'repair', generation_id: 'g4', tool_call_id: 'reseal' },
        retrievals: [],
      };
      receiver.notes.push(saved);
      return Response.json(saved);
    };
    const posts = await openSession(
      [
        step(1, [old], [result(old, 'error[E101]: invalid schema', true)], { cwd: CHILD }),
        step(2, [failed], [], { cwd: CHILD, parent_generation_ids: ['g1'] }),
        step(3, [other], [result(other, 'error[E303]: missing database', true)], {
          cwd: CHILD,
          agent_name: 'claude-code/explorer',
          parent_generation_ids: ['g2'],
        }),
        step(4, [selected], [result(failed, `checking fixtures\n  ${DIAGNOSTIC}\nexit status 2`, true)], {
          cwd: CHILD,
          parent_generation_ids: ['g2'],
        }),
        step(5, [later], [result(selected, 'sealed 214 fixtures'), result(later, 'error[E404]: missing test', true)], {
          parent_generation_ids: ['g4'],
        }),
      ],
      receiver,
    );
    for (const row of screen.getAllByRole('button', { name: /Bash .*error ·/, expanded: true })) await click(row);
    await click(button(/Bash .*ACME_RESEAL/));
    expect(screen.getByText('sealed 214 fixtures')).toBeTruthy();
    await click(button('Save fix'));
    const form = screen.getByRole('form', { name: 'Save fix to memory' });
    const editor = within(form);
    expect(editor.getByDisplayValue(DIAGNOSTIC)).toBe(editor.getByLabelText('Problem'));
    expect(editor.getByDisplayValue(COMMAND)).toBe(editor.getByLabelText('Fix'));
    expect(form.textContent).toContain(CHILD);
    expect(form.textContent).toContain('Expires in 90 days');
    expect(form.textContent).not.toMatch(/check for secrets/i);
    const scope = [`${API}:scope`, { conversation_id: 'repair', generation_id: 'g4', tool_call_id: 'reseal' }];
    expect(posts()).toEqual([scope]);
    fireEvent.change(editor.getByLabelText('Problem'), { target: { value: problem } });
    fireEvent.change(editor.getByLabelText('Fix'), { target: { value: fix } });
    const submit = editor.getByRole('button', { name: 'Save fix' });
    await click(submit);
    expect(editor.getByRole('alert').textContent).toMatch(/remove secrets/i);
    expect(editor.getByDisplayValue(problem)).toBeTruthy();
    expect(editor.getByDisplayValue(fix)).toBeTruthy();
    reject = false;
    await click(submit);
    const save = [
      API,
      { conversation_id: 'repair', generation_id: 'g4', tool_call_id: 'reseal', directory: CHILD, problem, fix },
    ];
    expect(posts()).toEqual([scope, save, save]);
    expect(screen.queryByRole('form', { name: 'Save fix to memory' })).toBeNull();
    expect(within(screen.getByRole('complementary')).getByText(problem)).toBeTruthy();
  });

  it('shows the resolved scope and keeps the edit if the directory changes before saving', async () => {
    const receiver = memoryReceiver((path, init) => {
      if (path === `${API}:scope`) return Response.json({ directory: CHILD });
      if (path === API && init.method === 'POST') return new Response('', { status: 409 });
    });
    const selected = bash('reseal', COMMAND);
    const posts = await openSession([step(1, [selected], [result(selected, 'done')])], receiver);
    await click(button(/Bash .*ACME_RESEAL/));
    await click(button('Save fix'));
    const form = within(screen.getByRole('form'));
    expect(form.getByText(CHILD)).toBeTruthy();
    fireEvent.change(form.getByLabelText('Problem'), { target: { value: DIAGNOSTIC } });
    await click(form.getByRole('button', { name: 'Save fix' }));
    expect(posts()[1]?.[1]).toMatchObject({ directory: CHILD });
    expect(form.getByRole('alert').textContent).toMatch(/directory changed/i);
    expect(form.getByDisplayValue(DIAGNOSTIC)).toBeTruthy();
  });

  it('does not prefill a failure from a different run of the same agent', async () => {
    const failed = bash('failed', 'make ci');
    const selected = bash('reseal', COMMAND);
    await openSession([
      step(1, [failed], [result(failed, DIAGNOSTIC, true)]),
      step(2, [], [], { parent_generation_ids: ['g1'] }),
      step(3, [], []),
      step(4, [selected], [result(selected, 'done')], { parent_generation_ids: ['g3'] }),
    ]);
    await click(button(/Bash make ci.*error/));
    await click(button(/Bash .*ACME_RESEAL/));
    await click(button('Save fix'));
    expect(screen.getByLabelText<HTMLTextAreaElement>('Problem').value).toBe('');
    expect(screen.getByLabelText<HTMLTextAreaElement>('Fix').value).toBe(COMMAND);
  });

  it('leaves both fields blank without an earlier failure or a command and returns focus on Escape', async () => {
    const read = { id: 'read', name: 'Read', input_json: { file_path: 'invoice.json' } };
    const posts = await openSession([step(1, [read], [result(read, 'raw invoice contents')])]);
    await click(button(/Read invoice.json/));
    const save = button('Save fix');
    await click(save);
    const problem = screen.getByLabelText<HTMLTextAreaElement>('Problem');
    expect(problem.value).toBe('');
    expect(screen.getByLabelText<HTMLTextAreaElement>('Fix').value).toBe('');
    fireEvent.keyDown(problem, { key: 'Escape' });
    expect(document.activeElement).toBe(save);
    expect(posts().map(([path]) => path)).toEqual([`${API}:scope`]);
  });

  it('does not offer actions when a result belongs to a different call of the same tool', async () => {
    const unresolved = bash('missing', 'make missing');
    const resolved = bash('present', 'make present');
    await openSession([step(1, [unresolved, resolved], [result(resolved, 'done')])]);
    await click(button(/Bash make missing/));
    expect(screen.queryByRole('button', { name: 'Find fix' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Save fix' })).toBeNull();
    await click(button(/Bash make present/));
    expect(button('Find fix')).toBeTruthy();
    expect(button('Save fix')).toBeTruthy();
  });
});

describe('Find a fix from a session', () => {
  const test = bash('test', 'make ci');

  it('shows the scoped miss and takes only the returned terms to the all-directories search', async () => {
    const directory = '/home/dev/projects/storefront';
    const receiver = memoryReceiver((path) => {
      if (path === `${API}:find`) return Response.json({ matches: [], searched: 3, terms: ['E217'], directory });
    });
    const posts = await openSession(
      [
        step(1, [], []),
        step(2, [test], [result(test, DIAGNOSTIC, true)], { cwd: directory, parent_generation_ids: ['g1'] }),
      ],
      receiver,
    );
    expect(posts()).toEqual([]);
    await click(button('Find fix'));
    const scoped = [[`${API}:find`, { directory, error: DIAGNOSTIC }]];
    expect(posts()).toEqual(scoped);
    expect(screen.getByText(/No saved fix matches/i)).toBeTruthy();
    const summary = screen.getByText(/^Searched 3 fixes/);
    expect(summary.textContent).toContain(directory);
    expect(summary.textContent).toContain('E217');
    noRetrieval();
    await click(screen.getByRole('link', { name: 'Search all directories' }));
    expect(window.location.pathname).toBe('/memory');
    expect(screen.getByRole<HTMLInputElement>('searchbox').value).toBe('E217');
    expect(button('All directories')).toBeTruthy();
    expect(screen.getByRole('article', { name: sealNote(receiver).problem })).toBeTruthy();
    expect(posts()).toEqual(scoped);
  });

  it('shows a manual match without counting it as an agent retrieval and focuses the note in Memory', async () => {
    const receiver = memoryReceiver();
    const note = sealNote(receiver);
    receiver.handle = (path) => {
      if (path === `${API}:find`)
        return Response.json({ matches: [note], searched: 4, terms: ['E217'], directory: CHILD });
    };
    await openSession([step(1, [test], [result(test, DIAGNOSTIC, true)], { cwd: CHILD })], receiver);
    await click(button('Find fix'));
    expect(screen.getByText(note.problem)).toBeTruthy();
    noRetrieval();
    await click(screen.getByRole('link', { name: 'View in Memory' }));
    expect(window.location.pathname).toBe('/memory');
    expect(document.activeElement).toBe(screen.getByRole('article', { name: note.problem }));
  });

  it('does not use a previous directory when the selected generation has no working directory', async () => {
    const posts = await openSession([
      step(1, [], []),
      step(2, [test], [result(test, DIAGNOSTIC, true)], { cwd: undefined, parent_generation_ids: ['g1'] }),
    ]);
    await click(button('Find fix'));
    expect(screen.getByRole('alert').textContent).toMatch(/working directory/i);
    expect(posts()).toEqual([]);
  });

  it('ignores a late match when the config poll turns Memory off', async () => {
    vi.useFakeTimers();
    let deliver!: (response: Response) => void;
    const pending = new Promise<Response>((resolve) => {
      deliver = resolve;
    });
    const receiver = memoryReceiver((path) => (path === `${API}:find` ? pending : undefined));
    const posts = await openSession([step(1, [test], [result(test, DIAGNOSTIC, true)])], receiver);
    await click(button('Find fix'));
    expect(posts()).toHaveLength(1);
    receiver.enabled = false;
    await act(async () => vi.advanceTimersByTimeAsync(30_000));
    const note = sealNote(receiver);
    await act(async () =>
      deliver(Response.json({ matches: [note], searched: 4, terms: ['E217'], directory: BILLING })),
    );
    expect(button(/Bash make ci.*error/)).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Find fix' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Save fix' })).toBeNull();
    expect(screen.queryByText(note.problem)).toBeNull();
  });
});

describe('Agent retrieval evidence', () => {
  it('counts duplicate deliveries once and links the Codex retrieval to the original Claude Code generation', async () => {
    const receiver = memoryReceiver();
    const note = sealNote(receiver);
    note.retrievals = note.retrievals?.flatMap((ref) => [ref, ref]);
    const original = bash('call_reseal_01', COMMAND);
    receiver.handle = (path) => {
      if (path !== '/api/v1/conversations/conv_billing_seal') return;
      return Response.json({
        id: 'conv_billing_seal',
        title: 'Repair the seal',
        generations: [
          step(1, [], []),
          step(2, [original], [result(original, 'sealed')], { generation_id: 'gen_conv_billing_seal' }),
        ],
      });
    };
    const delivered = result(LOOKUP, note.fix);
    await openSession([lookupStep([LOOKUP], [delivered, delivered])], receiver, SESSION);
    expect(button(/1 tool.*1 fix from memory/i)).toBeTruthy();
    const panel = within(screen.getByRole('complementary'));
    expect(panel.getByText('1 retrieved')).toBeTruthy();
    expect(panel.getByRole('link', { name: note.problem })).toBeTruthy();
    const row = button(/memory_find/);
    expect(within(row).getByText('Fix from memory')).toBeTruthy();
    await click(row);
    expect(screen.getByText('View in Memory')).toBeTruthy();
    const source = screen.getByRole('link', { name: 'View original session' });
    expect(source.getAttribute('href')).toBe('/conversations/conv_billing_seal#gen_conv_billing_seal');
    await click(source);
    expect(window.location.hash).toBe('#gen_conv_billing_seal');
    expect(button(/Bash .*ACME_RESEAL/)).toBeTruthy();
    await click(screen.getByRole('link', { name: /Back to session$/i }));
    expect(await screen.findByText('Fix from memory')).toBeTruthy();
    expect(window.location.pathname).toBe(`/conversations/${SESSION}`);
    expect(button(/memory_find/).getAttribute('aria-expanded')).toBe('true');
  });

  const fix = sealNote(memoryReceiver()).fix;
  const delivered = result(LOOKUP, fix);
  const confirmed = lookupStep([LOOKUP], [delivered]);
  const other = { ...LOOKUP, id: 'different' };

  it.each([
    { reason: 'missing result', generation: lookupStep([LOOKUP], []) },
    { reason: 'failed result', generation: lookupStep([LOOKUP], [result(LOOKUP, fix, true)]) },
    { reason: 'different tool', generation: lookupStep([{ ...LOOKUP, name: 'other_memory_find' }], [delivered]) },
    { reason: 'empty result', generation: lookupStep([LOOKUP], [result(LOOKUP, '')]) },
    { reason: 'other agent', generation: { ...confirmed, agent_name: 'claude-code' } },
    { reason: 'other generation', generation: { ...confirmed, generation_id: 'different' } },
    { reason: 'other session', generation: confirmed, id: 'different' },
    { reason: 'other call', generation: lookupStep([other], [result(other, fix)]) },
  ])('does not count a retrieval: $reason', async ({ generation, id = SESSION }) => {
    await openSession([generation], memoryReceiver(), id);
    const row = button(/memory_find/);
    if (row.getAttribute('aria-expanded') === 'false') await click(row);
    noRetrieval();
    expect(screen.queryByText('View original session')).toBeNull();
  });

  it('says when the fix changed after the agent retrieved it', async () => {
    const receiver = memoryReceiver();
    const note = sealNote(receiver);
    note.retrievals = note.retrievals?.map((ref) => ({ ...ref, earlier_version: true }));
    await openSession([confirmed], receiver, SESSION);
    expect(within(screen.getByRole('complementary')).getByText('1 retrieved')).toBeTruthy();
    await click(button(/memory_find/));
    expect(screen.getByText('This fix changed after the agent retrieved it.')).toBeTruthy();
  });

  it('distinguishes a repeated result from two different calls with the same ID', async () => {
    const collision = { ...LOOKUP, input_json: { error: 'E101' } };
    await openSession(
      [lookupStep([LOOKUP, collision], [delivered, result(collision, 'No matching fix.')])],
      memoryReceiver(),
      SESSION,
    );
    const rows = screen.getAllByRole('button', { name: /memory_find/ });
    expect(rows).toHaveLength(2);
    for (const row of rows) await click(row);
    expect(screen.queryByRole('button', { name: 'Save fix' })).toBeNull();
    noRetrieval();
  });

  it('keeps the live badge when imported calls and results interleave with live generations', async () => {
    const receiver = memoryReceiver();
    const note = sealNote(receiver);
    const agent = 'team/worker';
    note.retrievals = note.retrievals?.map((ref) => ({ ...ref, agent }));
    await openSession(
      [
        step(1, [LOOKUP], [], { generation_id: GENERATION, agent_name: agent }),
        step(2, [LOOKUP], [], { imported: true, agent_name: agent }),
        step(3, [], [delivered], { agent_name: agent }),
        step(4, [], [delivered], { imported: true, agent_name: agent }),
      ],
      receiver,
      SESSION,
    );
    expect(screen.getAllByText('Fix from memory')).toHaveLength(1);
    expect(within(screen.getByRole('complementary')).getByText('1 retrieved')).toBeTruthy();
  });

  it('displays a name-only result without treating it as a source or a retrieval', async () => {
    const withoutID = { name: FIND, input_json: LOOKUP.input_json };
    await openSession([lookupStep([withoutID], [delivered])], memoryReceiver(), SESSION);
    await click(button(/memory_find/));
    expect(screen.getByText(fix)).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Save fix' })).toBeNull();
    noRetrieval();
  });

  it('keeps failure and guard indicators without crediting denied or empty lookups', async () => {
    const failed = bash('failed', 'make ci');
    const empty = { ...LOOKUP, id: 'empty', input_json: { error: 'E101' } };
    const receiver = memoryReceiver((path) => {
      if (path !== '/api/v1/guards/events') return;
      return Response.json(
        guardEventsResponse(path, [
          {
            ts: '2026-12-09T12:00:01Z',
            conversation_id: SESSION,
            agent: 'codex',
            phase: 'postflight',
            tool_calls: [{ id: LOOKUP.id, name: FIND }],
            outcome: 'deny',
            decided_by: 'local',
            rule_title: 'Block lookup',
            redactions: [],
            latency_ms: 3,
          },
        ]),
      );
    });
    // A guard denial takes precedence even if the host omitted the error flag.
    const results = [result(failed, DIAGNOSTIC, true), result(LOOKUP, 'Denied'), result(empty, 'No matching fix.')];
    await openSession([lookupStep([failed, LOOKUP, empty], results)], receiver, SESSION);
    expect(button(/3 tools.*1 failed/)).toBeTruthy();
    expect(button(/Bash make ci.*error · 1 line/)).toBeTruthy();
    expect(button(/memory_find.*Blocked · Block lookup/)).toBeTruthy();
    expect(screen.getByText('Local guard · 3 ms')).toBeTruthy();
    noRetrieval();
  });
});

describe('Memory diagnostics', () => {
  const failed = bash('failed', 'make ci');
  const fixed = bash('fixed', COMMAND);

  function noMatches(directory: string) {
    return memoryReceiver((path) => {
      if (path === `${API}:find`) return Response.json({ matches: [], searched: 0, terms: null, directory });
    });
  }

  async function openSave() {
    await click(button(/Bash make ci.*error/));
    await click(button(/Bash .*ACME_RESEAL/));
    await click(button('Save fix'));
    return screen.getByLabelText<HTMLTextAreaElement>('Problem').value;
  }

  it('searches the original Codex output and prefills only the diagnostic line', async () => {
    const output = 'checking fixtures\nE217 seal mismatch\n';
    const content_json = { output, metadata: { exit_code: 1 } };
    const error = { ...result(failed, '', true), content_json };
    const posts = await openSession([lookupStep([failed, fixed], [error, result(fixed, 'done')])], noMatches(CHILD));
    expect(screen.getByText(/"exit_code": 1/)).toBeTruthy();
    await click(button('Find fix'));
    expect(posts()).toEqual([[`${API}:find`, { directory: CHILD, error: output.trim() }]]);
    expect(await openSave()).toBe('E217 seal mismatch');
  });

  it('searches only the failure when the text parts exceed the lookup limit', async () => {
    const content_json = [
      { type: 'text', text: `=== RUN TestPassing\n${'checking fixtures\n'.repeat(500)}` },
      { type: 'text', text: '--- FAIL: TestBroken' },
    ];
    const error = { ...result(failed, '', true), content_json };
    const posts = await openSession([step(1, [failed], [error])], noMatches(BILLING));
    await click(button('Find fix'));
    expect(posts()).toEqual([[`${API}:find`, { directory: BILLING, error: '--- FAIL: TestBroken' }]]);
  });

  it.each([
    [
      'a failure after a passing test',
      '=== RUN TestPassing\n--- PASS: TestPassing\n=== RUN TestBroken\n--- FAIL: TestBroken\nFAIL',
      '--- FAIL: TestBroken',
    ],
    ['a colored error', 'checking TestFixtures\nerror[\x1b[31mE217\x1b[0m]: seal mismatch', DIAGNOSTIC],
    ['only progress lines', '=== RUN TestPassing\n--- PASS: TestPassing', ''],
    ['two failed tests', '--- FAIL: TestBroken\n--- FAIL: TestOther', ''],
    ['two errors', 'error[E101]: invalid schema\nerror[E217]: seal mismatch', ''],
  ])('prefills the problem only for a clear failure: %s', async (_, output, expected) => {
    await openSession([step(1, [failed, fixed], [result(failed, output, true), result(fixed, 'done')])]);
    expect(await openSave()).toBe(expected);
  });
});

it('keeps the lookup in view on Back even if the session URL points to an earlier turn', async () => {
  const scrollTo = vi.fn();
  vi.stubGlobal('scrollTo', scrollTo);
  const receiver = memoryReceiver();
  const note = sealNote(receiver);
  const original = bash(note.source.tool_call_id, COMMAND);
  receiver.handle = (path) => {
    if (path !== `/api/v1/conversations/${note.source.conversation_id}`) return;
    return Response.json({
      id: note.source.conversation_id,
      generations: [step(1, [original], [result(original, 'done')], { generation_id: note.source.generation_id })],
    });
  };
  const lookup = lookupStep([LOOKUP], [result(LOOKUP, note.fix)]);
  lookup.input?.unshift({ role: 'user', parts: [{ kind: 'text', text: 'Fix CI' }] });
  await openSession([step(0, [], []), lookup], receiver, SESSION);
  window.history.replaceState({}, '', '#g0');
  await click(button(/memory_find/));
  await click(screen.getByRole('link', { name: 'View original session' }));
  await click(screen.getByRole('link', { name: /Back to session$/i }));
  await screen.findByText('Fix from memory');
  await act(async () => {
    await new Promise((done) => setTimeout(done, 50));
  });
  expect(document.activeElement).toBe(button(/memory_find/));
  expect(scrollTo).not.toHaveBeenCalled();
});

it('refreshes an open lookup when a poll reports an edited, deleted or newly saved match', async () => {
  vi.useFakeTimers();
  const receiver = memoryReceiver();
  const note = sealNote(receiver);
  const failed = bash('failed', 'make ci');
  receiver.handle = (path) => {
    if (path !== `${API}:find`) return;
    const matches = receiver.notes.filter(({ id }) => id === note.id || id === 'mem_new');
    return Response.json({ matches, searched: 4, terms: ['E217'], directory: BILLING });
  };
  const posts = await openSession([step(1, [failed], [result(failed, DIAGNOSTIC, true)])], receiver);
  await click(button('Find fix'));
  const old = note.fix;
  expect(screen.getByText(old)).toBeTruthy();
  await act(async () => vi.advanceTimersByTimeAsync(30_000));
  expect(posts()).toHaveLength(1);
  note.revision++;
  note.fix = 'Run make reseal.';
  await act(async () => vi.advanceTimersByTimeAsync(30_000));
  expect(screen.queryByText(old)).toBeNull();
  expect(screen.getByText(note.fix)).toBeTruthy();
  receiver.notes = receiver.notes.filter(({ id }) => id !== note.id);
  await act(async () => vi.advanceTimersByTimeAsync(30_000));
  expect(screen.queryByText(note.fix)).toBeNull();
  expect(screen.getByText(/No saved fix matches/i)).toBeTruthy();
  receiver.notes.push({ ...note, id: 'mem_new', revision: 1, fix: 'Reseal from the new note.' });
  await act(async () => vi.advanceTimersByTimeAsync(30_000));
  expect(screen.getByText('Reseal from the new note.')).toBeTruthy();
  expect(posts()).toHaveLength(4);
});

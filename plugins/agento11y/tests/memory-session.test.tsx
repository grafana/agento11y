import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { App } from '../internal/local/web/src/app';
import type { Generation, ToolCall, ToolResult } from '../internal/local/web/src/types';
import { EMPTY_BUCKETS, guardEventsResponse, memoryReceiver } from './fixtures';

const API = '/api/v1/memories';
const SEARCH = 'mcp__agento11y__memory_search';
const SEAL = 'Build fails with E217 seal mismatch';
const BILLING = '/home/dev/projects/billing';
const CHILD = `${BILLING}/api`;
const DIAGNOSTIC = 'error[E217]: seal mismatch';
const COMMAND = 'ACME_RESEAL=1 tools/acme-check';
const SESSION = 'conv_billing_vat';
const GENERATION = `gen_${SESSION}`;
const LOOKUP = { id: 'call_find_01', name: SEARCH, input_json: { query: DIAGNOSTIC } };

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

function piStep(call: ToolCall, tool_result: ToolResult) {
  return step(1, [], [], {
    agent_name: 'pi',
    generation_id: GENERATION,
    cwd: CHILD,
    input: [],
    output: [
      { role: 'assistant', parts: [{ kind: 'tool_call', tool_call: call }] },
      { role: 'tool', parts: [{ kind: 'tool_result', tool_result }] },
    ],
  });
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
    return Response.json({ directory, worktrees: false });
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
  expect(screen.queryByText('Retrieved from memory')).toBeNull();
  expect(screen.queryByRole('button', { name: /\d+ memor(?:y|ies) retrieved/i })).toBeNull();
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

describe('Save a note from a session', () => {
  it('uses the nearest earlier failure in the same run and saves edits against the call, not the result generation', async () => {
    const old = bash('old', 'make lint');
    const failed = bash('failed', 'make ci');
    const other = bash('other', 'make integration');
    const selected = bash('reseal', COMMAND);
    const later = bash('later', 'make test');
    const receiver = memoryReceiver();
    const content = 'The billing service owns the invoice fixtures.';
    let reject = true;
    receiver.handle = (path, init) => {
      if (path !== API || init.method !== 'POST') return;
      if (reject) return new Response('remove secrets and email addresses', { status: 400 });
      const note = sealNote(receiver);
      const saved = {
        ...note,
        id: 'new',
        content,
        directory: CHILD,
        worktrees: false,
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
    await click(button('Save memory'));
    const form = screen.getByRole('form', { name: 'Save memory' });
    const editor = within(form);
    expect(editor.getAllByRole('textbox')).toHaveLength(1);
    const input = editor.getByLabelText<HTMLTextAreaElement>('Note');
    expect(input.value).toBe(`${DIAGNOSTIC}\n\n${COMMAND}`);
    expect(form.textContent).toContain('model providers');
    expect(form.textContent).not.toContain('worktrees');
    expect(form.textContent).toContain(CHILD);
    expect(form.textContent).toContain('Expires in 90 days');
    expect(form.textContent).not.toMatch(/check for secrets/i);
    const scope = [`${API}:scope`, { conversation_id: 'repair', generation_id: 'g4', tool_call_id: 'reseal' }];
    expect(posts()).toEqual([scope]);
    fireEvent.change(input, { target: { value: content } });
    const submit = editor.getByRole('button', { name: 'Save memory' });
    await click(submit);
    expect(editor.getByRole('alert').textContent).toMatch(/remove secrets/i);
    expect(editor.getByDisplayValue(content)).toBeTruthy();
    reject = false;
    await click(submit);
    const save = [
      API,
      { conversation_id: 'repair', generation_id: 'g4', tool_call_id: 'reseal', directory: CHILD, content },
    ];
    expect(posts()).toEqual([scope, save, save]);
    expect(screen.queryByRole('form', { name: 'Save memory' })).toBeNull();
    expect(within(screen.getByRole('complementary')).getByText(content)).toBeTruthy();
  });

  it('saves a note from a successful Pi tool result in the output of the calling generation', async () => {
    const call = { ...bash('reseal', COMMAND), name: 'bash' };
    const receiver = memoryReceiver((path, init) => {
      if (path === API && init.method === 'POST') return Response.json(sealNote(receiver));
    });
    const posts = await openSession([piStep(call, result(call, 'sealed'))], receiver, SESSION);
    await click(button(/bash .*ACME_RESEAL/));
    await click(button('Save memory'));
    const editor = within(screen.getByRole('form', { name: 'Save memory' }));
    expect(editor.getByLabelText<HTMLTextAreaElement>('Note').value).toBe(COMMAND);
    await click(editor.getByRole('button', { name: 'Save memory' }));
    const source = { conversation_id: SESSION, generation_id: GENERATION, tool_call_id: call.id };
    expect(posts()).toEqual([
      [`${API}:scope`, source],
      [API, { ...source, directory: CHILD, content: COMMAND }],
    ]);
    expect(screen.getByText('Memory saved.')).toBeTruthy();
  });

  it('waits for the receiver to confirm worktree scope before allowing a save', async () => {
    const receiver = memoryReceiver((path) => {
      if (path === `${API}:scope`) return Response.json({ directory: BILLING });
    });
    const selected = bash('reseal', COMMAND);
    const posts = await openSession([step(1, [selected], [result(selected, 'done')])], receiver);
    await click(button(/Bash .*ACME_RESEAL/));
    await click(button('Save memory'));
    expect(screen.getByRole('alert').textContent).toContain('Could not confirm where this note applies');
    expect(screen.queryByRole('form', { name: 'Save memory' })).toBeNull();
    expect(posts().map(([path]) => path)).toEqual([`${API}:scope`]);
  });

  it('shows the resolved scope and keeps the edit if the directory changes before saving', async () => {
    const receiver = memoryReceiver((path, init) => {
      if (path === `${API}:scope`) return Response.json({ directory: CHILD, worktrees: true, scope_key: 'project' });
      if (path === API && init.method === 'POST') return new Response('', { status: 409 });
    });
    const selected = bash('reseal', COMMAND);
    const posts = await openSession([step(1, [selected], [result(selected, 'done')])], receiver);
    await click(button(/Bash .*ACME_RESEAL/));
    await click(button('Save memory'));
    const form = within(screen.getByRole('form'));
    expect(form.getByText(CHILD)).toBeTruthy();
    expect(
      form.getByText(/corresponding directory and its subdirectories in verified linked Git worktrees/),
    ).toBeTruthy();
    fireEvent.change(form.getByLabelText('Note'), { target: { value: DIAGNOSTIC } });
    await click(form.getByRole('button', { name: 'Save memory' }));
    expect(posts()[1]?.[1]).toEqual({
      directory: CHILD,
      scope_key: 'project',
      content: DIAGNOSTIC,
      conversation_id: 'repair',
      generation_id: 'g1',
      tool_call_id: selected.id,
    });
    expect(form.getByRole('alert').textContent).toMatch(/directory changed/i);
    expect(form.getByDisplayValue(DIAGNOSTIC)).toBeTruthy();
  });

  it.each([true, false])('prefills a parentless subagent failure (linked: %s)', async (linked) => {
    const agent = { agent_name: 'claude-code/worker' };
    const failed = bash('failed', 'make ci');
    const selected = bash('reseal', COMMAND);
    const error = result(failed, DIAGNOSTIC, true);
    await openSession([
      step(1, [failed], linked ? [] : [error], agent),
      step(2, [selected], linked ? [error] : [], agent),
      step(3, [], [result(selected, 'done')], agent),
    ]);
    await click(button(/Bash make ci.*error/));
    await click(button(/Bash .*ACME_RESEAL/));
    await click(button('Save memory'));
    expect(screen.getByLabelText<HTMLTextAreaElement>('Note').value).toBe(
      linked ? `${DIAGNOSTIC}\n\n${COMMAND}` : COMMAND,
    );
  });

  it.each([true, false])('prefills a failure with a pending call only in the same run (same: %s)', async (same) => {
    const agent = { agent_name: 'claude-code/worker' };
    const failed = bash('failed', 'make ci');
    const other = bash('other', 'make lint');
    const selected = bash('reseal', COMMAND);
    await openSession([
      step(1, same ? [failed, other] : [failed], [], agent),
      ...(same ? [] : [step(2, [other], [], agent)]),
      step(3, [selected], [result(failed, DIAGNOSTIC, true)], agent),
      step(4, [], [result(selected, 'done'), result(other, 'done')], agent),
    ]);
    await click(button(/Bash make ci.*error/));
    await click(button(/Bash .*ACME_RESEAL/));
    await click(button('Save memory'));
    expect(screen.getByLabelText<HTMLTextAreaElement>('Note').value).toBe(
      same ? `${DIAGNOSTIC}\n\n${COMMAND}` : COMMAND,
    );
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
    await click(button('Save memory'));
    expect(screen.getByLabelText<HTMLTextAreaElement>('Note').value).toBe(COMMAND);
  });

  it('leaves the note blank without an earlier failure or a command and returns focus on Escape', async () => {
    const read = { id: 'read', name: 'Read', input_json: { file_path: 'invoice.json' } };
    const posts = await openSession([step(1, [read], [result(read, 'raw invoice contents')])]);
    await click(button(/Read invoice.json/));
    const save = button('Save memory');
    await click(save);
    const note = screen.getByLabelText<HTMLTextAreaElement>('Note');
    expect(note.value).toBe('');
    fireEvent.keyDown(note, { key: 'Escape' });
    expect(document.activeElement).toBe(save);
    expect(posts().map(([path]) => path)).toEqual([`${API}:scope`]);
  });

  it('saves free-form content without an error or command and checks the UTF-8 byte limit', async () => {
    const read = { id: 'read', name: 'Read', input_json: { file_path: 'invoice.json' } };
    const receiver = memoryReceiver((path, init) => {
      if (path === API && init.method === 'POST') return Response.json(sealNote(receiver));
    });
    const posts = await openSession([step(1, [read], [result(read, 'raw invoice contents')])], receiver);
    await click(button(/Read invoice.json/));
    await click(button('Save memory'));
    const input = screen.getByLabelText('Note');
    const save = within(screen.getByRole('form')).getByRole('button', { name: 'Save memory' });
    fireEvent.change(input, { target: { value: '  \n  ' } });
    await click(save);
    expect(screen.getByRole('alert').textContent).toContain('Enter a note');
    const content = 'é'.repeat(4096);
    fireEvent.change(input, { target: { value: `${content}x` } });
    await click(save);
    expect(screen.getByRole('alert').textContent).toContain('8,192 bytes');
    expect(posts()).toHaveLength(1);
    fireEvent.change(input, { target: { value: content } });
    await click(save);
    expect(posts()[1]).toEqual([
      API,
      { directory: BILLING, conversation_id: 'repair', generation_id: 'g1', tool_call_id: 'read', content },
    ]);
  });

  it('does not offer actions when a result belongs to a different call of the same tool', async () => {
    const unresolved = bash('missing', 'make missing');
    const resolved = bash('present', 'make present');
    await openSession([step(1, [unresolved, resolved], [result(resolved, 'done')])]);
    await click(button(/Bash make missing/));
    expect(screen.queryByRole('button', { name: 'Search memory' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Save memory' })).toBeNull();
    await click(button(/Bash make present/));
    expect(button('Search memory')).toBeTruthy();
    expect(button('Save memory')).toBeTruthy();
  });
});

describe('Search memory from a session', () => {
  const test = bash('test', 'make ci');

  it('searches by any query after a successful result and lets you change the terms', async () => {
    const receiver = memoryReceiver();
    const note = sealNote(receiver);
    note.content = 'Project meetings use the UTC time zone.\n<em>Local time</em>';
    receiver.handle = (path, init) => {
      if (path !== `${API}:search`) return;
      const { query } = JSON.parse(String(init.body));
      return Response.json({
        matches: query === 'meetings' ? [note] : [],
        searched: 1,
        terms: [query],
        directory: CHILD,
      });
    };
    const posts = await openSession([step(1, [test], [result(test, 'successful output')], { cwd: CHILD })], receiver);
    await click(button(/Bash make ci/));
    const search = button('Search memory');
    await click(search);
    const input = screen.getByRole<HTMLInputElement>('searchbox', { name: 'Search saved memories' });
    expect(input.value).toBe('');
    expect(document.activeElement).toBe(input);
    expect(posts()).toEqual([]);
    fireEvent.change(input, { target: { value: '  meetings  ' } });
    await click(button('Search'));
    expect(screen.getByText(/Project meetings/).textContent).toBe(note.content);
    expect(screen.getByText(/verified linked Git worktrees/)).toBeTruthy();
    expect(screen.queryByText('Local time')).toBeNull();
    fireEvent.change(input, { target: { value: 'schedule' } });
    await click(button('Search'));
    expect(screen.queryByText(/Project meetings/)).toBeNull();
    expect(screen.getByText('No matching memory.')).toBeTruthy();
    expect(posts()).toEqual([
      [`${API}:search`, { query: 'meetings', directory: CHILD }],
      [`${API}:search`, { query: 'schedule', directory: CHILD }],
    ]);
    noRetrieval();
    fireEvent.keyDown(input, { key: 'Escape' });
    expect(document.activeElement).toBe(search);
  });

  it('rejects empty or oversized queries and keeps the query after a search error', async () => {
    const receiver = memoryReceiver((path) => {
      if (path === `${API}:search`) return new Response('unavailable', { status: 503 });
    });
    const posts = await openSession([step(1, [test], [result(test, 'done')])], receiver);
    await click(button(/Bash make ci/));
    await click(button('Search memory'));
    const input = screen.getByRole<HTMLInputElement>('searchbox', { name: 'Search saved memories' });
    fireEvent.change(input, { target: { value: '  ' } });
    await click(button('Search'));
    expect(screen.getByRole('alert').textContent).toContain('Enter a search term');
    fireEvent.change(input, { target: { value: 'é'.repeat(4097) } });
    await click(button('Search'));
    expect(screen.getByRole('alert').textContent).toContain('8,192 bytes');
    expect(posts()).toEqual([]);
    fireEvent.change(input, { target: { value: 'calendar' } });
    await click(button('Search'));
    expect(screen.getByRole('alert').textContent).toMatch(/unavailable/);
    expect(input.value).toBe('calendar');
    expect(posts()).toEqual([[`${API}:search`, { query: 'calendar', directory: BILLING }]]);
  });

  it('shows the scoped miss and takes only the returned terms to the all-directories search', async () => {
    const directory = '/home/dev/projects/storefront';
    const receiver = memoryReceiver((path) => {
      if (path === `${API}:search`) return Response.json({ matches: [], searched: 3, terms: ['E217'], directory });
    });
    const posts = await openSession(
      [
        step(1, [], []),
        step(2, [test], [result(test, DIAGNOSTIC, true)], { cwd: directory, parent_generation_ids: ['g1'] }),
      ],
      receiver,
    );
    expect(posts()).toEqual([]);
    await click(button('Search memory'));
    const scoped = [[`${API}:search`, { directory, query: DIAGNOSTIC }]];
    expect(posts()).toEqual(scoped);
    expect(screen.getByText('No matching memory.')).toBeTruthy();
    const summary = screen.getByText(/^Searched 3 notes/);
    expect(summary.textContent).toContain(directory);
    expect(summary.textContent).toContain('E217');
    noRetrieval();
    await click(screen.getByRole('link', { name: 'Search all directories' }));
    expect(window.location.pathname).toBe('/memory');
    expect(screen.getByRole<HTMLInputElement>('searchbox').value).toBe('E217');
    expect(button('All directories')).toBeTruthy();
    expect(screen.getByRole('article', { name: SEAL })).toBeTruthy();
    expect(posts()).toEqual(scoped);
  });

  it('shows a manual match without counting it as an agent retrieval and focuses the note in Memory', async () => {
    const receiver = memoryReceiver();
    const note = sealNote(receiver);
    receiver.handle = (path) => {
      if (path === `${API}:search`)
        return Response.json({ matches: [note], searched: 4, terms: ['E217'], directory: CHILD });
    };
    await openSession([step(1, [test], [result(test, DIAGNOSTIC, true)], { cwd: CHILD })], receiver);
    await click(button('Search memory'));
    expect(screen.getByText(/Regenerate the fixture seal/).textContent).toBe(note.content);
    noRetrieval();
    await click(screen.getByRole('link', { name: 'View in Memory' }));
    expect(window.location.pathname).toBe('/memory');
    expect(document.activeElement).toBe(screen.getByRole('article', { name: SEAL }));
  });

  it('does not use a previous directory when the selected generation has no working directory', async () => {
    const posts = await openSession([
      step(1, [], []),
      step(2, [test], [result(test, DIAGNOSTIC, true)], { cwd: undefined, parent_generation_ids: ['g1'] }),
    ]);
    await click(button('Search memory'));
    expect(screen.getByRole('alert').textContent).toMatch(/working directory/i);
    expect(posts()).toEqual([]);
  });

  it('ignores a late match when the config poll turns Memory off', async () => {
    vi.useFakeTimers();
    let deliver!: (response: Response) => void;
    const pending = new Promise<Response>((resolve) => {
      deliver = resolve;
    });
    const receiver = memoryReceiver((path) => (path === `${API}:search` ? pending : undefined));
    const posts = await openSession([step(1, [test], [result(test, DIAGNOSTIC, true)])], receiver);
    await click(button('Search memory'));
    expect(posts()).toHaveLength(1);
    receiver.enabled = false;
    await act(async () => vi.advanceTimersByTimeAsync(30_000));
    const note = sealNote(receiver);
    await act(async () =>
      deliver(Response.json({ matches: [note], searched: 4, terms: ['E217'], directory: BILLING })),
    );
    expect(button(/Bash make ci.*error/)).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Search memory' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Save memory' })).toBeNull();
    expect(screen.queryByText(/Regenerate the fixture seal/)).toBeNull();
  });
});

describe('Agent retrieval evidence', () => {
  const piLookup = { ...LOOKUP, name: 'agento11y_memory_search' };

  it.each(['mcp__agento11y__', 'agento11y_'])('recognizes historic %smemory_find results', async (prefix) => {
    const receiver = memoryReceiver();
    const note = sealNote(receiver);
    const call = { ...LOOKUP, name: `${prefix}memory_find`, input_json: { error: DIAGNOSTIC } };
    const output = result(call, `1 saved fix matched. Check it before you use it.\n\n## Fix 1 of 1\n${note.content}`);
    if (prefix === 'agento11y_') {
      note.retrievals = note.retrievals?.map((ref) => ({ ...ref, agent: 'pi' }));
      await openSession([piStep(call, output)], receiver, SESSION);
    } else await openSession([lookupStep([call], [output])], receiver, SESSION);
    expect(within(button(/memory_find/)).getByText('Retrieved from memory')).toBeTruthy();
  });

  it.each(['memory_save', 'memory_propose'])('labels %s calls without counting them as retrievals', async (name) => {
    const input_json = name === 'memory_save' ? { content: 'Use UTC' } : { problem: 'Time zones', fix: 'Use UTC' };
    const call = { ...LOOKUP, name: `mcp__agento11y__${name}`, input_json };
    const output = result(call, 'Memory pending review.');
    await openSession([lookupStep([call], [output])], memoryReceiver(), SESSION);
    expect(screen.getByText(name)).toBeTruthy();
    noRetrieval();
  });

  it('links a native Pi lookup to the saved note and original session', async () => {
    const receiver = memoryReceiver();
    const note = sealNote(receiver);
    note.retrievals = note.retrievals?.map((ref) => ({ ...ref, agent: 'pi' }));
    await openSession([piStep(piLookup, result(piLookup, note.content))], receiver, SESSION);
    expect(button(/1 tool.*1 memory retrieved/i)).toBeTruthy();
    const row = button(/memory_search/);
    expect(within(row).getByText('Retrieved from memory')).toBeTruthy();
    await click(row);
    expect(screen.getByRole('link', { name: 'View original session' }).getAttribute('href')).toBe(
      `/conversations/${note.source.conversation_id}#${note.source.generation_id}`,
    );
    await click(screen.getByRole('link', { name: 'View in Memory' }));
    expect(document.activeElement).toBe(screen.getByRole('article', { name: SEAL }));
  });

  it('ignores a Pi result for another lookup in the same output', async () => {
    const receiver = memoryReceiver();
    const note = sealNote(receiver);
    note.retrievals = note.retrievals?.map((ref) => ({ ...ref, agent: 'pi' }));
    const wrong = result({ ...piLookup, id: 'other' }, note.content);
    await openSession([piStep(piLookup, wrong)], receiver, SESSION);
    await click(button(/memory_search/));
    noRetrieval();
    expect(screen.queryByRole('button', { name: 'Save memory' })).toBeNull();
  });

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
    const delivered = result(LOOKUP, note.content);
    const later = step(2, [bash('later', 'echo later')], [], {
      agent_name: 'codex',
      input: [{ role: 'user', parts: [{ kind: 'text', text: 'Next task' }] }],
    });
    await openSession([lookupStep([LOOKUP], [delivered, delivered]), later], receiver, SESSION);
    expect(button(/1 tool.*1 memory retrieved/i)).toBeTruthy();
    const panel = within(screen.getByRole('complementary'));
    expect(panel.getByText('1 retrieved')).toBeTruthy();
    expect(panel.getByRole('link', { name: SEAL })).toBeTruthy();
    const row = button(/memory_search/);
    expect(within(row).getByText('Retrieved from memory')).toBeTruthy();
    await click(row);
    expect(screen.getByText('View in Memory')).toBeTruthy();
    expect(screen.getByText(/verified linked Git worktrees/)).toBeTruthy();
    const source = screen.getByRole('link', { name: 'View original session' });
    expect(source.getAttribute('href')).toBe('/conversations/conv_billing_seal#gen_conv_billing_seal');
    await click(source);
    expect(window.location.hash).toBe('#gen_conv_billing_seal');
    expect(button(/Bash .*ACME_RESEAL/)).toBeTruthy();
    await click(screen.getByRole('link', { name: /Back to session$/i }));
    expect(await screen.findByText('Retrieved from memory')).toBeTruthy();
    expect(window.location.pathname).toBe(`/conversations/${SESSION}`);
    expect(button(/memory_search/).getAttribute('aria-expanded')).toBe('true');
    vi.stubGlobal('scrollTo', vi.fn());
    act(() => {
      window.history.replaceState(window.history.state, '', '#g2?call=0');
      window.dispatchEvent(new HashChangeEvent('hashchange'));
    });
    await waitFor(() => expect(document.activeElement).toBe(button(/echo later/)));
  });

  const content = sealNote(memoryReceiver()).content;
  const delivered = result(LOOKUP, content);
  const confirmed = lookupStep([LOOKUP], [delivered]);
  const other = { ...LOOKUP, id: 'different' };

  it.each([
    { reason: 'missing result', generation: lookupStep([LOOKUP], []) },
    { reason: 'failed result', generation: lookupStep([LOOKUP], [result(LOOKUP, content, true)]) },
    { reason: 'different tool', generation: lookupStep([{ ...LOOKUP, name: 'other_memory_search' }], [delivered]) },
    { reason: 'empty result', generation: lookupStep([LOOKUP], [result(LOOKUP, '')]) },
    { reason: 'other agent', generation: { ...confirmed, agent_name: 'claude-code' } },
    { reason: 'other generation', generation: { ...confirmed, generation_id: 'different' } },
    { reason: 'other session', generation: confirmed, id: 'different' },
    { reason: 'other call', generation: lookupStep([other], [result(other, content)]) },
  ])('does not count a retrieval: $reason', async ({ generation, id = SESSION }) => {
    await openSession([generation], memoryReceiver(), id);
    const row = button(/memory_search/);
    if (row.getAttribute('aria-expanded') === 'false') await click(row);
    noRetrieval();
    expect(screen.queryByText('View original session')).toBeNull();
  });

  it('counts a retrieval inside a nested subagent in the work group and session', async () => {
    const receiver = memoryReceiver();
    const note = sealNote(receiver);
    const agent = 'codex/worker/check';
    note.retrievals = note.retrievals?.map((ref) => ({ ...ref, agent }));
    await openSession(
      [
        step(1, [], []),
        step(2, [], [], { agent_name: 'codex/worker', parent_generation_ids: ['g1'] }),
        step(3, [LOOKUP], [delivered], {
          agent_name: agent,
          generation_id: GENERATION,
          parent_generation_ids: ['g2'],
        }),
      ],
      receiver,
      SESSION,
    );
    expect(button(/1 memory retrieved/i)).toBeTruthy();
    expect(within(screen.getByRole('complementary')).getByText('1 retrieved')).toBeTruthy();
  });

  it('says when the note changed after the agent retrieved it', async () => {
    const receiver = memoryReceiver();
    const note = sealNote(receiver);
    note.retrievals = note.retrievals?.map((ref) => ({ ...ref, earlier_version: true }));
    await openSession([confirmed], receiver, SESSION);
    expect(within(screen.getByRole('complementary')).getByText('1 retrieved')).toBeTruthy();
    await click(button(/memory_search/));
    expect(screen.getByText('This note changed after the agent retrieved it.')).toBeTruthy();
  });

  it('distinguishes a repeated result from two different calls with the same ID', async () => {
    const collision = { ...LOOKUP, input_json: { query: 'E101' } };
    await openSession(
      [lookupStep([LOOKUP, collision], [delivered, result(collision, 'No matching memory.')])],
      memoryReceiver(),
      SESSION,
    );
    const rows = screen.getAllByRole('button', { name: /memory_search/ });
    expect(rows).toHaveLength(2);
    for (const row of rows) await click(row);
    expect(screen.queryByRole('button', { name: 'Save memory' })).toBeNull();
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
    expect(screen.getAllByText('Retrieved from memory')).toHaveLength(1);
    expect(within(screen.getByRole('complementary')).getByText('1 retrieved')).toBeTruthy();
  });

  it('displays a name-only result without treating it as a source or a retrieval', async () => {
    const withoutID = { name: SEARCH, input_json: LOOKUP.input_json };
    await openSession([lookupStep([withoutID], [delivered])], memoryReceiver(), SESSION);
    await click(button(/memory_search/));
    expect(screen.getByText(/Regenerate the fixture seal/).textContent).toBe(content);
    expect(screen.queryByRole('button', { name: 'Save memory' })).toBeNull();
    noRetrieval();
  });

  it('keeps failure and guard indicators without crediting denied or empty lookups', async () => {
    const failed = bash('failed', 'make ci');
    const empty = { ...LOOKUP, id: 'empty', input_json: { query: 'E101' } };
    const receiver = memoryReceiver((path) => {
      if (path !== '/api/v1/guards/events') return;
      return Response.json(
        guardEventsResponse(path, [
          {
            ts: '2026-12-09T12:00:01Z',
            conversation_id: SESSION,
            agent: 'codex',
            phase: 'postflight',
            tool_calls: [{ id: LOOKUP.id, name: SEARCH }],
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
    const results = [result(failed, DIAGNOSTIC, true), result(LOOKUP, 'Denied'), result(empty, 'No matching memory.')];
    await openSession([lookupStep([failed, LOOKUP, empty], results)], receiver, SESSION);
    expect(button(/3 tools.*1 failed/)).toBeTruthy();
    expect(button(/Bash make ci.*error · 1 line/)).toBeTruthy();
    expect(button(/memory_search.*Blocked · Block lookup/)).toBeTruthy();
    expect(screen.getByText('Local guard · 3 ms')).toBeTruthy();
    noRetrieval();
  });
});

describe('Memory diagnostics', () => {
  const failed = bash('failed', 'make ci');
  const fixed = bash('fixed', COMMAND);

  function noMatches(directory: string) {
    return memoryReceiver((path) => {
      if (path === `${API}:search`) return Response.json({ matches: [], searched: 0, terms: null, directory });
    });
  }

  async function openSave() {
    await click(button(/Bash make ci.*error/));
    await click(button(/Bash .*ACME_RESEAL/));
    await click(button('Save memory'));
    return screen.getByLabelText<HTMLTextAreaElement>('Note').value;
  }

  it('searches the original Codex output and prefills only the diagnostic line', async () => {
    const output = 'checking fixtures\nE217 seal mismatch\n';
    const content_json = { output, metadata: { exit_code: 1 } };
    const error = { ...result(failed, '', true), content_json };
    const posts = await openSession([lookupStep([failed, fixed], [error, result(fixed, 'done')])], noMatches(CHILD));
    expect(screen.getByText(/"exit_code": 1/)).toBeTruthy();
    await click(button('Search memory'));
    expect(posts()).toEqual([[`${API}:search`, { directory: CHILD, query: output.trim() }]]);
    expect(await openSave()).toBe(`E217 seal mismatch\n\n${COMMAND}`);
  });

  it('searches only the failure when the text parts exceed the lookup limit', async () => {
    const content_json = [
      { type: 'text', text: `=== RUN TestPassing\n${'checking fixtures\n'.repeat(500)}` },
      { type: 'text', text: '--- FAIL: TestBroken' },
    ];
    const error = { ...result(failed, '', true), content_json };
    const posts = await openSession([step(1, [failed], [error])], noMatches(BILLING));
    await click(button('Search memory'));
    expect(posts()).toEqual([[`${API}:search`, { directory: BILLING, query: '--- FAIL: TestBroken' }]]);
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
  ])('includes an earlier failure in the draft only when clear: %s', async (_, output, expected) => {
    await openSession([step(1, [failed, fixed], [result(failed, output, true), result(fixed, 'done')])]);
    expect(await openSave()).toBe(expected ? `${expected}\n\n${COMMAND}` : COMMAND);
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
  const lookup = lookupStep([LOOKUP], [result(LOOKUP, note.content)]);
  lookup.input?.unshift({ role: 'user', parts: [{ kind: 'text', text: 'Fix CI' }] });
  await openSession([step(0, [], []), lookup], receiver, SESSION);
  window.history.replaceState({}, '', '#g0');
  await click(button(/memory_search/));
  await click(screen.getByRole('link', { name: 'View original session' }));
  await click(screen.getByRole('link', { name: /Back to session$/i }));
  await screen.findByText('Retrieved from memory');
  await act(async () => {
    await new Promise((done) => setTimeout(done, 50));
  });
  expect(document.activeElement).toBe(button(/memory_search/));
  expect(scrollTo).not.toHaveBeenCalled();
});

it('refreshes an open lookup when a poll reports an edited, deleted or newly saved match', async () => {
  vi.useFakeTimers();
  const receiver = memoryReceiver();
  const note = sealNote(receiver);
  const failed = bash('failed', 'make ci');
  receiver.handle = (path) => {
    if (path !== `${API}:search`) return;
    const matches = receiver.notes.filter(({ id }) => id === note.id || id === 'mem_new');
    return Response.json({ matches, searched: 4, terms: ['E217'], directory: BILLING });
  };
  const posts = await openSession([step(1, [failed], [result(failed, DIAGNOSTIC, true)])], receiver);
  await click(button('Search memory'));
  const old = /Regenerate the fixture seal/;
  expect(screen.getByText(old)).toBeTruthy();
  await act(async () => vi.advanceTimersByTimeAsync(30_000));
  expect(posts()).toHaveLength(1);
  note.revision++;
  note.content = 'Run make reseal.';
  await act(async () => vi.advanceTimersByTimeAsync(30_000));
  expect(screen.queryByText(old)).toBeNull();
  expect(screen.getByText(note.content)).toBeTruthy();
  receiver.notes = receiver.notes.filter(({ id }) => id !== note.id);
  await act(async () => vi.advanceTimersByTimeAsync(30_000));
  expect(screen.queryByText(note.content)).toBeNull();
  expect(screen.getByText('No matching memory.')).toBeTruthy();
  receiver.notes.push({ ...note, id: 'mem_new', revision: 1, content: 'Reseal from the new note.' });
  await act(async () => vi.advanceTimersByTimeAsync(30_000));
  expect(screen.getByText('Reseal from the new note.')).toBeTruthy();
  expect(posts()).toHaveLength(4);
});

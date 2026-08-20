import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../internal/local/web/src/app';
import { conversationPath, generationIDFromHash, highlightTerms } from '../internal/local/web/src/routing';
import type {
  ConversationDetail,
  ConversationSummary,
  Generation,
  Message,
  SearchHit,
} from '../internal/local/web/src/types';
import { EMPTY_BUCKETS, metricsResponse } from './fixtures';

const A = '01a1b6bf-e6c8-7627-a64e-26fbc210f69f';
const QUERY = 'ENOENT';
const SNIPPET = 'open config.yaml: ENOENT no such file';
const TITLE = 'Fix the build';
const FIRST_PROMPT = 'Set up the project';
const MATCH_PROMPT = 'Run the failing tool';
const LAST_PROMPT = 'Summarize the work';
// The second generation of the second turn supplied the snippet.
const MATCH_GEN = 'gen/2#b';
function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
}

interface Deferred<T> {
  promise: Promise<T>;
  resolve: (value: T) => void;
}

function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

function text(role: Message['role'], value: string): Message {
  return { role, parts: [{ kind: 'text', text: value }] };
}

function generation(id: string, second: number, input: Message[], output: Message[]): Generation {
  return {
    generation_id: id,
    agent_name: 'pi',
    started_at: new Date(Date.UTC(2026, 0, 1, 0, 0, second)).toISOString(),
    completed_at: new Date(Date.UTC(2026, 0, 1, 0, 0, second + 1)).toISOString(),
    duration_seconds: 1,
    input,
    output,
    input_tokens: 0,
    output_tokens: 0,
    total_tokens: 0,
    token_buckets: { ...EMPTY_BUCKETS },
    parent_generation_ids: [],
  };
}

// Three turns. The second has two generations: a tool call, then the step
// that read the failed result.
function transcript(): ConversationDetail {
  const call: Message = {
    role: 'assistant',
    parts: [{ kind: 'tool_call', tool_call: { id: 'call-1', name: 'Read', input_json: {} } }],
  };
  const result: Message = {
    role: 'tool',
    parts: [
      {
        kind: 'tool_result',
        tool_result: { tool_call_id: 'call-1', name: 'Read', content_json: SNIPPET, is_error: true },
      },
    ],
  };
  const first = generation('gen-1', 0, [text('user', FIRST_PROMPT)], [text('assistant', 'Done.')]);
  const secondInput = [...(first.input ?? []), ...(first.output ?? []), text('user', MATCH_PROMPT)];
  const secondCall = generation('gen-2a', 10, secondInput, [call]);
  const secondRead = generation(
    MATCH_GEN,
    20,
    [...secondInput, call, result],
    [text('assistant', 'The file is gone.')],
  );
  const last = generation(
    'gen-3',
    30,
    [...(secondRead.input ?? []), ...(secondRead.output ?? []), text('user', LAST_PROMPT)],
    [text('assistant', 'Summary.')],
  );
  return { id: A, title: TITLE, generations: [first, secondCall, secondRead, last] };
}

function hit(generationID?: string): SearchHit {
  return {
    id: A,
    title: TITLE,
    agents: ['pi'],
    models: [],
    last_activity: new Date().toISOString(),
    total_tokens: 0,
    calls: 4,
    status: 'err',
    snippet: SNIPPET,
    match_count: 1,
    ...(generationID === undefined ? {} : { generation_id: generationID }),
    token_buckets: { ...EMPTY_BUCKETS },
  };
}

function summary(): ConversationSummary {
  return {
    id: A,
    title: TITLE,
    started_at: new Date().toISOString(),
    last_activity: new Date().toISOString(),
    calls: 4,
    input_tokens: 0,
    output_tokens: 0,
    total_tokens: 0,
    token_buckets: { ...EMPTY_BUCKETS },
    agents: ['pi'],
    models: [],
    status: 'ok',
  };
}

class FakeEventSource {
  onmessage: ((event: { data: string }) => void) | null = null;
  close() {}
}

interface Backend {
  hits?: SearchHit[];
  rows?: ConversationSummary[];
  detail?: Promise<Response>;
}

function installFetch({ hits = [], rows = [], detail }: Backend) {
  const fetchMock = vi.fn((input: string | URL | Request) => {
    const url = String(input);
    if (url.startsWith('/api/v1/search?')) return Promise.resolve(jsonResponse({ hits, mode: 'fts' }));
    if (url === `/api/v1/conversations/${A}`) return detail ?? Promise.resolve(jsonResponse(transcript()));
    if (url.startsWith('/api/v1/conversations?')) {
      return Promise.resolve(jsonResponse({ conversations: rows, total_conversations: rows.length }));
    }
    if (url.startsWith('/api/v1/metrics/conversations?')) return Promise.resolve(jsonResponse(metricsResponse()));
    if (url.startsWith('/api/v1/metrics/tokens')) {
      return Promise.resolve(jsonResponse({ interval_seconds: 10, points: [] }));
    }
    if (url === '/api/v1/history/agents') return Promise.resolve(jsonResponse({ agents: [] }));
    if (url === '/api/v1/history/offer') return Promise.resolve(jsonResponse({ offers: [] }));
    return Promise.resolve(jsonResponse({}));
  });
  vi.stubGlobal('fetch', fetchMock);
  vi.stubGlobal('EventSource', FakeEventSource);
  return fetchMock;
}

function searchInput() {
  return screen.getByPlaceholderText(/^Search prompts/) as HTMLInputElement;
}

async function search() {
  await act(async () => {
    render(<App />);
  });
  fireEvent.change(searchInput(), { target: { value: QUERY } });
  return resultLink();
}

async function resultLink() {
  const title = await screen.findByText(TITLE, {}, { timeout: 2000 });
  const link = title.closest('a');
  if (!link) throw new Error('search result is not a link');
  return link;
}

function flashedTurns() {
  return Array.from(document.querySelectorAll('section.sigil-step-flash'), (node) => node.textContent ?? '');
}

async function expectFlashOnMatch() {
  await waitFor(() => expect(flashedTurns()).toHaveLength(1));
  expect(flashedTurns()[0]).toContain(MATCH_PROMPT);
  expect(flashedTurns()[0]).not.toContain(FIRST_PROMPT);
}

function expectNoSearchTextInHistory() {
  for (const value of [window.location.href, JSON.stringify(window.history.state ?? null)]) {
    expect(value).not.toContain(QUERY);
    expect(value).not.toContain(encodeURIComponent(SNIPPET));
    expect(value).not.toContain(SNIPPET);
  }
}

let scrollTo: ReturnType<typeof vi.fn>;

beforeEach(() => {
  window.history.replaceState({}, '', '/');
  scrollTo = vi.fn();
  vi.stubGlobal('scrollTo', scrollTo);
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  window.history.replaceState({}, '', '/');
});

describe('conversation links', () => {
  it.each([
    ['no generation', undefined],
    ['an empty generation', ''],
  ])('leave out the fragment for %s', (_name, generationID) => {
    expect(conversationPath(A, generationID)).toBe(`/conversations/${A}`);
  });

  it.each([
    ['a plain ID', 'gen-1-10', 'gen-1-10'],
    ['reserved characters', 'a#b?c/d%e f', 'a%23b%3Fc%2Fd%25e%20f'],
    ['non-ASCII text', 'génération', 'g%C3%A9n%C3%A9ration'],
  ])('encode %s in the fragment', (_name, generationID, encoded) => {
    const path = conversationPath(A, generationID);
    expect(path).toBe(`/conversations/${A}#${encoded}`);
    window.history.replaceState({}, '', path);
    expect(window.location.pathname).toBe(`/conversations/${A}`);
    expect(generationIDFromHash()).toBe(generationID);
  });
});

describe('search highlights', () => {
  it.each([
    ['stderr ERROR error panic PANIC:', 'err\tpanic: ERR', ['ERR', 'err', 'PANIC:']],
    ['二err 1err e\u0301err _Error errant ÉrrOR', 'err', ['Err', 'err']],
    ['panic panicked aab a+b done!!!', 'panic: a+b\u00a0!!!', ['a+b', '!!!']],
    ['İstanbul ΣΟΣ "café" cafe', 'ist σοσ "CAFÉ"', ['İst', 'ΣΟΣ', '"café"']],
    ['error err', 'err error', ['error', 'err']],
    ['🧪report panic:retry', 'rep panic: :retry', ['rep', 'panic:retry']],
    ['stderr panic', 'err panic:', []],
  ] as const)('marks literal prefixes in %s', (text, query, expected) => {
    const { container } = render(<span>{highlightTerms(text, query)}</span>);
    expect(container.textContent).toBe(text);
    expect(Array.from(container.querySelectorAll('mark'), (mark) => mark.textContent)).toEqual(expected);
  });
});

describe('opening a search result', () => {
  it('links to the turn of the generation that supplied the snippet', async () => {
    installFetch({ hits: [hit(MATCH_GEN)] });
    const link = await search();
    expect(link.getAttribute('href')).toBe(conversationPath(A, MATCH_GEN));
  });

  it.each([
    ['a click', (link: HTMLAnchorElement) => fireEvent.click(link, { button: 0 })],
    [
      'ArrowDown then Enter',
      () => {
        fireEvent.keyDown(searchInput(), { key: 'ArrowDown' });
        fireEvent.keyDown(searchInput(), { key: 'Enter' });
      },
    ],
  ])('opens the matching turn on %s after the detail arrives', async (_name, open) => {
    const detail = deferred<Response>();
    installFetch({ hits: [hit(MATCH_GEN)], detail: detail.promise });
    const link = await search();

    open(link);
    expect(window.location.pathname).toBe(`/conversations/${A}`);
    expect(generationIDFromHash()).toBe(MATCH_GEN);
    expectNoSearchTextInHistory();

    await act(async () => {
      detail.resolve(jsonResponse(transcript()));
    });
    await expectFlashOnMatch();
    expect(scrollTo).toHaveBeenCalled();
  });

  it('leaves a modified click to the browser and keeps the results', async () => {
    installFetch({ hits: [hit(MATCH_GEN)] });
    const link = await search();
    let prevented: boolean | null = null;
    // Runs after React's root listener. It records the app's decision, then
    // stops the test DOM from navigating.
    const record = (e: Event) => {
      prevented = e.defaultPrevented;
      e.preventDefault();
    };
    window.addEventListener('click', record);
    try {
      fireEvent.click(link, { button: 0, metaKey: true });
    } finally {
      window.removeEventListener('click', record);
    }
    expect(prevented).toBe(false);
    expect(window.location.pathname).toBe('/');
    expect(searchInput().value).toBe(QUERY);
    expect(screen.getByText(TITLE)).toBeTruthy();
  });

  it('shows the same turn when the link is loaded in a new tab and reloaded', async () => {
    installFetch({});
    window.history.replaceState({}, '', conversationPath(A, MATCH_GEN));
    for (let load = 0; load < 2; load++) {
      cleanup();
      await act(async () => {
        render(<App />);
      });
      await expectFlashOnMatch();
    }
  });

  it.each([
    ['an absent', undefined],
    ['an empty', ''],
  ])('opens the conversation without a fragment for %s generation ID', async (_name, generationID) => {
    installFetch({ hits: [hit(generationID)] });
    const link = await search();
    expect(link.getAttribute('href')).toBe(`/conversations/${A}`);
    fireEvent.click(link, { button: 0 });
    expect(window.location.pathname).toBe(`/conversations/${A}`);
    expect(window.location.hash).toBe('');
    await screen.findAllByText(MATCH_PROMPT);
    expect(flashedTurns()).toEqual([]);
  });

  it('shows the transcript without a highlight for a stale generation ID', async () => {
    installFetch({ hits: [hit('gen-deleted')] });
    fireEvent.click(await search(), { button: 0 });
    expect(generationIDFromHash()).toBe('gen-deleted');
    await screen.findAllByText(MATCH_PROMPT);
    await act(async () => {
      await new Promise((done) => setTimeout(done, 50));
    });
    expect(flashedTurns()).toEqual([]);
    expect(scrollTo).not.toHaveBeenCalled();
    expect(screen.getAllByText(FIRST_PROMPT).length).toBeGreaterThan(0);
    expect(screen.getAllByText(LAST_PROMPT).length).toBeGreaterThan(0);
  });

  it('returns to the query and its results on Back', async () => {
    installFetch({ hits: [hit(MATCH_GEN)] });
    fireEvent.click(await search(), { button: 0 });
    await expectFlashOnMatch();

    await act(async () => {
      window.history.back();
      await waitFor(() => expect(window.location.pathname).toBe('/'));
    });
    expect(searchInput().value).toBe(QUERY);
    expect((await resultLink()).getAttribute('href')).toBe(conversationPath(A, MATCH_GEN));
  });
});

describe('opening a session row', () => {
  it('opens the conversation without a fragment', async () => {
    installFetch({ rows: [summary()] });
    await act(async () => {
      render(<App />);
    });
    const link = (await screen.findByText(TITLE)).closest('a');
    if (!link) throw new Error('session row is not a link');
    expect(link.getAttribute('href')).toBe(`/conversations/${A}`);
    fireEvent.click(link, { button: 0 });
    expect(window.location.pathname).toBe(`/conversations/${A}`);
    expect(window.location.hash).toBe('');
  });
});

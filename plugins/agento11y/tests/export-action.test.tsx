import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../internal/local/web/src/app';
import { TraceDetailView } from '../internal/local/web/src/detail';
import { summaryFromDetail } from '../internal/local/web/src/routing';
import type { ConversationDetail, Generation, Message } from '../internal/local/web/src/types';
import { metricsResponse } from './fixtures';

const formatting = vi.hoisted(() => ({ fail: false }));

vi.mock('../internal/local/web/src/transcript-export', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../internal/local/web/src/transcript-export')>();
  return {
    ...actual,
    formatTranscript: (...args: Parameters<typeof actual.formatTranscript>) => {
      if (formatting.fail) throw new RangeError('Maximum call stack size exceeded');
      return actual.formatTranscript(...args);
    },
  };
});

const ID = '01a1b6bf-e6c8-7627-a64e-26fbc210f69f';
const OTHER = '9f3c2a10-4b7e-4d21-9c5a-0e8f6d1b2c3a';
const NO_TOKENS = { fresh_input: 0, cache_read: 0, cache_write: 0, output: 0, reasoning: 0 };

function gen(id: string, second: number, input: Message[], output: Message[], extra: Partial<Generation> = {}) {
  const at = (s: number) => `2026-05-21T10:00:${String(s).padStart(2, '0')}Z`;
  return {
    generation_id: id,
    agent_name: 'claude-code',
    model: 'claude-opus-4-7',
    started_at: at(second),
    completed_at: at(second + 1),
    duration_seconds: 1,
    input_tokens: 0,
    output_tokens: 0,
    total_tokens: 0,
    token_buckets: { ...NO_TOKENS },
    input,
    output,
    ...extra,
  } satisfies Generation;
}

function text(role: Message['role'], value: string): Message {
  return { role, parts: [{ kind: 'text', text: value }] };
}

function sessionDetail(overrides: Partial<ConversationDetail> = {}): ConversationDetail {
  return {
    id: ID,
    title: 'Fix the parser',
    generations: [gen('g1', 0, [text('user', 'Fix the parser')], [text('assistant', 'Done.')])],
    ...overrides,
  };
}

interface RenderOptions {
  conv?: ReturnType<typeof summaryFromDetail>;
  loading?: boolean;
  error?: string | null;
}

function renderDetail(detail: ConversationDetail | null, options: RenderOptions = {}) {
  return render(
    <TraceDetailView
      conv={options.conv ?? summaryFromDetail(detail, detail?.id ?? ID)}
      detail={detail}
      loading={options.loading ?? false}
      error={options.error ?? null}
      backHref="/"
      backLabel="Sessions"
      onBack={() => {}}
    />,
  );
}

function exportButton() {
  return screen.getByRole('button', { name: 'Export' }) as HTMLButtonElement;
}

function openMenu() {
  fireEvent.click(exportButton());
}

function captureDownloads() {
  const downloads: { name: string; blob: Blob }[] = [];
  let pending: Blob | null = null;
  vi.spyOn(URL, 'createObjectURL').mockImplementation((blob) => {
    pending = blob as Blob;
    return 'blob:test';
  });
  vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => {});
  vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) {
    if (pending) downloads.push({ name: this.download, blob: pending });
    pending = null;
  });
  return downloads;
}

// Detail panels fetch guard events; nothing here may reach a real listener.
beforeEach(() => {
  vi.stubGlobal(
    'fetch',
    vi.fn(() => new Promise<Response>(() => {})),
  );
});

afterEach(() => {
  formatting.fail = false;
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe('Export disclosure', () => {
  it('offers Markdown and JSON, and explains what JSON contains', () => {
    renderDetail(sessionDetail());
    expect(exportButton().disabled).toBe(false);
    expect(exportButton().getAttribute('aria-expanded')).toBe('false');

    openMenu();
    expect(exportButton().getAttribute('aria-expanded')).toBe('true');
    const json = screen.getByRole('button', { name: 'Download JSON' });
    expect(screen.getByRole('button', { name: 'Markdown transcript…' })).toBeTruthy();
    const note = document.getElementById(json.getAttribute('aria-describedby') as string);
    expect(note?.textContent).toMatch(/tool inputs, tool results and reasoning/);
  });

  it('closes with Escape and returns focus to the trigger', () => {
    renderDetail(sessionDetail());
    const outer = vi.fn();
    window.addEventListener('keydown', outer);
    openMenu();
    const json = screen.getByRole('button', { name: 'Download JSON' });
    json.focus();
    fireEvent.keyDown(json, { key: 'Escape' });
    expect(screen.queryByRole('button', { name: 'Download JSON' })).toBeNull();
    expect(document.activeElement).toBe(exportButton());
    expect(outer).not.toHaveBeenCalled();
    window.removeEventListener('keydown', outer);
  });

  it('closes when the pointer goes down outside it', () => {
    renderDetail(sessionDetail());
    openMenu();
    fireEvent.pointerDown(document.body);
    expect(screen.queryByRole('button', { name: 'Download JSON' })).toBeNull();
  });

  it.each([
    ['while the detail loads', null, { loading: true }],
    ['after the detail failed to load', null, { error: 'HTTP 500' }],
    ['while a refresh reports loading over old detail', sessionDetail(), { loading: true }],
  ] as const)('is disabled %s', (_name, detail, options) => {
    renderDetail(detail, options);
    expect(exportButton().disabled).toBe(true);
    openMenu();
    expect(screen.queryByRole('button', { name: 'Download JSON' })).toBeNull();
  });

  it('is disabled while the previous session detail is still present', () => {
    const previous = sessionDetail();
    const selected = summaryFromDetail(null, OTHER);
    const downloads = captureDownloads();
    const { rerender } = renderDetail(sessionDetail(), {});
    openMenu();
    rerender(
      <TraceDetailView
        conv={selected}
        detail={previous}
        loading={false}
        error={null}
        backHref="/"
        backLabel="Sessions"
        onBack={() => {}}
      />,
    );
    expect(screen.queryByRole('button', { name: 'Download JSON' })).toBeNull();
    expect(exportButton().disabled).toBe(true);
    openMenu();
    expect(downloads).toHaveLength(0);
  });

  it('keeps JSON available for a session without message text', async () => {
    const downloads = captureDownloads();
    const detail = sessionDetail({ generations: [gen('g1', 0, [], [])] });
    renderDetail(detail);
    openMenu();
    fireEvent.click(screen.getByRole('button', { name: 'Download JSON' }));
    expect(downloads.map((download) => download.name)).toEqual([`${ID}.json`]);
  });

  it('downloads the existing JSON without the new detail fields', async () => {
    const downloads = captureDownloads();
    const generations = [
      gen('g1', 0, [text('user', 'Fix the parser')], [text('assistant', 'Delegating.')]),
      gen('child', 2, [text('user', 'Look around')], [text('assistant', 'Found it.')]),
    ];
    const detail = sessionDetail({
      generations,
      resume: { status: 'ready', agent: 'claude-code', session_id: ID, cwd: '/work/repo' },
      child_generation_ids: ['child'],
    });
    renderDetail(detail);
    openMenu();
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Download JSON' }));
    });

    expect(downloads).toHaveLength(1);
    expect(downloads[0]?.name).toBe(`${ID}.json`);
    const body = await downloads[0]?.blob.text();
    expect(body).toBe(JSON.stringify({ ...summaryFromDetail(detail, ID), generations }, null, 2));
    expect(body).not.toContain('child_generation_ids');
    expect(body).not.toContain('"resume"');
    expect(screen.queryByRole('button', { name: 'Download JSON' })).toBeNull();
  });
});

function dialog() {
  return document.querySelector('dialog') as HTMLDialogElement | null;
}

// Browsers make everything outside an open modal dialog inert, so focus()
// on the page does nothing until the dialog closes. happy-dom does not.
function emulateModalInertness() {
  const focus = HTMLElement.prototype.focus;
  vi.spyOn(HTMLElement.prototype, 'focus').mockImplementation(function (this: HTMLElement, options) {
    const modal = document.querySelector('dialog[open]');
    if (modal && !modal.contains(this)) return;
    focus.call(this, options);
  });
}

function openDialog() {
  openMenu();
  fireEvent.click(screen.getByRole('button', { name: 'Markdown transcript…' }));
  const opened = dialog();
  if (!opened) throw new Error('no dialog');
  return opened;
}

function redactBox() {
  return screen.getByRole('checkbox', { name: 'Redact known secrets and email addresses' }) as HTMLInputElement;
}

describe('Markdown preview dialog', () => {
  it('opens as a modal with redaction on and focus on the redaction choice', () => {
    renderDetail(sessionDetail());
    const opened = openDialog();
    expect(opened.open).toBe(true);
    expect(screen.queryByRole('button', { name: 'Download JSON' })).toBeNull();
    expect(opened.getAttribute('aria-labelledby')).toBeTruthy();
    expect(document.getElementById(opened.getAttribute('aria-labelledby') as string)?.textContent).toBe(
      'Export Markdown',
    );
    expect(redactBox().checked).toBe(true);
    expect(document.activeElement).toBe(redactBox());
    expect(opened.textContent).toContain('Review the text for private code, names and paths.');
    for (const name of ['Close', 'Cancel', 'Download Markdown']) {
      expect(screen.getByRole('button', { name })).toBeTruthy();
    }
  });

  it.each([
    ['Escape', () => fireEvent.keyDown(redactBox(), { key: 'Escape' })],
    ['a native close request', (opened) => fireEvent(opened, new Event('cancel', { cancelable: true }))],
    ['Close', () => fireEvent.click(screen.getByRole('button', { name: 'Close' }))],
    ['Cancel', () => fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))],
  ] satisfies [
    string,
    (opened: HTMLDialogElement) => boolean,
  ][])('dismisses with %s and returns focus to Export', (_name, dismiss) => {
    emulateModalInertness();
    renderDetail(sessionDetail());
    const outer = vi.fn();
    window.addEventListener('keydown', outer);
    const opened = openDialog();
    dismiss(opened);
    expect(dialog()).toBeNull();
    expect(opened.open).toBe(false);
    expect(document.activeElement).toBe(exportButton());
    expect(outer).not.toHaveBeenCalled();
    window.removeEventListener('keydown', outer);
  });

  it('keeps every key pressed inside it away from the viewer shortcuts', () => {
    renderDetail(sessionDetail());
    const outer = vi.fn();
    window.addEventListener('keydown', outer);
    openDialog();
    const cancel = screen.getByRole('button', { name: 'Cancel' });
    fireEvent.keyDown(cancel, { key: 'c' });
    fireEvent.keyDown(cancel, { key: 't' });
    fireEvent.keyDown(cancel, { key: 'k', metaKey: true });
    fireEvent.keyDown(cancel, { key: 'Tab' });
    expect(outer).not.toHaveBeenCalled();
    expect(dialog()?.open).toBe(true);
    window.removeEventListener('keydown', outer);
  });

  it('starts with redaction on each time it opens', () => {
    renderDetail(sessionDetail());
    openDialog();
    fireEvent.click(redactBox());
    expect(redactBox().checked).toBe(false);
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    openDialog();
    expect(redactBox().checked).toBe(true);
  });

  it('closes when another session is selected', () => {
    const { rerender } = renderDetail(sessionDetail());
    openDialog();
    rerender(
      <TraceDetailView
        conv={summaryFromDetail(null, OTHER)}
        detail={sessionDetail()}
        loading={false}
        error={null}
        backHref="/"
        backLabel="Sessions"
        onBack={() => {}}
      />,
    );
    expect(dialog()).toBeNull();
  });
});

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
}

function installViewerFetch(detail: ConversationDetail) {
  vi.stubGlobal(
    'fetch',
    vi.fn((input: string | URL | Request) => {
      const url = String(input);
      if (url === `/api/v1/conversations/${detail.id}`) return Promise.resolve(jsonResponse(detail));
      if (url.startsWith('/api/v1/conversations?')) {
        return Promise.resolve(jsonResponse({ conversations: [], total_conversations: 0 }));
      }
      if (url.startsWith('/api/v1/metrics/conversations?')) return Promise.resolve(jsonResponse(metricsResponse()));
      if (url.startsWith('/api/v1/metrics/tokens')) {
        return Promise.resolve(jsonResponse({ interval_seconds: 10, points: [] }));
      }
      if (url === '/api/v1/history/agents') return Promise.resolve(jsonResponse({ agents: [] }));
      if (url === '/api/v1/history/offer') return Promise.resolve(jsonResponse({ offers: [] }));
      return Promise.resolve(jsonResponse({}));
    }),
  );
  vi.stubGlobal(
    'EventSource',
    class {
      onmessage = null;
      close() {}
    },
  );
}

describe('viewer shortcuts behind the dialog', () => {
  afterEach(() => {
    window.history.replaceState({}, '', '/');
  });

  it('does not leave the session when the search shortcut is pressed', async () => {
    window.history.replaceState({}, '', `/conversations/${ID}`);
    installViewerFetch(sessionDetail());
    await act(async () => {
      render(<App />);
    });
    await waitFor(() => expect(exportButton().disabled).toBe(false));
    openDialog();

    // Focus can fall back to the page; the window handler must still stand down.
    fireEvent.keyDown(window, { key: 'k', metaKey: true });
    expect(window.location.pathname).toBe(`/conversations/${ID}`);
    expect(dialog()?.open).toBe(true);

    // The same shortcut works again once the dialog is gone.
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    fireEvent.keyDown(window, { key: 'k', metaKey: true });
    await waitFor(() => expect(window.location.pathname).toBe('/'));
  });
});

// Synthetic values only.
const EMAIL = 'dev.person@example.test';
const LONG_PROMPT = Array.from({ length: 9 }, (_, i) => `Line ${i + 1} of the prompt`).join('\n');
const PREAMBLE = '<user_info>OS: private-host</user_info>';

interface Deferred<T> {
  promise: Promise<T>;
  resolve: (value: T) => void;
  reject: (error: Error) => void;
}

function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  let reject!: (error: Error) => void;
  const promise = new Promise<T>((done, fail) => {
    resolve = done;
    reject = fail;
  });
  return { promise, resolve, reject };
}

// The receiver's behaviour for these tests: replace the synthetic address.
function fakeRedact(init?: RequestInit): Response {
  const body = JSON.parse(String(init?.body)) as { messages: string[] };
  return jsonResponse({ messages: body.messages.map((m) => m.replaceAll(EMAIL, '[REDACTED:email]')) });
}

type RedactReply = (init?: RequestInit) => Promise<Response>;

function installRedact(...replies: RedactReply[]) {
  const calls: RequestInit[] = [];
  vi.stubGlobal(
    'fetch',
    vi.fn((input: string | URL | Request, init?: RequestInit) => {
      if (String(input) !== '/api/v1/transcripts:redact') return new Promise<Response>(() => {});
      calls.push(init ?? {});
      const reply = replies.shift() ?? ((i) => Promise.resolve(fakeRedact(i)));
      return reply(init);
    }),
  );
  return calls;
}

function multipartDetail(overrides: Partial<ConversationDetail> = {}): ConversationDetail {
  return sessionDetail({
    generations: [
      gen(
        'g1',
        0,
        [text('user', `${PREAMBLE}\n\nMail ${EMAIL} about the parser`)],
        [
          {
            role: 'assistant',
            parts: [
              { kind: 'text', text: 'First part.' },
              { kind: 'thinking', thinking: 'private reasoning' },
              { kind: 'text', text: `Second part for ${EMAIL}.` },
            ],
          },
        ],
      ),
    ],
    ...overrides,
  });
}

function preview() {
  return screen.queryByRole('textbox', { name: 'Markdown preview' }) as HTMLTextAreaElement | null;
}

function downloadMarkdownButton() {
  return screen.getByRole('button', { name: 'Download Markdown' }) as HTMLButtonElement;
}

// Opens the dialog and lets the redaction request settle.
async function openDialogSettled() {
  openMenu();
  const item = screen.getByRole('button', { name: 'Markdown transcript…' });
  await act(async () => {
    fireEvent.click(item);
  });
}

async function openReadyDialog() {
  await openDialogSettled();
  await waitFor(() => expect(preview()).not.toBeNull());
  return preview() as HTMLTextAreaElement;
}

describe('Markdown preview and download', () => {
  it('sends only the message strings and downloads exactly the redacted preview', async () => {
    const calls = installRedact();
    const downloads = captureDownloads();
    renderDetail(multipartDetail());
    const shown = await openReadyDialog();

    expect(calls).toHaveLength(1);
    const request = calls[0] as RequestInit;
    expect(request.method).toBe('POST');
    expect(request.redirect).toBe('error');
    expect(JSON.parse(String(request.body))).toEqual({
      messages: [`Mail ${EMAIL} about the parser`, `First part.\n\nSecond part for ${EMAIL}.`],
    });
    expect(String(request.body)).not.toContain(ID);

    expect(shown.readOnly).toBe(true);
    expect(shown.value).toContain('Mail [REDACTED:email] about the parser');
    expect(shown.value).toContain('First part.\n\nSecond part for [REDACTED:email].');
    expect(shown.value).not.toContain(EMAIL);
    expect(shown.value).not.toContain('private-host');
    expect(shown.value).not.toContain('private reasoning');

    fireEvent.click(downloadMarkdownButton());
    expect(downloads).toHaveLength(1);
    expect(downloads[0]?.name).toBe('transcript.md');
    expect(await downloads[0]?.blob.text()).toBe(shown.value);
    expect(dialog()).toBeNull();
    expect(document.activeElement).toBe(exportButton());
  });

  it('keeps the reviewed snapshot when a live update adds a turn', async () => {
    installRedact();
    const downloads = captureDownloads();
    const first = multipartDetail();
    const { rerender } = renderDetail(first);
    const reviewed = (await openReadyDialog()).value;

    const updated = {
      ...first,
      generations: [
        ...first.generations,
        gen('g2', 5, [text('user', 'A new turn')], [text('assistant', 'Late reply')]),
      ],
    };
    rerender(
      <TraceDetailView
        conv={summaryFromDetail(updated, ID)}
        detail={updated}
        loading={false}
        error={null}
        backHref="/"
        backLabel="Sessions"
        onBack={() => {}}
      />,
    );
    expect(preview()?.value).toBe(reviewed);

    fireEvent.click(redactBox());
    fireEvent.click(redactBox());
    await waitFor(() => expect(preview()?.value).toBe(reviewed));
    fireEvent.click(downloadMarkdownButton());
    const saved = await downloads[0]?.blob.text();
    expect(saved).toBe(reviewed);
    expect(saved).not.toContain('A new turn');
  });

  it('shows the original eligible text only after redaction is turned off', async () => {
    const calls = installRedact();
    const downloads = captureDownloads();
    renderDetail(multipartDetail());
    await openReadyDialog();

    fireEvent.click(redactBox());
    expect(calls).toHaveLength(1);
    const original = preview()?.value ?? '';
    expect(original).toContain(`Mail ${EMAIL} about the parser`);
    expect(original).not.toContain('private-host');
    expect(original).not.toContain('private reasoning');
    fireEvent.click(downloadMarkdownButton());
    expect(await downloads[0]?.blob.text()).toBe(original);

    await openReadyDialog();
    expect(redactBox().checked).toBe(true);
    expect(preview()?.value).not.toContain(EMAIL);
    expect(calls).toHaveLength(2);
  });

  it('disables download while the redaction is pending', async () => {
    const pending = deferred<Response>();
    installRedact(() => pending.promise);
    renderDetail(multipartDetail());
    await openDialogSettled();
    expect(within(dialog() as HTMLElement).getByRole('status').textContent).toBe('Redacting the transcript…');
    expect(downloadMarkdownButton().disabled).toBe(true);
    expect(preview()).toBeNull();
  });

  it.each([
    ['turning redaction off', () => fireEvent.click(redactBox()), true],
    ['closing the dialog', () => fireEvent.click(screen.getByRole('button', { name: 'Cancel' })), false],
    [
      'closing and reopening the dialog',
      () => {
        fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
        openDialog();
      },
      true,
    ],
  ])('ignores a redaction response that arrives after %s', async (_name, supersede, stillOpen) => {
    const late = deferred<Response>();
    let lateInit: RequestInit | undefined;
    installRedact((init) => {
      lateInit = init;
      return late.promise;
    });
    renderDetail(multipartDetail());
    await openDialogSettled();
    supersede();
    await act(async () => {});
    const before = preview()?.value;
    await act(async () => {
      late.resolve(jsonResponse({ messages: JSON.parse(String(lateInit?.body)).messages.map(() => 'stale') }));
    });
    expect(dialog() !== null).toBe(stillOpen);
    expect(preview()?.value).toBe(before);
    expect(preview()?.value ?? '').not.toContain('stale');
    expect(lateInit?.signal?.aborted).toBe(true);
  });

  it('ignores a redaction response that arrives after another session is selected', async () => {
    const late = deferred<Response>();
    installRedact(() => late.promise);
    const { rerender } = renderDetail(multipartDetail());
    await openDialogSettled();
    const other = { ...multipartDetail(), id: OTHER };
    rerender(
      <TraceDetailView
        conv={summaryFromDetail(other, OTHER)}
        detail={other}
        loading={false}
        error={null}
        backHref="/"
        backLabel="Sessions"
        onBack={() => {}}
      />,
    );
    await act(async () => {
      late.resolve(jsonResponse({ messages: ['stale', 'stale'] }));
    });
    expect(dialog()).toBeNull();
  });

  it.each([
    ['the receiver is unreachable', () => Promise.reject(new TypeError('Failed to fetch')), /Could not reach/, true],
    ['the receiver fails', () => Promise.resolve(jsonResponse({}, 503)), /HTTP 503/, true],
    [
      'the request is too large',
      () => Promise.resolve(new Response('body too large', { status: 413 })),
      /4 MiB/,
      false,
    ],
    ['the request is refused', () => Promise.resolve(new Response('invalid', { status: 400 })), /HTTP 400/, false],
    [
      'the result has the wrong length',
      () => Promise.resolve(jsonResponse({ messages: ['one'] })),
      /unexpected/,
      false,
    ],
    ['the result is not JSON', () => Promise.resolve(new Response('<html>', { status: 200 })), /unexpected/, false],
  ] satisfies [
    string,
    RedactReply,
    RegExp,
    boolean,
  ][])('explains the failure when %s and never shows the original text', async (_name, reply, message, transient) => {
    installRedact(reply);
    renderDetail(multipartDetail());
    await openDialogSettled();
    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toMatch(message);
    expect(preview()).toBeNull();
    expect(dialog()?.textContent).not.toContain(EMAIL);
    expect(downloadMarkdownButton().disabled).toBe(true);

    const retry = screen.queryByRole('button', { name: 'Try again' });
    expect(retry !== null).toBe(transient);
    if (!retry) return;
    await act(async () => {
      fireEvent.click(retry);
    });
    await waitFor(() => expect(preview()?.value).toContain('[REDACTED:email]'));
    expect(downloadMarkdownButton().disabled).toBe(false);
  });

  it.each([
    ['redacted', false],
    ['original', true],
  ])('explains a formatting failure in the %s preview without a retry', async (_name, turnOff) => {
    installRedact();
    renderDetail(multipartDetail());
    if (turnOff) {
      await openReadyDialog();
      formatting.fail = true;
      fireEvent.click(redactBox());
    } else {
      formatting.fail = true;
      await openDialogSettled();
    }
    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toMatch(/could not be formatted/);
    expect(preview()).toBeNull();
    expect(downloadMarkdownButton().disabled).toBe(true);
    expect(screen.queryByRole('button', { name: 'Try again' })).toBeNull();
  });

  // Rendering the large transcript takes most of the time, and CI runners are slow.
  it('previews a large reply with many backtick runs', { timeout: 20_000 }, async () => {
    installRedact();
    // Enough runs to overflow a spread argument list. The tilde fence makes the
    // transcript render one code block instead of 65,000 inline code spans.
    const reply = `~~~\n${'x`'.repeat(130_000)}\n~~~`;
    renderDetail(sessionDetail({ generations: [gen('g1', 0, [text('user', 'Go')], [text('assistant', reply)])] }));
    const shown = await openReadyDialog();
    expect(shown.value).toContain(reply);
    expect(downloadMarkdownButton().disabled).toBe(false);
  });

  it('points to JSON when the session has no eligible text, without a request', async () => {
    const calls = installRedact();
    renderDetail(
      sessionDetail({
        generations: [
          gen('g1', 0, [text('user', PREAMBLE)], [{ role: 'assistant', parts: [{ kind: 'thinking', thinking: 'x' }] }]),
        ],
      }),
    );
    await openDialogSettled();
    expect(within(dialog() as HTMLElement).getByRole('status').textContent).toMatch(
      /no prompt or agent reply.*Download JSON/,
    );
    expect(downloadMarkdownButton().disabled).toBe(true);
    expect(calls).toHaveLength(0);
    fireEvent.click(redactBox());
    expect(within(dialog() as HTMLElement).getByRole('status').textContent).toMatch(/Download JSON/);
  });

  it('leaves child output out of the request, including a tag-only child', async () => {
    const calls = installRedact();
    renderDetail(
      sessionDetail({
        generations: [
          gen('g1', 0, [text('user', 'Parent prompt')], [text('assistant', 'Parent reply')]),
          gen('c1', 2, [text('user', 'Child task')], [text('assistant', 'Child reply')], {
            parent_generation_ids: ['g1'],
          }),
        ],
        child_generation_ids: ['c1'],
      }),
    );
    await openReadyDialog();
    expect(JSON.parse(String(calls[0]?.body))).toEqual({ messages: ['Parent prompt', 'Parent reply'] });
  });
});

function stubClipboard(writeText: (text: string) => Promise<void>) {
  const spy = vi.fn(writeText);
  Object.defineProperty(navigator, 'clipboard', { value: { writeText: spy }, configurable: true });
  return spy;
}

describe('copying one message', () => {
  afterEach(() => {
    Object.defineProperty(navigator, 'clipboard', { value: undefined, configurable: true });
  });

  function copyDetail() {
    return sessionDetail({
      generations: [
        gen(
          'g1',
          0,
          [text('user', `${PREAMBLE}\n\n${LONG_PROMPT}`)],
          [
            {
              role: 'assistant',
              parts: [
                { kind: 'text', text: '## Plan\n\n- one' },
                { kind: 'tool_call', tool_call: { id: 'c1', name: 'read', input_json: { path: 'a.go' } } },
                { kind: 'text', text: '```go\nfunc a() {}\n```' },
              ],
            },
            text('assistant', `Mail ${EMAIL}`),
          ],
        ),
      ],
    });
  }

  it('copies the full clipped prompt without its preamble, and reports success only after the write', async () => {
    const write = deferred<void>();
    const writeText = stubClipboard(() => write.promise);
    renderDetail(copyDetail());
    expect(screen.getByText(/Show full message/)).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Copy prompt' }));
    expect(writeText).toHaveBeenCalledWith(LONG_PROMPT);
    expect(screen.queryByText('Copied')).toBeNull();
    await act(async () => {
      write.resolve();
    });
    expect(screen.getByText('Copied')).toBeTruthy();
  });

  it('copies each reply as its original Markdown, one control per message', async () => {
    const writeText = stubClipboard(() => Promise.resolve());
    renderDetail(copyDetail());
    const replies = screen.getAllByRole('button', { name: 'Copy reply' });
    expect(replies).toHaveLength(2);
    await act(async () => {
      fireEvent.click(replies[0] as HTMLElement);
    });
    expect(writeText).toHaveBeenLastCalledWith('## Plan\n\n- one\n\n```go\nfunc a() {}\n```');
    await act(async () => {
      fireEvent.click(replies[1] as HTMLElement);
    });
    expect(writeText).toHaveBeenLastCalledWith(`Mail ${EMAIL}`);
  });

  it('shows the same text for manual selection when the clipboard refuses', async () => {
    stubClipboard(() => Promise.reject(new Error('denied')));
    const outer = vi.fn();
    window.addEventListener('keydown', outer);
    renderDetail(copyDetail());
    const trigger = screen.getByRole('button', { name: 'Copy prompt' });
    await act(async () => {
      fireEvent.click(trigger);
    });
    const field = screen.getByRole('textbox', { name: 'Message text' }) as HTMLTextAreaElement;
    expect(field.value).toBe(LONG_PROMPT);
    expect(document.activeElement).toBe(field);
    expect(screen.queryByText('Copied')).toBeNull();

    fireEvent.keyDown(field, { key: 'Escape' });
    expect(screen.queryByRole('textbox', { name: 'Message text' })).toBeNull();
    expect(document.activeElement).toBe(trigger);
    expect(outer).not.toHaveBeenCalled();
    window.removeEventListener('keydown', outer);
  });
});

import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { App } from '../internal/local/web/src/app';
import type { MemoryNote } from '../internal/local/web/src/memory-api';
import { EMPTY_BUCKETS, memoryReceiver } from './fixtures';

const LABS = '/settings?tab=labs';
const API = '/api/v1/memories';
const POSTGRES = 'Integration tests use a Postgres container on port 5432.';
const PLAYWRIGHT = 'Playwright tests use Chromium.';
const SEAL = 'Build fails with E217 seal mismatch';
const GRAPHQL = 'GraphQL types come from the schema.';

async function open(path = '/memory', receiver = memoryReceiver()) {
  const fetchMock = vi.fn(receiver.fetch);
  vi.stubGlobal('fetch', fetchMock);
  vi.stubGlobal('EventSource', undefined);
  window.history.replaceState({}, '', path);
  await act(async () => {
    render(<App />);
  });
  const writes = () =>
    fetchMock.mock.calls.flatMap(([input, init]) =>
      init?.method && init.method !== 'GET' && input !== '/api/v1/config:preview'
        ? [[init.method, input, JSON.parse(String(init.body))]]
        : [],
    );
  // Mutations return {}. Only the subsequent list fetch carries the next
  // revision, text and counts; don't share objects with the rendered App.
  function nextChange(id: string, patch: Partial<MemoryNote> | null) {
    receiver.handle = (path) => {
      if (!path.startsWith(`${API}/${id}`)) return;
      receiver.notes = receiver.notes.flatMap((note) => {
        if (note.id !== id) return note;
        return patch ? { ...note, revision: note.revision + 1, ...patch } : [];
      });
      return Response.json({});
    };
  }
  return { receiver, fetchMock, writes, nextChange };
}

function cloudReceiver(patchDelay?: Promise<void>) {
  const receiver = memoryReceiver();
  receiver.enabled = false;
  const connection = {
    endpoint: 'https://a.example/ingest',
    otlpEndpoint: 'https://a.example/otlp',
    tenantId: 'tenant-a',
    token: '',
    tokenSet: true,
    tokenCleared: false,
    otlpHeaders: '',
    otlpHeadersSet: true,
    otlpHeadersCleared: false,
    localForward: true,
  };
  const fetch = receiver.fetch;
  receiver.fetch = async (input, init) => {
    if (init?.method === 'PATCH') await patchDelay;
    const response = await fetch(input, init);
    if (input !== '/api/v1/config') return response;
    const body = await response.json();
    Object.assign(body.settings, connection);
    return Response.json(body);
  };
  return { receiver, connection };
}

function nav() {
  return within(screen.getByRole('navigation'));
}

function card(firstLine: string) {
  return within(screen.getByRole('article', { name: firstLine }));
}

async function click(element: HTMLElement) {
  await act(async () => {
    fireEvent.click(element);
  });
}

function change(field: HTMLElement, value: string) {
  fireEvent.change(field, { target: { value } });
}

async function poll() {
  await act(async () => vi.advanceTimersByTimeAsync(30_000));
}

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  window.history.replaceState({}, '', '/');
});

describe('Memory in Settings › Labs', () => {
  it('patches just Memory and previews it alongside the still-unsaved Local tag', async () => {
    const receiver = memoryReceiver();
    receiver.enabled = false;
    const { writes } = await open('/settings?tab=local', receiver);
    change(screen.getByDisplayValue('billing'), 'storefront');
    await click(screen.getByRole('button', { name: /^Labs Experimental features/ }));
    expect(window.location.search).toBe('?tab=labs');
    expect(nav().queryByRole('link', { name: /^Memory/ })).toBeNull();
    expect(screen.queryByRole('switch', { name: 'Auto-approve suggestions' })).toBeNull();
    expect(screen.getByText(/retrieved notes to their model providers, even in Local only mode/i)).toBeTruthy();
    expect(screen.getByText(/verified linked Git worktrees/i)).toBeTruthy();
    await click(screen.getByRole('switch', { name: 'Memory', checked: false }));

    expect(writes()).toEqual([['PATCH', '/api/v1/config', { memory: true }]]);
    expect(receiver.tags).toEqual([{ key: 'team', value: 'billing' }]);
    expect(screen.getByText('Memory turned on. Saved to config.env.')).toBeTruthy();
    await click(
      screen.getByRole('switch', {
        name: 'Auto-approve suggestions',
        description: /all local projects.*pending suggestions.*approval/i,
        checked: false,
      }),
    );
    expect(writes().at(-1)).toEqual(['PATCH', '/api/v1/config', { memoryAutoApprove: true }]);
    expect(receiver.tags).toEqual([{ key: 'team', value: 'billing' }]);
    expect(screen.getByRole('switch', { name: 'Auto-approve suggestions', checked: true })).toBeTruthy();
    expect(screen.getByText('9 saved')).toBeTruthy();
    expect(screen.getByText('2 pending review')).toBeTruthy();
    expect(nav().getByLabelText('2 pending review').textContent).toBe('2');
    expect(
      nav()
        .getAllByRole('link')
        .map((link) => link.getAttribute('href')),
    ).toEqual(['/', '/analytics', '/security', '/memory', '/settings']);
    await waitFor(() => {
      expect(screen.getByText('AGENTO11Y_LABS_MEMORY').parentElement?.textContent).toBe('AGENTO11Y_LABS_MEMORY=true');
      expect(screen.getByText('AGENTO11Y_LABS_MEMORY_AUTO_APPROVE').parentElement?.textContent).toBe(
        'AGENTO11Y_LABS_MEMORY_AUTO_APPROVE=true',
      );
      expect(screen.getByText('AGENTO11Y_TAGS').parentElement?.textContent).toBe('AGENTO11Y_TAGS=team=storefront');
    });
    await click(screen.getByRole('button', { name: /^Local Tags/ }));
    expect(screen.getByDisplayValue('storefront')).toBeTruthy();
    expect(screen.getByText('Unsaved changes')).toBeTruthy();
    await click(screen.getByRole('button', { name: 'Reset' }));
    expect(screen.getByDisplayValue('billing')).toBeTruthy();
    await click(screen.getByRole('button', { name: /^Labs / }));
    await click(screen.getByRole('switch', { name: 'Memory', checked: true }));
    expect(writes().at(-1)).toEqual(['PATCH', '/api/v1/config', { memory: false }]);
    expect(screen.queryByRole('switch', { name: 'Auto-approve suggestions' })).toBeNull();
    expect(nav().queryByRole('link', { name: /^Memory/ })).toBeNull();
    expect(screen.queryByText('Unsaved changes')).toBeNull();
  });

  it.each([
    { endpoint: 'https://b.example/ingest', otlpEndpoint: 'https://b.example/otlp', tenantId: 'tenant-b' },
    { tenantId: 'tenant-b' },
    { otlpEndpoint: 'https://b.example/otlp' },
  ])('keeps the token with its original destination when the Memory patch reports %j', async (replacement) => {
    const { receiver, connection } = cloudReceiver();
    const { writes } = await open('/settings?tab=cloud', receiver);
    await click(screen.getByRole('button', { name: 'Edit connection' }));
    await click(screen.getByRole('button', { name: 'Reset' }));
    change(screen.getByPlaceholderText('new token, or blank to remove'), 'replacement-for-a');
    await click(screen.getByRole('button', { name: /^Local Tags/ }));
    change(screen.getByDisplayValue('billing'), 'storefront');
    await click(screen.getByRole('button', { name: /^Labs / }));
    Object.assign(connection, replacement);
    await click(screen.getByRole('switch', { name: 'Memory', checked: false }));
    await click(screen.getByRole('button', { name: 'Save to config.env' }));
    expect(writes()).toEqual([['PATCH', '/api/v1/config', { memory: true }]]);
    expect(screen.getByRole('alert').textContent).toContain('The saved Cloud connection changed');

    await click(screen.getByRole('button', { name: /^Cloud Ingest/ }));
    await click(screen.getByRole('button', { name: 'Edit connection' }));
    expect(screen.getByDisplayValue('https://a.example/ingest')).toBeTruthy();
    expect(screen.getByDisplayValue('https://a.example/otlp')).toBeTruthy();
    expect(screen.getByDisplayValue('tenant-a')).toBeTruthy();
    expect(screen.getByDisplayValue('replacement-for-a')).toBeTruthy();
    await click(screen.getByRole('button', { name: 'Use saved connection' }));
    expect(screen.queryByDisplayValue('replacement-for-a')).toBeNull();
    expect(screen.getByDisplayValue(connection.tenantId)).toBeTruthy();
    await click(screen.getByRole('button', { name: 'Save to config.env' }));
    expect(writes().at(-1)).toMatchObject([
      'PUT',
      '/api/v1/config',
      { settings: { ...connection, tags: [{ key: 'team', value: 'storefront' }], memory: true } },
    ]);
  });

  it('keeps an endpoint edit made during the Memory patch separate from saved credentials', async () => {
    vi.useFakeTimers();
    let finishPatch = () => {};
    const delay = new Promise<void>((resolve) => {
      finishPatch = resolve;
    });
    const { receiver, connection } = cloudReceiver(delay);
    const { writes } = await open(LABS, receiver);
    await click(screen.getByRole('switch', { name: 'Memory' }));
    await click(screen.getByRole('button', { name: /^Cloud Ingest/ }));
    await click(screen.getByRole('button', { name: 'Edit connection' }));
    change(screen.getByDisplayValue(connection.endpoint), 'https://a.example/new');
    connection.tenantId = 'tenant-b';
    await act(async () => finishPatch());
    expect(screen.getByDisplayValue('tenant-a')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Save to config.env' }).hasAttribute('disabled')).toBe(true);

    connection.endpoint = 'https://b.example/ingest';
    await poll();
    await click(screen.getByRole('button', { name: 'Local only' }));
    expect(writes().at(-1)).toMatchObject([
      'PUT',
      '/api/v1/config',
      { settings: { ...connection, localForward: false } },
    ]);
    expect(screen.getByDisplayValue('https://a.example/new')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Save to config.env' }).hasAttribute('disabled')).toBe(true);
  });

  it('keeps a replacement token pending when Memory changes on the same stack', async () => {
    const { receiver, connection } = cloudReceiver();
    const { writes } = await open('/settings?tab=cloud', receiver);
    await click(screen.getByRole('button', { name: 'Edit connection' }));
    await click(screen.getByRole('button', { name: 'Reset' }));
    change(screen.getByPlaceholderText('new token, or blank to remove'), 'replacement-for-a');
    await click(screen.getByRole('button', { name: /^Labs / }));
    await click(screen.getByRole('switch', { name: 'Memory' }));
    expect(writes()).toEqual([['PATCH', '/api/v1/config', { memory: true }]]);
    await click(screen.getByRole('button', { name: 'Save to config.env' }));
    expect(writes().at(-1)).toMatchObject([
      'PUT',
      '/api/v1/config',
      { settings: { ...connection, token: 'replacement-for-a', capture: 'metadata_only' } },
    ]);
  });

  it('leaves Memory off if the patch fails and allows a retry', async () => {
    const receiver = memoryReceiver((path, init) =>
      path === '/api/v1/config' && init.method === 'PATCH'
        ? new Response('config unavailable', { status: 503 })
        : undefined,
    );
    receiver.enabled = false;
    await open(LABS, receiver);
    await click(screen.getByRole('switch', { name: 'Memory' }));
    expect(screen.getByText('config unavailable')).toBeTruthy();
    expect(nav().queryByRole('link', { name: /^Memory/ })).toBeNull();
    expect(screen.queryByText('Unsaved changes')).toBeNull();
    receiver.handle = undefined;
    await click(screen.getByRole('switch', { name: 'Memory', checked: false }));
    expect(nav().getByLabelText('2 pending review')).toBeTruthy();
  });

  it('confirms auto-approval with the receiver and tracks changes while other edits are pending', async () => {
    vi.useFakeTimers();
    const { receiver, writes } = await open('/settings?tab=local');
    change(screen.getByDisplayValue('billing'), 'storefront');
    await click(screen.getByRole('button', { name: /^Labs / }));
    const toggle = (checked: boolean) => screen.getByRole('switch', { name: 'Auto-approve suggestions', checked });
    receiver.handle = (path, init) =>
      path === '/api/v1/config' && init.method === 'PATCH' ? Response.json({ settings: { memory: true } }) : undefined;
    await click(toggle(false));
    expect(screen.getByText(/could not confirm the Memory setting/i)).toBeTruthy();
    expect(toggle(false)).toBeTruthy();
    receiver.handle = undefined;
    receiver.autoApprove = true;
    await poll();
    await click(toggle(true));
    expect(writes().at(-1)).toEqual(['PATCH', '/api/v1/config', { memoryAutoApprove: false }]);
    expect(toggle(false)).toBeTruthy();
    expect(screen.getByText('AGENTO11Y_TAGS').parentElement?.textContent).toBe('AGENTO11Y_TAGS=team=storefront');
  });

  it('redirects a disabled deep link to Labs without requesting any notes', async () => {
    const receiver = memoryReceiver();
    receiver.enabled = false;
    const { fetchMock } = await open('/memory/', receiver);
    expect(window.location.pathname + window.location.search).toBe(LABS);
    expect(screen.getByRole('switch', { name: 'Memory', checked: false })).toBeTruthy();
    expect(nav().queryByRole('link', { name: /^Memory/ })).toBeNull();
    expect(fetchMock.mock.calls.some(([input]) => String(input).startsWith(API))).toBe(false);
  });

  it('hides Labs and Memory until experimental features are on', async () => {
    const receiver = memoryReceiver();
    receiver.labs = false;
    const notes = (fetchMock: ReturnType<typeof vi.fn>) =>
      fetchMock.mock.calls.some(([input]) => String(input).startsWith(API));
    const settings = await open(LABS, receiver);
    expect(window.location.pathname + window.location.search).toBe('/settings');
    expect(screen.queryByRole('button', { name: /^Labs / })).toBeNull();
    expect(screen.getByRole('button', { name: /^History / })).toBeTruthy();
    expect(nav().queryByRole('link', { name: /^Memory/ })).toBeNull();
    expect(notes(settings.fetchMock)).toBe(false);
    cleanup();
    const memory = await open('/memory', receiver);
    expect(window.location.pathname).toBe('/');
    expect(screen.queryByRole('heading', { name: 'Memory' })).toBeNull();
    expect(notes(memory.fetchMock)).toBe(false);
  });

  it('updates Labs and the badge on config polls, and redirects the open page on disable', async () => {
    vi.useFakeTimers();
    const { receiver } = await open(LABS);
    expect(screen.getByText('2 pending review')).toBeTruthy();
    receiver.notes = receiver.notes.filter((note) => note.id !== 'mem_01' && note.id !== 'mem_03');
    await poll();
    expect(screen.getByText('8 saved')).toBeTruthy();
    expect(screen.getByText('1 pending review')).toBeTruthy();
    await click(nav().getByRole('link', { name: /Memory 1 pending review/ }));
    expect(window.location.pathname).toBe('/memory');
    expect(screen.getByText(PLAYWRIGHT)).toBeTruthy();
    receiver.enabled = false;
    await poll();
    expect(window.location.pathname + window.location.search).toBe(LABS);
    expect(nav().queryByRole('link', { name: /^Memory/ })).toBeNull();
    expect(screen.queryByText(PLAYWRIGHT)).toBeNull();
  });
});

describe('Memory page', () => {
  it('opens the trailing-slash route with local storage, privacy, scope and retrieval evidence', async () => {
    await open('/memory/');
    expect(nav().getByRole('link', { name: /^Memory/, current: 'page' })).toBeTruthy();
    expect(screen.getByRole('heading', { name: 'Memory' })).toBeTruthy();
    expect(screen.getByText('Showing 4 of 9')).toBeTruthy();
    const help = screen.getByRole('complementary', { name: 'How memory works' });
    expect(help.textContent).toContain('/home/dev/.local/state/agento11y/local/conversations.db');
    expect(help.textContent).toContain('or a parent directory');
    expect(help.textContent).toMatch(/without review.*project context, not instructions/);
    expect(help.textContent).not.toMatch(/never forwarded/i);
    expect(help.textContent).toMatch(/model provider.*Full capture.*Cloud guards.*history imports.*does not delete/i);
    expect(screen.queryByText(/check for secrets/i)).toBeNull();
    expect(
      card(POSTGRES).getByRole('button', {
        name: 'Approve',
        description: /billing and its subdirectories.*verified linked Git worktrees/i,
      }),
    ).toBeTruthy();
    expect(
      card(SEAL)
        .getByRole('link', { name: /Retrieved by codex/i })
        .getAttribute('href'),
    ).toBe('/conversations/conv_billing_vat#gen_conv_billing_vat');
    expect(card(SEAL).getByText('ACME_RESEAL=1 tools/acme-check')).toBeTruthy();
    expect(card(SEAL).getByText(/verified linked Git worktrees/)).toBeTruthy();
    expect(card(PLAYWRIGHT).getByText(/unavailable/i)).toBeTruthy();
    expect(card(PLAYWRIGHT).queryByText(/worktrees/)).toBeNull();
    expect(card(GRAPHQL).queryByText(/worktrees/)).toBeNull();
    await click(screen.getByRole('link', { name: /Memory settings/i }));
    expect(window.location.pathname + window.location.search).toBe(LABS);
    await act(async () => window.history.back());
    expect(await screen.findByText(POSTGRES)).toBeTruthy();
  });

  it('opens the original generation and returns to Memory, preserving the search', async () => {
    const receiver = memoryReceiver((path) => {
      if (path !== '/api/v1/conversations/conv_billing_seal') return;
      return Response.json({
        id: 'conv_billing_seal',
        title: 'fix CI seal check on invoice-rounding',
        generations: [
          {
            generation_id: 'gen_conv_billing_seal',
            agent_name: 'claude-code',
            started_at: new Date().toISOString(),
            completed_at: new Date().toISOString(),
            duration_seconds: 1,
            input_tokens: 1,
            output_tokens: 1,
            total_tokens: 2,
            token_buckets: EMPTY_BUCKETS,
            input: [{ role: 'user', parts: [{ kind: 'text', text: 'Can you fix the CI check?' }] }],
            output: [{ role: 'assistant', parts: [{ kind: 'text', text: 'Resealed.' }] }],
          },
        ],
      });
    });
    await open('/memory', receiver);
    change(screen.getByRole('searchbox'), 'E217');
    const source = card(SEAL).getByRole('link', { name: 'View original session' });
    expect(source.getAttribute('href')).toBe('/conversations/conv_billing_seal#gen_conv_billing_seal');
    await click(source);
    expect(window.location.hash).toBe('#gen_conv_billing_seal');
    expect(screen.getByText('Resealed.')).toBeTruthy();
    await click(screen.getByRole('link', { name: 'Back to Memory' }));
    expect(await screen.findByDisplayValue('E217')).toBeTruthy();
    expect(window.location.pathname).toBe('/memory');
    expect(document.activeElement).toBe(screen.getByRole('article', { name: SEAL }));
    expect(screen.queryByText(GRAPHQL)).toBeNull();
  });

  it('says when the latest retrieval was of text that an edit replaced', async () => {
    const receiver = memoryReceiver();
    const seal = receiver.notes.find((note) => note.content.startsWith(SEAL));
    if (!seal?.retrievals) throw new Error('fixture has no retrieved seal note');
    seal.retrievals = seal.retrievals.map((ref) => ({ ...ref, earlier_version: true }));
    await open('/memory', receiver);
    expect(card(SEAL).getByRole('link', { name: /Retrieved by codex .*, before an edit$/i })).toBeTruthy();
  });

  it('sorts by retrieval or save time, expands the list and filters only saved notes', async () => {
    const { receiver, writes } = await open();
    expect(screen.queryByText('Local previews use port 8081.')).toBeNull();
    expect(screen.getByText(GRAPHQL)).toBeTruthy();
    await click(screen.getByRole('button', { name: 'Recently retrieved' }));
    await click(screen.getByRole('option', { name: 'Recently saved' }));
    expect(screen.queryByText(GRAPHQL)).toBeNull();
    expect(screen.getByText('Invoice dates use UTC.')).toBeTruthy();
    await click(screen.getByRole('button', { name: 'Show all' }));
    expect(screen.getAllByRole('article')).toHaveLength(receiver.notes.length);
    const search = screen.getByRole('searchbox');
    change(search, 'previewS 8081');
    expect(screen.getByText('Local previews use port 8081.')).toBeTruthy();
    change(search, 'acme_reseal');
    expect(screen.getByRole('article', { name: SEAL })).toBeTruthy();
    expect(screen.queryByText(GRAPHQL)).toBeNull();
    await click(screen.getByRole('button', { name: 'All directories' }));
    await click(screen.getByRole('option', { name: '/home/dev/projects/storefront' }));
    expect(screen.queryByRole('article', { name: SEAL })).toBeNull();
    expect(screen.getByText('No matching memories')).toBeTruthy();
    expect(screen.getByText(POSTGRES)).toBeTruthy();
    change(search, '');
    expect(screen.getByText(GRAPHQL)).toBeTruthy();
    expect(screen.queryByRole('article', { name: SEAL })).toBeNull();
    expect(writes()).toEqual([]);
  });

  it('distinguishes a retryable list error from first use and hides a zero badge', async () => {
    const receiver = memoryReceiver();
    receiver.notes = [];
    receiver.handle = (path) => (path === API ? new Response('memory unavailable', { status: 503 }) : undefined);
    await open('/memory', receiver);
    expect(screen.getByText(/could not load memories/i)).toBeTruthy();
    receiver.handle = undefined;
    await click(screen.getByRole('button', { name: 'Retry' }));
    expect(nav().getByRole('link', { name: 'Memory' }).textContent).toBe('Memory');
    expect(screen.getByText('Nothing pending review')).toBeTruthy();
    expect(screen.getByText('No saved memories yet')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Approve' })).toBeNull();
  });
});

describe('Memory review', () => {
  it('edits without approving, approves the new revision, then dismisses the last proposal', async () => {
    const { writes, nextChange } = await open();
    await click(card(POSTGRES).getByRole('button', { name: 'Edit' }));
    const content = 'The billing service uses a separate database for tests.';
    const form = within(screen.getByRole('form', { name: 'Edit memory' }));
    expect(form.getAllByRole('textbox')).toHaveLength(1);
    expect(form.getByText(/verified linked Git worktrees/)).toBeTruthy();
    change(form.getByLabelText('Note'), content);
    nextChange('mem_01', { content });
    await click(form.getByRole('button', { name: 'Save changes' }));
    expect(writes()).toEqual([['PATCH', `${API}/mem_01`, { revision: 1, content }]]);
    expect(nav().getByLabelText('2 pending review')).toBeTruthy();
    expect(card(content).getByText(content)).toBeTruthy();
    nextChange('mem_01', { status: 'saved', approved_at: new Date().toISOString() });
    await click(card(content).getByRole('button', { name: 'Approve' }));
    expect(nav().getByLabelText('1 pending review')).toBeTruthy();
    expect(screen.getByText('Showing 4 of 10')).toBeTruthy();
    nextChange('mem_02', null);
    await click(card(PLAYWRIGHT).getByRole('button', { name: 'Dismiss' }));
    expect(screen.queryByText(PLAYWRIGHT)).toBeNull();
    expect(nav().getByRole('link', { name: 'Memory' }).textContent).toBe('Memory');
    expect(writes().slice(1)).toEqual([
      ['POST', `${API}/mem_01:approve`, { revision: 2 }],
      ['POST', `${API}/mem_02:dismiss`, { revision: 1 }],
    ]);
  });

  it('renders legacy content as text and edits both parts in one note when they fit', async () => {
    const receiver = memoryReceiver();
    const problem = 'Local preview';
    const fix = '<img src="/image"> [open](https://example.com) <script>alert(1)</script>';
    const content = `${problem}\n\n${fix}`;
    receiver.notes = receiver.notes.slice(0, 1).map((note) => ({
      ...note,
      problem,
      fix,
      content,
      status: 'saved',
      worktrees: false,
    }));
    const { writes, nextChange } = await open('/memory', receiver);
    change(screen.getByRole('searchbox'), 'preview image');
    const article = screen.getByRole('article', { name: problem });
    expect(article.textContent).toContain(content);
    expect(article.querySelector('img, script, a[href="https://example.com"]')).toBeNull();
    await click(card(problem).getByRole('button', { name: 'Edit' }));
    const input = screen.getByLabelText<HTMLTextAreaElement>('Note');
    expect(input.value).toBe(content);
    const updated = 'Review the preview image before release.';
    change(input, updated);
    nextChange('mem_01', { content: updated, problem: undefined, fix: undefined });
    await click(screen.getByRole('button', { name: 'Save changes' }));
    expect(writes()).toEqual([['PATCH', `${API}/mem_01`, { revision: 1, content: updated }]]);
    expect(card(updated).queryByText(/worktrees/)).toBeNull();
  });

  it('keeps both fields editable for older notes over 8,192 UTF-8 bytes combined', async () => {
    const receiver = memoryReceiver();
    const problem = 'Legacy note';
    const fix = 'é'.repeat(4096);
    receiver.notes = receiver.notes.slice(0, 1).map((note) => ({
      ...note,
      problem,
      fix,
      content: `${problem}\n\n${fix}`,
      worktrees: false,
    }));
    const { writes, nextChange } = await open('/memory', receiver);
    await click(card(problem).getByRole('button', { name: 'Edit' }));
    expect(screen.getByLabelText<HTMLTextAreaElement>('Problem').value).toBe(problem);
    const input = screen.getByLabelText<HTMLTextAreaElement>('Fix');
    expect(input.value).toBe(fix);
    change(input, `${fix}x`);
    await click(screen.getByRole('button', { name: 'Save changes' }));
    expect(screen.getByRole('alert').textContent).toContain('8,192 bytes');
    expect(document.activeElement).toBe(input);
    expect(writes()).toEqual([]);
    change(input, fix);
    change(screen.getByLabelText('Problem'), 'Revised');
    nextChange('mem_01', { problem: 'Revised', content: `Revised\n\n${fix}` });
    await click(screen.getByRole('button', { name: 'Save changes' }));
    expect(writes()).toEqual([['PATCH', `${API}/mem_01`, { revision: 1, problem: 'Revised', fix }]]);
  });

  it('labels automatic approval by note even after the setting changes', async () => {
    vi.useFakeTimers();
    const receiver = memoryReceiver();
    receiver.autoApprove = true;
    receiver.notes = receiver.notes
      .filter((note) => note.status === 'saved')
      .map((note) => (note.id === 'mem_04' ? { ...note, auto_approved: true } : note));
    await open('/memory', receiver);
    expect(screen.getByText('Memory saves new suggestions automatically.')).toBeTruthy();
    receiver.autoApprove = false;
    await poll();
    expect(screen.getByText('Suggestions from agents appear here.')).toBeTruthy();
    expect(card('Storybook build runs out of memory').getByText(/approved automatically/)).toBeTruthy();
    expect(card(SEAL).getByText(/Saved by you/)).toBeTruthy();
    await click(screen.getByRole('button', { name: 'Show all' }));
    expect(card('Migrations fail: role "billing_app" does not exist').getByText(/approved by you/)).toBeTruthy();
  });

  it('offers renewal when a poll crosses the seven-day boundary', async () => {
    vi.useFakeTimers();
    const receiver = memoryReceiver();
    const expiry = new Date(Date.now() + 7 * 86_400_000 + 30_000).toISOString();
    receiver.notes = receiver.notes.map((note) => (note.id === 'mem_03' ? { ...note, expires_at: expiry } : note));
    await open('/memory', receiver);
    expect(card(SEAL).queryByRole('button', { name: 'Keep 90 more days' })).toBeNull();
    await poll();
    expect(card(SEAL).getByRole('button', { name: 'Keep 90 more days' })).toBeTruthy();
  });

  it('keeps the draft on a rejected saved edit and preserves expiry until explicit renewal', async () => {
    const { receiver, writes, nextChange } = await open();
    expect(screen.getAllByRole('button', { name: 'Keep 90 more days' })).toHaveLength(1);
    expect(card(GRAPHQL).getByText(/Expires in 6 days/)).toBeTruthy();
    await click(card(GRAPHQL).getByRole('button', { name: 'Edit' }));
    const draft = 'Run the code generator.';
    change(screen.getByLabelText('Note'), draft);
    receiver.handle = (path) =>
      path === `${API}/mem_06` ? new Response('remove secrets and email addresses', { status: 400 }) : undefined;
    await click(screen.getByRole('button', { name: 'Save changes' }));
    expect(screen.getByRole('alert').textContent).toMatch(/remove secrets and email addresses/i);
    expect(screen.getByDisplayValue(draft)).toBeTruthy();
    const content = `${GRAPHQL}\n\nRun \`pnpm codegen\` first.`;
    change(screen.getByLabelText('Note'), content);
    nextChange('mem_06', { content });
    await click(screen.getByRole('button', { name: 'Save changes' }));
    expect(writes().at(-1)).toEqual(['PATCH', `${API}/mem_06`, { revision: 1, content }]);
    expect(card(GRAPHQL).getByText(/Expires in 6 days/)).toBeTruthy();
    nextChange('mem_06', { expires_at: new Date(Date.now() + 90 * 86_400_000).toISOString() });
    await click(card(GRAPHQL).getByRole('button', { name: 'Keep 90 more days' }));
    expect(writes().at(-1)).toEqual(['POST', `${API}/mem_06:renew`, { revision: 2 }]);
    expect(card(GRAPHQL).getByText(/Expires in 90 days/)).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Keep 90 more days' })).toBeNull();
    nextChange('mem_06', null);
    await click(card(GRAPHQL).getByRole('button', { name: 'Delete' }));
    expect(writes().at(-1)).toEqual(['DELETE', `${API}/mem_06`, { revision: 3 }]);
    expect(screen.queryByRole('article', { name: GRAPHQL })).toBeNull();
    expect(screen.getByText('Showing 4 of 8')).toBeTruthy();
  });

  it('does not silently approve newer text after another viewer edits the proposal', async () => {
    const { receiver, writes } = await open();
    const content = 'Check which service owns the port first.';
    receiver.notes = receiver.notes.map((note) => (note.id === 'mem_01' ? { ...note, revision: 2, content } : note));
    receiver.handle = (path) =>
      path === `${API}/mem_01:approve` ? new Response('memory changed or expired', { status: 409 }) : undefined;
    await click(card(POSTGRES).getByRole('button', { name: 'Approve' }));
    expect(screen.getByText(/memory changed or expired/i)).toBeTruthy();
    expect(card(content).getByText(content)).toBeTruthy();
    expect(card(content).getByRole('button', { name: 'Approve' })).toBeTruthy();
    expect(writes()).toEqual([['POST', `${API}/mem_01:approve`, { revision: 1 }]]);
    expect(nav().getByLabelText('2 pending review')).toBeTruthy();
  });

  it('keeps a stale editor on its original revision across polls and restores focus on Escape', async () => {
    vi.useFakeTimers();
    const { receiver, writes } = await open();
    await click(card(POSTGRES).getByRole('button', { name: 'Edit' }));
    expect(document.activeElement).toBe(screen.getByLabelText('Note'));
    const content = 'My unsaved draft';
    change(screen.getByLabelText('Note'), content);
    const other = 'Other viewer’s edit';
    receiver.notes = receiver.notes.map((note) =>
      note.id === 'mem_01' ? { ...note, revision: 2, content: other } : note,
    );
    await poll();
    expect(screen.getByText(/memory changed or expired/i)).toBeTruthy();
    expect(screen.getByDisplayValue(content)).toBeTruthy();
    receiver.handle = (path) =>
      path === `${API}/mem_01` ? new Response('memory changed or expired', { status: 409 }) : undefined;
    await click(screen.getByRole('button', { name: 'Save changes' }));
    expect(writes()).toEqual([['PATCH', `${API}/mem_01`, { revision: 1, content }]]);
    fireEvent.keyDown(screen.getByDisplayValue(content), { key: 'Escape' });
    expect(card(other).getByText(other)).toBeTruthy();
    expect(document.activeElement).toBe(card(other).getByRole('button', { name: 'Edit' }));
  });
});

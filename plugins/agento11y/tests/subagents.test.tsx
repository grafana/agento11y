import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { TraceDetailView } from '../internal/local/web/src/detail';
import type { ConversationDetail, Generation } from '../internal/local/web/src/types';
import { EMPTY_BUCKETS, response, SUBAGENT_SAMPLE_PRICES, subagentSampleGenerations } from './fixtures';

const ID = 'sample-session';

beforeEach(() => {
  const stored = new Map([['sigil.modelPrices.v1', JSON.stringify({ at: Date.now(), map: SUBAGENT_SAMPLE_PRICES })]]);
  vi.stubGlobal('localStorage', {
    getItem: (key: string) => stored.get(key) ?? null,
    setItem: (key: string, value: string) => stored.set(key, value),
    removeItem: (key: string) => stored.delete(key),
  });
  vi.stubGlobal(
    'fetch',
    vi.fn(() => Promise.resolve(response({}))),
  );
  vi.stubGlobal('scrollTo', vi.fn());
  window.history.replaceState({}, '', `/conversations/${ID}`);
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  window.history.replaceState({}, '', '/');
});

function renderDetail(detail: ConversationDetail) {
  return render(
    <TraceDetailView
      conv={{ id: detail.id, agents: ['claude-code'], models: [] }}
      detail={detail}
      loading={false}
      error={null}
      backHref="/"
      backLabel="Sessions"
      onBack={() => {}}
    />,
  );
}

const sample = (): ConversationDetail => ({ id: ID, generations: subagentSampleGenerations() });

function chain(depth: number): ConversationDetail {
  const generations = Array.from(
    { length: depth + 1 },
    (_, index): Generation => ({
      generation_id: `g${index}`,
      agent_name: index ? `claude-code/agent${index}` : 'claude-code',
      parent_generation_ids: index ? [`g${index - 1}`] : [],
      model: 'claude-sonnet-4',
      started_at: '2026-01-01T00:00:00Z',
      completed_at: '2026-01-01T00:00:10Z',
      duration_seconds: 10,
      input_tokens: 0,
      output_tokens: 0,
      total_tokens: 0,
      token_buckets: { ...EMPTY_BUCKETS },
      input: index ? [] : [{ role: 'user', parts: [{ kind: 'text', text: 'Hello' }] }],
      output: [{ role: 'assistant', parts: [{ kind: 'text', text: 'Hi' }] }],
    }),
  );
  return { id: ID, generations };
}

function row(name: string) {
  return screen.getByRole('button', { name: new RegExp(`^${name}, `) });
}

function card(title: RegExp) {
  return screen.getByRole('button', { name: title });
}

describe('subagent profiler view', () => {
  it('offers the Subagents view only for a session with subagents', async () => {
    const { unmount } = renderDetail(chain(0));
    await act(async () => {});
    expect(screen.queryByRole('navigation', { name: 'Session view' })).toBeNull();
    unmount();

    renderDetail(sample());
    const group = await screen.findByRole('navigation', { name: 'Session view' });
    const links = within(group).getAllByRole('link');
    expect(links.map((link) => link.textContent)).toEqual(['Transcript', 'Subagents10']);
    expect(links[0]?.getAttribute('aria-current')).toBe('page');
    expect(links[1]?.getAttribute('href')).toBe(`/conversations/${ID}?view=subagents`);
  });

  it('keeps deep tree dots inside the same gutter on every row', async () => {
    window.history.replaceState({}, '', `/conversations/${ID}?view=subagents`);
    renderDetail(chain(6));
    const strip = await screen.findByRole('img', { name: /^Agents running over time/ });
    const deepest = row('agent6');
    const grid = deepest.style.gridTemplateColumns;
    expect(row('main').style.gridTemplateColumns).toBe(grid);
    expect(strip.parentElement?.style.gridTemplateColumns).toBe(grid);
    const dot = deepest.firstElementChild?.lastElementChild as HTMLElement;
    expect(Number.parseFloat(dot.style.left) + Number.parseFloat(dot.style.width)).toBeLessThanOrEqual(
      Number.parseFloat(grid),
    );
  });

  it('keeps separate breakdown rows for repeated reads of two versions of one file', async () => {
    const detail = chain(1);
    for (const gen of detail.generations) {
      const parts = ['first version', 'second version'].flatMap((content, index) => {
        const id = `${gen.generation_id}-${index}`;
        return [
          { kind: 'tool_call', tool_call: { id, name: 'Read', input_json: { file_path: 'a.go' } } },
          { kind: 'tool_result', tool_result: { tool_call_id: id, content } },
        ];
      });
      gen.output = [{ role: 'assistant', parts }];
    }
    const errors = vi.spyOn(console, 'error');
    window.history.replaceState({}, '', `/conversations/${ID}?view=subagents`);
    renderDetail(detail);
    const selected = await screen.findByRole('region', { name: 'SELECTED AGENT' });
    expect(within(selected).getAllByText('Read a.go')).toHaveLength(2);
    expect(errors.mock.calls.flat().join(' ')).not.toContain('same key');
  });

  it('switches to the profiler and back through the URL', async () => {
    renderDetail(sample());
    fireEvent.click(await screen.findByRole('link', { name: /^Subagents/ }));
    expect(window.location.search).toBe('?view=subagents');
    expect(screen.getByRole('heading', { name: 'Subagent profiler' })).toBeTruthy();
    expect(screen.getByRole('link', { name: /^Subagents/ }).getAttribute('aria-current')).toBe('page');
    expect(screen.queryByRole('region', { name: 'Estimated session cost' })).toBeNull();

    act(() => {
      window.history.back();
    });
    await waitFor(() => expect(screen.queryByRole('heading', { name: 'Subagent profiler' })).toBeNull());
    expect(screen.getByRole('link', { name: 'Transcript' }).getAttribute('aria-current')).toBe('page');
  });

  it('opens from a direct link with the stats, findings and the default selection', async () => {
    window.history.replaceState({}, '', `/conversations/${ID}?view=subagents`);
    renderDetail(sample());
    const stats = await screen.findByRole('region', { name: 'SESSION' });
    await waitFor(() => expect(stats.textContent).toContain('$6.71'));
    for (const text of ['18m 42s', 'agents · 10 subagents', 'levels of delegation', 'running at once · 2 working']) {
      expect(stats.textContent).toContain(text);
    }
    expect(stats.textContent).toContain('$0.76avoidable · 162.6k tokens');

    const findings = screen.getByRole('region', { name: 'WORTH A LOOK' });
    expect(findings.textContent).toContain('3 findings · pick one to highlight it');
    const cascade = card(/A three-level delegation cascade/);
    expect(cascade.textContent).toContain(
      'Refactor auth sessionshanded toRefactor auth session storehanded toRefactor session store',
    );
    expect(cascade.textContent).toContain(
      'Two general-purpose agents loaded context and re-read the same files, then passed the assignment on almost word for word. Only the third changed any code.',
    );
    expect(cascade.textContent).toContain('133.2k tokens$0.6429s before work began');
    expect(card(/One file, read by five agents/).textContent).toContain(
      'internal/auth/session.go was read 5 times and docs/architecture.md 2 times, all at the same revision.',
    );
    expect(card(/Two agents edited handler.go at once/).textContent).toContain(
      'The second edit came 38s later, from a copy read before the first, so it may have overwritten the first edit.',
    );
    for (const button of [cascade, card(/One file/), card(/Two agents edited/)]) {
      expect(button.getAttribute('aria-pressed')).toBe('false');
    }

    expect(
      screen.getByRole('img', { name: /^Agents running over time\. Peak: 5 running, 2 of them working\./ }),
    ).toBeTruthy();
    expect(row('Refactor auth session store').getAttribute('aria-pressed')).toBe('true');
    const selected = screen.getByRole('region', { name: 'SELECTED AGENT' });
    expect(selected.textContent).toContain('started by “Refactor auth sessions” at 3:04');
    expect(selected.textContent).toContain('Handed to “Refactor session store” at 3:19');
    expect(selected.textContent).toContain(
      '93% the same as the assignment it received. Only the highlighted words are new.',
    );
    expect(selected.textContent).toContain('The agents it started used another 353.6k tokens, not counted here.');
    expect(within(selected).getByText('Start').style.background).toBe('var(--diff-bg)');
  });

  it('highlights a finding, selects its run and clears the highlight', async () => {
    window.history.replaceState({}, '', `/conversations/${ID}?view=subagents`);
    renderDetail(sample());
    const edits = await screen.findByRole('button', { name: /Two agents edited handler.go at once/ });
    fireEvent.click(edits);
    expect(edits.getAttribute('aria-pressed')).toBe('true');
    expect(edits.textContent).toContain('Clear highlight');
    expect(row('Add session expiry errors').getAttribute('aria-pressed')).toBe('true');
    expect(row('Update API handlers').style.opacity).toBe('1');
    expect(row('Find session tests').style.opacity).toBe('0.3');
    expect(
      screen.getByRole('img', { name: 'Update API handlers edited pkg/api/handler.go at 15:41' }).getAttribute('title'),
    ).toBe('Update API handlers edited pkg/api/handler.go at 15:41');
    expect(screen.getByRole('region', { name: 'SELECTED AGENT' }).textContent).toContain(
      'It edited pkg/api/handler.go 38s after “Update API handlers” did, from a copy read before that edit.',
    );

    fireEvent.click(screen.getByRole('button', { name: 'Clear highlight' }));
    expect(edits.getAttribute('aria-pressed')).toBe('false');
    expect(row('Find session tests').style.opacity).toBe('1');
    expect(screen.queryByRole('button', { name: 'Clear highlight' })).toBeNull();

    fireEvent.click(row('main'));
    expect(row('main').getAttribute('aria-pressed')).toBe('true');
    const selected = screen.getByRole('region', { name: 'SELECTED AGENT' });
    expect(selected.textContent).toContain('Your request');
    expect(selected.textContent).toContain('Ran the session and started 8 subagents directly. Those started 2 more.');
  });
});

import { describe, expect, it } from 'vitest';
import {
  BlockedElement,
  buildTranscript,
  buildTranscriptMetrics,
  estimateSessionCost,
  MARKDOWN_OPTIONS,
  markdownURL,
  missingUsageNotice,
  promptWithoutPreamble,
  resultBody,
  SafeAnchor,
  splitPreamble,
  type TranscriptBlock,
  type TranscriptWorkBlock,
} from '../internal/local/web/src/detail';
import { conversationCostByModel, formatCost, sumTokenBuckets } from '../internal/local/web/src/formatters';
import { formatTranscript, transcriptMessages } from '../internal/local/web/src/transcript-export';
import type {
  ConversationDetail,
  Generation,
  Message,
  MessageRole,
  ModelPrices,
  Part,
  TokenBuckets,
} from '../internal/local/web/src/types';

// The transcript is derived, not stored: the daemon records generations, and
// the viewer folds them into turns, pairs each tool call with the result that
// answered it, and reports what failed. These scenarios are the ones the Go
// suite used to cover by running the viewer through Babel and a node vm, which
// is the harness this change removes.

const NO_TOKENS = { fresh_input: 0, cache_read: 0, cache_write: 0, output: 0, reasoning: 0 };

function message(role: MessageRole, parts: Part[]): Message {
  return { role, parts };
}

function callPart(id: string, name: string, input: Record<string, unknown> = {}): Part {
  return { kind: 'tool_call', tool_call: { id, name, input_json: input } };
}

function resultPart(id: string, name: string, content: string, isError = false): Part {
  return { kind: 'tool_result', tool_result: { tool_call_id: id, name, content_json: content, is_error: isError } };
}

function generation(id: string, input: Message[], output: Message[], overrides: Partial<Generation> = {}): Generation {
  const second = id === 'g1' ? '0' : '2';
  return {
    generation_id: id,
    agent_name: 'cursor',
    started_at: `2026-01-01T00:00:0${second}Z`,
    completed_at: `2026-01-01T00:00:0${id === 'g1' ? '1' : '3'}Z`,
    duration_seconds: 1,
    input,
    output,
    input_tokens: 0,
    output_tokens: 0,
    total_tokens: 0,
    token_buckets: { ...NO_TOKENS },
    parent_generation_ids: [],
    ...overrides,
  };
}

function userTurn(text = 'question'): Message[] {
  return [message('user', [{ kind: 'text', text }])];
}

function workBlocks(blocks: TranscriptBlock[]): TranscriptWorkBlock[] {
  return blocks.filter((block): block is TranscriptWorkBlock => block.kind === 'work');
}

function firstWork(blocks: TranscriptBlock[]): TranscriptWorkBlock {
  const block = workBlocks(blocks)[0];
  if (!block) throw new Error('no work block in the turn');
  return block;
}

function turnBlocks(steps: Generation[]): TranscriptBlock[] {
  const turns = buildTranscript(steps);
  const turn = turns[0];
  if (!turn) throw new Error('buildTranscript produced no turn');
  return turn.blocks;
}

describe('user turn boundaries', () => {
  it('keeps full-history model and tool steps in one user turn', () => {
    const steps: Generation[] = [];
    let input = userTurn('Investigate the alert');
    for (let index = 0; index < 20; index++) {
      const output = [
        message('assistant', [callPart(`call-${index}`, 'Read')]),
        message('tool', [resultPart(`call-${index}`, 'Read', `result ${index}`)]),
      ];
      steps.push(
        generation(`step-${index}`, input, output, {
          agent_name: 'investigator',
          started_at: new Date(Date.UTC(2026, 0, 1, 0, 0, index * 2)).toISOString(),
          completed_at: new Date(Date.UTC(2026, 0, 1, 0, 0, index * 2 + 1)).toISOString(),
          total_tokens: 10,
        }),
      );
      input = [...input, ...output];
    }
    const turns = buildTranscript(steps);
    expect(turns).toHaveLength(1);
    expect(turns[0]?.userText).toBe('Investigate the alert');
    expect(turns[0]?.genIds).toEqual(steps.map((step) => step.generation_id));
    expect(turns[0]?.toolCount).toBe(20);
    expect(buildTranscriptMetrics(steps, turns).totalTokens).toBe(200);
  });

  it.each(['A different follow-up', 'question'])('starts a turn for an appended user message: %s', (text) => {
    const first = generation('g1', userTurn(), [message('assistant', [{ kind: 'text', text: 'answer' }])]);
    const second = generation(
      'g2',
      [...(first.input || []), ...(first.output || []), ...userTurn(text)],
      [message('assistant', [callPart('follow-up', 'Read')])],
    );
    const third = generation(
      'g3',
      [...(second.input || []), ...(second.output || []), message('tool', [resultPart('follow-up', 'Read', 'done')])],
      [],
    );
    const turns = buildTranscript([first, second, third]);
    expect(turns.map((turn) => turn.userText)).toEqual(['question', text]);
    expect(turns.map((turn) => turn.genIds)).toEqual([['g1'], ['g2', 'g3']]);
  });

  it('does not deduplicate identical delta-only prompts', () => {
    const first = generation('g1', userTurn(), [message('assistant', [{ kind: 'text', text: 'answer' }])]);
    const second = generation('g2', userTurn(), []);
    expect(buildTranscript([first, second]).map((turn) => turn.userText)).toEqual(['question', 'question']);
  });

  it('shows the latest user message when the capture starts with existing history', () => {
    const step = generation(
      'g1',
      [
        ...userTurn('Old prompt'),
        message('assistant', [{ kind: 'text', text: 'Old answer' }]),
        ...userTurn('Current prompt'),
      ],
      [],
    );
    expect(buildTranscript([step])[0]?.userText).toBe('Current prompt');
  });

  it("does not mistake another agent's matching input for history", () => {
    const first = generation('g1', userTurn(), []);
    const second = generation('g2', [...userTurn(), message('assistant', [callPart('a', 'Read')])], [], {
      agent_name: 'other',
    });
    expect(buildTranscript([first, second])).toHaveLength(2);
  });
});

describe('pairing a tool call with its result', () => {
  it('pairs a call and a result recorded in the same generation', () => {
    const same = generation('g1', userTurn(), [
      message('assistant', [callPart('', 'Read'), resultPart('', 'Read', 'line 1\nline 2')]),
    ]);
    const row = firstWork(turnBlocks([same])).calls[0];
    expect(resultBody(row?.result)).toBe('line 1\nline 2');
    expect(resultBody(row?.result).split('\n')).toHaveLength(2);
    expect(row?.failed).toBe(false);
  });

  it('pairs a call with a result that arrives in the next generation', () => {
    const first = generation('g1', userTurn(), [message('assistant', [callPart('call-1', 'Read')])]);
    const second = generation(
      'g2',
      [message('tool', [resultPart('call-1', 'Read', 'done')])],
      [message('assistant', [{ kind: 'text', text: 'answer' }])],
    );
    const row = firstWork(turnBlocks([first, second])).calls[0];
    expect(resultBody(row?.result)).toBe('done');
  });

  it('leaves a call unanswered rather than inventing a result', () => {
    const final = generation('g1', userTurn(), [message('assistant', [callPart('call-final', 'Read')])]);
    const row = firstWork(turnBlocks([final])).calls[0];
    expect(row?.result).toBeNull();
    expect(row?.failed).toBe(false);
  });

  it('keeps two calls of the same name in the order their results arrived', () => {
    const sameName = generation('g1', userTurn(), [
      message('assistant', [
        callPart('', 'Read'),
        callPart('', 'Read'),
        resultPart('', 'Read', 'first'),
        resultPart('', 'Read', 'second'),
      ]),
    ]);
    expect(firstWork(turnBlocks([sameName])).calls.map((call) => resultBody(call.result))).toEqual(['first', 'second']);
  });

  it('does not reuse one result for a call repeated across generations', () => {
    const first = generation('g1', userTurn(), [message('assistant', [callPart('', 'weather')])]);
    const second = generation(
      'g2',
      [message('tool', [resultPart('', 'weather', 'first result')])],
      [message('assistant', [callPart('', 'weather')])],
    );
    const third = generation(
      'g3',
      [message('tool', [resultPart('', 'weather', 'second result')])],
      [message('assistant', [{ kind: 'text', text: 'answer' }])],
      { started_at: '2026-01-01T00:00:04Z', completed_at: '2026-01-01T00:00:05Z' },
    );
    const blocks = turnBlocks([first, second, third]);
    expect(
      blocks.flatMap((block) => (block.kind === 'work' ? block.calls : [])).map((call) => resultBody(call.result)),
    ).toEqual(['first result', 'second result']);
  });

  it('keeps every call of a long generation', () => {
    const large = generation('g1', userTurn(), [
      message(
        'assistant',
        Array.from({ length: 41 }, (_, index) => callPart(`call-${index}`, 'Read')),
      ),
    ]);
    expect(firstWork(turnBlocks([large])).calls).toHaveLength(41);
  });
});

describe('block layout', () => {
  it('orders the blocks the way the parts were recorded', () => {
    const mixed = generation('g1', userTurn(), [
      message('assistant', [
        { kind: 'text', text: 'before' },
        { kind: 'thinking', thinking: 'reason' },
        callPart('a', 'Read'),
        callPart('b', 'Grep'),
        { kind: 'text', text: 'after' },
      ]),
    ]);
    expect(turnBlocks([mixed]).map((block) => block.kind)).toEqual(['prose', 'reasoning', 'work', 'prose']);
  });

  // A generation that interleaves prose and tool calls splits into several work
  // blocks. Only the first one carries the generation's duration, so a merge
  // with the next generation's work adds that generation's time and nothing
  // more.
  it('charges a generation duration to one work block only', () => {
    const split = generation(
      'g1',
      userTurn(),
      [
        message('assistant', [
          callPart('a', 'Read'),
          { kind: 'text', text: 'middle' },
          callPart('b', 'Grep'),
          { kind: 'text', text: '' },
          callPart('c', 'Glob'),
        ]),
      ],
      { duration_seconds: 4 },
    );
    expect(turnBlocks([split]).map((block) => block.kind)).toEqual(['work', 'prose', 'work']);
    expect(workBlocks(turnBlocks([split])).map((block) => block.durationSec)).toEqual([4, 0]);

    const next = generation(
      'g2',
      [message('tool', [resultPart('c', 'Glob', 'done')])],
      [message('assistant', [callPart('d', 'Read')])],
      { duration_seconds: 3 },
    );
    expect(workBlocks(turnBlocks([split, next])).map((block) => block.durationSec)).toEqual([4, 3]);
  });
});

describe('failure accounting', () => {
  it('counts a tool result marked as an error', () => {
    const failed = generation('g1', userTurn(), [
      message('assistant', [callPart('failed-call', 'Shell'), resultPart('failed-call', 'Shell', 'bad', true)]),
    ]);
    const turns = buildTranscript([failed]);
    expect(turns[0]?.failedCount).toBe(1);
    expect(firstWork(turnBlocks([failed])).calls[0]?.failed).toBe(true);
  });

  it('renders a call error as its own block', () => {
    const callErrorOnly = generation('g1', userTurn(), [], { call_error: 'provider unavailable' });
    const turns = buildTranscript([callErrorOnly]);
    expect(turns[0]?.failedCount).toBe(1);
    const blocks = turnBlocks([callErrorOnly]);
    expect(blocks.map((block) => block.kind)).toEqual(['error']);
    expect(blocks[0]?.kind === 'error' && blocks[0].text).toBe('provider unavailable');
  });

  it('keeps a successful call successful when the generation later failed', () => {
    const gen = generation(
      'g1',
      userTurn(),
      [message('assistant', [callPart('successful-call', 'Read'), resultPart('successful-call', 'Read', 'ok')])],
      { call_error: 'model call failed' },
    );
    const blocks = turnBlocks([gen]);
    const row = firstWork(blocks).calls[0];
    expect(row?.failed).toBe(false);
    expect(resultBody(row?.result)).toBe('ok');
    const errorBlock = blocks.find((block) => block.kind === 'error');
    expect(errorBlock?.kind === 'error' && errorBlock.text).toBe('model call failed');
    expect(buildTranscript([gen])[0]?.failedCount).toBe(1);
  });

  it.each(['input', 'output', 'next'])('keeps both results when a call ID is reused (first result: %s)', (location) => {
    const agent = { agent_name: 'cursor/worker' };
    const call = () => message('assistant', [callPart('same', 'Bash')]);
    const failure = message('tool', [resultPart('same', 'Bash', 'failed', true)]);
    const blocks = turnBlocks([
      generation(
        'g1',
        location === 'input' ? [failure] : [],
        location === 'output' ? [call(), failure] : [call()],
        agent,
      ),
      generation('g2', location === 'next' ? [failure] : [], [call()], agent),
      generation('g3', [message('tool', [resultPart('same', 'Bash', 'done')])], [], agent),
    ]);
    const calls = workBlocks(blocks).flatMap((block) => block.calls);
    expect(calls.map((row) => [resultBody(row.result), row.failed])).toEqual([
      ['failed', true],
      ['done', false],
    ]);
  });

  it.each(['detached', 'linked', 'multi-step'])('isolates overlapping IDs with a %s call', (kind) => {
    const agent = { agent_name: 'cursor/worker' };
    const call = () => message('assistant', [callPart('same', 'Bash')]);
    const result = (text: string) => message('tool', [resultPart('same', 'Bash', text)]);
    const steps = [generation('g1', [], [call()], agent)];
    if (kind !== 'detached') {
      steps.push(generation('parent', [], [], kind === 'linked' ? {} : agent));
    }
    steps.push(
      generation('g2', [], [call()], { ...agent, parent_generation_ids: kind === 'detached' ? [] : ['parent'] }),
      generation('g3', [result('ambiguous one')], [], agent),
      generation('g4', [result('ambiguous two')], [], agent),
      generation('g5', [], [call()], agent),
      generation('g6', [result('later')], [], agent),
    );
    const work = workBlocks(turnBlocks(steps));
    const calls = work.flatMap((block) => [...block.calls, ...block.subruns.flatMap((run) => run.calls)]);
    expect(Object.fromEntries(calls.map((row) => [row.genId, row.result?.content_json]))).toStrictEqual({
      g1: undefined,
      g2: undefined,
      g5: 'later',
    });
  });

  it('reserves an earlier detached result before a linked call reuses its ID', () => {
    const agent = { agent_name: 'cursor/worker' };
    const call = () => message('assistant', [callPart('same', 'Bash')]);
    const result = (text: string) => message('tool', [resultPart('same', 'Bash', text)]);
    const work = workBlocks(
      turnBlocks([
        generation('g1', [], [call()], agent),
        generation('parent', [], []),
        generation('g2', [result('first')], [call()], { ...agent, parent_generation_ids: ['parent'] }),
        generation('g3', [result('linked')], [], { ...agent, parent_generation_ids: ['g2'] }),
        generation('g4', [result('other')], [], agent),
      ]),
    );
    const calls = work.flatMap((block) => [...block.calls, ...block.subruns.flatMap((run) => run.calls)]);
    expect(Object.fromEntries(calls.map((row) => [row.genId, row.result?.content_json]))).toEqual({
      g1: 'first',
      g2: 'linked',
    });
  });

  it('keeps interleaved orphan subagent results in their own runs', () => {
    const agent = { agent_name: 'cursor/worker' };
    const start = (id: string) => generation(id, [], [message('assistant', [callPart('same', 'Bash')])], agent);
    const finish = (id: string) =>
      generation(`${id}-end`, [message('tool', [resultPart('same', 'Bash', id)])], [], {
        ...agent,
        parent_generation_ids: [id],
      });
    const blocks = turnBlocks([start('a'), start('b'), finish('a'), finish('b')]);
    const calls = workBlocks(blocks).flatMap((block) => block.calls);
    expect(calls.map((call) => call.result?.content_json)).toEqual(['a', 'b']);
  });

  it('rolls a nested subagent failure up to the turn', () => {
    const parent = generation('g1', userTurn(), []);
    const child = generation('child', [], [], {
      agent_name: 'cursor/subagent',
      parent_generation_ids: ['g1'],
      started_at: '2026-01-01T00:00:02Z',
      completed_at: '2026-01-01T00:00:03Z',
    });
    const nested = generation('nested', [], [], {
      agent_name: 'cursor/nested',
      parent_generation_ids: ['child'],
      call_error: 'nested model call failed',
      started_at: '2026-01-01T00:00:04Z',
      completed_at: '2026-01-01T00:00:05Z',
    });
    const turns = buildTranscript([parent, child, nested]);
    expect(turns[0]?.failedCount).toBe(1);
    expect(firstWork(turnBlocks([parent, child, nested])).subruns[0]?.failedCount).toBe(1);
  });

  it('nests a subagent started by a subagent of the same type', () => {
    const at = (second: number) => `2026-01-01T00:00:${String(second).padStart(2, '0')}Z`;
    const step = (id: string, start: number, input: Message[], output: Message[], parent: string) =>
      generation(id, input, output, {
        agent_name: 'claude-code/general-purpose',
        parent_generation_ids: [parent],
        started_at: at(start),
        completed_at: at(start + 1),
      });
    const spawn = (id: string, prompt: string) =>
      message('assistant', [callPart(id, 'Agent', { description: id, prompt })]);
    const main = generation('g1', userTurn(), [spawn('outer', 'Refactor the store.')], { agent_name: 'claude-code' });
    const outer = step(
      'outer-1',
      2,
      userTurn('Refactor the store.'),
      [spawn('inner', 'Refactor the store now.')],
      'g1',
    );
    const inner = step('inner-1', 4, userTurn('Refactor the store now.'), [], 'outer-1');
    const outerNext = step('outer-2', 6, [message('tool', [resultPart('inner', 'Agent', 'done')])], [], 'outer-1');
    const [run] = firstWork(turnBlocks([main, outer, inner, outerNext])).subruns;
    expect(run?.gens.map((gen) => gen.generation_id)).toEqual(['outer-1', 'outer-2']);
    expect(run?.subruns.map((child) => child.gens.map((gen) => gen.generation_id))).toEqual([['inner-1']]);
  });
});

describe('transcript metrics', () => {
  it('reports usage as unavailable when no generation recorded tokens', () => {
    const same = generation('g1', userTurn(), [
      message('assistant', [callPart('', 'Read'), resultPart('', 'Read', 'line 1\nline 2')]),
    ]);
    const turns = buildTranscript([same]);
    const metrics = buildTranscriptMetrics([same], turns);
    expect(metrics.usageAvailable).toBe(false);
    expect(metrics.totalTokens).toBe(0);
  });

  it('sums the tokens of every generation', () => {
    const first = generation('g1', userTurn(), [message('assistant', [callPart('call-1', 'Read')])], {
      total_tokens: 120,
    });
    const second = generation('g2', [message('tool', [resultPart('call-1', 'Read', 'done')])], [], {
      total_tokens: 30,
    });
    const metrics = buildTranscriptMetrics([first, second], buildTranscript([first, second]));
    expect(metrics.usageAvailable).toBe(true);
    expect(metrics.totalTokens).toBe(150);
  });

  it('names the host in the missing-usage notice, and omits it when unknown', () => {
    expect(missingUsageNotice('cursor')).toBe(
      'No token usage was recorded for this cursor session, so token counts and cost are unavailable.',
    );
    expect(missingUsageNotice('')).toBe(
      'No token usage was recorded for this session, so token counts and cost are unavailable.',
    );
  });
});

describe('splitting the harness preamble off a prompt', () => {
  it('splits complete blocks at the head and leaves markup inside the prompt alone', () => {
    expect(splitPreamble('<user_info>A</user_info>\n<rules>B</rules>\nCompare <old> and <new>.')).toEqual({
      preamble: '<user_info>A</user_info>\n<rules>B</rules>\n',
      prompt: 'Compare <old> and <new>.',
    });
  });

  it('keeps a message that is only preamble as the prompt', () => {
    const only = '<user_info>A</user_info>\n<rules>B</rules>';
    expect(splitPreamble(only)).toEqual({ preamble: '', prompt: only });
  });

  it('handles a block with attributes, which is how pi records a skill', () => {
    const skill = '<skill name="plan" location="/x/y/SKILL.md">body</skill>';
    expect(splitPreamble(`${skill}\nfix rebase issues`)).toEqual({
      preamble: `${skill}\n`,
      prompt: 'fix rebase issues',
    });
    expect(splitPreamble(skill)).toEqual({ preamble: '', prompt: skill });
  });

  it('drops a preamble-only input for export while the display keeps it', () => {
    const only = '<user_info>A</user_info>\n<rules>B</rules>';
    expect(promptWithoutPreamble(only)).toBe('');
    expect(promptWithoutPreamble(`${only}\n\nCompare <old> and <new>.`)).toBe('Compare <old> and <new>.');
    expect(promptWithoutPreamble('Compare <old> and <new>.')).toBe('Compare <old> and <new>.');
  });
});

describe('Markdown transcript text', () => {
  const SESSION = '01a1b6bf-e6c8-7627-a64e-26fbc210f69f';
  const at = (second: number) => `2026-01-01T00:00:${String(second).padStart(2, '0')}Z`;
  function step(id: string, second: number, input: Message[], output: Message[], extra: Partial<Generation> = {}) {
    return generation(id, input, output, { started_at: at(second), completed_at: at(second + 1), ...extra });
  }
  function detailOf(generations: Generation[], extra: Partial<ConversationDetail> = {}): ConversationDetail {
    return { id: SESSION, title: 'Private title', generations, ...extra };
  }
  const text = (value: string): Part => ({ kind: 'text', text: value });

  it('keeps a repeated prompt once and joins the parts of one reply in order', () => {
    const prompt = message('user', [text('Fix the parser')]);
    const first = step('g1', 0, [prompt], [message('assistant', [text('Looking.'), callPart('c1', 'read')])]);
    const second = step(
      'g2',
      2,
      [
        prompt,
        message('assistant', [text('Looking.'), callPart('c1', 'read')]),
        message('tool', [resultPart('c1', 'read', 'file body')]),
      ],
      [message('assistant', [text('First part.'), callPart('c2', 'edit'), text('Second part.')])],
    );
    expect(transcriptMessages(detailOf([first, second]))).toEqual([
      { turn: 1, role: 'user', text: 'Fix the parser' },
      { turn: 1, role: 'assistant', text: 'Looking.' },
      { turn: 1, role: 'assistant', text: 'First part.\n\nSecond part.' },
    ]);
  });

  it('numbers turns and keeps speaker order across mixed roles', () => {
    const gens = [
      step(
        'g1',
        0,
        [message('user', [text('one')])],
        [message('assistant', [text('reply one')]), message('tool', [text('tool text')])],
      ),
      step(
        'g2',
        2,
        [message('user', [text('two')])],
        [message('user', [text('echoed input')]), message('assistant', [text('reply two')])],
      ),
    ];
    const messages = transcriptMessages(detailOf(gens));
    expect(messages).toEqual([
      { turn: 1, role: 'user', text: 'one' },
      { turn: 1, role: 'assistant', text: 'reply one' },
      { turn: 2, role: 'user', text: 'two' },
      { turn: 2, role: 'assistant', text: 'reply two' },
    ]);
    expect(formatTranscript(messages)).toBe(
      [
        '## Turn 1',
        '',
        '### You',
        '',
        '```text',
        'one',
        '```',
        '',
        '### Agent',
        '',
        '```text',
        'reply one',
        '```',
        '',
        '## Turn 2',
        '',
        '### You',
        '',
        '```text',
        'two',
        '```',
        '',
        '### Agent',
        '',
        '```text',
        'reply two',
        '```',
        '',
      ].join('\n'),
    );
  });

  it('excludes preambles, tools, reasoning, media, errors, children and session metadata', () => {
    const preamble = '<user_info>OS: secret-host</user_info>';
    const gens = [
      step('g1', 0, [message('user', [text(preamble)])], [message('assistant', [text('Hello.')])]),
      step(
        'g2',
        2,
        [message('user', [text(`${preamble}\n\nReal prompt`)])],
        [
          message('assistant', [
            { kind: 'thinking', thinking: 'private reasoning' },
            callPart('c1', 'bash', { command: 'cat secrets.env' }),
            { kind: 'media', text: 'media caption' },
            text('Answer.'),
          ]),
        ],
        { call_error: 'upstream exploded', thinking_enabled: true },
      ),
      step(
        'g3',
        3,
        [message('tool', [resultPart('c1', 'bash', 'tool output')])],
        [message('assistant', [text('After tools.')])],
      ),
      step('sub', 4, [message('user', [text('suffixed task')])], [message('assistant', [text('suffixed reply')])], {
        agent_name: 'cursor/explore',
        parent_generation_ids: ['g2'],
      }),
      step('tagged', 5, [message('user', [text('tag-only task')])], [message('assistant', [text('tag-only reply')])]),
    ];
    const messages = transcriptMessages(detailOf(gens, { child_generation_ids: ['tagged'] }));
    expect(messages).toEqual([
      { turn: 1, role: 'assistant', text: 'Hello.' },
      { turn: 2, role: 'user', text: 'Real prompt' },
      { turn: 2, role: 'assistant', text: 'Answer.' },
      { turn: 2, role: 'assistant', text: 'After tools.' },
    ]);
    const markdown = formatTranscript(messages);
    for (const leaked of [
      'secret-host',
      'private reasoning',
      'cat secrets.env',
      'media caption',
      'upstream exploded',
      'tool output',
      'suffixed',
      'tag-only',
      SESSION,
      'Private title',
      'g2',
    ]) {
      expect(markdown).not.toContain(leaked);
    }
  });

  it('returns nothing for a session without eligible text', () => {
    const gens = [
      step('g1', 0, [message('user', [text('<rules>only</rules>')])], [message('assistant', [callPart('c1', 'read')])]),
    ];
    expect(transcriptMessages(detailOf(gens))).toEqual([]);
    expect(transcriptMessages(null)).toEqual([]);
  });

  it('fences each body with a delimiter longer than any backtick run in it', () => {
    const reply = [
      'Use this:',
      '````ts',
      'const a = `x`;',
      '````',
      '<img src="https://example.test/x.png">',
      '![logo](https://example.test/logo.png)',
    ].join('\n');
    const messages = [
      { turn: 1, role: 'user' as const, text: '<script>alert(1)</script> ``` inline' },
      { turn: 1, role: 'assistant' as const, text: reply },
    ];
    const markdown = formatTranscript(messages);
    expect(markdown).toContain(`\`\`\`\`text\n<script>alert(1)</script> \`\`\` inline\n\`\`\`\`\n`);
    expect(markdown).toContain(`\`\`\`\`\`text\n${reply}\n\`\`\`\`\`\n`);
  });

  it('fences a body with more backtick runs than fit in one call', () => {
    const reply = `${'x`'.repeat(150_000)}\n\`\`\`\`\`\``;
    const markdown = formatTranscript([{ turn: 1, role: 'assistant', text: reply }]);
    expect(markdown).toContain(`\`\`\`\`\`\`\`text\n${reply}\n\`\`\`\`\`\`\`\n`);
  });

  it('lays out replacement texts in message order', () => {
    const messages = [
      { turn: 1, role: 'user' as const, text: 'mail a@example.test' },
      { turn: 1, role: 'assistant' as const, text: 'ok' },
    ];
    expect(formatTranscript(messages, ['mail [REDACTED]', 'ok'])).toContain('mail [REDACTED]');
    expect(() => formatTranscript(messages, ['only one'])).toThrow();
  });
});

// Agent prose is model output rendered as markdown, so a link target and a raw
// HTML tag are both attacker-controlled as far as the viewer is concerned.
describe('markdown safety', () => {
  it('passes relative and allowed-scheme targets through', () => {
    for (const relative of ['/panel', './notes.md', '../up', '#anchor', '?q=1']) {
      expect(markdownURL(relative)).toBe(relative);
    }
    expect(markdownURL('https://grafana.com/')).toBe('https://grafana.com/');
    expect(markdownURL('mailto:a@b.c')).toBe('mailto:a@b.c');
  });

  it('renders no href at all for a scheme that can run script or carry a payload', () => {
    for (const blocked of [
      'javascript:alert(1)',
      'JaVaScRiPt:alert(1)',
      'java\tscript:alert(1)',
      'java\nscript:alert(1)',
      'data:text/html;base64,PHNjcmlwdD4=',
      'vbscript:msgbox(1)',
      'file:///etc/passwd',
      '//evil.example.com',
      '\\\\evil.example.com',
      '',
      '   ',
    ]) {
      expect(markdownURL(blocked), `must not render href ${JSON.stringify(blocked)}`).toBeUndefined();
    }
  });

  it('parses no raw HTML and drops every remote-loading tag', () => {
    expect(MARKDOWN_OPTIONS.disableParsingRawHTML).toBe(true);
    const overrides = MARKDOWN_OPTIONS.overrides as Record<string, { component: unknown }>;
    for (const tag of ['script', 'iframe', 'img', 'style', 'object', 'embed', 'form', 'svg']) {
      expect(overrides[tag]?.component, `${tag} must be blocked`).toBe(BlockedElement);
    }
    expect(MARKDOWN_OPTIONS.overrides.a.component).toBe(SafeAnchor);
  });
});

describe('session cost estimate', () => {
  const PRICES: ModelPrices = {
    'costly-model': { input: 10, output: 20, cache_read: 1, cache_write: 12.5 },
    'a-cheap': { input: 1, output: 1 },
    'z-pricey': { input: 100, output: 100 },
    free: { input: 0, output: 0 },
  };
  const T0 = Date.UTC(2026, 0, 1);

  // A prompt opens a turn; null continues the current one.
  function costGen(
    id: string,
    startSec: number,
    endSec: number,
    prompt: string | null,
    tokens: Partial<TokenBuckets>,
    overrides: Partial<Generation> = {},
  ): Generation {
    const token_buckets = { ...NO_TOKENS, ...tokens };
    return generation(id, prompt ? userTurn(prompt) : [message('tool', [resultPart(`c-${id}`, 'bash', 'ok')])], [], {
      model: 'costly-model',
      started_at: new Date(T0 + startSec * 1000).toISOString(),
      completed_at: new Date(T0 + endSec * 1000).toISOString(),
      token_buckets,
      total_tokens: sumTokenBuckets(token_buckets),
      ...overrides,
    });
  }

  function estimate(steps: Generation[], prices: ModelPrices | null = PRICES) {
    const turns = buildTranscript(steps);
    const cost = estimateSessionCost(turns, prices);
    return { turns, cost, turnCost: (index: number) => cost.turns.get(turns[index]?.startGenId ?? '') };
  }

  it('prices all five token types per generation at its own model', () => {
    const { cost } = estimate([
      costGen('g1', 0, 10, 'first', {
        fresh_input: 1e6,
        cache_read: 2e6,
        cache_write: 1e6,
        output: 1e6,
        reasoning: 5e5,
      }),
      costGen('g2', 20, 30, 'second', { fresh_input: 1e6, output: 1e6 }, { model: 'a-cheap' }),
    ]);
    expect(cost.session.tokens).toEqual({
      fresh_input: 2e6,
      cache_read: 2e6,
      cache_write: 1e6,
      output: 2e6,
      reasoning: 5e5,
    });
    expect(cost.session.costs).toEqual({
      fresh_input: 11,
      cache_read: 2,
      cache_write: 12.5,
      output: 21,
      reasoning: 10,
    });
    expect(cost.session.value).toBe(56.5);
    expect(cost.session.complete).toBe(true);
  });

  it('agrees with the Sessions row for the $101 mixed-model session', () => {
    const steps = [
      costGen('g1', 0, 10, 'first', { fresh_input: 1e6 }, { model: 'a-cheap' }),
      costGen('g2', 20, 30, 'second', { fresh_input: 1e6 }, { model: 'z-pricey' }),
    ];
    const { cost, turnCost } = estimate(steps);
    const row = conversationCostByModel(
      {
        models: ['a-cheap', 'z-pricey'],
        token_buckets: { ...NO_TOKENS, fresh_input: 2e6 },
        token_buckets_by_model: {
          'a-cheap': { ...NO_TOKENS, fresh_input: 1e6 },
          'z-pricey': { ...NO_TOKENS, fresh_input: 1e6 },
        },
      },
      PRICES,
    );
    expect(cost.session.value).toBe(101);
    expect(cost.session.value).toBe(row);
    expect(turnCost(0)?.value).toBe(1);
    expect(turnCost(1)?.value).toBe(100);
  });

  it('counts nested subagents once and ranks a short expensive turn above a slow one', () => {
    const steps = [
      costGen('g1', 0, 600, 'slow and cheap', { fresh_input: 1000 }),
      costGen('g2', 700, 720, 'short with a subagent', { fresh_input: 1000 }),
      costGen('s1', 701, 710, null, { output: 1e5 }, { agent_name: 'cursor/explore', parent_generation_ids: ['g2'] }),
      costGen(
        's2',
        702,
        708,
        null,
        { cache_read: 1e6 },
        { agent_name: 'cursor/nested', parent_generation_ids: ['s1'] },
      ),
    ];
    const { turns, cost, turnCost } = estimate(steps);
    expect(turns.map((turn) => turn.durationSec)).toEqual([600, 20]);
    expect(turns[1]?.gens.map((gen) => gen.generation_id).sort()).toEqual(['g2', 's1', 's2']);
    expect(turnCost(1)?.tokens).toEqual({ ...NO_TOKENS, fresh_input: 1000, output: 1e5, cache_read: 1e6 });
    expect(turnCost(1)?.value).toBeCloseTo(0.01 + 2 + 1);
    expect(cost.top?.startGenId).toBe('g2');
    expect(sumTokenBuckets(cost.session.tokens)).toBe(steps.reduce((sum, gen) => sum + gen.total_tokens, 0));
  });

  it('breaks a tie for the most expensive turn by the earliest turn', () => {
    const { cost } = estimate([
      costGen('g1', 0, 10, 'first', { fresh_input: 1e6 }),
      costGen('g2', 20, 30, 'second', { fresh_input: 1e6 }),
    ]);
    expect(cost.top?.startGenId).toBe('g1');
  });

  it('sums sub-cent amounts unrounded', () => {
    const { cost, turnCost } = estimate([
      costGen('g1', 0, 10, 'first', { fresh_input: 300 }, { model: 'a-cheap' }),
      costGen('g2', 20, 30, 'second', { fresh_input: 400 }, { model: 'a-cheap' }),
    ]);
    expect(turnCost(0)?.value).toBeCloseTo(0.0003, 10);
    expect(cost.session.value).toBeCloseTo(0.0007, 10);
    expect(formatCost(cost.session.value)).toBe('<$0.01');
    expect(cost.top?.startGenId).toBe('g2');
  });

  it('leaves the estimate unavailable when no usage was recorded', () => {
    const { cost } = estimate([costGen('g1', 0, 10, 'first', {})]);
    expect(cost.session).toMatchObject({ hasUsage: false, value: null, complete: false, unsplitTokens: 0 });
    expect(cost.top).toBeNull();
  });

  it('does not split a total recorded without token types', () => {
    const { cost, turnCost } = estimate([
      costGen('g1', 0, 10, 'first', {}, { total_tokens: 4200 }),
      costGen('g2', 20, 30, 'second', { fresh_input: 1e6 }),
    ]);
    expect(turnCost(0)).toMatchObject({ hasUsage: true, value: null, complete: false, unsplitTokens: 4200 });
    expect(cost.session).toMatchObject({ value: 10, complete: false, unsplitTokens: 4200 });
    expect(sumTokenBuckets(cost.session.tokens)).toBe(1e6);
    expect(cost.top).toBeNull();
  });

  it('keeps unpriced token counts out of a partial subtotal', () => {
    const { cost, turnCost } = estimate([
      costGen('g1', 0, 10, 'first', { fresh_input: 1e6 }),
      costGen('g2', 20, 30, 'second', { fresh_input: 2e6 }, { model: 'mystery-model' }),
    ]);
    expect(turnCost(1)).toMatchObject({ value: null, complete: false, unpricedModels: ['mystery-model'] });
    expect(cost.session).toMatchObject({ value: 10, complete: false, unpricedModels: ['mystery-model'] });
    expect(cost.session.tokens.fresh_input).toBe(3e6);
    expect(cost.session.pricedTokens.fresh_input).toBe(1e6);
    expect(cost.top).toBeNull();
  });

  it('reports $0 for usage at a zero rate without a most expensive turn', () => {
    const { cost } = estimate([costGen('g1', 0, 10, 'first', { fresh_input: 1e6, output: 5 }, { model: 'free' })]);
    expect(cost.session).toMatchObject({ value: 0, complete: true });
    expect(formatCost(cost.session.value)).toBe('$0');
    expect(cost.top).toBeNull();
  });

  it('uses bundled rates without a catalog and leaves unsupported models unpriced', () => {
    const { cost } = estimate(
      [
        costGen('g1', 0, 10, 'first', { fresh_input: 1e6 }, { model: 'claude-sonnet-4-5' }),
        costGen('g2', 20, 30, 'second', { fresh_input: 1e6 }, { model: 'costly-model' }),
      ],
      null,
    );
    expect(cost.session).toMatchObject({ value: 3, complete: false, unpricedModels: ['costly-model'] });
  });
});

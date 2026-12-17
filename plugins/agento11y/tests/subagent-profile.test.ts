import { describe, expect, it } from 'vitest';
import {
  buildTranscript,
  formatEstimate,
  resultBody,
  spawnCall,
  spawnedWith,
  toolCallArgs,
} from '../internal/local/web/src/detail';
import { formatCostEstimate, formatDuration, formatTokens, shortModel } from '../internal/local/web/src/formatters';
import { agentShort } from '../internal/local/web/src/shell';
import {
  type BreakdownTone,
  buildSubagentProfile,
  clock,
  defaultSelection,
  estimateLabelPx,
  type Focus,
  findingSelection,
  focusRuns,
  markerLit,
  type ProfileRun,
  placeLabel,
  type RunRole,
  runAriaLabel,
  runMarkers,
  runTip,
  runVerdict,
  type SubagentProfile,
  timelineTicks,
  tokenBreakdown,
  treeGuides,
  wordDiff,
} from '../internal/local/web/src/subagent-profile';
import type { Generation, Part, ToolResult } from '../internal/local/web/src/types';
import { EMPTY_BUCKETS, SUBAGENT_SAMPLE_PRICES, subagentSampleGenerations } from './fixtures';
import expectedSource from './testdata/subagent-profiler-view-model.json?raw';

interface ExpectedRow {
  name: string;
  solid: string;
  left: string;
  width: string;
  works: Array<{ left: string; width: string }>;
  wall: string;
  labLeft: string;
  labWidth: string;
  labShift: string;
  guides: Array<{ left: string; top: string; height: string; width: string }>;
  dotLeft: string;
  marks: Array<{ left: string; label: string }>;
  tip: string;
  tok: string;
  tokW: string;
  cost: string;
  aria: string;
}

interface ExpectedPanel {
  name: string;
  agent: string;
  model: string;
  depth: number;
  swatch: string;
  isPass: boolean;
  hasDup: boolean;
  hasEdit: boolean;
  ran: string;
  wall: string;
  own: string;
  total: string;
  cost: string;
  prompt: string;
  handoffText: string;
  handoffChanged: string[];
  simLabel: string;
  verdict: string;
  breakdown: Array<{ label: string; value: string; share: string; bar: string; color: string }>;
}

interface Expected {
  stats: Record<string, string | number>;
  findings: Record<string, string | number>;
  ticks: Array<{ left: string; label: string }>;
  segments: Array<{ left: string; width: string; workH: string; waitH: string; label: string }>;
  rows: ExpectedRow[];
  focus: Record<'cascade' | 'reads' | 'edits', Array<{ name: string; bg: string; opacity: number; marks: number[] }>>;
  panels: ExpectedPanel[];
}

const expected = JSON.parse(expectedSource) as Expected;

// The design rendered the track 1000px wide.
const DESIGN_TRACK_PX = 1000;

const ROLE_BY_SOLID: Record<string, RunRole> = {
  'var(--role-main)': 'main',
  'var(--viz-blue)': 'explore',
  'var(--viz-green)': 'work',
  'var(--viz-orange)': 'pass',
};

const TONE_BY_COLOR: Record<string, BreakdownTone> = {
  'var(--tool-neutral)': 'context',
  'var(--warning-main)': 'repeat',
  'var(--error-text)': 'edit',
  'var(--fg3)': 'tool',
};

const pct = (fraction: number) => `${(fraction * 100).toFixed(3)}%`;
const px = (value: number) => `${value}px`;

function sampleProfile(steps: Generation[] = subagentSampleGenerations()): SubagentProfile {
  const profile = buildSubagentProfile(steps, buildTranscript(steps), SUBAGENT_SAMPLE_PRICES);
  if (!profile) throw new Error('the sample session has subagents');
  return profile;
}

function run(profile: SubagentProfile, name: string): ProfileRun {
  const found = profile.runs.find((item) => item.name === name);
  if (!found) throw new Error(`no run named ${name}`);
  return found;
}

describe('subagent profile of the design sample', () => {
  const profile = sampleProfile();

  it('lists the runs in tree order with their roles, depths and the pass-through set', () => {
    expect(profile.runs.map((item) => item.name)).toEqual(expected.rows.map((row) => row.name));
    expect(profile.runs.map((item) => item.role)).toEqual(expected.rows.map((row) => ROLE_BY_SOLID[row.solid]));
    expect(profile.runs.filter((item) => item.passThrough).map((item) => item.name)).toEqual([
      'Refactor auth sessions',
      'Refactor auth session store',
    ]);
    expect(run(profile, 'Refactor session store').parent?.name).toBe('Refactor auth session store');
  });

  it('matches the session stats', () => {
    const { stats } = expected;
    expect(formatDuration(profile.span)).toBe(stats.elapsed);
    expect(profile.runs.length).toBe(stats.agents);
    expect(profile.runs.length - 1).toBe(stats.subagents);
    expect(profile.depth).toBe(stats.depth);
    expect(profile.peak).toEqual({ alive: 5, working: 2 });
    expect(profile.peak.alive).toBe(stats.peak);
    expect(profile.peak.working).toBe(stats.peakWorking);
    expect(formatTokens(profile.tokens)).toBe(stats.tokens);
    expect(formatEstimate(profile.cost)).toBe(stats.cost);
    expect(formatTokens(profile.avoidable.tokens)).toBe(stats.avoidTok);
    expect(formatCostEstimate(profile.avoidable.cost)).toBe(stats.avoidCost);
  });

  it('finds the delegation cascade', () => {
    const { findings } = expected;
    expect(profile.delegation).toHaveLength(1);
    const [chain] = profile.delegation;
    expect(chain?.passes.map((item) => item.name)).toEqual(['Refactor auth sessions', 'Refactor auth session store']);
    expect(chain?.worker.name).toBe('Refactor session store');
    expect(formatTokens(chain?.tokens)).toBe(findings.cascadeTok);
    expect(formatCostEstimate(chain?.cost ?? { value: null, complete: false })).toBe(findings.cascadeCost);
    expect(formatDuration(chain?.delay)).toBe(findings.cascadeDelay);
  });

  it('finds the identical reads', () => {
    const { findings } = expected;
    const reads = profile.reads;
    expect(reads?.files).toEqual([
      { path: 'internal/auth/session.go', reads: findings.sessionReaders, runs: 5 },
      { path: 'docs/architecture.md', reads: findings.archReaders, runs: 2 },
    ]);
    expect(formatTokens(reads?.tokens)).toBe(findings.redTok);
    expect(formatCostEstimate(reads?.cost ?? { value: null, complete: false })).toBe(findings.redCost);
    expect(reads?.agents).toBe(findings.dupAgents);
  });

  it('finds the same-file edit pair', () => {
    const { findings } = expected;
    expect(profile.edits?.pairs).toHaveLength(1);
    const [pair] = profile.edits?.pairs || [];
    expect(pair?.path).toBe('pkg/api/handler.go');
    expect(pair?.first.run.name).toBe('Update API handlers');
    expect(pair?.second.run.name).toBe('Add session expiry errors');
    expect(pair?.stale).toBe(true);
    expect(clock(pair?.first.call.at ?? 0)).toBe(findings.editA);
    expect(clock(pair?.second.call.at ?? 0)).toBe(findings.editB);
    expect(formatDuration((pair?.second.call.at ?? 0) - (pair?.first.call.at ?? 0))).toBe(findings.editGap);
  });

  it('matches the ticks and the running-at-once strip', () => {
    expect(
      timelineTicks(profile.span).map((tick) => ({ left: pct(tick.at / profile.span), label: tick.label })),
    ).toEqual(expected.ticks);
    expect(
      profile.segments.map((segment) => ({
        left: pct(segment.start / profile.span),
        width: pct((segment.end - segment.start) / profile.span),
        workH: px(segment.working * 4),
        waitH: px((segment.alive - segment.working) * 4),
        label: `${clock(segment.start)} to ${clock(segment.end)}: ${segment.alive} running, ${segment.working} working`,
      })),
    ).toEqual(expected.segments);
  });

  it('matches every timeline row', () => {
    const maxOwn = Math.max(...profile.runs.map((item) => item.ownTokens));
    profile.runs.forEach((item, index) => {
      const row = expected.rows[index] as ExpectedRow;
      const wall = formatDuration(item.end - item.start);
      const place = placeLabel(item, profile.span, DESIGN_TRACK_PX, estimateLabelPx(item.name, wall));
      const { guides, dot } = treeGuides(item);
      expect({
        name: item.name,
        left: pct(item.start / profile.span),
        width: pct((item.end - item.start) / profile.span),
        works: item.working.map(([start, end]) => ({
          left: pct(start / profile.span),
          width: pct((end - start) / profile.span),
        })),
        wall,
        labLeft: pct(place.at / profile.span),
        labWidth: place.width == null ? 'auto' : pct(place.width / profile.span),
        labShift: place.before ? 'translateX(-100%)' : 'none',
        guides: guides.map((line) => ({
          left: px(line.left),
          top: px(line.top),
          height: px(line.height),
          width: px(line.width),
        })),
        dotLeft: px(dot),
        marks: runMarkers(item, profile).map((marker) => ({
          left: pct(marker.at / profile.span),
          label: marker.label,
        })),
        tip: runTip(item),
        tok: formatTokens(item.ownTokens),
        tokW: pct(item.ownTokens / maxOwn),
        cost: formatEstimate(item.cost),
        aria: runAriaLabel(item),
      }).toEqual({
        name: row.name,
        left: row.left,
        width: row.width,
        works: row.works,
        wall: row.wall,
        labLeft: row.labLeft,
        labWidth: row.labWidth,
        labShift: row.labShift,
        guides: row.guides,
        dotLeft: row.dotLeft,
        marks: row.marks,
        tip: row.tip,
        tok: row.tok,
        tokW: row.tokW,
        cost: row.cost,
        aria: row.aria,
      });
    });
  });

  it.each(['cascade', 'reads', 'edits'] as const)('highlights the %s finding', (focus: Exclude<Focus, 'none'>) => {
    const involved = focusRuns(profile, focus);
    expect(profile.runs.map((item) => (involved.has(item) ? 1 : 0.3))).toEqual(
      expected.focus[focus].map((row) => row.opacity),
    );
    expect(
      profile.runs.map((item) => runMarkers(item, profile).map((marker) => (markerLit(marker, item, focus) ? 1 : 0.3))),
    ).toEqual(expected.focus[focus].map((row) => row.marks));
  });

  it('selects a run for each finding and by default', () => {
    expect(defaultSelection(profile).name).toBe('Refactor auth session store');
    expect(findingSelection(profile, 'cascade')?.name).toBe('Refactor auth session store');
    expect(findingSelection(profile, 'edits')?.name).toBe('Add session expiry errors');
    // The handover asks for the first repeat reader; the design's data picked the worker instead.
    expect(findingSelection(profile, 'reads')?.name).toBe('Refactor auth sessions');
  });

  it('matches the selected-agent panel of every run', () => {
    for (const panel of expected.panels) {
      const item = run(profile, panel.name);
      const words = item.handoff?.words || [];
      const maxPart = Math.max(...tokenBreakdown(item, profile).map((part) => part.tokens));
      expect({
        name: item.name,
        agent: agentShort(item.agent),
        model: shortModel(item.model),
        depth: item.depth,
        role: item.role,
        isPass: item.passThrough,
        hasDup: item.calls.some((call) => profile.reads?.flagged.has(call)),
        hasEdit: item.calls.some((call) => profile.edits?.flagged.has(call)),
        ran: `${clock(item.start)} → ${clock(item.end)}`,
        wall: formatDuration(item.end - item.start),
        own: formatTokens(item.ownTokens),
        total: formatTokens(item.totalTokens),
        cost: formatEstimate(item.cost),
        prompt: item.prompt,
        handoffText: words.map((word) => word.text).join(' '),
        handoffChanged: words.filter((word) => word.changed).map((word) => word.text),
        similarity: item.handoff ? Math.round(item.handoff.similarity * 100) : null,
        verdict: runVerdict(item, profile),
        breakdown: tokenBreakdown(item, profile).map((part) => ({
          label: part.label,
          value: formatTokens(part.tokens),
          share: `${Math.round((part.tokens / item.ownTokens) * 100)}%`,
          bar: pct(part.tokens / maxPart),
          tone: part.tone,
        })),
      }).toEqual({
        name: panel.name,
        agent: panel.agent,
        model: panel.model,
        depth: panel.depth,
        role: ROLE_BY_SOLID[panel.swatch],
        isPass: panel.isPass,
        hasDup: panel.hasDup,
        hasEdit: panel.hasEdit,
        ran: panel.ran,
        wall: panel.wall,
        own: panel.own,
        total: panel.total,
        cost: panel.cost,
        prompt: panel.prompt,
        handoffText: panel.handoffText,
        handoffChanged: panel.handoffChanged,
        similarity: panel.simLabel ? Number.parseInt(panel.simLabel, 10) : null,
        verdict: panel.verdict,
        breakdown: panel.breakdown.map(({ color, ...part }) => ({
          ...part,
          tone: color === panel.swatch ? 'output' : TONE_BY_COLOR[color],
        })),
      });
    }
  });
});

describe('subagent profile edge cases', () => {
  const at = (sec: number) => new Date(Date.UTC(2026, 0, 1) + sec * 1000).toISOString();
  const step = (id: string, agent: string, start: number, end: number, overrides: Partial<Generation> = {}) =>
    ({
      generation_id: id,
      agent_name: agent,
      model: 'claude-sonnet-4',
      started_at: at(start),
      completed_at: at(end),
      duration_seconds: end - start,
      input_tokens: 0,
      output_tokens: 0,
      total_tokens: 0,
      token_buckets: { ...EMPTY_BUCKETS },
      input: [],
      output: [{ role: 'assistant', parts: [{ kind: 'text', text: 'done' }] }],
      parent_generation_ids: [],
      ...overrides,
    }) as Generation;

  const prompt = (text: string) => [{ role: 'user', parts: [{ kind: 'text', text }] }];
  const output = (...parts: Part[]) => [{ role: 'assistant', parts }];
  const call = (id: string, name = 'Read', input_json: Record<string, unknown> = { file_path: 'a.go' }) => ({
    kind: 'tool_call',
    tool_call: { id, name, input_json },
  });
  const result = (id: string, data: ToolResult) => ({
    role: 'tool',
    parts: [{ kind: 'tool_result', tool_result: { tool_call_id: id, ...data } }],
  });

  it('returns no profile for a session without subagents', () => {
    const steps = [step('g1', 'claude-code', 0, 10), step('g2', 'claude-code', 20, 30)];
    expect(buildSubagentProfile(steps, buildTranscript(steps), null)).toBeNull();
  });

  it('separates a tagged child from a same-name parent even when the opening prompt differs', () => {
    const steps = [
      step('g1', 'claude-code', 0, 5, {
        input: prompt('check the repo'),
        output: output(call('spawn', 'Agent', { description: 'Audit', prompt: 'audit' })),
        total_tokens: 10,
      }),
      step('s1', 'claude-code', 5, 10, {
        parent_generation_ids: ['g1'],
        input: prompt('audit the store'),
        output: output(call('read')),
        total_tokens: 20,
      }),
      step('s2', 'claude-code', 10, 15, { parent_generation_ids: ['s1'], total_tokens: 30 }),
      step('g2', 'claude-code', 15, 20, { input: [result('spawn', { content: 'done' })], total_tokens: 40 }),
    ];
    const childIds = ['s1', 's2'];
    const turns = buildTranscript(steps, childIds);
    const profile = buildSubagentProfile(steps, turns, null, childIds);
    expect(profile?.root.ownTokens).toBe(50);
    expect(profile?.root.calls[0]).toMatchObject({ genId: 'g1', result: 'done' });
    expect(profile?.root.children).toHaveLength(1);
    expect(profile?.root.children[0]).toMatchObject({ name: 'Audit', ownTokens: 50, calls: [{ genId: 's1' }] });
    expect(turns).toMatchObject([{ userText: 'check the repo', subrunCount: 1 }]);
  });

  it('keeps the main session idle between turns', () => {
    const steps = [
      step('g1', 'claude-code', 0, 10, { input: prompt('first') }),
      step('s1', 'claude-code/explore', 10, 40, { parent_generation_ids: ['g1'] }),
      step('g2', 'claude-code', 40, 50),
      step('g3', 'claude-code', 300, 320, { input: prompt('second') }),
    ];
    const profile = sampleProfile(steps);
    expect(profile.root.alive).toEqual([
      [0, 50],
      [300, 320],
    ]);
    expect(profile.root.working).toEqual([
      [0, 10],
      [40, 50],
      [300, 320],
    ]);
    expect(profile.segments.find((segment) => segment.start === 50)).toMatchObject({ alive: 0, working: 0 });
  });

  it('counts parent work alongside a background child, but only until the parent finishes', () => {
    const profile = sampleProfile([
      step('g1', 'claude-code', 0, 5, {
        output: output(
          call('bg', 'Agent', { prompt: 'audit', run_in_background: true }),
          call('fg', 'Task', { prompt: 'fix' }),
        ),
      }),
      step('fg', 'claude-code/work', 5, 10, { parent_generation_ids: ['g1'], input: prompt('fix') }),
      step('bg', 'claude-code/explore', 6, 40, { parent_generation_ids: ['g1'], input: prompt('audit') }),
      step('g2', 'claude-code', 10, 20),
    ]);
    expect(profile.root.waiting).toEqual([[5, 10]]);
    expect(profile.root.working).toEqual([
      [0, 5],
      [10, 20],
    ]);
    expect(profile.segments.slice(-2)).toEqual([
      { start: 10, end: 20, alive: 2, working: 2 },
      { start: 20, end: 40, alive: 1, working: 1 },
    ]);
  });

  it('does not describe a background handoff as a wait', () => {
    const profile = sampleProfile([
      step('g1', 'claude-code', 0, 5),
      step('s1', 'claude-code/relay', 5, 10, {
        parent_generation_ids: ['g1'],
        input: prompt('audit'),
        output: output(call('bg', 'Task', { prompt: 'audit', run_in_background: true })),
      }),
      step('s2', 'claude-code/explore', 10, 40, { parent_generation_ids: ['s1'], input: prompt('audit') }),
      step('s3', 'claude-code/relay', 10, 20, { parent_generation_ids: ['s1'] }),
    ]);
    const relay = run(profile, 'audit');
    expect(relay.passThrough).toBe(true);
    expect(relay.waiting).toEqual([]);
    expect(runVerdict(relay, profile)).not.toContain('waited');
    expect(profile.peak).toEqual({ alive: 3, working: 2 });
  });

  it('compares the main turn that edited the file, including edits at the end of a turn', () => {
    const steps = [
      step('g1', 'claude-code', 0, 10, { input: prompt('first'), output: output(call('e1', 'Edit')) }),
      step('g2', 'claude-code', 100, 105, {
        input: prompt('second'),
        output: output(call('bg', 'Agent', { run_in_background: true })),
      }),
      step('s1', 'claude-code/work', 105, 120, { parent_generation_ids: ['g2'], output: output(call('e2', 'Edit')) }),
    ];
    expect(sampleProfile([...steps, step('g3', 'claude-code', 105, 115)]).edits).toBeNull();
    const edit = step('g3', 'claude-code', 105, 115, { output: output(call('e3', 'Edit')) });
    const pairs = sampleProfile([...steps, edit]).edits?.pairs;
    expect(pairs?.map(({ first, second }) => [first.call.genId, second.call.genId])).toEqual([['g3', 's1']]);
  });

  it('ignores parent edits before and after a foreground child edits the same file', () => {
    const profile = sampleProfile([
      step('g1', 'claude-code', 0, 5, { output: output(call('before', 'Edit'), call('spawn', 'Agent', {})) }),
      step('s1', 'claude-code/work', 5, 15, { parent_generation_ids: ['g1'], output: output(call('child', 'Edit')) }),
      step('g2', 'claude-code', 15, 20, { output: output(call('after', 'Edit')) }),
    ]);
    expect(profile.edits).toBeNull();
  });

  it('reports commands an explore agent ran without editing files', () => {
    const profile = sampleProfile([
      step('g1', 'claude-code', 0, 5),
      step('s1', 'claude-code/explore', 5, 10, {
        parent_generation_ids: ['g1'],
        output: output(call('test', 'Bash', { command: 'go test ./...' })),
      }),
    ]);
    expect(runVerdict(run(profile, 'explore'), profile)).toBe('Research: 1 command, returned to main.');
  });

  it('puts a subagent without a parent link under the main session', () => {
    const steps = [step('g1', 'claude-code', 0, 60), step('s1', 'claude-code/explore', 5, 20)];
    const profile = sampleProfile(steps);
    expect(profile.runs.map((item) => [item.name, item.depth])).toEqual([
      ['main', 0],
      ['explore', 1],
    ]);
  });

  it.each([true, false])('groups reads without content across an edit only if it failed (failed: %s)', (failed) => {
    const profile = sampleProfile([
      step('g1', 'claude-code', 0, 5, { output: output(call('r1')) }),
      step('g2', 'claude-code', 5, 10, { output: output(call('e', 'Edit')) }),
      step('g3', 'claude-code', 10, 15, { input: [result('e', { is_error: failed })] }),
      step('s1', 'claude-code/work', 15, 20, { parent_generation_ids: ['g3'], output: output(call('r2')) }),
    ]);
    expect(profile.reads?.redundant.map((read) => read.genId) ?? []).toEqual(failed ? ['s1'] : []);
  });

  it('estimates structured results without the indentation used to display them', () => {
    const data = { content_json: { files: ['a.go', 'b.go'] } };
    const profile = sampleProfile([
      step('g1', 'claude-code', 0, 5, { output: output(call('r')), total_tokens: 100 }),
      step('g2', 'claude-code', 5, 10, { input: [result('r', data)] }),
      step('s1', 'claude-code/work', 10, 20, { parent_generation_ids: ['g2'] }),
    ]);
    const tokens = Math.round(JSON.stringify(data.content_json).length / 4);
    expect(tokenBreakdown(profile.root, profile).map((row) => [row.label, row.tokens])).toEqual([
      ['Context', 100 - tokens],
      ['Read', tokens],
    ]);
    expect(resultBody(data)).toBe(JSON.stringify(data.content_json, null, 2));
  });

  it('flags no identical read within one run', () => {
    const steps = [
      step('g1', 'claude-code', 0, 60),
      step('s1', 'claude-code/explore', 5, 10, {
        parent_generation_ids: ['g1'],
        output: output(call('r1'), call('r2')),
      }),
      step('s2', 'claude-code/explore', 10, 20, {
        parent_generation_ids: ['s1'],
        input: [result('r1', { content: 'same' }), result('r2', { content: 'same' })],
      }),
    ];
    expect(sampleProfile(steps).reads).toBeNull();
  });

  it('reads the fields of a tool input cut on export', () => {
    const edit = '{"file_path":"a/b.go","edits":[{"old_string":"}"}],"offset":3,"new_string":"long te [truncated]';
    expect(toolCallArgs({ name: 'MultiEdit', input_json: edit })).toEqual({
      file_path: 'a/b.go',
      offset: 3,
      new_string: 'long te',
    });
    const agent = { name: 'Agent', input_json: '{"description":"Audit","prompt":"Read the \\"store\\" pa [truncated]' };
    expect(spawnCall(agent)).toEqual({ description: 'Audit', prompt: 'Read the "store" pa', truncated: true });
    expect(spawnedWith(spawnCall(agent), 'Read the "store" package in full.')).toBe(true);
    expect(spawnedWith({ description: '', prompt: 'Read the', truncated: false }, 'Read the store.')).toBe(false);
    expect(toolCallArgs({ name: 'Task', input_json: '{"run_in_background":true,"prompt":"long [truncated]' })).toEqual({
      run_in_background: true,
      prompt: 'long',
    });
    expect(toolCallArgs({ name: 'Bash', input_json: 'ls -la' })).toBeNull();
  });

  it('highlights only the words the hand-off added', () => {
    const diff = wordDiff('Fix the cache test.', 'Fix the flaky cache test, then run it.');
    expect(diff.words.filter((word) => word.changed).map((word) => word.text)).toEqual(['flaky', 'then', 'run', 'it.']);
    expect(Math.round(diff.similarity * 100)).toBe(67);
    expect(wordDiff('', 'anything').similarity).toBe(0);
  });
});

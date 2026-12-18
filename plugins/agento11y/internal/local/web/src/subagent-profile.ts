import {
  buildSubagentForest,
  type CostBreakdown,
  costBreakdown,
  firstUserText,
  formatEstimate,
  promptWithoutPreamble,
  resultBody,
  type SpawnCall,
  type SubagentRunNode,
  type SubagentRunSummary,
  spawnCall,
  spawnedWith,
  type ToolCallRow,
  type TranscriptTurn,
  toolCallArgs,
} from './detail';
import { type CostEstimate, formatDuration, formatTokens, modelTokenRates, sumTokenBuckets } from './formatters';
import { agentShort } from './shell';
import type { Generation, ModelPrices } from './types';

// ============================================================
// Subagent profiler: who ran when, what each agent spent, and three
// detections. Pure, so the tests check it without rendering.
// ============================================================

/** A half-open span in seconds from the session start. */
export type Interval = [number, number];

export type RunRole = 'main' | 'explore' | 'work' | 'pass';

type CallKind = 'read' | 'edit' | 'command' | 'search' | 'spawn' | 'other';

// The handover proposes 85%; tune it on real sessions.
export const PASS_THROUGH_SIMILARITY = 0.85;
const CHARS_PER_TOKEN = 4;
// Markers of one kind closer than this are drawn as one.
const MARKER_MERGE_SEC = 15;

const READ_TOOLS = new Set(['read', 'read_file']);
const EDIT_TOOLS = new Set(['edit', 'write', 'multiedit', 'notebookedit', 'edit_file', 'write_file', 'apply_patch']);
const COMMAND_TOOLS = new Set(['bash', 'shell', 'exec_command']);
const SEARCH_TOOLS = new Set(['grep', 'glob']);

export interface ProfileCall {
  key: string;
  genId: string;
  name: string;
  kind: CallKind;
  /** The file a read or edit names, or ''. */
  path: string;
  /** When the call was made: the end of the generation that made it. */
  at: number;
  /** The result's size at about four characters per token. */
  tokens: number;
  result: string;
  failed: boolean;
  args: Record<string, unknown> | null;
  spawn: SpawnCall | null;
  model: string;
}

export interface DiffWord {
  text: string;
  /** Not part of the longest common subsequence with the received prompt. */
  changed: boolean;
}

export interface WordDiff {
  /** 2·LCS / (|a| + |b|) over words. */
  similarity: number;
  words: DiffWord[];
}

export interface Handoff extends WordDiff {
  to: ProfileRun;
}

export interface ProfileRun {
  id: string;
  name: string;
  agent: string;
  model: string;
  parent: ProfileRun | null;
  children: ProfileRun[];
  depth: number;
  start: number;
  end: number;
  /** When the run was alive. The main session is idle between turns. */
  alive: Interval[];
  waiting: Interval[];
  working: Interval[];
  prompt: string;
  /** The parent's call that started this run. */
  via: ProfileCall | null;
  /** The child whose prompt is closest to this run's own. */
  handoff: Handoff | null;
  calls: ProfileCall[];
  ownTokens: number;
  outputTokens: number;
  totalTokens: number;
  cost: CostBreakdown;
  role: RunRole;
  passThrough: boolean;
}

export interface ConcurrencySegment {
  start: number;
  end: number;
  alive: number;
  working: number;
}

export interface DelegationChain {
  passes: ProfileRun[];
  worker: ProfileRun;
  tokens: number;
  cost: CostEstimate;
  /** From the first pass-through start to the worker's start. */
  delay: number;
}

export interface RepeatedFile {
  path: string;
  reads: number;
  runs: number;
}

export interface ReadsFinding {
  files: RepeatedFile[];
  /** Every read in a group of identical reads by two or more runs. */
  flagged: Set<ProfileCall>;
  /** The earliest read of each group. */
  originals: Set<ProfileCall>;
  redundant: ProfileCall[];
  tokens: number;
  cost: CostEstimate;
  agents: number;
  /** The first agent that re-read the most-read file. */
  select: ProfileRun;
}

export interface EditSide {
  run: ProfileRun;
  call: ProfileCall;
}

export interface EditPair {
  path: string;
  first: EditSide;
  second: EditSide;
  /** The second editor last read the file before the first edit. */
  stale: boolean;
}

export interface EditsFinding {
  pairs: EditPair[];
  flagged: Set<ProfileCall>;
}

export interface SubagentProfile {
  span: number;
  root: ProfileRun;
  /** Depth first, children by start. */
  runs: ProfileRun[];
  byId: Map<string, ProfileRun>;
  segments: ConcurrencySegment[];
  peak: { alive: number; working: number };
  depth: number;
  tokens: number;
  cost: CostBreakdown;
  delegation: DelegationChain[];
  reads: ReadsFinding | null;
  edits: EditsFinding | null;
  avoidable: { tokens: number; cost: CostEstimate };
}

const ms = (value: string | null | undefined): number => {
  const time = value ? new Date(value).getTime() : 0;
  return Number.isFinite(time) ? time : 0;
};

export function mergeIntervals(list: Interval[]): Interval[] {
  const sorted = list.filter(([start, end]) => end > start).sort((a, b) => a[0] - b[0]);
  const out: Interval[] = [];
  for (const [start, end] of sorted) {
    const last = out[out.length - 1];
    if (last && start <= last[1]) last[1] = Math.max(last[1], end);
    else out.push([start, end]);
  }
  return out;
}

function intersect(a: Interval[], b: Interval[]): Interval[] {
  const out: Interval[] = [];
  for (const [aStart, aEnd] of a) {
    for (const [bStart, bEnd] of b) {
      const start = Math.max(aStart, bStart);
      const end = Math.min(aEnd, bEnd);
      if (end > start) out.push([start, end]);
    }
  }
  return mergeIntervals(out);
}

function subtract(from: Interval[], minus: Interval[]): Interval[] {
  const out: Interval[] = [];
  for (const [start, end] of from) {
    let cursor = start;
    for (const [cutStart, cutEnd] of minus) {
      if (cutEnd <= cursor || cutStart >= end) continue;
      if (cutStart > cursor) out.push([cursor, cutStart]);
      cursor = Math.max(cursor, cutEnd);
    }
    if (cursor < end) out.push([cursor, end]);
  }
  return out;
}

function covers(list: Interval[], t: number): boolean {
  return list.some(([start, end]) => start <= t && t < end);
}

function callKind(name: string, spawn: SpawnCall | null): CallKind {
  const lower = name.toLowerCase();
  if (spawn) return 'spawn';
  if (READ_TOOLS.has(lower)) return 'read';
  if (EDIT_TOOLS.has(lower)) return 'edit';
  if (COMMAND_TOOLS.has(lower)) return 'command';
  if (SEARCH_TOOLS.has(lower)) return 'search';
  return 'other';
}

function callPath(args: Record<string, unknown> | null): string {
  for (const key of ['file_path', 'path', 'notebook_path']) {
    const value = args?.[key];
    if (typeof value === 'string' && value.trim()) return value.trim();
  }
  return '';
}

function firstLine(text: string, max = 60): string {
  const line =
    text
      .split('\n')
      .map((part) => part.trim())
      .find(Boolean) || '';
  return line.length > max ? `${line.slice(0, max - 1)}…` : line;
}

function estimateOf(cost: CostBreakdown): CostEstimate {
  // No usage at all costs nothing; it is not an unpriced model.
  if (!cost.hasUsage) return { value: 0, complete: true };
  return { value: cost.value, complete: cost.complete };
}

function sumEstimates(list: CostEstimate[]): CostEstimate {
  let value = 0;
  let priced = false;
  let complete = true;
  for (const item of list) {
    if (item.value == null) {
      complete = false;
      continue;
    }
    priced = true;
    value += item.value;
    complete &&= item.complete;
  }
  return { value: priced || list.length === 0 ? value : null, complete };
}

// Tokens the run read from a tool result, priced as fresh input.
function readEstimate(call: ProfileCall, prices: ModelPrices | null): CostEstimate {
  if (call.tokens === 0) return { value: 0, complete: true };
  const rate = modelTokenRates(call.model, prices)?.fresh_input;
  if (rate == null || !Number.isFinite(rate)) return { value: null, complete: false };
  return { value: (call.tokens * rate) / 1e6, complete: true };
}

const normWord = (word: string) => word.toLowerCase().replace(/[.,:;]+$/, '');
// Above these sizes the word table is too large to keep: the middle of the
// diff is all marked new, or also left out of the similarity.
const DIFF_TABLE_CELLS = 4_000_000;
const DIFF_LENGTH_CELLS = 64_000_000;

function lcsLength(a: string[], b: string[]): number {
  let prev = new Uint32Array(b.length + 1);
  let next = new Uint32Array(b.length + 1);
  for (let i = a.length - 1; i >= 0; i--) {
    for (let j = b.length - 1; j >= 0; j--) {
      next[j] = a[i] === b[j] ? (prev[j + 1] ?? 0) + 1 : Math.max(prev[j] ?? 0, next[j + 1] ?? 0);
    }
    [prev, next] = [next, prev];
  }
  return prev[0] ?? 0;
}

/**
 * Word-level similarity of a received prompt and the prompt handed on.
 * Words are lowercased with trailing .,:; stripped. The common prefix and
 * suffix belong to a longest common subsequence, so only the middle needs
 * the table.
 */
export function wordDiff(from: string, to: string): WordDiff {
  const x = from.trim().split(/\s+/).filter(Boolean);
  const y = to.trim().split(/\s+/).filter(Boolean);
  if (x.length === 0 || y.length === 0) return { similarity: 0, words: y.map((text) => ({ text, changed: true })) };
  const nx = x.map(normWord);
  const ny = y.map(normWord);
  let prefix = 0;
  while (prefix < nx.length && prefix < ny.length && nx[prefix] === ny[prefix]) prefix++;
  let suffix = 0;
  while (
    suffix < nx.length - prefix &&
    suffix < ny.length - prefix &&
    nx[nx.length - 1 - suffix] === ny[ny.length - 1 - suffix]
  ) {
    suffix++;
  }
  const a = nx.slice(prefix, nx.length - suffix);
  const b = ny.slice(prefix, ny.length - suffix);
  const keep = y.map((_, index) => index < prefix || index >= y.length - suffix);
  let common = prefix + suffix;
  const cells = (a.length + 1) * (b.length + 1);
  if (a.length > 0 && b.length > 0 && cells <= DIFF_TABLE_CELLS) {
    const width = b.length + 1;
    const table = new Uint32Array(cells);
    const at = (i: number, j: number) => table[i * width + j] ?? 0;
    for (let i = a.length - 1; i >= 0; i--) {
      for (let j = b.length - 1; j >= 0; j--) {
        table[i * width + j] = a[i] === b[j] ? at(i + 1, j + 1) + 1 : Math.max(at(i + 1, j), at(i, j + 1));
      }
    }
    common += at(0, 0);
    let i = 0;
    let j = 0;
    while (i < a.length && j < b.length) {
      if (a[i] === b[j]) {
        keep[prefix + j] = true;
        i++;
        j++;
      } else if (at(i + 1, j) >= at(i, j + 1)) i++;
      else j++;
    }
  } else if (a.length > 0 && b.length > 0 && cells <= DIFF_LENGTH_CELLS) {
    common += lcsLength(a, b);
  }
  return {
    similarity: (2 * common) / (x.length + y.length),
    words: y.map((text, index) => ({ text, changed: !keep[index] })),
  };
}

function newRun(id: string, name: string, agent: string, model: string, prices: ModelPrices | null): ProfileRun {
  return {
    id,
    name,
    agent,
    model,
    parent: null,
    children: [],
    depth: 0,
    start: 0,
    end: 0,
    alive: [],
    waiting: [],
    working: [],
    prompt: '',
    via: null,
    handoff: null,
    calls: [],
    ownTokens: 0,
    outputTokens: 0,
    totalTokens: 0,
    cost: costBreakdown([], prices),
    role: 'work',
    passThrough: false,
  };
}

function runsInBackground(run: ProfileRun): boolean {
  return run.via?.args?.run_in_background === true;
}

function firstModel(gens: Generation[]): string {
  return gens.find((gen) => gen.model)?.model || '';
}

/**
 * Builds the profile of a session's agent runs, or null when it has no
 * subagent runs. turns must be buildTranscript(steps, childIds): the tool calls and
 * their results come from there, so both views match a call to the same
 * result.
 */
export function buildSubagentProfile(
  steps: Generation[] | null | undefined,
  turns: TranscriptTurn[] | null | undefined,
  prices: ModelPrices | null,
  childIds: string[] | null | undefined = [],
): SubagentProfile | null {
  const ordered = (steps || []).slice().sort((a, b) => ms(a.started_at) - ms(b.started_at));
  if (ordered.length === 0) return null;
  const forest = buildSubagentForest(ordered, childIds);
  // A top-level run with a subagent name or tag lost its parent link. It
  // still ran under the main session.
  const orphan = (run: SubagentRunNode) => run.gens.some(forest.isChild);
  // Claude Code links no main-session step to the one before, so each is a top-level run.
  const mainNodes = new Set(forest.topRuns.filter((run) => !orphan(run)));
  const subNodes = [...forest.runs.values()].filter((run) => !mainNodes.has(run));
  if (subNodes.length === 0) return null;

  let t0 = Number.POSITIVE_INFINITY;
  let t1 = Number.NEGATIVE_INFINITY;
  for (const gen of ordered) {
    const start = ms(gen.started_at);
    const end = ms(gen.completed_at) || start;
    if (start) t0 = Math.min(t0, start);
    if (end) t1 = Math.max(t1, end);
  }
  if (!Number.isFinite(t0)) t0 = 0;
  if (!Number.isFinite(t1) || t1 < t0) t1 = t0;
  const sec = (value: number) => (value > 0 ? Math.max(0, (value - t0) / 1000) : 0);
  const span = Math.max(1, (t1 - t0) / 1000);

  const genById = new Map(ordered.map((gen) => [gen.generation_id, gen]));
  const runByGen = new Map<string, ProfileRun>();
  const mainGens = [...mainNodes].flatMap((run) => run.gens).sort((a, b) => ms(a.started_at) - ms(b.started_at));
  const host = (subNodes[0]?.agent || '').split('/')[0] || '';
  const root = newRun('main', 'main', mainGens[0]?.agent_name || host, firstModel(mainGens), prices);
  for (const gen of mainGens) runByGen.set(gen.generation_id, root);
  const gensOf = new Map<ProfileRun, Generation[]>([[root, mainGens]]);
  const nodeRuns = new Map<SubagentRunNode, ProfileRun>();
  for (const node of subNodes) {
    const run = newRun(node.id, '', node.agent || '', firstModel(node.gens), prices);
    nodeRuns.set(node, run);
    gensOf.set(run, node.gens);
    for (const gen of node.gens) runByGen.set(gen.generation_id, run);
    const start = Number.isFinite(node.start) ? sec(node.start ?? 0) : 0;
    run.start = start;
    run.end = Math.max(start, sec(node.end ?? 0));
    run.alive = mergeIntervals([[run.start, run.end]]);
  }

  const order = new Map(ordered.map((gen, index) => [gen.generation_id, index]));
  const link = (parent: ProfileRun, child: ProfileRun) => {
    if (child.parent || child === parent) return;
    child.parent = parent;
    parent.children.push(child);
  };
  for (const [parentGenId, kids] of forest.spawnedBy) {
    const parent = runByGen.get(parentGenId) ?? root;
    for (const kid of kids) {
      const child = nodeRuns.get(kid);
      if (child) link(parent, child);
    }
  }
  for (const node of forest.topRuns) {
    const run = nodeRuns.get(node);
    if (run) link(root, run);
  }
  const firstIndex = (run: ProfileRun) => order.get(gensOf.get(run)?.[0]?.generation_id ?? '') ?? 0;
  for (const run of gensOf.keys()) {
    run.children.sort((a, b) => a.start - b.start || firstIndex(a) - firstIndex(b));
  }

  const seen = new Set<string>();
  const addRow = (row: ToolCallRow) => {
    if (seen.has(row.key)) return;
    seen.add(row.key);
    const run = runByGen.get(row.genId);
    const gen = genById.get(row.genId);
    if (!run || !gen) return;
    const call = { name: row.name, input_json: row.input };
    const args = toolCallArgs(call);
    const spawn = spawnCall(call);
    const result = resultBody(row.result, 0);
    run.calls.push({
      key: row.key,
      genId: row.genId,
      name: row.name,
      kind: callKind(row.name, spawn),
      path: callPath(args),
      at: sec(ms(gen.completed_at) || ms(gen.started_at)),
      tokens: Math.round(result.length / CHARS_PER_TOKEN),
      result,
      failed: row.failed,
      args,
      spawn,
      model: gen.model || run.model,
    });
  };
  const visit = (summary: SubagentRunSummary) => {
    summary.calls.forEach(addRow);
    summary.subruns.forEach(visit);
  };
  for (const turn of turns || []) {
    for (const block of turn.blocks) {
      if (block.kind !== 'work') continue;
      block.calls.forEach(addRow);
      block.subruns.forEach(visit);
    }
  }

  root.prompt = promptWithoutPreamble(turns?.[0]?.userText) || (mainGens[0] ? firstUserText(mainGens[0]) : '');

  for (const [run, gens] of gensOf) {
    run.calls.sort((a, b) => a.at - b.at);
    run.cost = costBreakdown(gens, prices);
    for (const gen of gens) {
      const buckets = gen.token_buckets || {};
      const split = sumTokenBuckets(buckets);
      run.ownTokens += split > 0 ? split : Math.max(0, Number(gen.total_tokens) || 0);
      run.outputTokens += Math.max(0, Number(buckets.output) || 0) + Math.max(0, Number(buckets.reasoning) || 0);
    }
  }

  // Pair each child with the call that started it: by prompt, then in order.
  for (const parent of gensOf.keys()) {
    const byGen = new Map<string, ProfileRun[]>();
    for (const child of parent.children) {
      const genId = gensOf.get(child)?.[0]?.parent_generation_ids?.[0] ?? '';
      byGen.set(genId, [...(byGen.get(genId) || []), child]);
    }
    for (const [genId, kids] of byGen) {
      const calls = parent.calls.filter((call) => call.genId === genId && call.spawn);
      const used = new Set<ProfileCall>();
      const openingText = (run: ProfileRun) => {
        const first = gensOf.get(run)?.[0];
        return first ? firstUserText(first) : '';
      };
      for (const kid of kids) {
        const call = calls.find((item) => !used.has(item) && spawnedWith(item.spawn, openingText(kid)));
        if (call) {
          kid.via = call;
          used.add(call);
        }
      }
      for (const kid of kids) {
        if (kid.via) continue;
        const call = calls.find((item) => !used.has(item));
        if (!call) break;
        kid.via = call;
        used.add(call);
      }
    }
  }

  for (const [node, run] of nodeRuns) {
    // The opening prompt is whole. The call's copy can be cut on export.
    const opening = node.gens[0] ? firstUserText(node.gens[0]) : '';
    run.prompt = opening || run.via?.spawn?.prompt || '';
    run.name = run.via?.spawn?.description || firstLine(run.prompt) || agentShort(run.agent);
  }

  const runs: ProfileRun[] = [];
  const backgroundGens = new Set<string>();
  const walk = (run: ProfileRun, depth: number, background = false) => {
    run.depth = depth;
    runs.push(run);
    if (background) {
      for (const gen of gensOf.get(run) ?? []) backgroundGens.add(gen.generation_id);
    }
    for (const child of run.children) walk(child, depth + 1, background || runsInBackground(child));
  };
  walk(root, 0);

  // Transcript turns include background work that can outlast the main session's reply.
  const turnEnd = (turn: TranscriptTurn) => {
    if (!backgroundGens.size) return turn.end;
    let end = turn.start;
    for (const gen of turn.gens) {
      if (!backgroundGens.has(gen.generation_id)) end = Math.max(end, ms(gen.completed_at) || ms(gen.started_at));
    }
    return end;
  };
  // The main session is alive during its turns. The gaps are the user's.
  const turnSpans = mergeIntervals(
    (turns || []).filter((turn) => turn.start > 0).map((turn): Interval => [sec(turn.start), sec(turnEnd(turn))]),
  );
  if (turnSpans.length > 0) root.alive = turnSpans;
  else if (mainGens.length > 0) {
    root.alive = mergeIntervals([
      [sec(ms(mainGens[0]?.started_at)), Math.max(...mainGens.map((gen) => sec(ms(gen.completed_at))))],
    ]);
  } else root.alive = [[0, span]];
  root.start = root.alive[0]?.[0] ?? 0;
  root.end = root.alive[root.alive.length - 1]?.[1] ?? span;

  const total = (run: ProfileRun): number => {
    run.totalTokens = run.ownTokens + run.children.reduce((sum, child) => sum + total(child), 0);
    return run.totalTokens;
  };
  total(root);

  for (const run of runs) {
    const waits = run.children.flatMap((child) => (runsInBackground(child) ? [] : child.alive));
    run.waiting = intersect(run.alive, mergeIntervals(waits));
    run.working = run.alive.length > 0 ? subtract(run.alive, run.waiting) : [[run.start, run.end]];
    if (run !== root && run.prompt) {
      for (const child of run.children) {
        if (!child.via || !child.prompt) continue;
        const diff = wordDiff(run.prompt, child.prompt);
        if (!run.handoff || diff.similarity > run.handoff.similarity) run.handoff = { ...diff, to: child };
      }
    }
    // The main session is the user's conversation, so it has no assignment to pass on.
    run.passThrough =
      run !== root &&
      !!run.handoff &&
      run.handoff.similarity >= PASS_THROUGH_SIMILARITY &&
      !run.calls.some((call) => call.kind === 'edit' || call.kind === 'command');
    run.role =
      run === root
        ? 'main'
        : run.passThrough
          ? 'pass'
          : agentShort(run.agent).toLowerCase().includes('explore')
            ? 'explore'
            : 'work';
  }

  const bounds = [...new Set(runs.flatMap((run) => run.alive.flat()))].sort((a, b) => a - b);
  const segments: ConcurrencySegment[] = [];
  const peak = { alive: 0, working: 0 };
  for (let index = 0; index < bounds.length - 1; index++) {
    const start = bounds[index] ?? 0;
    const end = bounds[index + 1] ?? start;
    const mid = (start + end) / 2;
    const alive = runs.filter((run) => covers(run.alive, mid));
    const working = alive.filter((run) => covers(run.working, mid)).length;
    const segment = { start, end, alive: alive.length, working };
    segments.push(segment);
    if (segment.alive > peak.alive) {
      peak.alive = segment.alive;
      peak.working = segment.working;
    }
  }

  const delegation = delegationChains(runs);
  const reads = identicalReads(runs, prices);
  const edits = sameFileEdits(runs);
  const passes = new Set(delegation.flatMap((chain) => chain.passes));
  const outside = (reads?.redundant || []).filter((call) => !passes.has(runByGen.get(call.genId) as ProfileRun));
  return {
    span,
    root,
    runs,
    byId: new Map(runs.map((run) => [run.id, run])),
    segments,
    peak,
    depth: Math.max(...runs.map((run) => run.depth)),
    tokens: root.totalTokens,
    cost: costBreakdown(
      [],
      prices,
      runs.map((run) => run.cost),
    ),
    delegation,
    reads,
    edits,
    avoidable: {
      tokens:
        [...passes].reduce((sum, run) => sum + run.ownTokens, 0) + outside.reduce((sum, call) => sum + call.tokens, 0),
      cost: sumEstimates([
        ...[...passes].map((run) => estimateOf(run.cost)),
        ...outside.map((call) => readEstimate(call, prices)),
      ]),
    },
  };
}

function delegationChains(runs: ProfileRun[]): DelegationChain[] {
  const heads = runs.filter((run) => run.passThrough && !(run.parent?.passThrough && run.parent.handoff?.to === run));
  const chains: DelegationChain[] = [];
  for (const head of heads) {
    const passes: ProfileRun[] = [];
    let current: ProfileRun | undefined = head;
    let worker: ProfileRun | undefined;
    while (current) {
      passes.push(current);
      const next: ProfileRun | undefined = current.handoff?.to;
      if (!next?.passThrough || passes.includes(next)) {
        worker = next;
        break;
      }
      current = next;
    }
    if (!worker || !passes[0]) continue;
    chains.push({
      passes,
      worker,
      tokens: passes.reduce((sum, run) => sum + run.ownTokens, 0),
      cost: sumEstimates(passes.map((run) => estimateOf(run.cost))),
      delay: Math.max(0, worker.start - passes[0].start),
    });
  }
  return chains.sort((a, b) => b.tokens - a.tokens);
}

// FNV-1a over UTF-16 code units. With the length beside it in the key, two
// different results of one file collide with negligible odds.
function contentHash(text: string): number {
  let hash = 0x811c9dc5;
  for (let index = 0; index < text.length; index++) {
    hash ^= text.charCodeAt(index);
    hash = Math.imul(hash, 0x01000193);
  }
  return hash >>> 0;
}

function identicalReads(runs: ProfileRun[], prices: ModelPrices | null): ReadsFinding | null {
  const owner = new Map<ProfileCall, ProfileRun>();
  for (const run of runs) for (const call of run.calls) owner.set(call, run);
  const all = [...owner.keys()].sort((a, b) => a.at - b.at);
  const edits = all.filter((call) => call.kind === 'edit' && call.path && !call.failed);
  const groups = new Map<string, ProfileCall[]>();
  for (const call of all) {
    if (call.kind !== 'read' || !call.path || call.failed) continue;
    let key: string;
    if (call.result) key = `${call.path}\0${call.result.length}\0${contentHash(call.result)}`;
    else {
      // Without the content, the same range with no edit in between.
      const epoch = edits.filter((edit) => edit.path === call.path && edit.at < call.at).length;
      key = `${call.path}\0\0${String(call.args?.offset ?? '')}\0${String(call.args?.limit ?? '')}\0${epoch}`;
    }
    groups.set(key, [...(groups.get(key) || []), call]);
  }
  const flagged = new Set<ProfileCall>();
  const originals = new Set<ProfileCall>();
  const redundant: ProfileCall[] = [];
  const files = new Map<string, { reads: number; runs: Set<ProfileRun>; first: number }>();
  for (const group of groups.values()) {
    // A run re-reading its own copy is not this finding.
    const readers = new Set<ProfileRun>();
    const firsts = group.filter((call) => {
      const run = owner.get(call) as ProfileRun;
      if (readers.has(run)) return false;
      readers.add(run);
      return true;
    });
    const [original, ...later] = firsts;
    if (!original || later.length === 0) continue;
    originals.add(original);
    redundant.push(...later);
    const file = files.get(original.path) || { reads: 0, runs: new Set<ProfileRun>(), first: original.at };
    for (const call of firsts) {
      flagged.add(call);
      file.reads++;
      file.runs.add(owner.get(call) as ProfileRun);
    }
    file.first = Math.min(file.first, original.at);
    files.set(original.path, file);
  }
  if (flagged.size === 0) return null;
  const list = [...files.entries()]
    .sort((a, b) => b[1].reads - a[1].reads || a[1].first - b[1].first)
    .map(([path, file]) => ({ path, reads: file.reads, runs: file.runs.size }));
  const headline = list[0]?.path;
  redundant.sort((a, b) => a.at - b.at);
  const select = redundant.find((call) => call.path === headline) ?? redundant[0];
  return {
    files: list,
    flagged,
    originals,
    redundant,
    tokens: redundant.reduce((sum, call) => sum + call.tokens, 0),
    cost: sumEstimates(redundant.map((call) => readEstimate(call, prices))),
    agents: new Set([...flagged].map((call) => owner.get(call))).size,
    select: owner.get(select as ProfileCall) as ProfileRun,
  };
}

function sameFileEdits(runs: ProfileRun[]): EditsFinding | null {
  const byPath = new Map<string, Array<EditSide & { span: Interval }>>();
  for (const run of runs) {
    const lastSpan = new Map<string, Interval>();
    for (const call of run.calls) {
      if (call.kind !== 'edit' || !call.path || call.failed) continue;
      // Calls are timestamped at generation end, including the last call of a turn.
      const span = run.working.find(([start, end]) => start < end && start <= call.at && call.at <= end);
      if (!span || lastSpan.get(call.path) === span) continue;
      lastSpan.set(call.path, span);
      byPath.set(call.path, [...(byPath.get(call.path) || []), { run, call, span }]);
    }
  }
  const pairs: EditPair[] = [];
  for (const [path, sides] of byPath) {
    sides.sort((a, b) => a.call.at - b.call.at);
    for (let i = 0; i < sides.length; i++) {
      for (let j = i + 1; j < sides.length; j++) {
        const first = sides[i];
        const second = sides[j];
        if (!first || !second || first.span[0] >= second.span[1] || second.span[0] >= first.span[1]) continue;
        const lastRead = second.run.calls
          .filter((call) => call.kind === 'read' && call.path === path && call.at < second.call.at)
          .pop();
        pairs.push({ path, first, second, stale: !!lastRead && lastRead.at < first.call.at });
      }
    }
  }
  if (pairs.length === 0) return null;
  pairs.sort((a, b) => a.first.call.at - b.first.call.at);
  return { pairs, flagged: new Set(pairs.flatMap((pair) => [pair.first.call, pair.second.call])) };
}

// ---------- display derivations ----------

export type Focus = 'none' | 'cascade' | 'reads' | 'edits';

export const ROLE_LABEL: Record<RunRole, string> = {
  main: 'main session',
  explore: 'explore',
  work: 'did the work',
  pass: 'delegated everything',
};

/** m:ss into the session, or h:mm:ss from an hour on. */
export function clock(seconds: number): string {
  const total = Math.max(0, Math.round(seconds));
  const h = Math.floor(total / 3600);
  const m = Math.floor((total % 3600) / 60);
  const s = String(total % 60).padStart(2, '0');
  return h > 0 ? `${h}:${String(m).padStart(2, '0')}:${s}` : `${m}:${s}`;
}

const TICK_STEPS = [1, 2, 5, 10, 15, 30, 60, 120, 180, 300, 600, 900, 1800, 3600, 7200, 10800, 21600, 43200, 86400];

export function timelineTicks(span: number): Array<{ at: number; label: string }> {
  const step = TICK_STEPS.find((candidate) => span / candidate <= 7) ?? Math.ceil(span / 7 / 86400) * 86400;
  const out: Array<{ at: number; label: string }> = [];
  for (let at = 0; at <= span; at += step) out.push({ at, label: clock(at) });
  return out;
}

export function estimateLabelPx(name: string, wall: string): number {
  return name.length * 6.8 + wall.length * 6.9 + 28;
}

export interface LabelPlacement {
  at: number;
  /** Set when the label sits inside a working segment of this many seconds. */
  width: number | null;
  /** Right-aligned to the bar start. */
  before: boolean;
}

// Inside the longest working segment, else along the waiting line after the
// first one, else after the bar, else before it.
export function placeLabel(run: ProfileRun, span: number, trackPx: number, labelPx: number): LabelPlacement {
  const px = (seconds: number) => (seconds / span) * trackPx;
  let best: Interval | null = null;
  for (const segment of run.working) {
    if (!best || segment[1] - segment[0] > best[1] - best[0]) best = segment;
  }
  if (best && px(best[1] - best[0]) >= labelPx) return { at: best[0], width: best[1] - best[0], before: false };
  const first = run.working[0];
  if (first && px(run.end - run.start) >= labelPx + 40) return { at: first[1], width: null, before: false };
  if (px(span - run.end) >= labelPx) return { at: run.end, width: null, before: false };
  return { at: run.start, width: null, before: true };
}

export interface GuideLine {
  left: number;
  top: number;
  width: number;
  height: number;
}

const ROW_H = 32;
const ROW_MID = 16;
export const TREE_INDENT = 12;

/** The tree lines in a row's gutter, and where the row's dot sits. */
export function treeGuides(run: ProfileRun): { guides: GuideLine[]; dot: number } {
  const gx = (level: number) => (level - 0.5) * TREE_INDENT;
  const hasNext = (node: ProfileRun) => {
    const siblings = node.parent?.children;
    return !!siblings && siblings.indexOf(node) < siblings.length - 1;
  };
  const path: ProfileRun[] = [];
  for (let node: ProfileRun | null = run; node; node = node.parent) path.unshift(node);
  const guides: GuideLine[] = [];
  for (let level = 1; level < run.depth; level++) {
    const ancestor = path[level];
    if (ancestor && hasNext(ancestor)) guides.push({ left: gx(level), top: 0, width: 1, height: ROW_H });
  }
  if (run.depth > 0) {
    guides.push({ left: gx(run.depth), top: 0, width: 1, height: hasNext(run) ? ROW_H : ROW_MID });
    guides.push({ left: gx(run.depth), top: ROW_MID, width: 9, height: 1 });
  }
  if (run.children.length > 0) {
    guides.push({ left: gx(run.depth + 1), top: ROW_MID + 3, width: 1, height: ROW_H - ROW_MID - 3 });
  }
  return { guides, dot: gx(run.depth + 1) - 3 };
}

export function runTip(run: ProfileRun): string {
  const waiting = run.waiting.length > 0 ? ', thin while waiting on a subagent' : '';
  return `${run.name}: ${clock(run.start)} to ${clock(run.end)} (${formatDuration(run.end - run.start)})${waiting}`;
}

export function runAriaLabel(run: ProfileRun): string {
  const tokens = formatTokens(run.ownTokens);
  return `${run.name}, ${ROLE_LABEL[run.role]}, ${clock(run.start)} to ${clock(run.end)}, ${tokens} tokens, ${formatEstimate(run.cost)}. Inspect it.`;
}

export function listJoin(items: string[]): string {
  if (items.length <= 1) return items[0] ?? '';
  return `${items.slice(0, -1).join(', ')} and ${items[items.length - 1]}`;
}

export interface RunMarker {
  at: number;
  kind: 'read' | 'edit';
  calls: ProfileCall[];
  label: string;
}

export function runMarkers(run: ProfileRun, profile: SubagentProfile): RunMarker[] {
  const out: RunMarker[] = [];
  for (const call of run.calls) {
    const kind = profile.reads?.flagged.has(call) ? 'read' : profile.edits?.flagged.has(call) ? 'edit' : null;
    if (!kind) continue;
    const last = out[out.length - 1];
    if (last && last.kind === kind && call.at - last.at < MARKER_MERGE_SEC) last.calls.push(call);
    else out.push({ at: call.at, kind, calls: [call], label: '' });
  }
  for (const marker of out) {
    const files = [...new Set(marker.calls.map((call) => call.path))];
    marker.label = `${run.name}${marker.kind === 'read' ? ' read ' : ' edited '}${listJoin(files)} at ${clock(marker.at)}`;
  }
  return out;
}

export function focusRuns(profile: SubagentProfile, focus: Focus): Set<ProfileRun> {
  if (focus === 'cascade') return new Set(profile.delegation.flatMap((chain) => [...chain.passes, chain.worker]));
  const owners = (calls: Set<ProfileCall> | undefined) =>
    new Set(profile.runs.filter((run) => run.calls.some((call) => calls?.has(call))));
  if (focus === 'reads') return owners(profile.reads?.flagged);
  if (focus === 'edits') return owners(profile.edits?.flagged);
  return new Set();
}

export function markerLit(marker: RunMarker, run: ProfileRun, focus: Focus): boolean {
  if (focus === 'none') return true;
  if (focus === 'cascade') return run.passThrough;
  return focus === 'reads' ? marker.kind === 'read' : marker.kind === 'edit';
}

/** The run a finding selects: the middle of the cascade, the first re-reader, the later editor. */
export function findingSelection(profile: SubagentProfile, focus: Focus): ProfileRun | null {
  if (focus === 'cascade') {
    const top = profile.delegation[0];
    if (!top) return null;
    const chain = [...top.passes, top.worker];
    return chain[Math.floor((chain.length - 1) / 2)] ?? null;
  }
  if (focus === 'reads') return profile.reads?.select ?? null;
  if (focus === 'edits') return profile.edits?.pairs[0]?.second.run ?? null;
  return null;
}

export function defaultSelection(profile: SubagentProfile): ProfileRun {
  const cascade = findingSelection(profile, 'cascade');
  if (cascade) return cascade;
  let best: ProfileRun | null = null;
  for (const run of profile.runs) {
    if (run !== profile.root && (!best || run.ownTokens > best.ownTokens)) best = run;
  }
  return best ?? profile.root;
}

export type BreakdownTone = 'context' | 'repeat' | 'edit' | 'tool' | 'output';

export interface BreakdownRow {
  key: string;
  label: string;
  tokens: number;
  tone: BreakdownTone;
}

/**
 * Where a run's own tokens went. Output and reasoning are recorded. Each
 * tool row is estimated from its results' length. Context is the rest of
 * its input, which includes the history re-sent on every call.
 */
export function tokenBreakdown(run: ProfileRun, profile: SubagentProfile): BreakdownRow[] {
  const groups = new Map<string, BreakdownRow & { count: number }>();
  for (const call of run.calls) {
    const flag = profile.reads?.flagged.has(call) ? 'repeat' : profile.edits?.flagged.has(call) ? 'edit' : null;
    const key = flag ? `${flag}:${call.key}` : call.kind === 'spawn' ? 'spawn' : `tool:${call.name}`;
    const group = groups.get(key) || {
      key,
      label: flag ? `${call.name} ${call.path}` : call.kind === 'spawn' ? 'Subagent results' : call.name,
      tokens: 0,
      count: 0,
      tone: flag ?? (call.kind === 'spawn' ? 'context' : 'tool'),
    };
    group.tokens += call.tokens;
    group.count++;
    groups.set(key, group);
  }
  const tools = [...groups.values()].map(({ key, label, count, tokens, tone }) => ({
    key,
    label: tone !== 'repeat' && tone !== 'edit' && count > 1 ? `${label} ×${count}` : label,
    tokens,
    tone,
  }));
  const toolTokens = tools.reduce((sum, row) => sum + row.tokens, 0);
  const context = Math.max(0, run.ownTokens - run.outputTokens - toolTokens);
  return [
    { key: 'context', label: 'Context', tokens: context, tone: 'context' as const },
    ...tools,
    { key: 'output', label: 'Output and reasoning', tokens: run.outputTokens, tone: 'output' as const },
  ].filter((row) => row.tokens > 0);
}

function plural(n: number, one: string, many: string): string {
  return `${n} ${n === 1 ? one : many}`;
}

const quoted = (run: ProfileRun) => `“${run.name}”`;

export function runVerdict(run: ProfileRun, profile: SubagentProfile): string {
  const count = (kind: CallKind) => run.calls.filter((call) => call.kind === kind).length;
  const edits = count('edit');
  const commands = count('command');
  let verdict: string;
  if (run.passThrough && run.handoff) {
    const to = run.handoff.to;
    const wait = Math.min(run.end, to.end) - Math.max(run.start, to.start);
    verdict =
      `Made no edits and ran no commands. It spent ${formatTokens(run.ownTokens)} tokens on context and reads, ` +
      `then handed the assignment to ${quoted(to)} with ${Math.round(run.handoff.similarity * 100)}% of the wording unchanged` +
      (wait > 0 && !runsInBackground(to) ? `, and waited ${formatDuration(wait)} for it.` : '.');
  } else if (run === profile.root) {
    const direct = run.children.length;
    const more = profile.runs.length - 1 - direct;
    verdict = `Ran the session and started ${plural(direct, 'subagent', 'subagents')} directly.`;
    if (more > 0) verdict += ` Those started ${more} more.`;
  } else if (run.role === 'explore' && edits === 0) {
    const parts = [];
    if (count('read') > 0) parts.push(plural(count('read'), 'read', 'reads'));
    if (count('search') > 0) parts.push(plural(count('search'), 'search', 'searches'));
    if (commands > 0) parts.push(plural(commands, 'command', 'commands'));
    const parent = run.parent === profile.root ? 'main' : run.parent ? quoted(run.parent) : 'main';
    const label = commands > 0 ? 'Research' : 'Read-only research';
    verdict = `${label}${parts.length ? `: ${listJoin(parts)}` : ''}, returned to ${parent}.`;
  } else if (edits + commands > 0) {
    const parts = [];
    if (edits > 0) parts.push(plural(edits, 'edit', 'edits'));
    if (commands > 0) parts.push(plural(commands, 'command', 'commands'));
    verdict = `Did the work itself: ${parts.join(' and ')}.`;
  } else {
    verdict = 'Made no edits and ran no commands.';
  }
  const reads = profile.reads;
  if (reads) {
    const mine = run.calls.filter((call) => reads.flagged.has(call));
    const firsts = [...new Set(mine.filter((call) => reads.originals.has(call)).map((call) => call.path))];
    const repeats = [...new Set(mine.filter((call) => !reads.originals.has(call)).map((call) => call.path))];
    if (firsts.length) verdict += ` Other agents later read ${listJoin(firsts)} again.`;
    if (repeats.length) verdict += ` It re-read ${listJoin(repeats)}, which another agent had already read.`;
  }
  for (const pair of profile.edits?.pairs || []) {
    const gap = formatDuration(pair.second.call.at - pair.first.call.at);
    if (pair.first.run === run) {
      verdict += pair.stale
        ? ` Its edit of ${pair.path} may have been overwritten by ${quoted(pair.second.run)} ${gap} later.`
        : ` ${quoted(pair.second.run)} edited ${pair.path} ${gap} later, while both were running.`;
    } else if (pair.second.run === run) {
      verdict += pair.stale
        ? ` It edited ${pair.path} ${gap} after ${quoted(pair.first.run)} did, from a copy read before that edit.`
        : ` It edited ${pair.path} ${gap} after ${quoted(pair.first.run)} did, while both were running.`;
    }
  }
  return verdict;
}

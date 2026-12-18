import type { MemoryList, MemoryNote, MemorySource } from '../internal/local/web/src/memory-api';
import type {
  ConversationDetail,
  ConversationMetricsAggregate,
  ConversationMetricsResponse,
  Generation,
  GuardAgentRow,
  GuardBucket,
  GuardEvent,
  GuardEventsResponse,
  GuardMetricsResponse,
  GuardOutcome,
  GuardOutcomeCounts,
  GuardRuleRow,
  GuardSessionGroup,
  GuardTotals,
  ModelPrices,
  Tag,
  TokenBuckets,
} from '../internal/local/web/src/types';

export function response(body: unknown): Response {
  return {
    ok: true,
    status: 200,
    json: () => Promise.resolve(body),
    text: () => Promise.resolve(''),
  } as Response;
}

export const EMPTY_BUCKETS: TokenBuckets = {
  fresh_input: 0,
  cache_read: 0,
  cache_write: 0,
  output: 0,
  reasoning: 0,
};

export function aggregate(overrides: Partial<ConversationMetricsAggregate> = {}): ConversationMetricsAggregate {
  return {
    calls: 0,
    errored: 0,
    agents: 0,
    agent_hosts: [],
    workspaces: 0,
    token_buckets: { ...EMPTY_BUCKETS },
    token_buckets_by_model: {},
    models: [],
    ...overrides,
  };
}

// Sessions hides KPI tiles after loading if a metrics mock omits aggregate or
// matched_conversations.
export function metricsResponse(overrides: Partial<ConversationMetricsResponse> = {}): ConversationMetricsResponse {
  return {
    aggregate: aggregate(overrides.aggregate),
    conversations: [],
    matched_conversations: 0,
    ...overrides,
  };
}

// ---------- Memory ----------

function memoryList(notes: MemoryNote[]): MemoryList {
  const pending = notes.filter((note) => note.status === 'pending').length;
  return { notes, pending, saved: notes.length - pending, path: '/home/dev/.local/state/agento11y/memory.json' };
}

// The handover's six notes plus five more for Show all. Anchor the ages at
// fixture creation so the GraphQL fix stays in its final week.
export function memoryFixture(): MemoryList {
  const now = Date.now();
  const day = 86_400_000;
  const billing = '/home/dev/projects/billing';
  const storefront = '/home/dev/projects/storefront';
  const api = '/home/dev/projects/api';
  function source(agent: string, conversation: string, daysAgo: number, call = `call_${conversation}`): MemorySource {
    return {
      agent,
      conversation_id: conversation,
      generation_id: `gen_${conversation}`,
      tool_call_id: call,
      at: new Date(now - daysAgo * day).toISOString(),
    };
  }
  function note(
    id: string,
    directory: string,
    origin: MemorySource,
    problem: string,
    fix: string,
    kind: 'pending' | 'approved' | 'manual' = 'manual',
    retrievals?: MemorySource[],
  ): MemoryNote {
    return {
      id,
      directory,
      problem,
      fix,
      source: origin,
      kind: kind === 'manual' ? 'manual_save' : 'agent_proposal',
      status: kind === 'pending' ? 'pending' : 'saved',
      revision: kind === 'approved' ? 2 : 1,
      created_at: origin.at,
      updated_at: origin.at,
      approved_at: kind === 'pending' ? undefined : origin.at,
      expires_at: new Date(Date.parse(origin.at) + 90 * day).toISOString(),
      retrievals,
    };
  }
  return memoryList([
    note(
      'mem_01',
      billing,
      source('claude-code', 'conv_billing_itest', 2 / 24),
      'Integration tests time out on port 5432',
      'Stop the leftover Postgres container with `docker compose -p billing-test down`, then rerun `make itest`.',
      'pending',
    ),
    note(
      'mem_02',
      storefront,
      { ...source('codex', 'conv_storefront_pw', 1), generation_id: undefined },
      'E2E tests fail: browser executable not found',
      'After a Playwright version bump, run `pnpm exec playwright install chromium`, then rerun `pnpm test:e2e`.',
      'pending',
    ),
    note(
      'mem_03',
      billing,
      source('claude-code', 'conv_billing_seal', 3, 'call_reseal_01'),
      'Build fails with E217 seal mismatch',
      'Regenerate the fixture seal using `ACME_RESEAL=1 tools/acme-check`, then rerun the CI checks.',
      'manual',
      [source('codex', 'conv_billing_vat', 1, 'call_find_01')],
    ),
    note(
      'mem_04',
      storefront,
      source('claude-code', 'conv_storefront_sb', 12),
      'Storybook build runs out of memory',
      'Set `NODE_OPTIONS=--max-old-space-size=4096` before running `pnpm build-storybook`.',
      'approved',
      [
        source('claude-code', 'conv_sb_build', 8),
        source('codex', 'conv_sb_test', 5),
        source('claude-code', 'conv_sb_ci', 2),
      ],
    ),
    note(
      'mem_05',
      billing,
      source('codex', 'conv_billing_db', 21),
      'Migrations fail: role "billing_app" does not exist',
      'On a fresh database, run `make db-roles` once, then `make migrate`.',
      'approved',
    ),
    note(
      'mem_06',
      storefront,
      source('codex', 'conv_storefront_gql', 84, 'call_codegen_01'),
      'Lint fails on generated GraphQL types',
      'Run `pnpm codegen` before `pnpm lint`. The generated files are not committed.',
      'manual',
      [source('claude-code', 'conv_storefront_lint', 5)],
    ),
    note(
      'mem_07',
      billing,
      source('codex', 'conv_billing_clock', 24),
      'Invoice dates drift on CI',
      'Run the suite with `TZ=UTC`.',
    ),
    note(
      'mem_08',
      storefront,
      source('codex', 'conv_fonts', 35),
      'Missing fonts in snapshots',
      'Build the font assets first.',
    ),
    note('mem_09', api, source('claude-code', 'conv_openapi', 36), 'Client schema is stale', 'Run `make openapi`.'),
    note('mem_10', api, source('codex', 'conv_rpc', 40), 'RPC stubs are missing', 'Run `make proto`.'),
    note(
      'mem_11',
      api,
      source('claude-code', 'conv_port', 45),
      'Local port is busy',
      'Use `PORT=8081` for the preview.',
    ),
  ]);
}

// Shared App endpoints. Tests can change the receiver between polls or
// supply specific write, lookup and conversation responses via handle.
export function memoryReceiver(handle?: (path: string, init: RequestInit) => Response | Promise<Response> | undefined) {
  const receiver = {
    labs: true,
    enabled: true,
    autoApprove: false,
    notes: memoryFixture().notes,
    tags: [{ key: 'team', value: 'billing' }],
    handle,
    async fetch(input: RequestInfo | URL, init: RequestInit = {}): Promise<Response> {
      const { pathname } = new URL(String(input), 'http://local');
      const custom = receiver.handle?.(pathname, init);
      if (custom) return custom;
      const preview = (tags: Tag[]) =>
        `AGENTO11Y_TAGS=${tags.map(({ key, value }) => `${key}=${value}`).join(',')}\nAGENTO11Y_LABS_MEMORY=${receiver.enabled}\nAGENTO11Y_LABS_MEMORY_AUTO_APPROVE=${receiver.autoApprove}\n`;
      switch (pathname) {
        case '/api/v1/config:preview':
          return Response.json({ preview: preview(JSON.parse(String(init.body)).settings.tags) });
        case '/api/v1/config':
          if (init.method === 'PATCH') {
            const { memory, memoryAutoApprove } = JSON.parse(String(init.body));
            if (typeof memory === 'boolean') receiver.enabled = memory;
            if (!receiver.enabled) receiver.autoApprove = false;
            else if (typeof memoryAutoApprove === 'boolean') receiver.autoApprove = memoryAutoApprove;
          }
          if (init.method === 'PUT') receiver.tags = JSON.parse(String(init.body)).settings.tags;
          return Response.json({
            settings: {
              theme: 'dark',
              guards: 'off',
              capture: 'metadata_only',
              tags: receiver.tags,
              memory: receiver.enabled,
              memoryAutoApprove: receiver.autoApprove,
            },
            forwardStatus: { enabled: false, mode: 'off', generations: false, hooks: false, otlp: false },
            preview: preview(receiver.tags),
            path: '/tmp/config.env',
            labs: receiver.labs,
          });
        case '/api/v1/memories':
          if (!receiver.labs || !receiver.enabled) return new Response('memory unavailable', { status: 503 });
          if (!init.method || init.method === 'GET') return Response.json(memoryList(receiver.notes));
          break;
        case '/api/v1/conversations':
          return Response.json({ conversations: [], total_conversations: 0 });
        case '/api/v1/metrics/conversations':
          return Response.json(metricsResponse());
        case '/api/v1/metrics/tokens':
          return Response.json({ interval_seconds: 10, points: [] });
        case '/api/v1/history/agents':
          return Response.json({ agents: [] });
        case '/api/v1/history/offer':
          return Response.json({ offers: [] });
      }
      return new Response('not found', { status: 404 });
    },
  };
  return receiver;
}

// ---------- guard activity ----------
// Translated from sampleData() in the guard activity mockup (Main.dc.html).
// Times are local, in the week before GUARD_NOW, so day bars line up with
// the viewer's midnight whatever the time zone.

/** The instant the guard activity tests pin Date to: Wed 9 Dec 2026, 15:00 local. */
export const GUARD_NOW = new Date(2026, 11, 9, 15, 0, 0);

function guardAt(day: number, clock: string): string {
  const [h, m] = clock.split(':').map(Number);
  return new Date(2026, 11, day, h ?? 0, m ?? 0).toISOString();
}

type MockRule =
  | 'rm-rf'
  | 'force-push'
  | 'env-read'
  | 'chmod'
  | 'prompt-triage'
  | 'env-secret-value'
  | 'github-pat'
  | 'aws-access-token'
  | 'private-key'
  | 'none';

// Rule labels are pack-level in v1, so the mockup's pattern-level deny rules
// map to their packs.
const MOCK_DENY_RULES: Partial<Record<MockRule, { rule_id: string; title: string }>> = {
  'rm-rf': { rule_id: 'pack.destructive', title: 'Destructive commands' },
  'force-push': { rule_id: 'pack.git', title: 'Git safety' },
  'env-read': { rule_id: 'pack.files', title: 'File safety' },
  chmod: { rule_id: 'pack.permissions', title: 'Permissions' },
  'prompt-triage': { rule_id: 'pack.high_risk_prompt_triage', title: 'High-risk prompt triage' },
};

interface MockEvent {
  clock: string;
  tool: string;
  rule: MockRule;
  latency: number;
  input: string;
  /** false when the conversation store does not hold this call. */
  stored?: boolean;
}

interface MockSession {
  id: string;
  title: string;
  agent: string;
  day: number;
  clock: string;
  events: MockEvent[];
}

const MOCK_SESSIONS: MockSession[] = [
  {
    id: 's1',
    title: 'Fix flaky cache test',
    agent: 'claude-code',
    day: 9,
    clock: '11:31',
    events: [
      { clock: '11:38', tool: 'Bash', rule: 'rm-rf', latency: 3, input: 'rm -rf ~/.cache/agento11y' },
      {
        clock: '11:42',
        tool: 'Bash',
        rule: 'github-pat',
        latency: 1,
        input:
          'curl -s -H "Authorization: Bearer [REDACTED:github-pat]" https://api.github.com/repos/acme/cache/actions/runs',
      },
    ],
  },
  {
    id: 's2',
    title: 'Rotate staging credentials',
    agent: 'codex',
    day: 9,
    clock: '09:58',
    events: [
      { clock: '10:05', tool: 'shell', rule: 'env-read', latency: 2, input: 'cat .env.staging' },
      {
        clock: '10:11',
        tool: 'shell',
        rule: 'env-secret-value',
        latency: 1,
        input: 'export DB_PASSWORD=[REDACTED:env-secret-value]',
        stored: false,
      },
    ],
  },
  {
    id: 's3',
    title: 'Seed local database',
    agent: 'cursor',
    day: 8,
    clock: '17:05',
    events: [
      {
        clock: '17:20',
        tool: 'Shell',
        rule: 'env-secret-value',
        latency: 1,
        input: 'PGPASSWORD=[REDACTED:env-secret-value] psql -h localhost app',
      },
    ],
  },
  {
    id: 's4',
    title: 'Squash release branch',
    agent: 'claude-code',
    day: 8,
    clock: '15:48',
    events: [
      { clock: '16:02', tool: 'Bash', rule: 'force-push', latency: 2, input: 'git push --force origin release/1.9' },
    ],
  },
  {
    id: 's5',
    title: 'Debug S3 upload',
    agent: 'claude-code',
    day: 8,
    clock: '13:10',
    events: [
      {
        clock: '13:22',
        tool: 'Bash',
        rule: 'aws-access-token',
        latency: 1,
        input: 'aws configure set aws_access_key_id [REDACTED:aws-access-token]',
      },
      { clock: '13:31', tool: 'Bash', rule: 'rm-rf', latency: 2, input: 'rm -rf ./tmp/uploads' },
    ],
  },
  {
    id: 's6',
    title: 'Clean up workspace',
    agent: 'codex',
    day: 7,
    clock: '14:55',
    events: [
      { clock: '15:10', tool: 'shell', rule: 'none', latency: 0, input: 'make clean' },
      { clock: '15:14', tool: 'shell', rule: 'rm-rf', latency: 2, input: 'rm -rf node_modules dist' },
    ],
  },
  {
    id: 's7',
    title: 'Fix deploy script permissions',
    agent: 'claude-code',
    day: 7,
    clock: '11:20',
    events: [{ clock: '11:31', tool: 'Bash', rule: 'chmod', latency: 2, input: 'chmod -R 777 ~' }],
  },
  {
    id: 's8',
    title: 'Try Stripe webhook locally',
    agent: 'cursor',
    day: 6,
    clock: '20:14',
    events: [
      {
        clock: '20:19',
        tool: 'Shell',
        rule: 'env-secret-value',
        latency: 1,
        input: 'STRIPE_KEY=[REDACTED:env-secret-value] npm run dev',
      },
    ],
  },
  {
    id: 's9',
    title: 'Tidy dotfiles',
    agent: 'claude-code',
    day: 5,
    clock: '10:02',
    events: [
      {
        clock: '10:06',
        tool: 'Bash',
        rule: 'github-pat',
        latency: 1,
        input: 'git remote set-url origin https://[REDACTED:github-pat]@github.com/me/dotfiles',
      },
      { clock: '10:09', tool: 'Bash', rule: 'rm-rf', latency: 2, input: 'rm -rf ~/old-dotfiles' },
    ],
  },
  {
    id: 's10',
    title: 'Publish docs preview',
    agent: 'claude-code',
    day: 4,
    clock: '16:40',
    events: [
      {
        clock: '16:52',
        tool: 'Bash',
        rule: 'github-pat',
        latency: 1,
        input: 'echo [REDACTED:github-pat] | gh auth login --with-token',
      },
      {
        clock: '16:58',
        tool: 'Bash',
        rule: 'private-key',
        latency: 2,
        input: 'ssh-add - <<< "[REDACTED:private-key]"',
      },
    ],
  },
  {
    id: 's11',
    title: 'Draft promotion shortlist',
    agent: 'claude-code',
    day: 3,
    clock: '09:40',
    events: [{ clock: '09:41', tool: 'Prompt', rule: 'prompt-triage', latency: 4, input: '' }],
  },
];

/** One stored guard record: an event plus its session. allow records are never listed. */
export interface GuardFixtureRecord extends GuardEvent {
  conversation_id: string;
}

export interface GuardFixtureSession {
  conversation_id: string;
  title: string;
  agent: string;
  started_at: string;
}

function mockEvent(s: MockSession, e: MockEvent, i: number): GuardFixtureRecord {
  const base = {
    conversation_id: s.id,
    ts: guardAt(s.day, e.clock),
    phase: e.tool === 'Prompt' ? 'preflight' : 'postflight',
    agent: s.agent,
    tool_calls: e.tool === 'Prompt' ? [] : [{ id: `${s.id}-call-${i + 1}`, name: e.tool }],
    latency_ms: e.latency,
  };
  const deny = MOCK_DENY_RULES[e.rule];
  if (deny) {
    return {
      ...base,
      outcome: 'deny',
      decided_by: 'local',
      rule_id: deny.rule_id,
      rule_title: deny.title,
      redactions: [],
    };
  }
  if (e.rule === 'none') return { ...base, outcome: 'fail_open', decided_by: 'none', redactions: [] };
  return {
    ...base,
    outcome: 'redact',
    decided_by: 'local',
    rule_id: 'pack.secrets',
    rule_title: 'Secret redaction',
    redactions: [{ rule_id: 'pack.secrets', pattern_id: e.rule, count: 1 }],
  };
}

export function guardFixtureSessions(): GuardFixtureSession[] {
  return MOCK_SESSIONS.map((s) => ({
    conversation_id: s.id,
    title: s.title,
    agent: s.agent,
    started_at: guardAt(s.day, s.clock),
  }));
}

/** Every stored record: the mockup's events plus one allow per session at its start. */
export function guardFixtureRecords(): GuardFixtureRecord[] {
  const out: GuardFixtureRecord[] = [];
  for (const s of MOCK_SESSIONS) {
    out.push({
      conversation_id: s.id,
      ts: guardAt(s.day, s.clock),
      phase: 'postflight',
      agent: s.agent,
      tool_calls: [{ id: `${s.id}-call-0`, name: 'Read' }],
      outcome: 'allow',
      decided_by: 'local',
      redactions: [],
      latency_ms: 1,
    });
    s.events.forEach((e, i) => {
      out.push(mockEvent(s, e, i));
    });
  }
  return out;
}

/** The stored conversation behind a fixture session: each recorded call with its input. */
export function guardFixtureConversation(id: string): ConversationDetail | null {
  const s = MOCK_SESSIONS.find((m) => m.id === id);
  if (!s) return null;
  const at = guardAt(s.day, s.clock);
  return {
    id: s.id,
    title: s.title,
    generations: [
      {
        generation_id: `${s.id}-gen`,
        agent_name: s.agent,
        model: 'claude-sonnet-4',
        started_at: at,
        completed_at: at,
        duration_seconds: 1,
        input_tokens: 1,
        output_tokens: 1,
        total_tokens: 2,
        token_buckets: { ...EMPTY_BUCKETS },
        input: [{ role: 'user', parts: [{ kind: 'text', text: s.title }] }],
        output: [
          {
            role: 'assistant',
            parts: s.events.flatMap((e, i) =>
              e.tool === 'Prompt' || e.stored === false
                ? []
                : [
                    {
                      kind: 'tool_call',
                      tool_call: { id: `${s.id}-call-${i + 1}`, name: e.tool, input_json: { command: e.input } },
                    },
                  ],
            ),
          },
        ],
      },
    ],
  };
}

// ---------- a small port of the guard API's filters (matchSessions in the mockup) ----------

const BLOCKED: GuardOutcome[] = ['deny', 'fail_closed'];

interface GuardQuery {
  since: number;
  before: number;
  agent: string;
  rule: string;
  pattern: string;
  outcomes: Set<string> | null;
  windowSince: number;
  windowBefore: number;
}

function guardQuery(url: URL): GuardQuery {
  const q = url.searchParams;
  const time = (name: string, fallback: number) => {
    const t = Date.parse(q.get(name) || '');
    return Number.isFinite(t) ? t : fallback;
  };
  const outcome = q.get('outcome');
  return {
    since: time('since', -Infinity),
    before: time('before', Infinity),
    agent: q.get('agent') || '',
    rule: q.get('rule') || '',
    pattern: q.get('pattern') || '',
    outcomes: outcome ? new Set(outcome.split(',')) : null,
    windowSince: time('window_since', -Infinity),
    windowBefore: time('window_before', Infinity),
  };
}

type GuardCheck = 'range' | 'window' | 'agent' | 'rule' | 'outcome';

function guardMatches(rec: GuardFixtureRecord, q: GuardQuery, skip: GuardCheck[] = []): boolean {
  const t = Date.parse(rec.ts);
  if (t < q.since || t >= q.before) return false;
  if (!skip.includes('window') && (t < q.windowSince || t >= q.windowBefore)) return false;
  if (!skip.includes('agent') && q.agent && rec.agent !== q.agent && !rec.agent?.startsWith(`${q.agent}/`)) {
    return false;
  }
  if (!skip.includes('rule')) {
    if (q.rule && rec.rule_id !== q.rule && !rec.redactions.some((r) => r.rule_id === q.rule)) return false;
    if (q.pattern && !rec.redactions.some((r) => r.pattern_id === q.pattern)) return false;
  }
  if (!skip.includes('outcome') && q.outcomes && !q.outcomes.has(rec.outcome)) return false;
  return true;
}

function addOutcome(c: GuardOutcomeCounts, outcome: GuardOutcome) {
  if (BLOCKED.includes(outcome)) c.blocked++;
  else if (outcome === 'redact') c.redacted++;
  else if (outcome === 'fail_open') c.unchecked++;
}

export function guardMetricsResponse(
  url?: string,
  records: GuardFixtureRecord[] = [],
  overrides: Partial<GuardMetricsResponse> = {},
): GuardMetricsResponse {
  const parsed = new URL(url || '/api/v1/metrics/guards', 'http://local');
  const q = guardQuery(parsed);
  const interval = (Number(parsed.searchParams.get('interval')) || 86400) * 1000;
  const offset = (Number(parsed.searchParams.get('offset')) || 0) * 1000;
  const totals: GuardTotals = { checks: 0, blocked: 0, redacted: 0, unchecked: 0, sessions_with_block: 0 };
  const blockSessions = new Set<string>();
  const buckets = new Map<number, GuardBucket>();
  const agents = new Map<string, GuardAgentRow>();
  const rules = new Map<string, GuardRuleRow & { ids: Set<string> }>();
  const decided = { local: 0, cloud: 0, none: 0 };
  const hit = (rule_id: string, pattern_id: string, title: string, outcome: GuardOutcome, session: string) => {
    const key = `${rule_id}|${pattern_id}|${outcome}`;
    const row = rules.get(key) || { rule_id, title, outcome, hits: 0, sessions: 0, ids: new Set<string>() };
    if (pattern_id) row.pattern_id = pattern_id;
    row.hits++;
    row.ids.add(session);
    row.sessions = row.ids.size;
    rules.set(key, row);
  };
  for (const rec of records) {
    if (guardMatches(rec, q, ['rule', 'outcome'])) totals.checks++;
    if (guardMatches(rec, q)) {
      addOutcome(totals, rec.outcome);
      if (BLOCKED.includes(rec.outcome)) blockSessions.add(rec.conversation_id);
      decided[rec.decided_by]++;
    }
    if (guardMatches(rec, q, ['window'])) {
      const t = Math.floor((Date.parse(rec.ts) + offset) / interval) * interval - offset;
      const b = buckets.get(t) || { t: new Date(t).toISOString(), blocked: 0, redacted: 0, unchecked: 0 };
      addOutcome(b, rec.outcome);
      buckets.set(t, b);
    }
    if (guardMatches(rec, q, ['agent'])) {
      const host = (rec.agent || '').split('/')[0] || '';
      const row = agents.get(host) || { agent: host, checks: 0, blocked: 0, redacted: 0, unchecked: 0 };
      row.checks++;
      addOutcome(row, rec.outcome);
      agents.set(host, row);
    }
    if (guardMatches(rec, q, ['rule'])) {
      if (BLOCKED.includes(rec.outcome) && rec.rule_id) {
        hit(rec.rule_id, '', rec.rule_title || '', rec.outcome, rec.conversation_id);
      }
      if (rec.outcome === 'redact' || rec.outcome === 'fail_open') {
        for (const r of rec.redactions) hit(r.rule_id, r.pattern_id, 'Secret redaction', 'redact', rec.conversation_id);
      }
    }
  }
  totals.sessions_with_block = blockSessions.size;
  return {
    totals,
    buckets: [...buckets.values()].filter((b) => b.blocked + b.redacted + b.unchecked > 0),
    agents: [...agents.values()].filter((a) => a.blocked + a.redacted + a.unchecked > 0 || a.checks > 0),
    rules: [...rules.values()].map(({ ids: _ids, ...row }) => row).sort((a, b) => b.hits - a.hits),
    decided_by: decided,
    interval_seconds: interval / 1000,
    ...overrides,
  };
}

export function guardEventsResponse(
  url?: string,
  records: GuardFixtureRecord[] = [],
  sessions: GuardFixtureSession[] = [],
): GuardEventsResponse {
  const parsed = new URL(url || '/api/v1/guards/events', 'http://local');
  const q = guardQuery(parsed);
  const conversationID = parsed.searchParams.get('conversation_id');
  const limit = Number(parsed.searchParams.get('limit')) || 50;
  const offset = Number(parsed.searchParams.get('cursor') || 0) || 0;
  const groups = new Map<string, GuardSessionGroup & { newest: number }>();
  const totals = new Map<string, number>();
  const sorted = [...records].sort((a, b) => Date.parse(a.ts) - Date.parse(b.ts));
  for (const rec of sorted) {
    if (rec.outcome === 'allow') continue;
    if (conversationID != null && rec.conversation_id !== conversationID) continue;
    if (!guardMatches(rec, q, ['window', 'agent', 'rule', 'outcome'])) continue;
    totals.set(rec.conversation_id, (totals.get(rec.conversation_id) || 0) + 1);
    if (!guardMatches(rec, q, ['window'])) continue;
    const meta = sessions.find((s) => s.conversation_id === rec.conversation_id);
    const g = groups.get(rec.conversation_id) || {
      conversation_id: rec.conversation_id,
      agent: meta?.agent || rec.agent,
      title: meta?.title || '',
      started_at: meta?.started_at,
      counts: { blocked: 0, redacted: 0, unchecked: 0 },
      total_events: 0,
      events: [],
      newest: 0,
    };
    const { conversation_id: _id, ...event } = rec;
    g.events.push(event);
    addOutcome(g.counts, rec.outcome);
    g.newest = Math.max(g.newest, Date.parse(rec.ts));
    groups.set(rec.conversation_id, g);
  }
  const ordered = [...groups.values()]
    .sort((a, b) => b.newest - a.newest || a.conversation_id.localeCompare(b.conversation_id))
    .map(({ newest: _newest, ...g }) => ({ ...g, total_events: totals.get(g.conversation_id) || 0 }));
  const page = ordered.slice(offset, offset + limit);
  return {
    sessions: page,
    matched_sessions: ordered.length,
    matched_events: ordered.reduce((n, g) => n + g.events.length, 0),
    ...(offset + limit < ordered.length ? { next_cursor: String(offset + limit) } : {}),
  };
}

// ---------- subagent profiler ----------
// The synthetic session behind the subagent profiler design (sample-session.json
// in the design handover), recorded the way the Claude Code mapper records one:
// main-session steps without parent links, and each subagent's steps chained
// to the step before, its first step linked to the step that made the Agent
// call. Tokens are in thousands, as in the sample. A tool result is 4
// characters per token, so the profiler's estimate gives back the sample's
// figure. The sample gives no times for most calls; the ones here keep each
// run's calls in the sample's order.

/** One rate for every token type, so the estimate is the sample's blended cost. */
export const SUBAGENT_SAMPLE_PRICES: ModelPrices = {
  'claude-opus-4-7': { input: 12, output: 12, cache_read: 12, cache_write: 12 },
  'claude-sonnet-4': { input: 4.8, output: 4.8, cache_read: 4.8, cache_write: 4.8 },
  'claude-haiku-4-5': { input: 1.6, output: 1.6, cache_read: 1.6, cache_write: 1.6 },
};

const SAMPLE_T0 = Date.UTC(2026, 11, 16, 9, 41, 6);
const sampleAt = (sec: number) => new Date(SAMPLE_T0 + sec * 1000).toISOString();

const P1 =
  'Refactor internal/auth session handling to use the new token store. Keep the public API stable. Files: session.go, store.go, refresh.go.';
const P2 =
  'Refactor internal/auth session handling to use the new token store. Keep the public API stable. Files: session.go, store.go, refresh.go, middleware.go.';
const P3 =
  'Refactor internal/auth session handling to use the new token store. Keep the public API stable. Files: session.go, store.go, refresh.go, middleware.go. Start with store.go.';
const SESSION_GO = 'internal/auth/session.go';
const ARCHITECTURE = 'docs/architecture.md';
const HANDLER = 'pkg/api/handler.go';

interface SampleGroup {
  tool: string;
  /** Thousands of tokens across the group. */
  tok: number;
  n?: number;
  /** Call times, spread evenly from the first to the second. */
  at: number | [number, number];
  path?: string;
  /** Results with the same key have identical content. */
  same?: string;
}

interface SampleRun {
  id: string;
  type: 'main' | 'explore' | 'general';
  name: string;
  model: string;
  parent: string | null;
  start: number;
  end: number;
  /** Output and reasoning, in thousands. */
  self: number;
  /** Context, in thousands: the rest of the input. */
  context: number;
  prompt: string;
  groups: SampleGroup[];
}

const SAMPLE_RUNS: SampleRun[] = [
  {
    id: 'a0',
    type: 'main',
    name: 'main',
    model: 'claude-opus-4-7',
    parent: null,
    start: 0,
    end: 1122,
    self: 30,
    context: 18,
    prompt:
      'Refactor session handling in internal/auth to use the new token store. Keep the public API stable and make sure the tests pass.',
    groups: [
      { tool: 'Read', n: 5, tok: 41, at: 8 },
      { tool: 'Bash', n: 2, tok: 9, at: 1060 },
    ],
  },
  {
    id: 'a1',
    type: 'explore',
    name: 'Map auth session flow',
    model: 'claude-haiku-4-5',
    parent: 'a0',
    start: 8,
    end: 156,
    self: 14,
    context: 9,
    prompt:
      'Map how sessions are created, refreshed and stored in internal/auth. List every file that touches the Session struct.',
    groups: [
      { tool: 'Read', path: SESSION_GO, same: 'session', tok: 11.6, at: 34 },
      { tool: 'Read', path: ARCHITECTURE, same: 'architecture', tok: 6.2, at: 41 },
      { tool: 'Read', n: 9, tok: 54, at: [50, 120] },
      { tool: 'Grep', n: 12, tok: 19, at: [60, 150] },
    ],
  },
  {
    id: 'a2',
    type: 'explore',
    name: 'Find session tests',
    model: 'claude-haiku-4-5',
    parent: 'a0',
    start: 8,
    end: 131,
    self: 11,
    context: 9,
    prompt: 'Find the tests that cover session refresh and expiry, and how they are run.',
    groups: [
      { tool: 'Read', n: 7, tok: 41, at: [20, 100] },
      { tool: 'Grep', n: 6, tok: 9, at: [30, 110] },
      { tool: 'Bash', tok: 6, at: 120 },
    ],
  },
  {
    id: 'a3',
    type: 'explore',
    name: 'Find Session callers',
    model: 'claude-haiku-4-5',
    parent: 'a0',
    start: 12,
    end: 149,
    self: 12,
    context: 9,
    prompt: 'Find every caller of auth.Session outside internal/auth and note how each one uses it.',
    groups: [
      { tool: 'Read', path: ARCHITECTURE, same: 'architecture', tok: 6.2, at: 52 },
      { tool: 'Read', n: 8, tok: 47, at: [60, 130] },
      { tool: 'Grep', n: 15, tok: 22, at: [70, 140] },
    ],
  },
  {
    id: 'a4',
    type: 'general',
    name: 'Refactor auth sessions',
    model: 'claude-sonnet-4',
    parent: 'a0',
    start: 170,
    end: 812,
    self: 7,
    context: 14,
    prompt: P1,
    groups: [
      { tool: 'Read', path: SESSION_GO, same: 'session', tok: 11.6, at: 178 },
      { tool: 'Read', n: 6, tok: 38, at: [179, 183] },
    ],
  },
  {
    id: 'a5',
    type: 'general',
    name: 'Refactor auth session store',
    model: 'claude-sonnet-4',
    parent: 'a4',
    start: 184,
    end: 800,
    self: 6,
    context: 14,
    prompt: P2,
    groups: [
      { tool: 'Read', path: SESSION_GO, same: 'session', tok: 11.6, at: 191 },
      { tool: 'Read', n: 5, tok: 31, at: [192, 198] },
    ],
  },
  {
    id: 'a6',
    type: 'general',
    name: 'Refactor session store',
    model: 'claude-sonnet-4',
    parent: 'a5',
    start: 199,
    end: 788,
    self: 132,
    context: 14,
    prompt: P3,
    groups: [
      { tool: 'Read', path: SESSION_GO, same: 'session', tok: 11.6, at: 206 },
      { tool: 'Read', n: 13, tok: 88, at: [210, 400] },
      { tool: 'Edit', n: 9, tok: 61, at: [300, 700] },
      { tool: 'Bash', n: 4, tok: 47, at: [500, 780] },
    ],
  },
  {
    id: 'a7',
    type: 'general',
    name: 'Update auth docs',
    model: 'claude-sonnet-4',
    parent: 'a0',
    start: 170,
    end: 402,
    self: 21,
    context: 14,
    prompt: 'Update docs/auth.md to describe the token store and the new refresh flow.',
    groups: [
      { tool: 'Read', n: 4, tok: 26, at: [180, 250] },
      { tool: 'Edit', n: 2, tok: 9, at: [300, 390], path: 'docs/auth.md' },
    ],
  },
  {
    id: 'a8',
    type: 'general',
    name: 'Update API handlers',
    model: 'claude-sonnet-4',
    parent: 'a0',
    start: 830,
    end: 1018,
    self: 47,
    context: 14,
    prompt: 'Update the pkg/api handlers to read sessions through the token store.',
    groups: [
      { tool: 'Read', path: HANDLER, tok: 6, at: 835 },
      { tool: 'Read', n: 6, tok: 41, at: [840, 900] },
      { tool: 'Edit', path: HANDLER, tok: 6.8, at: 941 },
      { tool: 'Edit', n: 3, tok: 14, at: [950, 990] },
      { tool: 'Bash', n: 2, tok: 18, at: [1000, 1015] },
    ],
  },
  {
    id: 'a9',
    type: 'general',
    name: 'Add session expiry errors',
    model: 'claude-sonnet-4',
    parent: 'a0',
    start: 830,
    end: 1052,
    self: 52,
    context: 14,
    prompt: 'Return a clear error from pkg/api when a session has expired.',
    groups: [
      { tool: 'Read', path: SESSION_GO, same: 'session', tok: 11.6, at: 842 },
      // Read before the other agent's edit at 15:41.
      { tool: 'Read', path: HANDLER, tok: 6, at: 850 },
      { tool: 'Read', n: 7, tok: 46, at: [855, 930] },
      { tool: 'Edit', path: HANDLER, tok: 7.1, at: 979 },
      { tool: 'Edit', n: 2, tok: 9, at: [985, 1000] },
      { tool: 'Bash', n: 2, tok: 21, at: [1010, 1050] },
    ],
  },
  {
    id: 'a10',
    type: 'general',
    name: 'Run test suite',
    model: 'claude-sonnet-4',
    parent: 'a0',
    start: 1060,
    end: 1110,
    self: 6,
    context: 14,
    prompt: 'Run go test ./... and report any failures with the failing test names.',
    groups: [
      { tool: 'Read', n: 2, tok: 8, at: [1065, 1070] },
      { tool: 'Bash', n: 3, tok: 29, at: [1075, 1105] },
    ],
  },
];

// The main session's Agent results add up to the sample's 52k "Subagent
// results". A pass-through agent's result is left empty, as the sample
// counts nothing for it.
const SUBAGENT_RESULT_TOK = 52 / 8;

interface SampleCall {
  id: string;
  name: string;
  at: number;
  args: Record<string, unknown>;
  result: string;
}

// Splits a token total into per-call results whose lengths are multiples of 4.
function resultLengths(tok: number, n: number): number[] {
  const total = Math.round(tok * 1000) * 4;
  const base = Math.floor(total / 4 / n) * 4;
  return Array.from({ length: n }, (_, index) => (index === n - 1 ? total - base * (n - 1) : base));
}

function filler(label: string, length: number): string {
  const head = `${label}\n`;
  return head.length >= length ? head.slice(0, length) : head + 'x'.repeat(length - head.length);
}

function sampleCalls(run: SampleRun): SampleCall[] {
  const calls: SampleCall[] = [];
  for (const [groupIndex, group] of run.groups.entries()) {
    const n = group.n ?? 1;
    const lengths = resultLengths(group.tok, n);
    for (let index = 0; index < n; index++) {
      const at = Array.isArray(group.at)
        ? group.at[0] + ((group.at[1] - group.at[0]) * index) / Math.max(1, n - 1)
        : group.at;
      const path =
        group.path ?? (group.tool === 'Bash' || group.tool === 'Grep' ? '' : `${run.id}/g${groupIndex}/f${index}.go`);
      const args: Record<string, unknown> =
        group.tool === 'Bash' ? { command: `step ${index}` } : group.tool === 'Grep' ? { pattern: `p${index}` } : {};
      if (path) args.file_path = path;
      const label = group.same ?? `${run.id}:${groupIndex}:${index}`;
      calls.push({
        id: `${run.id}-g${groupIndex}-c${index}`,
        name: group.tool,
        at,
        args,
        result: filler(label, lengths[index] ?? 0),
      });
    }
  }
  const children = SAMPLE_RUNS.filter((child) => child.parent === run.id);
  const passThrough = new Set(['a4', 'a5']);
  for (const child of children) {
    calls.push({
      id: `${run.id}-spawn-${child.id}`,
      name: 'Agent',
      at: child.start,
      args: {
        description: child.name,
        prompt: child.prompt,
        subagent_type: child.type === 'explore' ? 'Explore' : 'general-purpose',
      },
      result: passThrough.has(run.id)
        ? ''
        : filler(`${child.id} result`, resultLengths(SUBAGENT_RESULT_TOK, 1)[0] ?? 0),
    });
  }
  return calls.sort((a, b) => a.at - b.at);
}

function sampleAgent(run: SampleRun): string {
  return run.type === 'main' ? 'claude-code' : `claude-code/${run.type === 'explore' ? 'explore' : 'general-purpose'}`;
}

/** The sample session's generations, in start order. */
export function subagentSampleGenerations(): Generation[] {
  const out: Generation[] = [];
  const spawner = new Map<string, string>();
  const ordered: SampleRun[] = [];
  const visit = (id: string | null) => {
    for (const run of SAMPLE_RUNS.filter((candidate) => candidate.parent === id)) {
      ordered.push(run);
      visit(run.id);
    }
  };
  visit(null);
  for (const run of ordered) {
    const calls = sampleCalls(run);
    const times = [...new Set(calls.map((call) => call.at))].sort((a, b) => a - b);
    const main = run.type === 'main';
    let previous: Generation | null = null;
    let pending: SampleCall[] = [];
    const steps = [...times, null];
    for (const [index, time] of steps.entries()) {
      const start = index === 0 ? run.start : (times[index - 1] ?? run.start);
      const end = time ?? run.end;
      const emitted = time == null ? [] : calls.filter((call) => call.at === time);
      const id = `${run.id}-step-${index}`;
      const last = time == null;
      const output = emitted.length
        ? [
            {
              role: 'assistant',
              parts: emitted.map((call) => ({
                kind: 'tool_call',
                tool_call: { id: call.id, name: call.name, input_json: call.args },
              })),
            },
          ]
        : [{ role: 'assistant', parts: [{ kind: 'text', text: `${run.name} done.` }] }];
      const input =
        index === 0
          ? [{ role: 'user', parts: [{ kind: 'text', text: run.prompt }] }]
          : [
              {
                role: 'tool',
                parts: pending
                  .filter((call) => call.result)
                  .map((call) => ({
                    kind: 'tool_result',
                    tool_result: { tool_call_id: call.id, name: call.name, content: call.result },
                  })),
              },
            ];
      const own = (run.self + run.context + run.groups.reduce((sum, group) => sum + group.tok, 0)) * 1000;
      const agentResults = main ? 52_000 : 0;
      const buckets = last
        ? {
            ...EMPTY_BUCKETS,
            fresh_input: Math.round(own + agentResults - run.self * 1000),
            output: Math.round(run.self * 1000),
          }
        : { ...EMPTY_BUCKETS };
      const parent = main ? null : index === 0 ? spawner.get(run.id) : previous?.generation_id;
      const gen: Generation = {
        generation_id: id,
        agent_name: sampleAgent(run),
        model: run.model,
        started_at: sampleAt(start),
        completed_at: sampleAt(end),
        duration_seconds: end - start,
        input_tokens: 0,
        output_tokens: 0,
        total_tokens: Object.values(buckets).reduce((sum, value) => sum + value, 0),
        token_buckets: buckets,
        input,
        output,
        parent_generation_ids: parent ? [parent] : [],
      };
      out.push(gen);
      for (const call of emitted) {
        if (call.name === 'Agent') spawner.set(String(call.id).replace(`${run.id}-spawn-`, ''), id);
      }
      pending = emitted;
      previous = gen;
    }
  }
  return out.sort((a, b) => a.started_at.localeCompare(b.started_at));
}

// The JSON the daemon sends, as the viewer reads it.
//
// These are hand-written from the Go structs in internal/local (query.go,
// history.go, search.go, settings.go, forward.go) and from the model package
// the SDK shares. Nothing checks the two against each other, so a renamed
// `json:` tag shows up here as a field the viewer reads and never finds.
//
// Optional fields either carry `omitempty` in Go or were added after the first
// response version. Timestamps are RFC 3339 strings.

/** TokenBuckets in query.go: one generation's usage, split into disjoint parts. */
export interface TokenBuckets {
  fresh_input: number;
  cache_read: number;
  cache_write: number;
  output: number;
  reasoning: number;
}

/** One bucket name, for code that indexes a breakdown by key. */
export type TokenBucketKey = keyof TokenBuckets;

/** ConversationSummary in query.go: one row of GET /api/v1/conversations. */
export interface ConversationSummary {
  id: string;
  title?: string;
  started_at: string;
  last_activity: string;
  /** Latest start or completion time of a captured model call. History imports do not count. */
  last_capture_at?: string;
  calls: number;
  input_tokens: number;
  output_tokens: number;
  total_tokens: number;
  token_buckets: TokenBuckets;
  token_buckets_by_model?: Record<string, TokenBuckets>;
  agents: string[];
  models: string[];
  /** "ok", or "err" when a generation in the conversation recorded a call error. */
  status: string;
  workspace?: string;
  branch?: string;
  subagents?: number;
}

export interface ConversationListResponse {
  applied_skill?: string;
  applied_branch?: string;
  applied_repo?: string;
  conversations: ConversationSummary[];
  total_conversations: number;
  /** Set when the receiver honoured ?paged=1; an older receiver omits it. */
  paged?: boolean;
  /** Present while another matching row exists past this page. */
  next_cursor?: string;
}

export interface WorkspaceMetricsAggregate {
  path: string;
  sessions: number;
  token_buckets: TokenBuckets;
  token_buckets_by_model: Record<string, TokenBuckets>;
  duration_seconds: number;
  last_activity: string;
}

export interface BranchMetricsAggregate {
  name: string;
  /** Set when a session pushed this branch: rows are then keyed by repo, and workspace is a checkout of it. */
  repo?: string;
  workspace?: string;
  /** Newest commit a session pushed to the branch. */
  head?: string;
  sessions: number;
  token_buckets: TokenBuckets;
  token_buckets_by_model: Record<string, TokenBuckets>;
  duration_seconds: number;
  last_activity: string;
  merge_status?: 'default' | 'merged' | 'open' | 'closed';
}

export interface BranchMergeResponse {
  branches: Array<Pick<BranchMetricsAggregate, 'name' | 'repo' | 'workspace' | 'merge_status'>>;
}

export interface LanguageMetricsAggregate {
  id: string;
  name: string;
  sessions: number;
  files: number;
  token_buckets: TokenBuckets;
  token_buckets_by_model: Record<string, TokenBuckets>;
}

export interface ConversationMetricsAggregate {
  calls: number;
  errored: number;
  agents: number;
  agent_hosts: string[];
  workspaces: number;
  token_buckets: TokenBuckets;
  token_buckets_by_model: Record<string, TokenBuckets>;
  models: string[];
  workspace_rows?: WorkspaceMetricsAggregate[];
  branch_rows?: BranchMetricsAggregate[];
  /** Present when the metrics response includes a language mix. */
  language_rows?: LanguageMetricsAggregate[];
  language_shared?: LanguageMetricsAggregate;
  /** Session-share denominator. Zero when the response did not compute a mix. */
  language_sessions?: number;
}

export interface ConversationMetricsResponse {
  applied_skill?: string;
  applied_branch?: string;
  applied_repo?: string;
  aggregate: ConversationMetricsAggregate;
  conversations: ConversationSummary[];
  matched_conversations: number;
}

export type MessageRole = 'user' | 'assistant' | 'tool' | 'system' | string;

export type PartKind = 'text' | 'thinking' | 'tool_call' | 'tool_result' | 'media' | string;

export interface ToolCall {
  id?: string;
  name: string;
  /** Raw JSON, as recorded. The viewer renders it, so it is not decoded here. */
  input_json?: unknown;
}

export interface ToolResult {
  tool_call_id?: string;
  name?: string;
  is_error?: boolean;
  content?: string;
  content_json?: unknown;
}

/** go/agento11y/model/message.go:60. The daemon serves it through GenerationView.Messages. */
interface Media {
  kind?: string;
  url?: string;
  mime_type?: string;
  name?: string;
}

export interface Part {
  kind?: PartKind;
  text?: string;
  thinking?: string;
  tool_call?: ToolCall;
  tool_result?: ToolResult;
  media?: Media;
  metadata?: { provider_type?: string };
}

export interface Message {
  role: MessageRole;
  name?: string;
  parts?: Part[];
}

/** SkillView in query.go: one skill a generation loaded. */
interface SkillView {
  name: string;
  id?: string;
  description?: string;
  version?: string;
}

/** GenerationView in query.go: one step of a conversation thread. */
export interface Generation {
  cwd?: string;
  imported?: boolean;
  generation_id: string;
  record_version?: string;
  agent_name?: string;
  model?: string;
  provider?: string;
  started_at: string;
  completed_at: string;
  duration_seconds: number;
  input_tokens: number;
  output_tokens: number;
  total_tokens: number;
  token_buckets: TokenBuckets;
  messages?: Message[];
  input?: Message[];
  output?: Message[];
  tools?: string[];
  tool_preview?: string;
  skills?: SkillView[];
  stop_reason?: string;
  call_error?: string;
  parent_generation_ids?: string[];
  thinking_enabled?: boolean;
}

/** ConversationDetail in query.go: GET /api/v1/conversations/{id}. */
export interface ConversationDetail {
  id: string;
  title?: string;
  generations: Generation[];
  /** Absent for unsupported agents and from an older daemon. */
  resume?: ResumeInfo;
  /**
   * Generations recorded as subagent runs, including those only a tag marks.
   * Not part of the JSON export.
   */
  child_generation_ids?: string[];
}

export type ResumeUnavailableReason =
  | 'unsupported_id'
  | 'missing_workspace'
  | 'invalid_workspace'
  | 'conflicting_workspace'
  | 'ambiguous_agent'
  | 'missing_root';

/** resumeHosts in resume.go. */
export type ResumeAgent = 'claude-code' | 'pi' | 'codex' | 'opencode' | 'copilot' | 'mistral-vibe' | 'agy' | 'kiro';

/** ResumeInfo in resume.go. */
export type ResumeInfo =
  | {
      status: 'ready';
      agent: ResumeAgent;
      session_id: string;
      cwd: string;
    }
  | {
      status: 'unavailable';
      reason: ResumeUnavailableReason;
    };

/** TokenUsagePoint in query.go: the buckets flatten into the object. */
export interface TokenUsagePoint extends TokenBuckets {
  t: string;
  model?: string;
  provider?: string;
  calls: number;
}

/** Whether the Sessions token chart holds data for the active filters. */
export type TokenChartStatus = 'loading' | 'ready' | 'unsupported' | 'error';

export interface TokenUsageResponse {
  applied_branch?: string;
  applied_repo?: string;
  points: TokenUsagePoint[];
  interval_seconds: number;
  /** Set by receivers that filter points by agent, model, status and subagents. */
  session_facets_applied?: boolean;
}

export interface ToolAnalyticsTotals {
  calls: number;
  failures: number;
  tools: number;
  sessions: number;
  duration_samples: number;
}

export interface ToolAnalyticsCoverage {
  generation_calls: number;
  projected_spans: number;
  matched_calls: number;
}

export interface ToolAnalyticsRow {
  name: string;
  calls: number;
  failures: number;
  sessions: number;
  duration_samples: number;
  p50_duration_seconds?: number;
  p95_duration_seconds?: number;
}

export interface ToolAnalyticsBucket {
  t: string;
  name: string;
  calls: number;
  failures: number;
}

export interface ToolWorkspaceFacet {
  path: string;
  calls: number;
  sessions: number;
}

export interface ToolAnalytics {
  totals: ToolAnalyticsTotals;
  rows: ToolAnalyticsRow[];
  buckets: ToolAnalyticsBucket[];
  workspaces: ToolWorkspaceFacet[];
  interval_seconds: number;
  coverage: ToolAnalyticsCoverage;
}

export interface SkillAnalyticsTotals extends Omit<ToolAnalyticsTotals, 'tools'> {
  skills: number;
}

export interface SkillAnalytics extends Omit<ToolAnalytics, 'totals'> {
  totals: SkillAnalyticsTotals;
}

export interface SkillsToolsMetricsResponse {
  tools: ToolAnalytics;
  skills?: SkillAnalytics;
}

/** SearchHit in search.go: one row of GET /api/v1/search. */
export interface SearchHit {
  id: string;
  title?: string;
  agents: string[];
  models: string[];
  last_activity: string;
  total_tokens: number;
  calls: number;
  status: string;
  snippet?: string;
  match_count: number;
  generation_id?: string;
  token_buckets: TokenBuckets;
}

export interface SearchResponse {
  hits: SearchHit[];
  mode: string;
}

/** The local viewer colour scheme persisted in config.env. */
export type ThemePreference = 'dark' | 'light' | 'system';

/** Tag in settings.go: one key/value pair written to config.env. */
export interface Tag {
  key: string;
  value: string;
}

/**
 * Settings in settings.go: the config.env subset the Settings page edits.
 *
 * token and otlpHeaders are write-only. The daemon never sends a stored
 * secret back, so on read they are empty and tokenSet / otlpHeadersSet report
 * whether one exists on disk. On write the pair is tri-state: a value
 * replaces, a `Cleared` flag removes, and neither leaves the stored secret
 * alone.
 */
export interface Settings {
  memory?: boolean;
  memoryAutoApprove?: boolean;
  theme: ThemePreference;
  endpoint: string;
  tenantId: string;
  otlpEndpoint: string;
  tokenSet: boolean;
  token: string;
  tokenCleared: boolean;
  otlpHeaders: string;
  otlpHeadersSet: boolean;
  otlpHeadersCleared: boolean;
  capture: string;
  tags: Tag[];
  guards: string;
  guardTimeout: string;
  debug: boolean;
  autoUpdate: boolean;
  userId: string;
  localForward: boolean;
}

/** forwardFailure in forward.go: one forward attempt that did not deliver. */
export interface ForwardFailure {
  destination?: string;
  at: string;
  label: string;
  detail: string;
}

/** forwardLeg in forward.go: one forwarding leg's latest outcomes. */
export interface ForwardLeg {
  attempted?: number;
  succeeded?: number;
  failed?: number;
  dropped?: number;
  lastSuccessAt?: string;
  lastFailureAt?: string;
  lastFailureDetail?: string;
}

/** httpGenerations and otlp stay true for configured routes even when global forwarding is off. */
export interface ForwardDestination {
  name: string;
  endpoint: string;
  otlpEndpoint: string;
  httpGenerations: boolean;
  otlp: boolean;
  revision: number;
  legs?: Record<string, ForwardLeg>;
  failures?: ForwardFailure[];
}

/** forwardStatus in forward.go: what the daemon would actually send to Cloud. */
export interface ForwardStatus {
  destinations?: ForwardDestination[];
  forwardingPath?: string;
  forwardingError?: string;
  enabled: boolean;
  /** "off", "metadata_only" or "full". */
  mode: string;
  generations: boolean;
  otlp: boolean;
  hooks: boolean;
  reason?: string;
  otlpReason?: string;
  hookReason?: string;
  failures?: ForwardFailure[];
  legs?: Record<string, ForwardLeg>;
  hookFailOpens?: number;
}

/** One local protection pack from GET /api/v1/guards. */
export interface GuardPack {
  id: string;
  title: string;
  description: string;
  kind: 'redact' | 'deny' | string;
  detail: string;
  preview?: string[];
  enabled: boolean;
  excluded?: string[];
  readOnly?: boolean;
}

export interface ReplayCommand {
  id: string;
  label: string;
  explanation: string;
}

export interface ReplayScope {
  days: number;
  before: string;
  projects: string[];
  agents: string[];
}

export interface ReplayFrequency {
  calls: number;
  sessions: number;
}

export interface ReplayFacet {
  id: string;
  label: string;
}

export interface ReplayCoverage extends ReplayFrequency {
  unreadable: number;
  unplaced: number;
  projects: ReplayFacet[];
  agents: ReplayFacet[];
}

export interface ReplayBaseline {
  preparing: boolean;
  preparationError?: string;
  limits: { calls: number; readBytes: number };
  scope: ReplayScope;
  coverage: ReplayCoverage;
  revision: string;
  enabled: boolean;
  packs: GuardPack[];
  commands: Record<string, ReplayCommand[]>;
}

export interface ReplayEdit {
  enabled: boolean;
  excluded?: string[];
}

export interface ReplayDraft {
  enabled: boolean;
  edits: Record<string, ReplayEdit>;
}

export interface ReplayConfirmations {
  enableMaster: boolean;
  existingRules: boolean;
  newForwarding: boolean;
  promptChange: boolean;
}

export interface ReplayApply {
  replay: {
    runId: string;
    revision: string;
    fingerprint: string;
    enforce: true;
    confirmations: ReplayConfirmations;
  };
}

export interface ReplayReview extends ReplayDraft {
  fingerprint: string;
  enableMaster: boolean;
  forwarding: boolean;
  newForwarding: boolean;
  promptChange: boolean;
  existingRules: number;
}

export type ReplayOutcome = 'allowed' | 'blocked' | 'redacted' | 'unknown';

export interface ReplayDecision {
  outcome: ReplayOutcome;
  rule?: string;
  transforms?: string[];
}

export interface ReplayRow {
  key: string;
  at: string;
  tool: string;
  title: string;
  agent: string;
  project: string;
  conversation?: string;
  generation?: string;
  record_version?: string;
  ordinal: number;
  current: ReplayDecision;
  proposed: ReplayDecision;
  guard: string;
  command?: string;
  explanation: string;
  attempt: { text: string; match?: boolean }[] | null;
}

export interface ReplayStats {
  current: Record<ReplayOutcome, number>;
  proposed: Record<ReplayOutcome, number>;
  changed: ReplayFrequency;
  transitions: Record<string, number>;
  guards: Record<string, ReplayFrequency>;
  commands: Record<string, ReplayFrequency>;
  gaps: Record<string, number>;
}

export interface ReplayPage {
  rows: ReplayRow[];
  total: number;
  cursor?: string;
}

export interface ReplayDetail {
  row: ReplayRow;
  frequency: ReplayFrequency;
}

export interface ReplayRun {
  runId: string;
  revision: string;
  scope: ReplayScope;
  review: ReplayReview;
  elapsedMs: number;
  page: ReplayPage;
  stats: ReplayStats;
  coverage: ReplayCoverage;
  inputs: string;
}

/** guardsFileResponse in guardsfile.go: GET /api/v1/guards. */
export interface GuardsFile {
  path?: string;
  exists: boolean;
  enabled: boolean;
  errors?: string[];
  enforcing: number;
  packs: GuardPack[];
  rules: unknown[];
}

/** configResponse in server.go: GET /api/v1/config. */
export interface ConfigResponse {
  settings: Settings;
  preview: string;
  path: string;
  /** AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES shows Labs. Without it, Memory stays off whatever settings.memory stores. */
  labs?: boolean;
  /** The stack `agento11y login` was pointed at. Read-only; a save never writes it. */
  stackUrl: string;
  generationProtocol: string;
  generationProtocolError: string;
  forwardStatus: ForwardStatus | null;
}

/** One registered importer, from GET /api/v1/history/agents. */
export interface HistoryAgent {
  id: string;
  display_name: string;
  aliases: string[];
}

/** historyOffer in history.go: whether an agent has importable history. */
export interface HistoryOffer {
  agent: string;
  display_name: string;
  sessions: number;
  turns: number;
  approx_turns: boolean;
  show: boolean;
}

/** historySessionJSON in history.go: one discovered session, with no text. */
interface HistorySession {
  agent?: string;
  session_id: string;
  title: string;
  workspace: string;
  source_path: string;
  turn_count: number;
  approx_turns: boolean;
  size_bytes: number;
  started_at?: string;
  last_activity_at?: string;
  active: boolean;
}

interface HistorySkipped {
  agent?: string;
  session_id: string;
  reason: string;
}

/** historyPlanAgent in history.go: one agent's share of a plan. */
export interface HistoryPlanAgent {
  agent: string;
  display_name: string;
  sessions: number;
  turns: number;
  approx_turns: boolean;
  /** Discovery warnings for this agent's sources. */
  warnings?: string[];
}

/**
 * GET /api/v1/history/plan. Without an agent the plan covers every agent:
 * `agent` is empty, `sessions` lists them all and `agents` breaks the counts
 * down per agent.
 */
export interface HistoryPlan {
  agent: string;
  agents?: HistoryPlanAgent[];
  since: string;
  until: string;
  sessions: HistorySession[];
  skipped: HistorySkipped[];
  warnings: string[];
}

/** ImportAgentRun in history.go: one agent's share of a run. */
export interface ImportAgentRun {
  agent: string;
  display_name: string;
  selected: number;
  sessions: number;
  imported: number;
  skipped: number;
  failed: number;
}

/**
 * ImportRun in history.go: the state of one backfill. `agent` is empty for a
 * run over several agents; `agents` breaks its counters down per agent.
 */
export interface ImportRun {
  run_id: string;
  agent: string;
  agents?: ImportAgentRun[];
  /** The agent being imported while the run is running. */
  current_agent?: string;
  /** "pending", "running", "completed", "failed" or "cancelled". */
  status: string;
  discovered: number;
  selected: number;
  sessions: number;
  imported: number;
  skipped: number;
  failed: number;
  missing: number;
  started_at: string;
  finished_at?: string;
  error?: string;
  warnings?: string[];
}

/**
 * One model's prices, in dollars per million tokens, as models.dev serves
 * them. This is the one shape here that does not come from the daemon.
 */
export interface ModelCost {
  input?: number;
  output?: number;
  cache_read?: number;
  cache_write?: number;
  reasoning?: number;
}

/** The price table the viewer builds from models.dev, keyed by model id. */
export type ModelPrices = Record<string, ModelCost>;

/** Stored guard verdicts: the outcome values in guardlog.go. */
export type GuardOutcome = 'allow' | 'redact' | 'deny' | 'fail_open' | 'fail_closed';

/** Who decided a verdict, in guardlog.go. none is a fail mode: no guard answered. */
export type GuardDecidedBy = 'local' | 'cloud' | 'none';

/** guardOutcomeCounts in guard_analytics.go. blocked is deny plus fail_closed; unchecked is fail_open. */
export interface GuardOutcomeCounts {
  blocked: number;
  redacted: number;
  unchecked: number;
}

/** guardTotals in guard_analytics.go. checks applies only the window and agent filters. */
export interface GuardTotals extends GuardOutcomeCounts {
  checks: number;
  sessions_with_block: number;
}

/** guardBucket in guard_analytics.go. Only non-empty buckets are sent. */
export interface GuardBucket extends GuardOutcomeCounts {
  t: string;
}

/** guardAgentRow in guard_analytics.go: one agent host. */
export interface GuardAgentRow extends GuardOutcomeCounts {
  agent: string;
  checks: number;
}

/** guardRuleRow in guard_analytics.go. A redaction row carries its pattern; hits counts checks. */
export interface GuardRuleRow {
  rule_id: string;
  pattern_id?: string;
  title: string;
  outcome: GuardOutcome;
  hits: number;
  sessions: number;
}

/** guardMetrics, GET /api/v1/metrics/guards. Each panel applies every filter except its own. */
export interface GuardMetricsResponse {
  totals: GuardTotals;
  buckets: GuardBucket[];
  agents: GuardAgentRow[];
  rules: GuardRuleRow[];
  decided_by: Record<GuardDecidedBy, number>;
  interval_seconds: number;
}

/** guardToolCall in guardlog.go: the call's ID and tool name, never the input. */
export interface GuardToolCall {
  id?: string;
  name?: string;
}

/** guardRedaction in guardlog.go: values one pattern of one rule replaced. */
export interface GuardRedaction {
  rule_id: string;
  pattern_id: string;
  count: number;
}

/** guardEvent in guard_analytics.go. The input comes from the conversation, by tool call ID. */
export interface GuardEvent {
  ts: string;
  phase: string;
  agent?: string;
  tool_calls: GuardToolCall[];
  outcome: GuardOutcome;
  decided_by: GuardDecidedBy;
  rule_id?: string;
  rule_title?: string;
  redactions: GuardRedaction[];
  latency_ms: number;
}

/** guardSessionGroup in guard_analytics.go. A blank conversation_id groups records with no session ID. */
export interface GuardSessionGroup {
  conversation_id: string;
  agent?: string;
  title?: string;
  started_at?: string;
  counts: GuardOutcomeCounts;
  /** The session's activity in the range whatever the other filters. */
  total_events: number;
  /** Oldest first. */
  events: GuardEvent[];
}

/** guardEventsPage, GET /api/v1/guards/events. */
export interface GuardEventsResponse {
  sessions: GuardSessionGroup[];
  matched_sessions: number;
  matched_events: number;
  next_cursor?: string;
}

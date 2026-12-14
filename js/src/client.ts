import {
  type Context,
  context,
  type Histogram,
  isSpanContextValid,
  type Meter,
  metrics,
  type Span,
  SpanKind,
  SpanStatusCode,
  type Tracer,
  trace,
} from '@opentelemetry/api';
import {
  CACHE_DIAGNOSTICS_MISS_REASON_KEY,
  CACHE_DIAGNOSTICS_MISSED_INPUT_TOKENS_KEY,
  CACHE_DIAGNOSTICS_PREVIOUS_MESSAGE_ID_KEY,
} from './cache-diagnostics.js';
import { defaultLogger, mergeConfig } from './config.js';
import {
  callContentCaptureResolver,
  resolveClientContentCaptureMode,
  resolveContentCaptureMode,
  shouldIncludeToolContent,
  stampContentCaptureMetadata,
  stripContent,
  stripWorkflowStepContent,
} from './content_capture.js';
import {
  agentNameFromContext,
  agentVersionFromContext,
  conversationIdFromContext,
  conversationTitleFromContext,
  userIdFromContext,
  withAgentName,
  withAgentVersion,
  withConversationId,
} from './context.js';
import { createDefaultGenerationExporter } from './exporters/default.js';
import { evaluateHook as evaluateHookImpl } from './hooks.js';
import type {
  Agento11yDebugSnapshot,
  Agento11yLogger,
  Agento11ySdkConfig,
  Agento11ySdkConfigInput,
  AgentRunRecorder,
  AgentRunStart,
  ContentCaptureMode,
  ConversationRating,
  ConversationRatingInput,
  ConversationRatingSummary,
  ConversationRatingValue,
  EmbeddingRecorder,
  EmbeddingResult,
  EmbeddingStart,
  ExecuteToolCallsOptions,
  Generation,
  GenerationExporter,
  GenerationMode,
  GenerationRecorder,
  GenerationResult,
  GenerationStart,
  HookEvaluateOptions,
  HookEvaluateRequest,
  HookEvaluateResponse,
  HooksConfig,
  Message,
  RecorderCallback,
  RecorderWithError,
  SubmitConversationRatingResponse,
  TokenInputSemantics,
  ToolExecution,
  ToolExecutionRecorder,
  ToolExecutionResult,
  ToolExecutionStart,
  ToolResultPart,
  WorkflowStep,
} from './types.js';
import {
  asError,
  baseURLFromAPIEndpoint,
  cloneArtifact,
  cloneEmbeddingResult,
  cloneEmbeddingStart,
  cloneGeneration,
  cloneGenerationResult,
  cloneGenerationStart,
  cloneMessage,
  cloneModelRef,
  cloneToolDefinition,
  cloneToolExecution,
  cloneToolExecutionResult,
  cloneToolExecutionStart,
  cloneWorkflowStep,
  defaultOperationNameForMode,
  defaultSleep,
  encodedSizeBytes,
  maybeUnref,
  newLocalID,
  validateEmbeddingResult,
  validateEmbeddingStart,
  validateGeneration,
  validateToolExecution,
  validateWorkflowStep,
} from './utils.js';

const spanAttrGenerationID = 'agento11y.generation.id';
const spanAttrSDKName = 'agento11y.sdk.name';
const spanAttrRecord = 'agento11y.record';
const spanAttrFrameworkRunID = 'agento11y.framework.run_id';
const spanAttrFrameworkThreadID = 'agento11y.framework.thread_id';
const spanAttrFrameworkParentRunID = 'agento11y.framework.parent_run_id';
const spanAttrFrameworkComponentName = 'agento11y.framework.component_name';
const spanAttrFrameworkRunType = 'agento11y.framework.run_type';
const spanAttrFrameworkRetryAttempt = 'agento11y.framework.retry_attempt';
const spanAttrFrameworkLangGraphNode = 'agento11y.framework.langgraph.node';
const spanAttrFrameworkEventID = 'agento11y.framework.event_id';
const spanAttrConversationID = 'gen_ai.conversation.id';
const spanAttrConversationTitle = 'agento11y.conversation.title';
const spanAttrUserID = 'user.id';
const spanAttrAgentName = 'gen_ai.agent.name';
const spanAttrAgentVersion = 'gen_ai.agent.version';
const spanAttrErrorType = 'error.type';
const spanAttrErrorCategory = 'error.category';
const spanAttrOperationName = 'gen_ai.operation.name';
const spanAttrProviderName = 'gen_ai.provider.name';
const spanAttrRequestModel = 'gen_ai.request.model';
const spanAttrRequestMaxTokens = 'gen_ai.request.max_tokens';
const spanAttrRequestTemperature = 'gen_ai.request.temperature';
const spanAttrRequestTopP = 'gen_ai.request.top_p';
const spanAttrRequestToolChoice = 'agento11y.gen_ai.request.tool_choice';
const spanAttrRequestThinkingEnabled = 'agento11y.gen_ai.request.thinking.enabled';
const spanAttrRequestThinkingBudget = 'agento11y.gen_ai.request.thinking.budget_tokens';
const spanAttrResponseID = 'gen_ai.response.id';
const spanAttrResponseModel = 'gen_ai.response.model';
const spanAttrFinishReasons = 'gen_ai.response.finish_reasons';
const spanAttrInputTokens = 'gen_ai.usage.input_tokens';
const spanAttrOutputTokens = 'gen_ai.usage.output_tokens';
const spanAttrEmbeddingInputCount = 'gen_ai.embeddings.input_count';
const spanAttrEmbeddingInputTexts = 'gen_ai.embeddings.input_texts';
const spanAttrEmbeddingDimCount = 'gen_ai.embeddings.dimension.count';
const spanAttrRequestEncodingFormats = 'gen_ai.request.encoding_formats';
const spanAttrCacheReadTokens = 'gen_ai.usage.cache_read_input_tokens';
const spanAttrCacheWriteTokens = 'gen_ai.usage.cache_write_input_tokens';
const spanAttrReasoningTokens = 'gen_ai.usage.reasoning_tokens';
const spanAttrToolName = 'gen_ai.tool.name';
const spanAttrToolCallID = 'gen_ai.tool.call.id';
const spanAttrToolType = 'gen_ai.tool.type';
const spanAttrToolDescription = 'gen_ai.tool.description';
const spanAttrToolCallArguments = 'gen_ai.tool.call.arguments';
const spanAttrToolCallResult = 'gen_ai.tool.call.result';
const spanAttrTagPrefix = 'agento11y.tag.';
const maxRatingConversationIdLen = 255;
const maxRatingIdLen = 128;
const maxRatingGenerationIdLen = 255;
const maxRatingActorIdLen = 255;
const maxRatingSourceLen = 64;
const maxRatingCommentBytes = 4096;
const maxRatingMetadataBytes = 16 * 1024;

const metricOperationDuration = 'gen_ai.client.operation.duration';
const metricTokenUsage = 'gen_ai.client.token.usage';
const metricTimeToFirstToken = 'gen_ai.client.time_to_first_token';
const metricToolCallsPerOperation = 'gen_ai.client.tool_calls_per_operation';
const metricAttrTokenType = 'gen_ai.token.type';
const metricTokenTypeInput = 'input';
const metricTokenTypeOutput = 'output';
// Marks token-usage telemetry (metric series and generation spans) whose input
// already follows the OTel GenAI contract: input_tokens includes both cache
// buckets. Absence means provider-raw or legacy telemetry.
const attrTokenSemantics = 'gen_ai.token.semantics';
const tokenSemanticsInclusive = 'inclusive';
const metricTokenTypeCacheRead = 'cache_read';
const metricTokenTypeCacheWrite = 'cache_write';
const metricTokenTypeReasoning = 'reasoning';

const durationBucketsSeconds: number[] = [
  0.01, 0.02, 0.04, 0.08, 0.16, 0.32, 0.64, 1.28, 2.56, 5.12, 10.24, 20.48, 40.96, 81.92,
];
const tokenUsageBuckets: number[] = [
  1, 4, 16, 64, 256, 1024, 4096, 16384, 65536, 262144, 1048576, 4194304, 16777216, 67108864,
];
const instrumentationName = 'github.com/grafana/sigil/sdks/js';
const sdkName = 'sdk-js';
const defaultEmbeddingOperationName = 'embeddings';
const metadataUserIDKey = 'agento11y.user.id';
const metadataLegacyUserIDKey = 'user.id';

function serializeToolResultPayload(value: unknown): { content: string; contentJSON?: string } {
  if (value == null) {
    return { content: '' };
  }
  if (typeof value === 'string') {
    return { content: value };
  }
  try {
    return { content: '', contentJSON: JSON.stringify(value) };
  } catch {
    return { content: String(value) };
  }
}

function buildToolResultMessage(
  toolName: string,
  toolCallId: string,
  result: unknown,
  isError: boolean,
  errorText: string,
): Message {
  if (isError) {
    return {
      role: 'tool',
      name: toolName,
      parts: [
        {
          type: 'tool_result',
          toolResult: {
            toolCallId,
            name: toolName,
            content: errorText,
            isError: true,
          },
        },
      ],
    };
  }
  const { content, contentJSON } = serializeToolResultPayload(result);
  const toolResult =
    contentJSON !== undefined
      ? { toolCallId, name: toolName, content, contentJSON }
      : { toolCallId, name: toolName, content };
  return {
    role: 'tool',
    name: toolName,
    parts: [{ type: 'tool_result', toolResult }],
  };
}

class DebugBuffer<T> {
  private readonly items: T[] = [];
  private next = 0;

  constructor(
    private readonly capacity: number,
    private readonly clone: (value: T) => T,
  ) {}

  push(value: T): void {
    if (this.capacity === 0) return;
    const copy = this.clone(value);
    if (this.items.length < this.capacity) {
      this.items.push(copy);
    } else {
      this.items[this.next] = copy;
      this.next = (this.next + 1) % this.capacity;
    }
  }

  snapshot(): T[] {
    return this.items.map((_, index) => this.clone(this.items[(this.next + index) % this.items.length] as T));
  }
}

export class Agento11yClient {
  private readonly config: Agento11ySdkConfig;
  private readonly nowFn: () => Date;
  private readonly sleepFn: (durationMs: number, signal?: AbortSignal) => Promise<void>;
  private readonly exportAbort = new AbortController();
  private readonly logger: Agento11yLogger;
  private readonly generationExporter: GenerationExporter;
  private readonly tracer: Tracer;
  private readonly meter: Meter;
  private readonly operationDurationHistogram: Histogram;
  private readonly tokenUsageHistogram: Histogram;
  private readonly ttftHistogram: Histogram;
  private readonly toolCallsHistogram: Histogram;
  private readonly generations: DebugBuffer<Generation>;
  private readonly workflowSteps: DebugBuffer<WorkflowStep>;
  private readonly toolExecutions: DebugBuffer<ToolExecution>;
  private readonly pendingGenerations: Generation[] = [];
  private readonly pendingWorkflowSteps: WorkflowStep[] = [];

  private flushPromise: Promise<void> | undefined;
  private flushRequested = false;
  private flushTimer: ReturnType<typeof setInterval> | undefined;
  private shutdownPromise: Promise<void> | undefined;
  private shuttingDown = false;
  private generationExporterClosed = false;
  private closed = false;

  /**
   * Creates an agento11y SDK client.
   *
   * `inputConfig` is merged with defaults.
   */
  constructor(inputConfig: Agento11ySdkConfigInput = {}) {
    this.config = mergeConfig(inputConfig);
    const debugBufferSize = this.config.debugBufferSize ?? 0;
    this.generations = new DebugBuffer(debugBufferSize, cloneGeneration);
    this.workflowSteps = new DebugBuffer(debugBufferSize, cloneWorkflowStep);
    this.toolExecutions = new DebugBuffer(debugBufferSize, cloneToolExecution);
    this.nowFn = this.config.now ?? (() => new Date());
    this.sleepFn = this.config.sleep ?? defaultSleep;
    this.logger = this.config.logger ?? defaultLogger;
    this.generationExporter =
      this.config.generationExporter ?? createDefaultGenerationExporter(this.config.generationExport);
    this.tracer = this.config.tracer ?? trace.getTracer(instrumentationName);
    this.meter = this.config.meter ?? metrics.getMeter(instrumentationName);
    this.operationDurationHistogram = this.meter.createHistogram(metricOperationDuration, {
      description: 'GenAI operation duration.',
      unit: 's',
      advice: { explicitBucketBoundaries: durationBucketsSeconds },
    });
    this.tokenUsageHistogram = this.meter.createHistogram(metricTokenUsage, {
      description: 'Number of input and output tokens used.',
      unit: '{token}',
      advice: { explicitBucketBoundaries: tokenUsageBuckets },
    });
    this.ttftHistogram = this.meter.createHistogram(metricTimeToFirstToken, {
      unit: 's',
      advice: { explicitBucketBoundaries: durationBucketsSeconds },
    });
    this.toolCallsHistogram = this.meter.createHistogram(metricToolCallsPerOperation, { unit: 'count' });

    if (this.config.generationExport.flushIntervalMs > 0) {
      this.flushTimer = setInterval(() => {
        this.triggerAsyncFlush();
      }, this.config.generationExport.flushIntervalMs);
      maybeUnref(this.flushTimer);
    }
  }

  /**
   * Enqueues a workflow execution node for export. Under `metadata_only` the
   * step is exported without its input and output state, and a non-empty
   * error is replaced by its category.
   */
  enqueueWorkflowStep(step: WorkflowStep): void {
    this.assertOpen();
    // Validate the raw input before defaulting timestamps, matching Go and
    // Python. The completedAt < startedAt rule only fires when the caller
    // supplied both; defaulting startedAt to now() first would spuriously
    // reject a step for which the caller only provided completedAt.
    const validationError = validateWorkflowStep(step);
    if (validationError !== undefined) {
      throw new Error(`agento11y workflow step validation failed: ${validationError.message}`);
    }
    const normalized = this.normalizeWorkflowStep(step);
    // Enqueue first: internalEnqueueWorkflowStep throws on a payload/queue
    // rejection, and enqueueWorkflowStep propagates it. Recording into the
    // debug buffer only after a successful enqueue keeps debugSnapshot from
    // listing a step the caller was told failed to enqueue.
    this.internalEnqueueWorkflowStep(normalized);
    this.workflowSteps.push(normalized);
  }

  /**
   * Starts a generation recorder (`SYNC` mode).
   *
   * Overloads:
   * - returns recorder for manual lifecycle
   * - executes callback and auto-ends recorder
   */
  startGeneration(start: GenerationStart): GenerationRecorder;
  startGeneration<TResult>(
    start: GenerationStart,
    callback: RecorderCallback<GenerationRecorder, TResult>,
  ): Promise<TResult>;
  startGeneration<TResult>(
    start: GenerationStart,
    callback?: RecorderCallback<GenerationRecorder, TResult>,
  ): GenerationRecorder | Promise<TResult> {
    return this.startGenerationWithMode(start, 'SYNC', callback);
  }

  /**
   * Starts a streaming generation recorder (`STREAM` mode).
   *
   * Overloads:
   * - returns recorder for manual lifecycle
   * - executes callback and auto-ends recorder
   */
  startStreamingGeneration(start: GenerationStart): GenerationRecorder;
  startStreamingGeneration<TResult>(
    start: GenerationStart,
    callback: RecorderCallback<GenerationRecorder, TResult>,
  ): Promise<TResult>;
  startStreamingGeneration<TResult>(
    start: GenerationStart,
    callback?: RecorderCallback<GenerationRecorder, TResult>,
  ): GenerationRecorder | Promise<TResult> {
    return this.startGenerationWithMode(start, 'STREAM', callback);
  }

  /**
   * Starts an embeddings recorder.
   *
   * Overloads:
   * - returns recorder for manual lifecycle
   * - executes callback and auto-ends recorder
   */
  startEmbedding(start: EmbeddingStart): EmbeddingRecorder;
  startEmbedding<TResult>(
    start: EmbeddingStart,
    callback: RecorderCallback<EmbeddingRecorder, TResult>,
  ): Promise<TResult>;
  startEmbedding<TResult>(
    start: EmbeddingStart,
    callback?: RecorderCallback<EmbeddingRecorder, TResult>,
  ): EmbeddingRecorder | Promise<TResult> {
    this.assertOpen();
    const seed = cloneEmbeddingStart(start);
    if (!notEmpty(seed.agentName)) {
      seed.agentName = agentNameFromContext();
    }
    if (!notEmpty(seed.agentName)) {
      const fromConfig = this.internalAgentName();
      if (fromConfig !== undefined && fromConfig.length > 0) {
        seed.agentName = fromConfig;
      }
    }
    if (!notEmpty(seed.agentVersion)) {
      seed.agentVersion = agentVersionFromContext();
    }
    if (!notEmpty(seed.agentVersion)) {
      const fromConfig = this.internalAgentVersion();
      if (fromConfig !== undefined && fromConfig.length > 0) {
        seed.agentVersion = fromConfig;
      }
    }
    const recorder = new EmbeddingRecorderImpl(this, seed);
    if (callback === undefined) {
      return recorder;
    }
    return runWithRecorder(recorder, callback);
  }

  /**
   * Starts a tool execution recorder.
   *
   * Empty tool names return a no-op recorder to keep instrumentation safe.
   */
  startToolExecution(start: ToolExecutionStart): ToolExecutionRecorder;
  startToolExecution<TResult>(
    start: ToolExecutionStart,
    callback: RecorderCallback<ToolExecutionRecorder, TResult>,
  ): Promise<TResult>;
  startToolExecution<TResult>(
    start: ToolExecutionStart,
    callback?: RecorderCallback<ToolExecutionRecorder, TResult>,
  ): ToolExecutionRecorder | Promise<TResult> {
    const recorder = this.internalStartToolExecution(start);
    if (callback === undefined) {
      return recorder;
    }
    return runWithRecorder(recorder, callback);
  }

  /**
   * Starts an `invoke_agent` span for one agent run.
   *
   * With a callback, the callback runs with the run span active and with the run's agent name,
   * agent version, and conversation ID in the context, so generations and tool executions it
   * starts are children of the run and inherit its identity. The span carries no provider,
   * model, or content: Agent Observability does not store it as a generation, and records the
   * run's duration as `agento11y_agent_invocation_duration_seconds`. The span sets
   * `agento11y.record=true`, so Grafana Cloud forwards it to Agent Observability.
   */
  startAgentRun(start?: AgentRunStart): AgentRunRecorder;
  startAgentRun<TResult>(start: AgentRunStart, callback: RecorderCallback<AgentRunRecorder, TResult>): Promise<TResult>;
  startAgentRun<TResult>(
    start: AgentRunStart = {},
    callback?: RecorderCallback<AgentRunRecorder, TResult>,
  ): AgentRunRecorder | Promise<TResult> {
    this.assertOpen();
    const seed = this.resolveAgentRunStart(start);
    const startedAt = start.startedAt ?? this.internalNow();
    const span = this.tracer.startSpan(agentRunSpanName(seed.agentName), {
      kind: SpanKind.INTERNAL,
      startTime: startedAt,
      attributes: agentRunSpanAttributes(seed),
    });
    setTagSpanAttributes(span, this.config.tags);
    const recorder = new AgentRunRecorderImpl(this, span);
    if (callback === undefined) {
      return recorder;
    }
    const { agentName, agentVersion, conversationId } = seed;
    let run = () => runWithRecorder(recorder, callback);
    if (notEmpty(conversationId)) {
      const inner = run;
      run = () => withConversationId(conversationId, inner);
    }
    if (notEmpty(agentVersion)) {
      const inner = run;
      run = () => withAgentVersion(agentVersion, inner);
    }
    if (notEmpty(agentName)) {
      const inner = run;
      run = () => withAgentName(agentName, inner);
    }
    return context.with(trace.setSpan(context.active(), span), run);
  }

  private resolveAgentRunStart(start: AgentRunStart): AgentRunStart {
    const agentName = firstNonBlank(start.agentName, agentNameFromContext(), this.internalAgentName()) ?? undefined;
    const agentVersion =
      firstNonBlank(start.agentVersion, agentVersionFromContext(), this.internalAgentVersion()) ?? undefined;
    const conversationId = firstNonBlank(start.conversationId, conversationIdFromContext()) ?? undefined;
    return { agentName, agentVersion, conversationId };
  }

  /**
   * Runs each `tool_call` part under `execute_tool` spans and returns tool messages.
   *
   * Walks `messages` (typically `GenerationResult.output`) and invokes `executor`
   * for every tool-call part. Returns `tool` role messages with `tool_result` parts.
   */
  async executeToolCalls(
    messages: Message[],
    executor: (toolName: string, args: unknown) => unknown | Promise<unknown>,
    options: ExecuteToolCallsOptions = {},
  ): Promise<Message[]> {
    this.assertOpen();
    const opts = options;
    const out: Message[] = [];
    const list = messages ?? [];

    for (const msg of list) {
      for (const part of msg.parts ?? []) {
        if (part.type !== 'tool_call') {
          continue;
        }
        const tc = part.toolCall;
        const name = (tc.name ?? '').trim();
        if (name.length === 0) {
          continue;
        }
        const callId = (tc.id ?? '').trim();
        const raw = tc.inputJSON?.trim() ?? '';
        let args: unknown = {};
        if (raw.length > 0) {
          try {
            args = JSON.parse(raw) as unknown;
          } catch {
            args = raw;
          }
        }

        const rec = this.startToolExecution({
          toolName: name,
          toolCallId: callId.length > 0 ? callId : undefined,
          toolType: opts.toolType ?? 'function',
          conversationId: opts.conversationId,
          conversationTitle: opts.conversationTitle,
          agentName: opts.agentName,
          agentVersion: opts.agentVersion,
          requestModel: opts.requestModel,
          requestProvider: opts.requestProvider,
          contentCapture: opts.contentCapture,
        });
        try {
          const result = await executor(name, args);
          rec.setResult({ arguments: args, result });
          out.push(buildToolResultMessage(name, callId, result, false, ''));
        } catch (err) {
          rec.setCallError(err);
          const msgText = err instanceof Error ? err.message : String(err);
          out.push(buildToolResultMessage(name, callId, null, true, msgText));
        } finally {
          rec.end();
        }
      }
    }

    return out;
  }

  /** Submits a user-facing conversation rating through Agent Observability HTTP API. */
  async submitConversationRating(
    conversationId: string,
    input: ConversationRatingInput,
  ): Promise<SubmitConversationRatingResponse> {
    this.assertOpen();

    const normalizedConversationId = conversationId.trim();
    if (normalizedConversationId.length === 0) {
      throw new Error('agento11y conversation rating validation failed: conversationId is required');
    }
    if (normalizedConversationId.length > maxRatingConversationIdLen) {
      throw new Error('agento11y conversation rating validation failed: conversationId is too long');
    }

    const normalizedInput = normalizeConversationRatingInput(input);
    const endpoint = buildConversationRatingEndpoint(
      this.config.api.endpoint,
      this.config.generationExport.insecure,
      normalizedConversationId,
    );
    const requestBody = {
      rating_id: normalizedInput.ratingId,
      rating: normalizedInput.rating,
      comment: normalizedInput.comment,
      metadata: normalizedInput.metadata,
      generation_id: normalizedInput.generationId,
      rater_id: normalizedInput.raterId,
      source: normalizedInput.source,
    };

    const response = await fetch(endpoint, {
      method: 'POST',
      headers: {
        'content-type': 'application/json',
        ...this.config.generationExport.headers,
      },
      body: JSON.stringify(requestBody),
    });

    const responseText = (await response.text()).trim();
    if (response.status === 400) {
      throw new Error(
        `agento11y conversation rating validation failed: ${ratingErrorText(responseText, response.status)}`,
      );
    }
    if (response.status === 409) {
      throw new Error(`agento11y conversation rating conflict: ${ratingErrorText(responseText, response.status)}`);
    }
    if (!response.ok) {
      throw new Error(
        `agento11y conversation rating transport failed: status ${response.status}: ${ratingErrorText(responseText, response.status)}`,
      );
    }

    if (responseText.length === 0) {
      throw new Error('agento11y conversation rating transport failed: empty response payload');
    }

    let payload: unknown;
    try {
      payload = JSON.parse(responseText);
    } catch (error) {
      throw new Error(
        `agento11y conversation rating transport failed: invalid JSON response: ${asError(error).message}`,
      );
    }

    return parseSubmitConversationRatingResponse(payload);
  }

  /**
   * Returns the resolved hook configuration. Framework adapters use this to
   * decide whether to invoke `evaluateHook` and which phases are configured.
   */
  get hooksConfig(): HooksConfig {
    return this.config.hooks;
  }

  /**
   * Evaluates synchronous hook rules for the given request.
   *
   * Use this to enforce preflight or postflight guardrails (PII, content
   * policy, etc.) on the LLM call's critical path. The server returns
   * `{ action: 'deny' }` to block; framework adapters typically translate that
   * into a `HookDeniedError`.
   *
   * When `hooks.enabled` is false, this short-circuits to `allow`. When
   * `hooks.failOpen` is true (default), network/timeout failures also resolve
   * to `allow` so the LLM call can proceed.
   *
   * Framework adapters can pass `hooksConfigOverride` to override specific
   * fields of the client's hooks config (e.g., force `enabled: true` when the
   * adapter has its own `enableHooks` option). Pass `signal` in the same options
   * to cancel the HTTP request. Caller cancellation rejects regardless of `failOpen`.
   */
  async evaluateHook(
    request: HookEvaluateRequest,
    hooksConfigOverride?: HookEvaluateOptions,
  ): Promise<HookEvaluateResponse> {
    this.assertOpen();
    const effectiveHooks: HooksConfig =
      hooksConfigOverride !== undefined ? { ...this.config.hooks, ...hooksConfigOverride } : this.config.hooks;
    return evaluateHookImpl({
      apiEndpoint: this.config.api.endpoint,
      insecure: this.config.generationExport.insecure,
      extraHeaders: this.config.generationExport.headers,
      hooks: effectiveHooks,
      request,
      signal: hooksConfigOverride?.signal,
      logger: this.logger,
    });
  }

  /** Forces immediate drain of queued generation exports. */
  async flush(): Promise<void> {
    this.assertOpen();
    await this.flushInternal();
  }

  /** Flushes pending generations and shuts down the generation exporter. */
  async shutdown(): Promise<void> {
    if (this.shutdownPromise !== undefined) {
      await this.shutdownPromise;
      return;
    }

    this.shuttingDown = true;
    this.shutdownPromise = (async () => {
      this.stopFlushTimer();
      try {
        await this.flushOnShutdown();
      } catch (error) {
        this.logWarn('agento11y generation export flush on shutdown failed', error);
      }

      this.stopGenerationExports();
      try {
        await this.generationExporter.shutdown?.();
      } catch (error) {
        this.logWarn('agento11y generation exporter shutdown failed', error);
      }

      this.closed = true;
    })();

    await this.shutdownPromise;
  }

  /** Returns a cloned in-memory snapshot for debugging and tests. */
  debugSnapshot(): Agento11yDebugSnapshot {
    return {
      generations: this.generations.snapshot(),
      workflowSteps: this.workflowSteps.snapshot(),
      toolExecutions: this.toolExecutions.snapshot(),
      queueSize: this.pendingGenerations.length,
      workflowStepQueueSize: this.pendingWorkflowSteps.length,
    };
  }

  internalNow(): Date {
    return this.nowFn();
  }

  internalStartToolExecution(
    start: ToolExecutionStart,
    parentContext: Context = context.active(),
  ): ToolExecutionRecorder {
    this.assertOpen();
    return start.toolName.trim().length === 0
      ? new NoopToolExecutionRecorder()
      : new ToolExecutionRecorderImpl(this, start, parentContext);
  }

  internalAgentName(): string | undefined {
    return this.config.agentName;
  }

  internalAgentVersion(): string | undefined {
    return this.config.agentVersion;
  }

  internalUserId(): string | undefined {
    return this.config.userId;
  }

  internalTags(): Record<string, string> | undefined {
    return this.config.tags;
  }

  internalRecordGeneration(generation: Generation): void {
    this.generations.push(generation);
  }

  internalRecordToolExecution(toolExecution: ToolExecution): void {
    this.toolExecutions.push(toolExecution);
  }

  internalEnqueueGeneration(generation: Generation): void {
    if (this.shuttingDown || this.closed) {
      throw new Error('agento11y client is shutdown');
    }

    const payloadMaxBytes = this.config.generationExport.payloadMaxBytes;
    if (payloadMaxBytes > 0) {
      const payloadBytes = encodedSizeBytes(generation);
      if (payloadBytes > payloadMaxBytes) {
        throw new Error(`generation payload exceeds max bytes (${payloadBytes} > ${payloadMaxBytes})`);
      }
    }

    const queueSize = Math.max(1, this.config.generationExport.queueSize);
    if (this.pendingGenerations.length >= queueSize) {
      throw new Error('generation queue is full');
    }

    this.pendingGenerations.push(cloneGeneration(generation));

    const batchSize = Math.max(1, this.config.generationExport.batchSize);
    if (this.pendingGenerations.length >= batchSize) {
      this.triggerAsyncFlush();
    }
  }

  internalEnqueueWorkflowStep(step: WorkflowStep): void {
    if (this.shuttingDown || this.closed) {
      throw new Error('agento11y client is shutdown');
    }

    const payloadMaxBytes = this.config.generationExport.payloadMaxBytes;
    if (payloadMaxBytes > 0) {
      const payloadBytes = encodedSizeBytes(step);
      if (payloadBytes > payloadMaxBytes) {
        throw new Error(`workflow step payload exceeds max bytes (${payloadBytes} > ${payloadMaxBytes})`);
      }
    }

    const queueSize = Math.max(1, this.config.generationExport.queueSize);
    if (this.pendingWorkflowSteps.length >= queueSize) {
      throw new Error('workflow step queue is full');
    }

    this.pendingWorkflowSteps.push(cloneWorkflowStep(step));

    const batchSize = Math.max(1, this.config.generationExport.batchSize);
    if (this.pendingWorkflowSteps.length >= batchSize) {
      this.triggerAsyncFlush();
    }
  }

  private normalizeWorkflowStep(step: WorkflowStep): WorkflowStep {
    const normalized = cloneWorkflowStep(step);
    const startedAt = normalized.startedAt ?? this.internalNow();
    normalized.startedAt = new Date(startedAt);
    normalized.completedAt = new Date(normalized.completedAt ?? normalized.startedAt);
    normalized.tags = mergeStringRecords(this.config.tags, normalized.tags);
    // Workflow steps gate on client config + resolver only, like embeddings.
    const resolverMode = callContentCaptureResolver(this.config.contentCaptureResolver, normalized.metadata);
    const mode = resolveClientContentCaptureMode(resolveContentCaptureMode(resolverMode, this.config.contentCapture));
    if (mode === 'metadata_only') {
      stripWorkflowStepContent(normalized, errorCategoryFromError(normalized.error, true));
    }
    return normalized;
  }

  internalLogWarn(message: string, error?: unknown): void {
    this.logWarn(message, error);
  }

  internalResolveGenerationContentCaptureMode(seed: GenerationStart): ContentCaptureMode {
    const resolverMode = callContentCaptureResolver(this.config.contentCaptureResolver, seed.metadata);
    const clientMode = resolveClientContentCaptureMode(
      resolveContentCaptureMode(resolverMode, this.config.contentCapture),
    );
    return resolveContentCaptureMode(seed.contentCapture ?? 'default', clientMode);
  }

  internalResolveEmbeddingContentCaptureMode(seed: EmbeddingStart): ContentCaptureMode {
    // Mirror generation resolution so a per-call resolver can hide
    // gen_ai.embeddings.input_texts without changing the client default.
    const resolverMode = callContentCaptureResolver(this.config.contentCaptureResolver, seed.metadata);
    return resolveClientContentCaptureMode(resolveContentCaptureMode(resolverMode, this.config.contentCapture));
  }

  internalResolveToolContentCaptureMode(seed: ToolExecutionStart): ContentCaptureMode {
    const resolverMode = callContentCaptureResolver(this.config.contentCaptureResolver, undefined);
    const clientMode = resolveClientContentCaptureMode(
      resolveContentCaptureMode(resolverMode, this.config.contentCapture),
    );
    return resolveContentCaptureMode(seed.contentCapture ?? 'default', clientMode);
  }

  /**
   * Reports whether a framework chain or retriever span must leave the error
   * text off. Its mode resolves the way the framework's generations resolve
   * theirs: the resolver sees this run's metadata, then the client default
   * applies. A
   * generation sanitizer cannot redact a chain error, so with one configured
   * the text stays off too.
   */
  internalShouldRedactFrameworkSpanErrors(metadata: Record<string, unknown>): boolean {
    const resolverMode = callContentCaptureResolver(this.config.contentCaptureResolver, metadata);
    const mode = resolveClientContentCaptureMode(resolveContentCaptureMode(resolverMode, this.config.contentCapture));
    return (
      mode === 'metadata_only' || mode === 'full_with_metadata_spans' || this.config.generationSanitizer !== undefined
    );
  }

  internalHasGenerationSanitizer(): boolean {
    return this.config.generationSanitizer !== undefined;
  }

  internalSanitizeGeneration(generation: Generation): Generation {
    const sanitizer = this.config.generationSanitizer;
    if (sanitizer === undefined) {
      return generation;
    }
    const sanitized = sanitizer(cloneGeneration(generation));
    if (sanitized === undefined) {
      throw new Error('generation sanitizer must return a generation');
    }
    return cloneGeneration(sanitized);
  }

  /**
   * Runs the generation sanitizer over the text a tool span shows. The
   * sanitizer only takes generations, so the text goes in one built from the
   * tool, where the same text sits in a real generation: the title in
   * conversationTitle, the arguments in a tool_call part, and the result and
   * the error in tool_result parts, the error one marked isError. Each gets
   * the redaction it gets there. Text the sanitizer drops, or hands back as
   * something other than a string, stays off the span. Returns undefined
   * when the sanitizer throws or returns parts the SDK cannot read.
   */
  internalSanitizeToolSpanText(tool: ToolExecutionStart, text: ToolSpanText): ToolSpanText | undefined {
    const output: Message[] = [];
    if (text.arguments !== undefined) {
      output.push({
        role: 'assistant',
        parts: [
          { type: 'tool_call', toolCall: { id: tool.toolCallId, name: tool.toolName, inputJSON: text.arguments } },
        ],
      });
    }
    const toolResults: ToolResultPart[] = [];
    if (text.result !== undefined) {
      toolResults.push({ toolCallId: tool.toolCallId, name: tool.toolName, content: text.result });
    }
    if (text.error !== undefined) {
      toolResults.push({ toolCallId: tool.toolCallId, name: tool.toolName, content: text.error, isError: true });
    }
    if (toolResults.length > 0) {
      output.push({ role: 'tool', parts: toolResults.map((toolResult) => ({ type: 'tool_result', toolResult })) });
    }
    const now = this.internalNow();
    try {
      const sanitized = this.internalSanitizeGeneration({
        id: tool.toolCallId ?? '',
        conversationId: tool.conversationId,
        conversationTitle: text.title,
        agentName: tool.agentName,
        agentVersion: tool.agentVersion,
        mode: 'SYNC',
        operationName: 'execute_tool',
        model: { provider: tool.requestProvider ?? '', name: tool.requestModel ?? '' },
        input: [],
        output,
        tools: [],
        startedAt: now,
        completedAt: now,
        tags: {},
        metadata: {},
      });

      let toolArguments: unknown;
      let toolResult: unknown;
      let toolError: unknown;
      for (const message of sanitized.output ?? []) {
        for (const part of message.parts ?? []) {
          if (part.type === 'tool_call') {
            toolArguments ??= part.toolCall.inputJSON;
          } else if (part.type === 'tool_result' && part.toolResult.isError === true) {
            toolError ??= part.toolResult.content;
          } else if (part.type === 'tool_result') {
            toolResult ??= part.toolResult.content;
          }
        }
      }
      // Only the fields the caller passed come back.
      return {
        title: text.title === undefined ? undefined : textOrUndefined(sanitized.conversationTitle),
        arguments: text.arguments === undefined ? undefined : textOrUndefined(toolArguments),
        result: text.result === undefined ? undefined : textOrUndefined(toolResult),
        error: text.error === undefined ? undefined : textOrUndefined(toolError),
      };
    } catch (error) {
      this.internalLogWarn('agento11y tool span sanitization failed; leaving its text off the span', error);
      return undefined;
    }
  }

  internalStartGenerationSpan(
    seed: GenerationStart,
    mode: GenerationMode,
    startedAt: Date,
    contentCaptureMode: ContentCaptureMode,
  ): Span {
    const operationName = seed.operationName ?? defaultOperationNameForMode(mode);
    const span = this.tracer.startSpan(generationSpanName(operationName, seed.model.name), {
      kind: SpanKind.CLIENT,
      startTime: startedAt,
    });

    // metadata_only and full_with_metadata_spans both drop the title from
    // the span. Under full_with_metadata_spans the proto payload still
    // carries the title — it is rebuilt from `seed.conversationTitle` in
    // end(), so we only zero the value sent to the span here.
    const spanTitle =
      contentCaptureMode === 'metadata_only' || contentCaptureMode === 'full_with_metadata_spans'
        ? undefined
        : seed.conversationTitle;

    setGenerationSpanAttributes(span, {
      id: seed.id,
      conversationId: seed.conversationId,
      conversationTitle: spanTitle,
      userId: seed.userId,
      agentName: seed.agentName,
      agentVersion: seed.agentVersion,
      operationName,
      model: seed.model,
      maxTokens: seed.maxTokens,
      temperature: seed.temperature,
      topP: seed.topP,
      toolChoice: seed.toolChoice,
      thinkingEnabled: seed.thinkingEnabled,
      metadata: seed.metadata,
    });
    setTagSpanAttributes(span, this.config.tags);

    return span;
  }

  internalStartEmbeddingSpan(seed: EmbeddingStart, startedAt: Date): Span {
    const span = this.tracer.startSpan(embeddingSpanName(seed.model.name), {
      kind: SpanKind.CLIENT,
      startTime: startedAt,
    });
    setEmbeddingStartSpanAttributes(span, seed);
    setTagSpanAttributes(span, this.config.tags);
    return span;
  }

  internalStartToolExecutionSpan(seed: ToolExecutionStart, startedAt: Date, parentContext: Context): Span {
    const span = this.tracer.startSpan(
      toolSpanName(seed),
      {
        kind: SpanKind.INTERNAL,
        startTime: startedAt,
        attributes: { ...toolSpanAttributes(seed), ...skillProcessAttributes(seed) },
      },
      parentContext,
    );
    setTagSpanAttributes(span, this.config.tags);
    return span;
  }

  internalApplyTraceContextFromSpan(span: Span, generation: Generation): void {
    const spanContext = span.spanContext();
    if (isSpanContextValid(spanContext)) {
      generation.traceId = spanContext.traceId;
      generation.spanId = spanContext.spanId;
    }
  }

  internalSyncGenerationSpan(span: Span, generation: Generation): void {
    setGenerationSpanAttributes(span, generation);
  }

  internalClearSpanConversationTitle(span: Span): void {
    span.setAttribute(spanAttrConversationTitle, '');
  }

  internalFinalizeGenerationSpan(
    span: Span,
    generation: Generation,
    callError: string | undefined,
    validationError: Error | undefined,
    enqueueError: Error | undefined,
    firstTokenAt: Date | undefined,
    precomputedCallErrorCategory?: string,
  ): void {
    span.updateName(generationSpanName(generation.operationName, generation.model.name));

    if (callError !== undefined) {
      span.recordException(new Error(callError));
    }
    if (validationError !== undefined) {
      span.recordException(validationError);
    }
    if (enqueueError !== undefined) {
      span.recordException(enqueueError);
    }

    let errorType = '';
    let errorCategory = '';
    if (callError !== undefined) {
      errorType = 'provider_call_error';
      errorCategory = precomputedCallErrorCategory ?? errorCategoryFromError(callError, true);
      span.setAttribute(spanAttrErrorType, errorType);
      span.setAttribute(spanAttrErrorCategory, errorCategory);
      span.setStatus({ code: SpanStatusCode.ERROR, message: callError });
    } else if (validationError !== undefined) {
      errorType = 'validation_error';
      errorCategory = 'sdk_error';
      span.setAttribute(spanAttrErrorType, errorType);
      span.setAttribute(spanAttrErrorCategory, errorCategory);
      span.setStatus({ code: SpanStatusCode.ERROR, message: validationError.message });
    } else if (enqueueError !== undefined) {
      errorType = 'enqueue_error';
      errorCategory = 'sdk_error';
      span.setAttribute(spanAttrErrorType, errorType);
      span.setAttribute(spanAttrErrorCategory, errorCategory);
      span.setStatus({ code: SpanStatusCode.ERROR, message: enqueueError.message });
    } else {
      span.setStatus({ code: SpanStatusCode.OK });
    }

    const spanCtx = trace.setSpan(context.active(), span);
    context.with(spanCtx, () => {
      this.recordGenerationMetrics(generation, errorType, errorCategory, firstTokenAt);
    });

    span.end(generation.completedAt);
  }

  internalFinalizeEmbeddingSpan(
    span: Span,
    seed: EmbeddingStart,
    result: EmbeddingResult,
    hasResult: boolean,
    callError: Error | undefined,
    localError: Error | undefined,
    startedAt: Date,
    completedAt: Date,
    contentCaptureMode: ContentCaptureMode = 'default',
  ): void {
    span.updateName(embeddingSpanName(seed.model.name));
    setEmbeddingEndSpanAttributes(span, result, hasResult, this.config.embeddingCapture, contentCaptureMode);

    // Redact span-side error text under both stripped modes. Embeddings have
    // no proto export, so the raw provider error never escapes the span
    // path; matches the generation full_with_metadata_spans contract.
    const redactSpanErrors =
      contentCaptureMode === 'metadata_only' || contentCaptureMode === 'full_with_metadata_spans';

    if (callError !== undefined && !redactSpanErrors) {
      span.recordException(callError);
    }
    if (localError !== undefined && !redactSpanErrors) {
      span.recordException(localError);
    }

    let errorType = '';
    let errorCategory = '';
    if (callError !== undefined) {
      errorType = 'provider_call_error';
      errorCategory = errorCategoryFromError(callError, true);
      span.setStatus({
        code: SpanStatusCode.ERROR,
        message: redactSpanErrors ? errorCategory : callError.message,
      });
    } else if (localError !== undefined) {
      errorType = 'validation_error';
      errorCategory = 'sdk_error';
      span.setStatus({
        code: SpanStatusCode.ERROR,
        message: redactSpanErrors ? errorCategory : localError.message,
      });
    } else {
      span.setStatus({ code: SpanStatusCode.OK });
    }

    if (errorType.length > 0) {
      span.setAttribute(spanAttrErrorType, errorType);
      span.setAttribute(spanAttrErrorCategory, errorCategory);
    }

    const spanCtx = trace.setSpan(context.active(), span);
    context.with(spanCtx, () => {
      this.recordEmbeddingMetrics(seed, result, startedAt, completedAt, errorType, errorCategory);
    });

    span.end(completedAt);
  }

  internalFinalizeToolExecutionSpan(
    span: Span,
    toolExecution: ToolExecution,
    localError: Error | undefined,
    contentCaptureMode: ContentCaptureMode = 'default',
  ): Error | undefined {
    const includePrivate = contentCaptureMode !== 'metadata_only' && contentCaptureMode !== 'full_with_metadata_spans';
    span.setAttributes({
      ...toolSpanAttributes(toolExecution),
      ...skillProcessAttributes(toolExecution, includePrivate),
    });
    if (
      toolExecution.executionKind === 'command' &&
      typeof toolExecution.processExitCode === 'number' &&
      Number.isSafeInteger(toolExecution.processExitCode)
    ) {
      span.setAttribute('process.exit.code', toolExecution.processExitCode);
    }

    let toolArguments: string | undefined;
    let toolResult: string | undefined;
    if (toolExecution.includeContent) {
      const argumentsResult = serializeToolContent(toolExecution.arguments);
      if (argumentsResult.error !== undefined && localError === undefined) {
        localError = argumentsResult.error;
      } else {
        toolArguments = argumentsResult.value;
      }

      const resultValue = serializeToolContent(toolExecution.result);
      if (resultValue.error !== undefined && localError === undefined) {
        localError = resultValue.error;
      } else {
        toolResult = resultValue.value;
      }
    }

    // Tools have no proto export; under both stripped modes the span must
    // not echo raw provider exception text via recordException events or the
    // status description.
    let redactSpanErrors = contentCaptureMode === 'metadata_only' || contentCaptureMode === 'full_with_metadata_spans';

    // The generation sanitizer redacts the same arguments, result and error
    // on the generation, where the error is an error tool result, so the
    // span shows them redacted too. If it throws, none of that text goes on
    // the span.
    const sanitizing = !redactSpanErrors && this.config.generationSanitizer !== undefined;
    let errorText = toolExecution.callError ?? localError?.message;
    if (sanitizing && (toolArguments !== undefined || toolResult !== undefined || errorText !== undefined)) {
      const sanitized = this.internalSanitizeToolSpanText(toolExecution, {
        arguments: toolArguments,
        result: toolResult,
        error: errorText,
      });
      toolArguments = sanitized?.arguments;
      toolResult = sanitized?.result;
      errorText = sanitized?.error;
      if (sanitized === undefined) {
        redactSpanErrors = true;
      }
    }
    if (toolArguments !== undefined) {
      span.setAttribute(spanAttrToolCallArguments, toolArguments);
    }
    if (toolResult !== undefined) {
      span.setAttribute(spanAttrToolCallResult, toolResult);
    }

    if (toolExecution.callError !== undefined) {
      const errorCategory = errorCategoryFromError(toolExecution.callError, true);
      // A sanitizer that cleared the error leaves only its category.
      const message = sanitizing ? errorText : toolExecution.callError;
      if (!redactSpanErrors && message !== undefined) {
        span.recordException(new Error(message));
      }
      span.setAttribute(spanAttrErrorType, 'tool_execution_error');
      span.setAttribute(spanAttrErrorCategory, errorCategory);
      span.setStatus({
        code: SpanStatusCode.ERROR,
        message: redactSpanErrors ? errorCategory : (message ?? errorCategory),
      });
    } else if (localError !== undefined) {
      const errorCategory = errorCategoryFromError(localError, true);
      const message = sanitizing ? errorText : localError.message;
      if (!redactSpanErrors && message !== undefined) {
        // The error's own stack starts with its raw message, so a sanitized
        // exception leaves the stack out.
        span.recordException(sanitizing ? { name: localError.name, message } : localError);
      }
      span.setAttribute(spanAttrErrorType, 'tool_execution_error');
      span.setAttribute(spanAttrErrorCategory, errorCategory);
      span.setStatus({
        code: SpanStatusCode.ERROR,
        message: redactSpanErrors ? errorCategory : (message ?? errorCategory),
      });
    } else {
      span.setStatus({ code: SpanStatusCode.OK });
    }

    const spanCtx = trace.setSpan(context.active(), span);
    context.with(spanCtx, () => {
      this.recordToolExecutionMetrics(
        toolExecution,
        localError ?? (toolExecution.callError !== undefined ? new Error(toolExecution.callError) : undefined),
      );
    });

    span.end(toolExecution.completedAt);
    return localError;
  }

  private recordGenerationMetrics(
    generation: Generation,
    errorType: string,
    errorCategory: string,
    firstTokenAt: Date | undefined,
  ): void {
    const startedMs = generation.startedAt.getTime();
    const completedMs = generation.completedAt.getTime();
    const durationSeconds = Math.max(0, (completedMs - startedMs) / 1_000);
    const identityAttributes = metricIdentityAttributes(
      generation.model.provider,
      generation.model.name,
      generation.agentName,
      generation.agentVersion,
    );
    const tagAttributes = tagMetricAttributes(this.config.tags);
    this.operationDurationHistogram.record(durationSeconds, {
      [spanAttrOperationName]: generation.operationName,
      ...identityAttributes,
      ...tagAttributes,
      [spanAttrErrorType]: errorType,
      [spanAttrErrorCategory]: errorCategory,
    });

    const usage = generation.usage;
    if (usage !== undefined) {
      this.recordTokenUsage(generation, metricTokenTypeInput, usage.inputTokens);
      this.recordTokenUsage(generation, metricTokenTypeOutput, usage.outputTokens);
      this.recordTokenUsage(generation, metricTokenTypeCacheRead, usage.cacheReadInputTokens);
      this.recordTokenUsage(generation, metricTokenTypeCacheWrite, usage.cacheWriteInputTokens);
      this.recordTokenUsage(generation, metricTokenTypeReasoning, usage.reasoningTokens);
    }

    this.toolCallsHistogram.record(countToolCallParts(generation.output ?? []), {
      ...identityAttributes,
      ...tagAttributes,
    });

    if (generation.operationName === 'streamText' && firstTokenAt !== undefined) {
      const ttftSeconds = (firstTokenAt.getTime() - startedMs) / 1_000;
      if (ttftSeconds >= 0) {
        this.ttftHistogram.record(ttftSeconds, {
          ...identityAttributes,
          ...tagAttributes,
        });
      }
    }
  }

  private recordEmbeddingMetrics(
    seed: EmbeddingStart,
    result: EmbeddingResult,
    startedAt: Date,
    completedAt: Date,
    errorType: string,
    errorCategory: string,
  ): void {
    const durationSeconds = Math.max(0, (completedAt.getTime() - startedAt.getTime()) / 1_000);
    const identityAttributes = metricIdentityAttributes(
      seed.model.provider,
      seed.model.name,
      seed.agentName,
      seed.agentVersion,
    );
    const tagAttributes = tagMetricAttributes(this.config.tags);
    this.operationDurationHistogram.record(durationSeconds, {
      [spanAttrOperationName]: defaultEmbeddingOperationName,
      ...identityAttributes,
      ...tagAttributes,
      [spanAttrErrorType]: errorType,
      [spanAttrErrorCategory]: errorCategory,
    });

    if (result.inputTokens !== undefined && result.inputTokens !== 0) {
      this.tokenUsageHistogram.record(result.inputTokens, {
        [spanAttrOperationName]: defaultEmbeddingOperationName,
        ...identityAttributes,
        ...tagAttributes,
        [metricAttrTokenType]: metricTokenTypeInput,
      });
    }
  }

  private recordTokenUsage(generation: Generation, tokenType: string, value: number | undefined): void {
    if (value === undefined || value === 0) {
      return;
    }
    const attributes: Record<string, string | number | boolean> = {
      [spanAttrOperationName]: generation.operationName,
      ...metricIdentityAttributes(
        generation.model.provider,
        generation.model.name,
        generation.agentName,
        generation.agentVersion,
      ),
      ...tagMetricAttributes(this.config.tags),
      [metricAttrTokenType]: tokenType,
    };
    if (generation.usage?.inputSemantics === 'inclusive') {
      attributes[attrTokenSemantics] = tokenSemanticsInclusive;
    }
    this.tokenUsageHistogram.record(value, attributes);
  }

  private recordToolExecutionMetrics(toolExecution: ToolExecution, finalError: Error | undefined): void {
    const startedMs = toolExecution.startedAt.getTime();
    const completedMs = toolExecution.completedAt.getTime();
    const durationSeconds = Math.max(0, (completedMs - startedMs) / 1_000);
    const errorType = finalError === undefined ? '' : 'tool_execution_error';
    const errorCategory = finalError === undefined ? '' : errorCategoryFromError(finalError, true);
    const skillAttributes: Record<string, string> = {};
    if (
      toolExecution.executionKind === 'load_skill' ||
      toolExecution.executionKind === 'read_skill_resource' ||
      toolExecution.executionKind === 'command'
    ) {
      skillAttributes['agento11y.tool.execution.kind'] = toolExecution.executionKind;
      const skillName = toolExecution.skillName?.trim();
      if (skillName) {
        skillAttributes['gen_ai.skill.name'] = skillName;
      }
    }
    this.operationDurationHistogram.record(durationSeconds, {
      [spanAttrOperationName]: 'execute_tool',
      ...skillAttributes,
      [spanAttrToolName]: toolExecution.toolName.trim(),
      ...metricIdentityAttributes(
        toolExecution.requestProvider ?? '',
        toolExecution.requestModel ?? '',
        toolExecution.agentName,
        toolExecution.agentVersion,
      ),
      ...tagMetricAttributes(this.config.tags),
      [spanAttrErrorType]: errorType,
      [spanAttrErrorCategory]: errorCategory,
    });
  }

  private assertOpen(): void {
    if (this.shuttingDown || this.closed) {
      throw new Error('agento11y client is shutdown');
    }
  }

  private startGenerationWithMode<TResult>(
    start: GenerationStart,
    mode: GenerationMode,
    callback?: RecorderCallback<GenerationRecorder, TResult>,
  ): GenerationRecorder | Promise<TResult> {
    this.assertOpen();
    const recorder = new GenerationRecorderImpl(this, start, mode);
    if (callback === undefined) {
      return recorder;
    }
    return runWithRecorder(recorder, callback);
  }

  private triggerAsyncFlush(): void {
    void this.flushInternal().catch((error) => {
      this.logWarn('agento11y generation export failed', error);
    });
  }

  private async flushOnShutdown(): Promise<void> {
    let flushTimeout: ReturnType<typeof setTimeout> | undefined;
    try {
      const flushPromise = this.flushInternal();
      const shutdownFlushTimeoutMs = this.config.generationExport.timeoutMs;
      const timeoutPromise = new Promise<never>((_resolve, reject) => {
        flushTimeout = setTimeout(() => {
          this.stopGenerationExports();
          reject(
            new Error(
              `generation export flush exceeded ${shutdownFlushTimeoutMs}ms shutdown deadline; agento11y discarded the remaining exports without a retry`,
            ),
          );
        }, shutdownFlushTimeoutMs);
        maybeUnref(flushTimeout);
      });
      await Promise.race([flushPromise, timeoutPromise]);
    } finally {
      if (flushTimeout !== undefined) {
        clearTimeout(flushTimeout);
      }
    }
  }

  private flushInternal(): Promise<void> {
    if (this.flushPromise !== undefined) {
      this.flushRequested = true;
      return this.flushPromise;
    }

    this.flushPromise = this.drainPendingExports().finally(() => {
      this.flushPromise = undefined;
    });

    return this.flushPromise;
  }

  private async drainPendingExports(): Promise<void> {
    const errors: Error[] = [];
    do {
      this.flushRequested = false;

      while (!this.generationExporterClosed && this.pendingGenerations.length > 0) {
        const batchSize = Math.max(1, this.config.generationExport.batchSize);
        const batch = this.pendingGenerations.splice(0, batchSize).map(cloneGeneration);
        try {
          await this.exportWithRetry(batch);
        } catch (error) {
          errors.push(asError(error));
        }
      }

      while (!this.generationExporterClosed && this.pendingWorkflowSteps.length > 0) {
        const batchSize = Math.max(1, this.config.generationExport.batchSize);
        const batch = this.pendingWorkflowSteps.splice(0, batchSize).map(cloneWorkflowStep);
        try {
          await this.exportWorkflowStepsWithRetry(batch);
        } catch (error) {
          errors.push(asError(error));
        }
      }
    } while (
      !this.generationExporterClosed &&
      (this.flushRequested || this.pendingGenerations.length > 0 || this.pendingWorkflowSteps.length > 0)
    );

    if (errors.length === 1) {
      throw errors[0];
    }
    if (errors.length > 1) {
      throw new AggregateError(errors, 'agento11y export failed');
    }
  }

  private async exportWithRetry(generations: Generation[]): Promise<void> {
    const maxRetries = Math.max(0, this.config.generationExport.maxRetries);
    const attempts = maxRetries + 1;
    const baseBackoffMs =
      this.config.generationExport.initialBackoffMs > 0 ? this.config.generationExport.initialBackoffMs : 100;
    const maxBackoffMs =
      this.config.generationExport.maxBackoffMs > 0 ? this.config.generationExport.maxBackoffMs : baseBackoffMs;

    let backoffMs = baseBackoffMs;
    let lastError: Error | undefined;

    for (let attempt = 0; attempt < attempts; attempt++) {
      if (this.generationExporterClosed) {
        lastError ??= new Error('agento11y generation exporter is shutdown');
        break;
      }

      try {
        const response = await this.generationExporter.exportGenerations({
          generations: generations.map(cloneGeneration),
        });
        this.logRejectedResults(response.results);
        return;
      } catch (error) {
        lastError = asError(error);
        if (attempt === attempts - 1 || this.generationExporterClosed) {
          break;
        }

        await this.backoffSleep(backoffMs);
        if (this.generationExporterClosed) {
          break;
        }
        backoffMs = Math.min(backoffMs * 2, maxBackoffMs);
      }
    }

    throw lastError ?? new Error('generation export failed');
  }

  private async exportWorkflowStepsWithRetry(workflowSteps: WorkflowStep[]): Promise<void> {
    const maxRetries = Math.max(0, this.config.generationExport.maxRetries);
    const attempts = maxRetries + 1;
    const baseBackoffMs =
      this.config.generationExport.initialBackoffMs > 0 ? this.config.generationExport.initialBackoffMs : 100;
    const maxBackoffMs =
      this.config.generationExport.maxBackoffMs > 0 ? this.config.generationExport.maxBackoffMs : baseBackoffMs;

    let backoffMs = baseBackoffMs;
    let lastError: Error | undefined;

    for (let attempt = 0; attempt < attempts; attempt++) {
      if (this.generationExporterClosed) {
        lastError ??= new Error('agento11y generation exporter is shutdown');
        break;
      }

      try {
        const response = await this.generationExporter.exportWorkflowSteps({
          workflowSteps: workflowSteps.map(cloneWorkflowStep),
        });
        this.logRejectedWorkflowStepResults(response.results);
        return;
      } catch (error) {
        lastError = asError(error);
        if (attempt === attempts - 1 || this.generationExporterClosed) {
          break;
        }

        await this.backoffSleep(backoffMs);
        if (this.generationExporterClosed) {
          break;
        }
        backoffMs = Math.min(backoffMs * 2, maxBackoffMs);
      }
    }

    throw lastError ?? new Error('workflow step export failed');
  }

  private logRejectedResults(results: Array<{ generationId: string; accepted: boolean; error?: string }>): void {
    for (const result of results) {
      if (!result.accepted) {
        this.logWarn(`agento11y generation rejected id=${result.generationId}`, result.error);
      }
    }
  }

  private logRejectedWorkflowStepResults(results: Array<{ stepId: string; accepted: boolean; error?: string }>): void {
    for (const result of results) {
      if (!result.accepted) {
        this.logWarn(`agento11y workflow step rejected id=${result.stepId}`, result.error);
      }
    }
  }

  /**
   * Waits out the retry backoff, returning as soon as exports stop.
   *
   * `defaultSleep` clears its timer when the signal aborts, so a backoff in
   * progress when `shutdown` gives up cannot keep the process alive. The race
   * covers an injected `sleep` that ignores the signal.
   */
  private async backoffSleep(durationMs: number): Promise<void> {
    if (this.generationExporterClosed) {
      return;
    }
    const signal = this.exportAbort.signal;
    let onAbort: () => void = () => {};
    const aborted = new Promise<void>((resolve) => {
      onAbort = resolve;
      signal.addEventListener('abort', onAbort, { once: true });
    });
    try {
      await Promise.race([this.sleepFn(durationMs, signal), aborted]);
    } finally {
      signal.removeEventListener('abort', onAbort);
    }
  }

  private stopGenerationExports(): void {
    this.generationExporterClosed = true;
    this.exportAbort.abort();
    this.pendingGenerations.length = 0;
    this.pendingWorkflowSteps.length = 0;
  }

  private stopFlushTimer(): void {
    if (this.flushTimer !== undefined) {
      clearInterval(this.flushTimer);
      this.flushTimer = undefined;
    }
  }

  private logWarn(message: string, error?: unknown): void {
    if (error === undefined) {
      this.logger.warn?.(message);
      return;
    }
    this.logger.warn?.(`${message}: ${asError(error).message}`);
  }
}

class GenerationRecorderImpl implements GenerationRecorder {
  private readonly seed: GenerationStart;
  private readonly startedAt: Date;
  private mode: GenerationMode;
  private readonly span: Span;
  private readonly contentCaptureMode: ContentCaptureMode;
  private ended = false;
  private result?: GenerationResult;
  private callError?: string;
  private localError?: Error;
  private firstTokenAt?: Date;
  private extraMetadata?: Record<string, unknown>;

  constructor(
    private readonly client: Agento11yClient,
    seed: GenerationStart,
    defaultMode: GenerationMode,
  ) {
    this.seed = cloneGenerationStart(seed);
    if (!notEmpty(this.seed.conversationId)) {
      this.seed.conversationId = conversationIdFromContext();
    }
    if (!notEmpty(this.seed.conversationTitle)) {
      this.seed.conversationTitle = conversationTitleFromContext();
    }
    if (!notEmpty(this.seed.userId)) {
      this.seed.userId = userIdFromContext();
    }
    if (!notEmpty(this.seed.userId)) {
      const fromConfig = this.client.internalUserId();
      if (fromConfig !== undefined && fromConfig.length > 0) {
        this.seed.userId = fromConfig;
      }
    }
    if (!notEmpty(this.seed.agentName)) {
      this.seed.agentName = agentNameFromContext();
    }
    if (!notEmpty(this.seed.agentName)) {
      const fromConfig = this.client.internalAgentName();
      if (fromConfig !== undefined && fromConfig.length > 0) {
        this.seed.agentName = fromConfig;
      }
    }
    if (!notEmpty(this.seed.agentVersion)) {
      this.seed.agentVersion = agentVersionFromContext();
    }
    if (!notEmpty(this.seed.agentVersion)) {
      const fromConfig = this.client.internalAgentVersion();
      if (fromConfig !== undefined && fromConfig.length > 0) {
        this.seed.agentVersion = fromConfig;
      }
    }
    const tags = this.client.internalTags();
    if (tags !== undefined && Object.keys(tags).length > 0) {
      this.seed.tags = { ...tags, ...(this.seed.tags ?? {}) };
    }
    if (!notEmpty(this.seed.operationName)) {
      this.seed.operationName = defaultOperationNameForMode(this.seed.mode ?? defaultMode);
    }
    this.mode = this.seed.mode ?? defaultMode;
    this.startedAt = this.seed.startedAt ?? this.client.internalNow();
    this.contentCaptureMode = this.client.internalResolveGenerationContentCaptureMode(this.seed);
    this.span = this.client.internalStartGenerationSpan(this.seed, this.mode, this.startedAt, this.contentCaptureMode);
  }

  startToolExecution(start: ToolExecutionStart): ToolExecutionRecorder {
    // Bind only parentage; suppression, baggage and sampler inputs belong to the tool caller.
    return this.client.internalStartToolExecution(start, trace.setSpan(context.active(), this.span));
  }

  setResult(result: GenerationResult): void {
    if (this.ended) {
      return;
    }
    this.result = cloneGenerationResult(result);
  }

  setCallError(error: unknown): void {
    if (this.ended) {
      return;
    }
    this.callError = asError(error).message;
  }

  setFirstTokenAt(firstTokenAt: Date): void {
    if (this.ended) {
      return;
    }
    if (!(firstTokenAt instanceof Date) || Number.isNaN(firstTokenAt.getTime())) {
      return;
    }
    this.firstTokenAt = new Date(firstTokenAt);
  }

  /**
   * Switches a generation started as SYNC to STREAM. Framework handlers call
   * this on the first streamed token when the start callback did not say the
   * call streams (e.g. LangChain `.stream()` on a default chat model).
   */
  internalUpgradeToStream(): void {
    if (this.ended || this.mode === 'STREAM') {
      return;
    }
    this.mode = 'STREAM';
    this.seed.mode = 'STREAM';
    if (this.seed.operationName === defaultOperationNameForMode('SYNC')) {
      this.seed.operationName = defaultOperationNameForMode('STREAM');
      this.span.updateName(generationSpanName(this.seed.operationName, this.seed.model.name));
      this.span.setAttribute(spanAttrOperationName, this.seed.operationName);
    }
  }

  setCacheDiagnostics(missReason: string, opts?: { missedInputTokens?: number; previousMessageId?: string }): void {
    if (this.ended) {
      return;
    }
    const trimmed = missReason.trim();
    if (trimmed.length === 0) {
      return;
    }
    if (this.extraMetadata === undefined) {
      this.extraMetadata = {};
    }
    delete this.extraMetadata[CACHE_DIAGNOSTICS_MISSED_INPUT_TOKENS_KEY];
    delete this.extraMetadata[CACHE_DIAGNOSTICS_PREVIOUS_MESSAGE_ID_KEY];
    this.extraMetadata[CACHE_DIAGNOSTICS_MISS_REASON_KEY] = trimmed;
    if (opts?.missedInputTokens !== undefined) {
      this.extraMetadata[CACHE_DIAGNOSTICS_MISSED_INPUT_TOKENS_KEY] = String(opts.missedInputTokens);
    }
    const prev = opts?.previousMessageId?.trim();
    if (prev !== undefined && prev.length > 0) {
      this.extraMetadata[CACHE_DIAGNOSTICS_PREVIOUS_MESSAGE_ID_KEY] = prev;
    }
  }

  end(): void {
    if (this.ended) {
      return;
    }
    this.ended = true;

    let generation: Generation = {
      id: this.seed.id ?? newLocalID('gen'),
      conversationId: firstNonEmptyString(this.result?.conversationId, this.seed.conversationId),
      conversationTitle: firstNonEmptyString(this.result?.conversationTitle, this.seed.conversationTitle),
      userId: firstNonEmptyString(this.result?.userId, this.seed.userId),
      agentName: firstNonEmptyString(this.result?.agentName, this.seed.agentName),
      agentVersion: firstNonEmptyString(this.result?.agentVersion, this.seed.agentVersion),
      mode: this.mode,
      operationName: this.result?.operationName ?? this.seed.operationName ?? defaultOperationNameForMode(this.mode),
      model: cloneModelRef(this.result?.model ?? this.seed.model),
      systemPrompt: this.seed.systemPrompt,
      responseId: this.result?.responseId,
      responseModel: this.result?.responseModel,
      maxTokens: this.result?.maxTokens ?? this.seed.maxTokens,
      temperature: this.result?.temperature ?? this.seed.temperature,
      topP: this.result?.topP ?? this.seed.topP,
      toolChoice: this.result?.toolChoice ?? this.seed.toolChoice,
      thinkingEnabled: this.result?.thinkingEnabled ?? this.seed.thinkingEnabled,
      parentGenerationIds: this.result?.parentGenerationIds?.length
        ? [...this.result.parentGenerationIds]
        : this.seed.parentGenerationIds?.length
          ? [...this.seed.parentGenerationIds]
          : undefined,
      effectiveVersion: firstNonEmptyString(this.result?.effectiveVersion, this.seed.effectiveVersion),
      input: this.result?.input?.map(cloneMessage),
      output: this.result?.output?.map(cloneMessage),
      tools: this.result?.tools?.map(cloneToolDefinition) ?? this.seed.tools?.map(cloneToolDefinition),
      usage: this.result?.usage ? { ...this.result.usage } : undefined,
      stopReason: this.result?.stopReason,
      startedAt: new Date(this.startedAt),
      completedAt: new Date(this.result?.completedAt ?? this.client.internalNow()),
      tags: mergeStringRecords(this.seed.tags, this.result?.tags),
      metadata: mergeUnknownRecords(mergeUnknownRecords(this.seed.metadata, this.result?.metadata), this.extraMetadata),
      artifacts: this.result?.artifacts?.map(cloneArtifact),
      callError: this.callError,
    };

    generation.conversationTitle = firstNonEmptyString(
      generation.conversationTitle,
      metadataStringValue(generation.metadata, spanAttrConversationTitle),
    )?.trim();
    if (notEmpty(generation.conversationTitle)) {
      if (generation.metadata === undefined) {
        generation.metadata = {};
      }
      generation.metadata[spanAttrConversationTitle] = generation.conversationTitle;
    }

    generation.userId = firstNonEmptyString(
      generation.userId,
      metadataStringValue(generation.metadata, metadataUserIDKey),
      metadataStringValue(generation.metadata, metadataLegacyUserIDKey),
    )?.trim();
    if (notEmpty(generation.userId)) {
      if (generation.metadata === undefined) {
        generation.metadata = {};
      }
      generation.metadata[metadataUserIDKey] = generation.userId;
    }

    if (this.callError !== undefined) {
      if (generation.metadata === undefined) {
        generation.metadata = {};
      }
      generation.metadata.call_error = this.callError;
    }
    if (generation.metadata === undefined) {
      generation.metadata = {};
    }
    generation.metadata[spanAttrSDKName] = sdkName;

    const callErrorCategory = errorCategoryFromError(this.callError, false);

    let effectiveContentCaptureMode = this.contentCaptureMode;
    let sanitized = false;
    let validationTarget = cloneGeneration(generation);
    stampContentCaptureMetadata(generation, this.contentCaptureMode);
    if (this.contentCaptureMode === 'metadata_only') {
      stripContent(generation, callErrorCategory);
    } else if (this.client.internalHasGenerationSanitizer()) {
      try {
        generation = this.client.internalSanitizeGeneration(generation);
        // The mirrors were written from the values before the sanitizer ran,
        // so a secret it redacted would still go out in them.
        syncCanonicalMetadataMirrors(generation);
        validationTarget = cloneGeneration(generation);
        sanitized = true;
      } catch (error) {
        effectiveContentCaptureMode = 'metadata_only';
        stripContent(generation, callErrorCategory);
        stampContentCaptureMetadata(generation, effectiveContentCaptureMode);
        this.client.internalLogWarn('agento11y generation sanitization failed; falling back to metadata_only', error);
      }
    }

    const validationError = validateGeneration(validationTarget);

    // full_with_metadata_spans: proto export keeps the title, but the span
    // path must drop it. Pass a shallow copy with the title cleared so the
    // in-memory generation (the proto payload) stays untouched.
    const spanGeneration =
      effectiveContentCaptureMode === 'full_with_metadata_spans'
        ? { ...generation, conversationTitle: '' }
        : generation;
    this.client.internalSyncGenerationSpan(this.span, spanGeneration);
    if (
      effectiveContentCaptureMode === 'metadata_only' &&
      this.contentCaptureMode !== 'metadata_only' &&
      this.contentCaptureMode !== 'full_with_metadata_spans'
    ) {
      // Sanitizer fallback downgrades effective mode to metadata_only.
      // Skipped when the original mode already left the attribute absent at
      // start time (metadata_only / full_with_metadata_spans) so the
      // start-span omission isn't re-emitted here as an empty value.
      this.client.internalClearSpanConversationTitle(this.span);
    }
    if (
      sanitized &&
      this.contentCaptureMode !== 'full_with_metadata_spans' &&
      notEmpty(this.seed.conversationTitle) &&
      !notEmpty(generation.conversationTitle)
    ) {
      // The start span published the seed title. A sanitizer that cleared
      // the title must not leave that value on the span.
      this.client.internalClearSpanConversationTitle(this.span);
    }
    this.client.internalApplyTraceContextFromSpan(this.span, generation);
    this.client.internalRecordGeneration(generation);

    let enqueueError: Error | undefined;
    if (validationError !== undefined) {
      this.localError = validationError;
      this.client.internalLogWarn('agento11y generation validation failed', validationError);
    } else {
      try {
        this.client.internalEnqueueGeneration(generation);
      } catch (error) {
        enqueueError = asError(error);
        this.localError = enqueueError;
        this.client.internalLogWarn('agento11y generation enqueue failed', enqueueError);
      }
    }

    // Under metadata_only stripContent already replaced generation.callError
    // with the category, so the span path can read it back from the
    // generation. Under full_with_metadata_spans generation.callError stays
    // raw for the gRPC export, so we substitute the precomputed category for
    // the span path here. After a sanitizer the span takes its text, so it
    // cannot show what the sanitizer redacted; a sanitizer that cleared the
    // error leaves the category, so the span still reads as an error.
    const callErrorFallback = callErrorCategory.length > 0 ? callErrorCategory : 'sdk_error';
    let finalCallError: string | undefined;
    if (this.callError === undefined) {
      finalCallError = undefined;
    } else if (effectiveContentCaptureMode === 'metadata_only') {
      finalCallError = generation.callError;
    } else if (effectiveContentCaptureMode === 'full_with_metadata_spans') {
      finalCallError = callErrorFallback;
    } else if (sanitized) {
      finalCallError = notEmpty(generation.callError) ? generation.callError : callErrorFallback;
    } else {
      finalCallError = this.callError;
    }

    this.client.internalFinalizeGenerationSpan(
      this.span,
      generation,
      finalCallError,
      validationError,
      enqueueError,
      this.firstTokenAt,
      callErrorCategory.length > 0 ? callErrorCategory : undefined,
    );
  }

  getError(): Error | undefined {
    return this.localError;
  }
}

class EmbeddingRecorderImpl implements EmbeddingRecorder {
  private readonly seed: EmbeddingStart;
  private readonly startedAt: Date;
  private readonly span: Span;
  private readonly contentCaptureMode: ContentCaptureMode;
  private ended = false;
  private callError?: Error;
  private result?: EmbeddingResult;
  private hasResult = false;
  private localError?: Error;

  constructor(
    private readonly client: Agento11yClient,
    seed: EmbeddingStart,
  ) {
    this.seed = cloneEmbeddingStart(seed);
    this.startedAt = this.seed.startedAt ?? this.client.internalNow();
    this.contentCaptureMode = this.client.internalResolveEmbeddingContentCaptureMode(this.seed);
    this.span = this.client.internalStartEmbeddingSpan(this.seed, this.startedAt);
  }

  setCallError(error: unknown): void {
    if (this.ended) {
      return;
    }
    this.callError = asError(error);
  }

  setResult(result: EmbeddingResult): void {
    if (this.ended) {
      return;
    }
    this.result = cloneEmbeddingResult(result);
    this.hasResult = true;
  }

  end(): void {
    if (this.ended) {
      return;
    }
    this.ended = true;

    const completedAt = this.client.internalNow();
    const normalizedResult = this.result ? cloneEmbeddingResult(this.result) : { inputCount: 0 };
    let localError = validateEmbeddingStart(this.seed);
    if (localError === undefined) {
      localError = validateEmbeddingResult(normalizedResult);
    }

    this.client.internalFinalizeEmbeddingSpan(
      this.span,
      this.seed,
      normalizedResult,
      this.hasResult,
      this.callError,
      localError,
      this.startedAt,
      completedAt,
      this.contentCaptureMode,
    );
    this.localError = localError;
  }

  getError(): Error | undefined {
    return this.localError;
  }
}

class ToolExecutionRecorderImpl implements ToolExecutionRecorder {
  private readonly seed: ToolExecutionStart;
  private readonly startedAt: Date;
  private readonly span: Span;
  private readonly resolvedIncludeContent: boolean;
  private readonly toolMode: ContentCaptureMode;
  private ended = false;
  private result?: ToolExecutionResult;
  private callError?: string;
  private localError?: Error;

  constructor(
    private readonly client: Agento11yClient,
    seed: ToolExecutionStart,
    parentContext: Context,
  ) {
    this.seed = cloneToolExecutionStart(seed);
    if (!notEmpty(this.seed.conversationId)) {
      this.seed.conversationId = conversationIdFromContext();
    }
    if (!notEmpty(this.seed.conversationTitle)) {
      this.seed.conversationTitle = conversationTitleFromContext();
    }
    if (!notEmpty(this.seed.agentName)) {
      this.seed.agentName = agentNameFromContext();
    }
    if (!notEmpty(this.seed.agentName)) {
      const fromConfig = this.client.internalAgentName();
      if (notEmpty(fromConfig)) {
        this.seed.agentName = fromConfig;
      }
    }
    if (!notEmpty(this.seed.agentVersion)) {
      this.seed.agentVersion = agentVersionFromContext();
    }
    if (!notEmpty(this.seed.agentVersion)) {
      const fromConfig = this.client.internalAgentVersion();
      if (notEmpty(fromConfig)) {
        this.seed.agentVersion = fromConfig;
      }
    }
    // Under metadata_only or full_with_metadata_spans, the start-time tool
    // span must not carry any content-bearing seed field. Tools have no
    // proto export, so dropping these on the seed is the only redaction
    // surface.
    this.toolMode = this.client.internalResolveToolContentCaptureMode(this.seed);
    if (this.toolMode === 'metadata_only' || this.toolMode === 'full_with_metadata_spans') {
      this.seed.conversationTitle = undefined;
      this.seed.toolDescription = undefined;
    } else if (notEmpty(this.seed.conversationTitle) && this.client.internalHasGenerationSanitizer()) {
      // The sanitizer redacts this title on the generation, so the tool span
      // shows it redacted too.
      this.seed.conversationTitle = this.client.internalSanitizeToolSpanText(this.seed, {
        title: this.seed.conversationTitle,
      })?.title;
    }
    this.resolvedIncludeContent = shouldIncludeToolContent(this.toolMode, this.seed.includeContent ?? false);
    this.startedAt = this.seed.startedAt ?? this.client.internalNow();
    this.span = this.client.internalStartToolExecutionSpan(this.seed, this.startedAt, parentContext);
  }

  startToolExecution(start: ToolExecutionStart): ToolExecutionRecorder {
    return this.client.internalStartToolExecution(start, trace.setSpan(context.active(), this.span));
  }

  setResult(result: ToolExecutionResult): void {
    if (this.ended) {
      return;
    }
    this.result = cloneToolExecutionResult(result);
  }

  setCallError(error: unknown): void {
    if (this.ended) {
      return;
    }
    this.localError = asError(error);
    this.callError = this.localError.message;
  }

  end(): void {
    if (this.ended) {
      return;
    }
    this.ended = true;

    const toolExecution: ToolExecution = {
      toolName: this.seed.toolName,
      toolCallId: this.seed.toolCallId,
      toolType: this.seed.toolType,
      toolDescription: this.seed.toolDescription,
      executionKind: this.seed.executionKind,
      skillName: this.seed.skillName,
      skillDescription: this.seed.skillDescription,
      skillSourceURI: this.seed.skillSourceURI,
      skillResourceName: this.seed.skillResourceName,
      processExecutableName: this.seed.processExecutableName,
      processExecutablePath: this.seed.processExecutablePath,
      processExitCode: this.result?.processExitCode,
      conversationId: this.seed.conversationId,
      conversationTitle: this.seed.conversationTitle,
      agentName: this.seed.agentName,
      agentVersion: this.seed.agentVersion,
      requestModel: this.seed.requestModel,
      requestProvider: this.seed.requestProvider,
      includeContent: this.resolvedIncludeContent,
      startedAt: new Date(this.startedAt),
      completedAt: new Date(this.result?.completedAt ?? this.client.internalNow()),
      arguments: this.result?.arguments,
      result: this.result?.result,
      callError: this.callError,
    };

    const validationError = validateToolExecution(toolExecution);
    if (validationError !== undefined) {
      this.localError = validationError;
      this.client.internalLogWarn('agento11y tool execution validation failed', validationError);
    } else {
      this.client.internalRecordToolExecution(toolExecution);
    }
    this.localError = this.client.internalFinalizeToolExecutionSpan(
      this.span,
      toolExecution,
      this.localError,
      this.toolMode,
    );
  }

  getError(): Error | undefined {
    return this.localError;
  }
}

const agentRunOperation = 'invoke_agent';
// The error message is never recorded: it can carry the user's input or the model's answer.
const agentRunErrorType = 'agent_run_error';
// The time, in seconds, a run was paused waiting for a person. Agent Observability subtracts it from the span's
// duration when it measures the run.
const spanAttrAgentRunPausedDuration = 'agento11y.agent_run.paused_duration';

class AgentRunRecorderImpl implements AgentRunRecorder {
  private ended = false;
  private callError?: Error;
  private pausedDurationMs = 0;

  constructor(
    private readonly client: Agento11yClient,
    private readonly span: Span,
  ) {}

  setCallError(error: unknown): void {
    if (this.ended) {
      return;
    }
    this.callError = asError(error);
  }

  setPausedDurationMs(durationMs: number): void {
    if (this.ended) {
      return;
    }
    this.pausedDurationMs = durationMs;
  }

  end(): void {
    if (this.ended) {
      return;
    }
    this.ended = true;
    if (Number.isFinite(this.pausedDurationMs) && this.pausedDurationMs > 0) {
      this.span.setAttribute(spanAttrAgentRunPausedDuration, this.pausedDurationMs / 1000);
    }
    if (this.callError !== undefined) {
      const category = errorCategoryFromError(this.callError, true);
      this.span.setAttribute(spanAttrErrorType, agentRunErrorType);
      this.span.setAttribute(spanAttrErrorCategory, category);
      this.span.setStatus({ code: SpanStatusCode.ERROR, message: category });
    } else {
      this.span.setStatus({ code: SpanStatusCode.OK });
    }
    this.span.end(this.client.internalNow());
  }

  getError(): Error | undefined {
    return undefined;
  }
}

function firstNonBlank(...values: Array<string | undefined>): string | undefined {
  for (const value of values) {
    const trimmed = value?.trim();
    if (trimmed !== undefined && trimmed.length > 0) {
      return trimmed;
    }
  }
  return undefined;
}

function agentRunSpanName(agentName: string | undefined): string {
  return notEmpty(agentName) ? `${agentRunOperation} ${agentName}` : agentRunOperation;
}

function agentRunSpanAttributes(seed: AgentRunStart): Record<string, string> {
  const attributes: Record<string, string> = {
    [spanAttrOperationName]: agentRunOperation,
    [spanAttrRecord]: 'true',
    [spanAttrSDKName]: sdkName,
  };
  if (notEmpty(seed.agentName)) {
    attributes[spanAttrAgentName] = seed.agentName;
  }
  if (notEmpty(seed.agentVersion)) {
    attributes[spanAttrAgentVersion] = seed.agentVersion;
  }
  if (notEmpty(seed.conversationId)) {
    attributes[spanAttrConversationID] = seed.conversationId;
  }
  return attributes;
}

class NoopToolExecutionRecorder implements ToolExecutionRecorder {
  startToolExecution(_start: ToolExecutionStart): ToolExecutionRecorder {
    return this;
  }

  setResult(_result: ToolExecutionResult): void {}

  setCallError(_error: unknown): void {}

  end(): void {}

  getError(): Error | undefined {
    return undefined;
  }
}

async function runWithRecorder<TRecorder extends RecorderWithError, TResult>(
  recorder: TRecorder,
  callback: RecorderCallback<TRecorder, TResult>,
): Promise<TResult> {
  let callbackError: unknown;
  try {
    return await callback(recorder);
  } catch (error) {
    callbackError = error;
    recorder.setCallError(error);
    throw error;
  } finally {
    recorder.end();
    const recorderError = recorder.getError();
    if (callbackError === undefined && recorderError !== undefined) {
      // biome-ignore lint/correctness/noUnsafeFinally: intentional — only throws when callback succeeded but recorder detected an error
      throw recorderError;
    }
  }
}

function generationSpanName(operationName: string, modelName: string): string {
  const operation = operationName.trim();
  const model = modelName.trim();
  if (model.length === 0) {
    return operation;
  }
  return `${operation} ${model}`;
}

function embeddingSpanName(modelName: string): string {
  const model = modelName.trim();
  if (model.length === 0) {
    return defaultEmbeddingOperationName;
  }
  return `${defaultEmbeddingOperationName} ${model}`;
}

function toolSpanName(tool: ToolExecutionStart): string {
  const base = `execute_tool ${tool.toolName.trim() || 'unknown'}`;
  let suffix: string | undefined;
  switch (tool.executionKind) {
    case 'load_skill':
      suffix = tool.skillName?.trim();
      break;
    case 'read_skill_resource':
    case 'command': {
      const skill = tool.skillName?.trim();
      const resource = tool.skillResourceName?.trim();
      suffix = resource ? (skill ? `${skill} ${resource}` : resource) : undefined;
      if (!suffix && tool.executionKind === 'command') {
        suffix = tool.processExecutableName?.trim();
      }
      break;
    }
  }
  return suffix ? `${base} ${suffix}` : base;
}

// Private fields are added at completion, never to sampler inputs.
function skillProcessAttributes(tool: ToolExecutionStart, includePrivate = false): Record<string, string> {
  const attrs: Record<string, string> = {};
  if (
    tool.executionKind !== 'load_skill' &&
    tool.executionKind !== 'read_skill_resource' &&
    tool.executionKind !== 'command'
  ) {
    return attrs;
  }
  const add = (key: string, value: string | undefined): void => {
    const normalized = value?.trim();
    if (normalized) {
      attrs[key] = normalized;
    }
  };
  add('gen_ai.skill.name', tool.skillName);
  if (tool.executionKind !== 'load_skill') {
    add('gen_ai.skill.resource.name', tool.skillResourceName);
  }
  if (tool.executionKind === 'command') {
    add('process.executable.name', tool.processExecutableName);
    if (includePrivate) {
      add('process.executable.path', tool.processExecutablePath);
    }
  }
  if (includePrivate) {
    add('gen_ai.skill.description', tool.skillDescription);
    const uri = projectSkillSourceURI(tool.skillSourceURI);
    if (uri) {
      attrs['gen_ai.skill.source.uri'] = uri;
    }
  }
  return attrs;
}

function projectSkillSourceURI(uri: string | undefined): string | undefined {
  uri = uri?.replace(/^[\s\u0085]+|[\s\u0085]+$/gu, '');
  if (!uri || /[\s\\]|\p{Cc}|%(?![\da-f]{2})/iu.test(uri)) {
    return undefined;
  }
  // Validate the original location before URL can repair a missing host or absolute path.
  const location = /^([a-z][a-z\d+.-]*):(?:\/\/([^/?#]*))?([^?#]*)/i.exec(uri);
  if (!location) {
    return undefined;
  }
  const [, scheme = '', authority, path = ''] = location;
  if (scheme.toLowerCase() === 'file' ? !path.startsWith('/') : !authority) {
    return undefined;
  }
  try {
    if (authority) {
      if (authority.split('@').length > 2 || authority.endsWith(':')) {
        return undefined;
      }
      // Validate host and port even for schemes with opaque WHATWG hosts (e.g. s3).
      new URL(`https://${authority}/`);
    }
    const url = new URL(uri);
    url.username = '';
    url.password = '';
    url.search = '';
    url.hash = '';
    return url.toString();
  } catch {
    return undefined;
  }
}

function tagMetricAttributes(tags: Record<string, string> | undefined): Record<string, string> {
  const out: Record<string, string> = {};
  if (tags === undefined) {
    return out;
  }
  const pairs: { key: string; value: string }[] = [];
  for (const [k, v] of Object.entries(tags)) {
    const key = k.trim();
    if (key.length === 0) {
      continue;
    }
    pairs.push({ key, value: (v ?? '').trim() });
  }
  pairs.sort((a, b) => a.key.localeCompare(b.key));
  for (const { key, value } of pairs) {
    out[`${spanAttrTagPrefix}${key}`] = value;
  }
  return out;
}

function setTagSpanAttributes(span: Span, tags: Record<string, string> | undefined): void {
  const attrs = tagMetricAttributes(tags);
  for (const [key, value] of Object.entries(attrs)) {
    span.setAttribute(key, value);
  }
}

function metricIdentityAttributes(
  provider: string,
  model: string,
  agentName: string | undefined,
  agentVersion: string | undefined,
): Record<string, string> {
  const attributes: Record<string, string> = {
    [spanAttrProviderName]: provider.trim(),
    [spanAttrRequestModel]: model.trim(),
    [spanAttrAgentName]: agentName?.trim() ?? '',
  };
  if (notEmpty(agentVersion)) {
    attributes[spanAttrAgentVersion] = agentVersion.trim();
  }
  return attributes;
}

function setGenerationSpanAttributes(
  span: Span,
  generation: {
    id?: string;
    conversationId?: string;
    conversationTitle?: string;
    userId?: string;
    agentName?: string;
    agentVersion?: string;
    operationName: string;
    model: { provider: string; name: string };
    maxTokens?: number;
    temperature?: number;
    topP?: number;
    toolChoice?: string;
    thinkingEnabled?: boolean;
    metadata?: Record<string, unknown>;
    responseId?: string;
    responseModel?: string;
    stopReason?: string;
    usage?: {
      inputTokens?: number;
      outputTokens?: number;
      cacheReadInputTokens?: number;
      cacheWriteInputTokens?: number;
      reasoningTokens?: number;
      inputSemantics?: TokenInputSemantics;
    };
  },
): void {
  span.setAttribute(spanAttrOperationName, generation.operationName);
  span.setAttribute(spanAttrSDKName, sdkName);

  if (notEmpty(generation.id)) {
    span.setAttribute(spanAttrGenerationID, generation.id);
  }
  if (notEmpty(generation.conversationId)) {
    span.setAttribute(spanAttrConversationID, generation.conversationId);
  }
  if (notEmpty(generation.conversationTitle)) {
    span.setAttribute(spanAttrConversationTitle, generation.conversationTitle);
  }
  if (notEmpty(generation.userId)) {
    span.setAttribute(spanAttrUserID, generation.userId);
  }
  if (notEmpty(generation.agentName)) {
    span.setAttribute(spanAttrAgentName, generation.agentName);
  }
  if (notEmpty(generation.agentVersion)) {
    span.setAttribute(spanAttrAgentVersion, generation.agentVersion);
  }
  if (notEmpty(generation.model.provider)) {
    span.setAttribute(spanAttrProviderName, generation.model.provider);
  }
  if (notEmpty(generation.model.name)) {
    span.setAttribute(spanAttrRequestModel, generation.model.name);
  }
  if (generation.maxTokens !== undefined) {
    span.setAttribute(spanAttrRequestMaxTokens, generation.maxTokens);
  }
  if (generation.temperature !== undefined) {
    span.setAttribute(spanAttrRequestTemperature, generation.temperature);
  }
  if (generation.topP !== undefined) {
    span.setAttribute(spanAttrRequestTopP, generation.topP);
  }
  if (notEmpty(generation.toolChoice)) {
    span.setAttribute(spanAttrRequestToolChoice, generation.toolChoice);
  }
  if (generation.thinkingEnabled !== undefined) {
    span.setAttribute(spanAttrRequestThinkingEnabled, generation.thinkingEnabled);
  }
  const thinkingBudget = thinkingBudgetFromMetadata(generation.metadata);
  if (thinkingBudget !== undefined) {
    span.setAttribute(spanAttrRequestThinkingBudget, thinkingBudget);
  }
  const frameworkRunId = metadataStringValue(generation.metadata, spanAttrFrameworkRunID);
  if (frameworkRunId !== undefined) {
    span.setAttribute(spanAttrFrameworkRunID, frameworkRunId);
  }
  const frameworkThreadId = metadataStringValue(generation.metadata, spanAttrFrameworkThreadID);
  if (frameworkThreadId !== undefined) {
    span.setAttribute(spanAttrFrameworkThreadID, frameworkThreadId);
  }
  const frameworkParentRunId = metadataStringValue(generation.metadata, spanAttrFrameworkParentRunID);
  if (frameworkParentRunId !== undefined) {
    span.setAttribute(spanAttrFrameworkParentRunID, frameworkParentRunId);
  }
  const frameworkComponentName = metadataStringValue(generation.metadata, spanAttrFrameworkComponentName);
  if (frameworkComponentName !== undefined) {
    span.setAttribute(spanAttrFrameworkComponentName, frameworkComponentName);
  }
  const frameworkRunType = metadataStringValue(generation.metadata, spanAttrFrameworkRunType);
  if (frameworkRunType !== undefined) {
    span.setAttribute(spanAttrFrameworkRunType, frameworkRunType);
  }
  const frameworkRetryAttempt = metadataIntValue(generation.metadata, spanAttrFrameworkRetryAttempt);
  if (frameworkRetryAttempt !== undefined) {
    span.setAttribute(spanAttrFrameworkRetryAttempt, frameworkRetryAttempt);
  }
  const frameworkLangGraphNode = metadataStringValue(generation.metadata, spanAttrFrameworkLangGraphNode);
  if (frameworkLangGraphNode !== undefined) {
    span.setAttribute(spanAttrFrameworkLangGraphNode, frameworkLangGraphNode);
  }
  const frameworkEventID = metadataStringValue(generation.metadata, spanAttrFrameworkEventID);
  if (frameworkEventID !== undefined) {
    span.setAttribute(spanAttrFrameworkEventID, frameworkEventID);
  }
  if (notEmpty(generation.responseId)) {
    span.setAttribute(spanAttrResponseID, generation.responseId);
  }
  if (notEmpty(generation.responseModel)) {
    span.setAttribute(spanAttrResponseModel, generation.responseModel);
  }
  if (notEmpty(generation.stopReason)) {
    span.setAttribute(spanAttrFinishReasons, [generation.stopReason]);
  }

  const usage = generation.usage;
  if (usage === undefined) {
    return;
  }
  if ((usage.inputTokens ?? 0) !== 0) {
    span.setAttribute(spanAttrInputTokens, usage.inputTokens ?? 0);
  }
  if ((usage.outputTokens ?? 0) !== 0) {
    span.setAttribute(spanAttrOutputTokens, usage.outputTokens ?? 0);
  }
  if ((usage.cacheReadInputTokens ?? 0) !== 0) {
    span.setAttribute(spanAttrCacheReadTokens, usage.cacheReadInputTokens ?? 0);
  }
  if ((usage.cacheWriteInputTokens ?? 0) !== 0) {
    span.setAttribute(spanAttrCacheWriteTokens, usage.cacheWriteInputTokens ?? 0);
  }
  if ((usage.reasoningTokens ?? 0) !== 0) {
    span.setAttribute(spanAttrReasoningTokens, usage.reasoningTokens ?? 0);
  }
  if (usage.inputSemantics === 'inclusive') {
    span.setAttribute(attrTokenSemantics, tokenSemanticsInclusive);
  }
}

function setEmbeddingStartSpanAttributes(span: Span, start: EmbeddingStart): void {
  span.setAttribute(spanAttrOperationName, defaultEmbeddingOperationName);
  span.setAttribute(spanAttrSDKName, sdkName);

  if (notEmpty(start.model.provider)) {
    span.setAttribute(spanAttrProviderName, start.model.provider);
  }
  if (notEmpty(start.model.name)) {
    span.setAttribute(spanAttrRequestModel, start.model.name);
  }
  if (notEmpty(start.agentName)) {
    span.setAttribute(spanAttrAgentName, start.agentName);
  }
  if (notEmpty(start.agentVersion)) {
    span.setAttribute(spanAttrAgentVersion, start.agentVersion);
  }
  if (start.dimensions !== undefined) {
    span.setAttribute(spanAttrEmbeddingDimCount, start.dimensions);
  }
  if (notEmpty(start.encodingFormat)) {
    span.setAttribute(spanAttrRequestEncodingFormats, [start.encodingFormat]);
  }
}

function setEmbeddingEndSpanAttributes(
  span: Span,
  result: EmbeddingResult,
  hasResult: boolean,
  captureConfig: Agento11ySdkConfig['embeddingCapture'],
  contentCaptureMode: ContentCaptureMode = 'default',
): void {
  if (hasResult) {
    span.setAttribute(spanAttrEmbeddingInputCount, result.inputCount);
  }
  if (result.inputTokens !== undefined && result.inputTokens !== 0) {
    span.setAttribute(spanAttrInputTokens, result.inputTokens);
  }
  if (notEmpty(result.responseModel)) {
    span.setAttribute(spanAttrResponseModel, result.responseModel);
  }
  if (result.dimensions !== undefined) {
    span.setAttribute(spanAttrEmbeddingDimCount, result.dimensions);
  }
  // Embeddings have no proto export; full_with_metadata_spans matches
  // metadata_only for input-text span attributes.
  const omitInputTexts = contentCaptureMode === 'metadata_only' || contentCaptureMode === 'full_with_metadata_spans';
  if (captureConfig.captureInput && result.inputTexts !== undefined && !omitInputTexts) {
    const texts = captureEmbeddingInputTexts(
      result.inputTexts,
      captureConfig.maxInputItems,
      captureConfig.maxTextLength,
    );
    if (texts.length > 0) {
      span.setAttribute(spanAttrEmbeddingInputTexts, texts);
    }
  }
}

/** The text on a tool span that the generation sanitizer redacts. */
interface ToolSpanText {
  title?: string;
  arguments?: string;
  result?: string;
  error?: string;
}

function toolSpanAttributes(tool: ToolExecutionStart): Record<string, string> {
  const attrs: Record<string, string> = {
    [spanAttrOperationName]: 'execute_tool',
    [spanAttrToolName]: tool.toolName.trim(),
    [spanAttrSDKName]: sdkName,
  };
  const optional = {
    [spanAttrToolCallID]: tool.toolCallId,
    [spanAttrToolType]: tool.toolType,
    [spanAttrToolDescription]: tool.toolDescription,
    [spanAttrConversationID]: tool.conversationId,
    [spanAttrConversationTitle]: tool.conversationTitle,
    [spanAttrAgentName]: tool.agentName,
    [spanAttrAgentVersion]: tool.agentVersion,
    [spanAttrProviderName]: tool.requestProvider,
    [spanAttrRequestModel]: tool.requestModel,
  };
  for (const [key, value] of Object.entries(optional)) {
    if (notEmpty(value)) {
      attrs[key] = value;
    }
  }
  return attrs;
}

function serializeToolContent(value: unknown): { value?: string; error?: Error } {
  if (value === undefined || value === null) {
    return {};
  }

  if (typeof value === 'string') {
    const trimmed = value.trim();
    if (trimmed.length === 0) {
      return {};
    }
    if (isJSON(trimmed)) {
      return { value: trimmed };
    }

    try {
      return { value: JSON.stringify(trimmed) };
    } catch (error) {
      return { error: asError(error) };
    }
  }

  try {
    const encoded = JSON.stringify(value);
    if (encoded === undefined || encoded === 'null') {
      return {};
    }
    return { value: encoded };
  } catch (error) {
    return { error: asError(error) };
  }
}

function normalizeConversationRatingInput(input: ConversationRatingInput): ConversationRatingInput {
  const normalized: ConversationRatingInput = {
    ratingId: input.ratingId.trim(),
    rating: input.rating.trim() as ConversationRatingValue,
    comment: input.comment?.trim(),
    metadata: input.metadata,
    generationId: input.generationId?.trim(),
    raterId: input.raterId?.trim(),
    source: input.source?.trim(),
  };

  if (normalized.ratingId.length === 0) {
    throw new Error('agento11y conversation rating validation failed: ratingId is required');
  }
  if (normalized.ratingId.length > maxRatingIdLen) {
    throw new Error('agento11y conversation rating validation failed: ratingId is too long');
  }
  if (normalized.rating !== 'CONVERSATION_RATING_VALUE_GOOD' && normalized.rating !== 'CONVERSATION_RATING_VALUE_BAD') {
    throw new Error(
      'agento11y conversation rating validation failed: rating must be CONVERSATION_RATING_VALUE_GOOD or CONVERSATION_RATING_VALUE_BAD',
    );
  }
  if (normalized.comment !== undefined && encodedSizeBytes(normalized.comment) > maxRatingCommentBytes) {
    throw new Error('agento11y conversation rating validation failed: comment is too long');
  }
  if (normalized.generationId !== undefined && normalized.generationId.length > maxRatingGenerationIdLen) {
    throw new Error('agento11y conversation rating validation failed: generationId is too long');
  }
  if (normalized.raterId !== undefined && normalized.raterId.length > maxRatingActorIdLen) {
    throw new Error('agento11y conversation rating validation failed: raterId is too long');
  }
  if (normalized.source !== undefined && normalized.source.length > maxRatingSourceLen) {
    throw new Error('agento11y conversation rating validation failed: source is too long');
  }
  if (normalized.metadata !== undefined && encodedSizeBytes(normalized.metadata) > maxRatingMetadataBytes) {
    throw new Error('agento11y conversation rating validation failed: metadata is too large');
  }

  return normalized;
}

function buildConversationRatingEndpoint(endpoint: string, insecure: boolean, conversationId: string): string {
  const baseURL = baseURLFromAPIEndpoint(endpoint, insecure, 'agento11y conversation rating transport failed');
  return `${baseURL}/api/v1/conversations/${encodeURIComponent(conversationId)}/ratings`;
}

function parseSubmitConversationRatingResponse(payload: unknown): SubmitConversationRatingResponse {
  if (!isObject(payload)) {
    throw new Error('agento11y conversation rating transport failed: invalid response payload');
  }
  if (!isObject(payload.rating) || !isObject(payload.summary)) {
    throw new Error('agento11y conversation rating transport failed: invalid response payload');
  }

  const rating = mapConversationRating(payload.rating);
  const summary = mapConversationRatingSummary(payload.summary);
  return { rating, summary };
}

function mapConversationRating(payload: Record<string, unknown>): ConversationRating {
  const ratingId = asString(payload.rating_id);
  const conversationId = asString(payload.conversation_id);
  const rating = asString(payload.rating) as ConversationRatingValue;
  const createdAt = asString(payload.created_at);
  if (ratingId === undefined || conversationId === undefined || rating === undefined || createdAt === undefined) {
    throw new Error('agento11y conversation rating transport failed: invalid rating payload');
  }

  return {
    ratingId,
    conversationId,
    generationId: asString(payload.generation_id),
    rating,
    comment: asString(payload.comment),
    metadata: asRecordUnknown(payload.metadata),
    raterId: asString(payload.rater_id),
    source: asString(payload.source),
    createdAt,
  };
}

function mapConversationRatingSummary(payload: Record<string, unknown>): ConversationRatingSummary {
  const totalCount = asNumber(payload.total_count);
  const goodCount = asNumber(payload.good_count);
  const badCount = asNumber(payload.bad_count);
  const latestRatedAt = asString(payload.latest_rated_at);
  const hasBadRating = asBoolean(payload.has_bad_rating);
  if (
    totalCount === undefined ||
    goodCount === undefined ||
    badCount === undefined ||
    latestRatedAt === undefined ||
    hasBadRating === undefined
  ) {
    throw new Error('agento11y conversation rating transport failed: invalid rating summary payload');
  }

  return {
    totalCount,
    goodCount,
    badCount,
    latestRating: asString(payload.latest_rating) as ConversationRatingValue | undefined,
    latestRatedAt,
    latestBadAt: asString(payload.latest_bad_at),
    hasBadRating,
  };
}

function asString(value: unknown): string | undefined {
  return typeof value === 'string' ? value : undefined;
}

function asNumber(value: unknown): number | undefined {
  return typeof value === 'number' && Number.isFinite(value) ? value : undefined;
}

function asBoolean(value: unknown): boolean | undefined {
  return typeof value === 'boolean' ? value : undefined;
}

function asRecordUnknown(value: unknown): Record<string, unknown> | undefined {
  return isObject(value) ? value : undefined;
}

function isObject(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function ratingErrorText(responseText: string, status: number): string {
  if (responseText.length > 0) {
    return responseText;
  }
  return `HTTP ${status}`;
}

function captureEmbeddingInputTexts(inputTexts: string[], maxInputItems: number, maxTextLength: number): string[] {
  if (inputTexts.length === 0) {
    return [];
  }
  const itemLimit = maxInputItems > 0 ? maxInputItems : 20;
  const textLimit = maxTextLength > 0 ? maxTextLength : 1024;
  const output: string[] = [];
  const end = Math.min(itemLimit, inputTexts.length);
  for (let index = 0; index < end; index++) {
    output.push(truncateEmbeddingText(inputTexts[index] ?? '', textLimit));
  }
  return output;
}

function truncateEmbeddingText(text: string, maxTextLength: number): string {
  if (text.length <= maxTextLength) {
    return text;
  }
  if (maxTextLength <= 3) {
    return text.slice(0, maxTextLength);
  }
  return `${text.slice(0, maxTextLength - 3)}...`;
}

function thinkingBudgetFromMetadata(metadata: Record<string, unknown> | undefined): number | undefined {
  if (metadata === undefined) {
    return undefined;
  }
  const raw = metadata[spanAttrRequestThinkingBudget];
  if (raw === undefined || raw === null || typeof raw === 'boolean') {
    return undefined;
  }
  if (typeof raw === 'number') {
    if (!Number.isFinite(raw) || !Number.isInteger(raw)) {
      return undefined;
    }
    return raw;
  }
  if (typeof raw === 'string') {
    const trimmed = raw.trim();
    if (trimmed.length === 0) {
      return undefined;
    }
    const parsed = Number.parseInt(trimmed, 10);
    if (Number.isNaN(parsed)) {
      return undefined;
    }
    return parsed;
  }
  return undefined;
}

function metadataStringValue(metadata: Record<string, unknown> | undefined, key: string): string | undefined {
  if (metadata === undefined) {
    return undefined;
  }
  const value = metadata[key];
  if (typeof value !== 'string') {
    return undefined;
  }
  const trimmed = value.trim();
  return trimmed.length > 0 ? trimmed : undefined;
}

function metadataIntValue(metadata: Record<string, unknown> | undefined, key: string): number | undefined {
  if (metadata === undefined) {
    return undefined;
  }
  const value = metadata[key];
  if (value === undefined || value === null || typeof value === 'boolean') {
    return undefined;
  }
  if (typeof value === 'number') {
    if (!Number.isFinite(value) || !Number.isInteger(value)) {
      return undefined;
    }
    return value;
  }
  if (typeof value === 'string') {
    const trimmed = value.trim();
    if (trimmed.length === 0) {
      return undefined;
    }
    const parsed = Number.parseInt(trimmed, 10);
    if (Number.isNaN(parsed)) {
      return undefined;
    }
    return parsed;
  }
  return undefined;
}

function firstNonEmptyString(...values: Array<string | undefined>): string | undefined {
  for (const value of values) {
    if (notEmpty(value)) {
      return value;
    }
  }
  return undefined;
}

function mergeStringRecords(
  left: Record<string, string> | undefined,
  right: Record<string, string> | undefined,
): Record<string, string> | undefined {
  if (left === undefined && right === undefined) {
    return undefined;
  }
  return {
    ...(left ?? {}),
    ...(right ?? {}),
  };
}

function mergeUnknownRecords(
  left: Record<string, unknown> | undefined,
  right: Record<string, unknown> | undefined,
): Record<string, unknown> | undefined {
  if (left === undefined && right === undefined) {
    return undefined;
  }
  return {
    ...(left ?? {}),
    ...(right ?? {}),
  };
}

function countToolCallParts(messages: Message[]): number {
  let total = 0;
  for (const message of messages) {
    if (message.parts === undefined) {
      continue;
    }
    for (const part of message.parts) {
      if (part.type === 'tool_call') {
        total += 1;
      }
    }
  }
  return total;
}

function errorCategoryFromError(error: unknown, fallbackSDK: boolean): string {
  if (error === undefined || error === null) {
    return fallbackSDK ? 'sdk_error' : '';
  }
  if (typeof error === 'string') {
    return classifyErrorCategory(extractStatusCodeFromError(error), error, fallbackSDK);
  }
  const typed = error as Record<string, unknown>;
  const statusCode = extractStatusCodeFromObject(typed) ?? extractStatusCodeFromError(asError(error).message);
  const message = asError(error).message;
  return classifyErrorCategory(statusCode, message, fallbackSDK);
}

function classifyErrorCategory(statusCode: number | undefined, message: string, fallbackSDK: boolean): string {
  const lowerMessage = message.toLowerCase();
  if (lowerMessage.includes('timeout') || lowerMessage.includes('deadline exceeded')) {
    return 'timeout';
  }
  if (statusCode === 429) {
    return 'rate_limit';
  }
  if (statusCode === 401 || statusCode === 403) {
    return 'auth_error';
  }
  if (statusCode === 408) {
    return 'timeout';
  }
  if (statusCode !== undefined && statusCode >= 500 && statusCode <= 599) {
    return 'server_error';
  }
  if (statusCode !== undefined && statusCode >= 400 && statusCode <= 499) {
    return 'client_error';
  }
  return fallbackSDK ? 'sdk_error' : '';
}

function extractStatusCodeFromObject(error: Record<string, unknown>): number | undefined {
  const direct = asStatusCode(error.status) ?? asStatusCode(error.statusCode);
  if (direct !== undefined) {
    return direct;
  }
  if (isRecord(error.response)) {
    return asStatusCode(error.response.status) ?? asStatusCode(error.response.statusCode);
  }
  if (isRecord(error.error)) {
    return asStatusCode(error.error.status) ?? asStatusCode(error.error.statusCode);
  }
  return undefined;
}

function extractStatusCodeFromError(message: string): number | undefined {
  const matches = message.match(/\b([1-5]\d\d)\b/g);
  if (matches === null) {
    return undefined;
  }
  for (const match of matches) {
    const parsed = Number.parseInt(match, 10);
    if (!Number.isNaN(parsed) && parsed >= 100 && parsed <= 599) {
      return parsed;
    }
  }
  return undefined;
}

function asStatusCode(value: unknown): number | undefined {
  if (typeof value !== 'number') {
    return undefined;
  }
  if (!Number.isInteger(value) || value < 100 || value > 599) {
    return undefined;
  }
  return value;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function isJSON(value: string): boolean {
  try {
    JSON.parse(value);
    return true;
  } catch {
    return false;
  }
}

function notEmpty(value: string | undefined): value is string {
  return value !== undefined && value.trim().length > 0;
}

function textOrUndefined(value: unknown): string | undefined {
  return typeof value === 'string' && value.trim().length > 0 ? value : undefined;
}

/**
 * Write the metadata mirrors of conversationTitle and callError from the
 * fields as they are now, and drop a mirror whose field is empty. The Go and
 * .NET SDKs do the same after their sanitizer runs.
 */
function syncCanonicalMetadataMirrors(generation: Generation): void {
  if (generation.metadata === undefined) {
    return;
  }
  if (notEmpty(generation.conversationTitle)) {
    generation.metadata[spanAttrConversationTitle] = generation.conversationTitle;
  } else {
    delete generation.metadata[spanAttrConversationTitle];
  }
  if (notEmpty(generation.callError)) {
    generation.metadata.call_error = generation.callError;
  } else {
    delete generation.metadata.call_error;
  }
}

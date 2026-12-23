import type { Agento11yClient, Message } from "@grafana/agento11y";
import type { Agento11yOpencodeConfig } from "./config.js";
import { resolveGitBranch } from "./git.js";
import {
  stableOpencodeCompactionGenerationId,
  stableOpencodeGenerationId,
} from "./lineage.js";
import type { Redactor } from "./mappers.js";
import { buildBuiltinTags } from "./tags.js";
import { emitToolSpans } from "./toolSpans.js";
import {
  copyOfferedTools,
  mapNativeCompactionGeneration,
  mapNativeGeneration,
  type NativeBlock,
  type NativeCompactionStart,
  type NativeCompactionTerminal,
  type NativeEvent,
  type NativeEventOf,
  type NativeLocation,
  type NativeMessage,
  type NativeModel,
  type NativeOfferedTool,
  type NativeTool,
  nativeAgentName,
  nativeOutput,
  nativeToolDefinitions,
  nativeToolRecords,
} from "./v2-mappers.js";
import type { GuardRedactions } from "./v2-redactions.js";

export type { NativeEvent } from "./v2-mappers.js";

type InboxItem = NativeEventOf<"session.inbox.enqueued">["data"]["item"];
type Terminal = NativeEventOf<
  "session.step.ended" | "session.step.failed"
>["data"];
interface Assistant {
  id: string;
  model: NativeModel;
  agent: string;
  startedAt: number;
  firstAt?: number;
  streamedAt?: number;
  input: NativeMessage[];
  systemPrompt?: string;
  tools?: NativeOfferedTool[];
  blocks: NativeBlock[];
  toolObservations: Map<string, string | null>;
  parent?: string;
  subagent: boolean;
  conversationId: string;
  title?: string;
  lineage?: Record<string, string>;
}
interface SessionState {
  history: NativeMessage[];
  systemPrompt?: string;
  tools?: NativeOfferedTool[];
  inbox: Map<string, InboxItem>;
  assistant?: Assistant;
  compaction?: NativeCompactionStart & { seq: number };
  lastGeneration?: string;
  title?: string;
  parentSession?: string;
  spawningGeneration?: string;
  conversationId: string;
}

/** Derived final-input observation only; never retain the host hook payload. */
export interface NativeToolObservation {
  sessionID: string;
  messageID: string;
  id: string;
  tool: string;
  agent: string;
  skillName: string | null;
}

export interface NativeCaptureOptions {
  client: Agento11yClient;
  config: Agento11yOpencodeConfig;
  redactor: Redactor;
  directory: string;
  workspaceID?: string;
  /** Running OpenCode version, the default when no agent version is configured. */
  hostVersion?: string;
  debugLog: (message: string, ...args: unknown[]) => void;
  /** Redactions native guards applied to outgoing requests. */
  redactions?: GuardRedactions;
}

interface CompactionGroup {
  users: number;
  // Durable sequence numbers distinguish compactions; the host supplies no compaction ID.
  owners: Map<string, Map<number, (event: NativeCompactionTerminal) => void>>;
  settled: Map<string, number | undefined>;
  completedSeq: Map<string, number>;
}
// Location subscriptions overlap, and local plugin reloads re-evaluate this module.
const compactionRegistryKey = Symbol.for(
  "grafana.agento11y.opencode.compactions.v1",
);
const processState = globalThis as typeof globalThis & {
  [compactionRegistryKey]?: Map<string, CompactionGroup>;
};
processState[compactionRegistryKey] ??= new Map();
const compactionGroups = processState[compactionRegistryKey];

/** Synchronous event fold. Export promises never block host guard callbacks. */
export function createNativeCapture({
  client,
  config,
  redactor,
  directory,
  workspaceID,
  hostVersion,
  debugLog,
  redactions,
}: NativeCaptureOptions): {
  handleEvent(event: NativeEvent): void;
  observeSystemPrompt(sessionID: string, systemPrompt: string): void;
  observeToolDefinitions(sessionID: string, tools: unknown): void;
  observeToolExecution(observation: NativeToolObservation): void;
  stopObservingTools(): void;
  shutdown(): Promise<void>;
  drain(): Promise<void>;
} {
  const groupKey = JSON.stringify([directory, workspaceID]);
  let compactions = compactionGroups.get(groupKey);
  if (!compactions) {
    compactions = {
      users: 0,
      owners: new Map(),
      settled: new Map(),
      completedSeq: new Map(),
    };
    compactionGroups.set(groupKey, compactions);
  }
  const group = compactions;
  group.users++;
  const releaseCompaction = (sessionID: string, seq?: number) => {
    const reservations = group.owners.get(sessionID);
    if (!reservations) return;
    for (const [started, owner] of reservations) {
      if (owner === handleEvent && (seq === undefined || started === seq))
        reservations.delete(started);
    }
    if (!reservations.size) group.owners.delete(sessionID);
  };
  const sessions = new Map<string, SessionState>();
  // Guard redactions live exactly as long as the session state that holds the
  // original text they cover.
  const dropSession = (id: string) => {
    sessions.delete(id);
    redactions?.forget(id);
  };
  // Ownership comes from events, never from a later session lookup.
  const locations = new Map<string, NativeLocation>();
  const locationSince = new Map<string, number>();
  const settled = new Set<string>();
  const seen = new Set<string>();
  const tasks = new Set<Promise<void>>();
  const agentVersion = config.agentVersion || hostVersion;
  let closed = false;
  let observingTools = true;
  // After location.shutdown a replacement instance owns new work; running steps finish here.
  let draining = false;
  let shutdownTask: Promise<void> | undefined;
  const owns = (location?: NativeLocation) =>
    location !== undefined &&
    location.directory === directory &&
    location.workspaceID === workspaceID;
  const enqueue = (work: () => Promise<void>) => {
    const task = Promise.resolve()
      .then(work)
      .catch(() => {
        debugLog("native telemetry task failed");
      })
      .finally(() => tasks.delete(task));
    tasks.add(task);
  };
  const getSession = (id: string): SessionState => {
    let session = sessions.get(id);
    if (!session) {
      session = {
        history: [],
        inbox: new Map(),
        conversationId: id,
      };
      sessions.set(id, session);
    }
    return session;
  };
  const settle = (
    sessionID: string,
    session: SessionState,
    at: number,
    reason: string,
    terminal?: Terminal,
  ) => {
    const assistant = session.assistant;
    if (!assistant) return;
    session.assistant = undefined;
    // A draining instance keeps no idle state. The session's guard redactions
    // go too, but only after this export has used them.
    const drop = draining && !session.compaction;
    if (drop) sessions.delete(sessionID);
    const id = stableOpencodeGenerationId(sessionID, assistant.id);
    if (settled.has(id)) {
      assistant.toolObservations.clear();
      if (drop) redactions?.forget(sessionID);
      return;
    }
    settled.add(id); // Commit before scheduling any asynchronous export.
    session.lastGeneration = id;
    session.history.push(...nativeOutput(assistant.blocks));
    // Guards redact the request sent to the model, but session events keep the
    // original text. Export what the model received.
    const exported = redactions
      ? {
          ...assistant,
          input: redactions.messages(sessionID, assistant.input),
          systemPrompt:
            assistant.systemPrompt === undefined
              ? undefined
              : redactions.text(sessionID, assistant.systemPrompt),
          title:
            assistant.title === undefined
              ? undefined
              : redactions.title(sessionID, assistant.title),
        }
      : assistant;
    // Guards don't rewrite tool definitions, but text a guard removed from the
    // request is removed from them too. Build them before the spans are forgotten.
    const tools = nativeToolDefinitions(
      assistant.tools,
      assistant.blocks,
      (text) =>
        redactor.redact(redactions ? redactions.text(sessionID, text) : text),
    );
    if (drop) redactions?.forget(sessionID);
    const result = mapNativeGeneration(
      {
        ...exported,
        terminalAt: at,
        settlement: reason,
        tokens: terminal?.tokens,
        cost: terminal?.cost,
        finish:
          terminal?.finish ?? (reason === "step.failed" ? "error" : undefined),
      },
      redactor,
      config.contentCapture,
      config.redactInputMessages,
    );
    const records = nativeToolRecords(sessionID, assistant.blocks);
    for (const record of records) {
      // Code Mode inner hooks can share an outer call ID, but not its tool name.
      const key = JSON.stringify([record.toolCallId, record.toolName]);
      if (assistant.toolObservations.has(key))
        record.skillName = assistant.toolObservations.get(key);
    }
    assistant.toolObservations.clear();
    const seed = {
      id,
      conversationId: assistant.conversationId,
      conversationTitle: exported.title,
      parentGenerationIds: assistant.parent ? [assistant.parent] : undefined,
      agentName: nativeAgentName(config.agentName, assistant.agent),
      agentVersion,
      effectiveVersion: agentVersion,
      model: { provider: assistant.model.providerID, name: assistant.model.id },
      startedAt: new Date(assistant.startedAt),
      contentCapture: config.contentCapture,
      systemPrompt:
        config.contentCapture !== "metadata_only" &&
        exported.systemPrompt !== undefined
          ? redactor.redact(exported.systemPrompt)
          : undefined,
      // Per turn, like v1, so a mid-session checkout reaches the next turn.
      tags: buildBuiltinTags({
        cwd: directory,
        gitBranch: resolveGitBranch(directory),
        isSubagent: assistant.subagent,
        contentCapture: config.contentCapture,
      }),
      metadata: assistant.lineage,
      // observeToolDefinitions keeps no offered set under metadata_only.
      tools,
    };
    // Host failure messages may contain secrets; retain only the structured error type.
    const error =
      terminal && "error" in terminal
        ? terminal.error.type
        : reason === "step.ended" || reason === "execution.succeeded"
          ? undefined
          : `opencode.${reason}`;
    enqueue(async () => {
      await client.startStreamingGeneration(seed, async (recorder) => {
        if (assistant.firstAt !== undefined)
          recorder.setFirstTokenAt(new Date(assistant.firstAt));
        recorder.setResult(result);
        if (error) recorder.setCallError(new Error(error));
        emitToolSpans((start) => recorder.startToolExecution(start), records, {
          conversationId: assistant.conversationId,
          conversationTitle: exported.title,
          agentName: seed.agentName,
          agentVersion,
          requestProvider: assistant.model.providerID,
          requestModel: assistant.model.id,
          contentCapture: config.contentCapture,
          debugLog,
        });
      });
    });
  };
  const settleCompaction = (
    event: NativeCompactionTerminal,
    session: SessionState,
  ) => {
    const sessionID = event.data.sessionID;
    const id = stableOpencodeCompactionGenerationId(sessionID, event.id);
    const complete = (seq: number | undefined) => {
      if (seq === undefined) return;
      if (session.compaction?.seq === seq) session.compaction = undefined;
      releaseCompaction(sessionID, seq);
    };
    if (group.settled.has(id)) {
      complete(group.settled.get(id));
      return;
    }
    const reservations = group.owners.get(sessionID);
    let started: number | undefined;
    for (const seq of reservations?.keys() ?? []) {
      if (seq < event.durable.seq && (started === undefined || seq > started))
        started = seq;
    }
    const reserved =
      started === undefined ? undefined : reservations?.get(started);
    if (reserved !== undefined && reserved !== handleEvent) {
      // The draining subscription may close before it consumes this terminal.
      reserved(event);
      return;
    }
    const observed =
      session.compaction?.seq === started ? session.compaction : undefined;
    const snapshot =
      observed && redactions
        ? { ...observed, input: redactions.messages(sessionID, observed.input) }
        : observed;
    const mapped = mapNativeCompactionGeneration(
      event,
      snapshot,
      config,
      redactor,
    );
    group.settled.set(id, started);
    group.completedSeq.set(
      sessionID,
      Math.max(group.completedSeq.get(sessionID) ?? -1, event.durable.seq),
    );
    complete(started);
    const seed = {
      ...mapped.seed,
      conversationId: session.conversationId,
      conversationTitle:
        session.conversationId === event.data.sessionID &&
        session.title !== undefined
          ? (redactions?.title(sessionID, session.title) ?? session.title)
          : undefined,
      parentGenerationIds: snapshot?.parent ? [snapshot.parent] : undefined,
      agentVersion,
      effectiveVersion: agentVersion,
      tags: {
        ...buildBuiltinTags({
          cwd: directory,
          gitBranch: resolveGitBranch(directory),
          isSubagent: session.parentSession !== undefined,
          contentCapture: config.contentCapture,
        }),
        ...mapped.seed.tags,
      },
      metadata: session.parentSession
        ? {
            "opencode.parent_session_id": session.parentSession,
            ...(session.conversationId !== event.data.sessionID && {
              "opencode.child_session_id": event.data.sessionID,
            }),
          }
        : undefined,
    };
    enqueue(async () => {
      await client.startGeneration(seed, async (recorder) => {
        recorder.setResult(mapped.result);
        if (mapped.error) recorder.setCallError(new Error(mapped.error));
      });
    });
  };
  const textMessage = (text: string): Message => ({
    role: "user",
    parts: [{ type: "text", text }],
  });
  const deliver = (item: InboxItem): Message[] => {
    if (item.type === "synthetic") return [textMessage(item.payload.text)];
    if (item.type !== "user") return [];
    // Skills are observed plaintext; binary attachments/signatures aren't reconstructed.
    const texts = [
      ...(item.payload.skills ?? []).flatMap((skill) =>
        skill.text === undefined ? [] : [skill.text],
      ),
      item.payload.text,
    ];
    return [
      {
        role: "user",
        parts: texts.filter(Boolean).map((text) => ({ type: "text", text })),
      },
    ];
  };
  const tool = (assistant: Assistant, id: string): NativeTool | undefined =>
    assistant.blocks.find(
      (block): block is NativeTool => block.type === "tool" && block.id === id,
    );

  function handleEvent(event: NativeEvent): void {
    if (closed || seen.has(event.id)) return;
    if (event.type === "location.shutdown") {
      if (owns(event.location)) {
        draining = true;
        for (const [id, session] of sessions)
          if (!session.assistant && !session.compaction) dropSession(id);
      }
      return;
    }
    if (
      !("sessionID" in event.data) ||
      typeof event.data.sessionID !== "string"
    )
      return;
    const sessionID = event.data.sessionID;
    const pending = sessions.get(sessionID);
    if (draining && !pending?.assistant && !pending?.compaction) return;
    if (
      draining &&
      (event.type === "session.compaction.started" ||
        ((event.type === "session.compaction.ended" ||
          event.type === "session.compaction.failed") &&
          !pending?.compaction))
    )
      return;
    const since = locationSince.get(sessionID);
    if (
      since !== undefined &&
      "durable" in event &&
      event.durable.seq < since &&
      (!event.location ||
        event.type === "session.moved" ||
        event.type === "session.created")
    )
      return;
    if (event.type === "session.moved") {
      const previous = locations.get(sessionID) ?? event.location;
      if (owns(previous)) {
        const session = sessions.get(sessionID);
        if (session) settle(sessionID, session, event.created, "moved");
      }
      // Neither side imports the other location's retained history or queued inbox.
      releaseCompaction(sessionID);
      dropSession(sessionID);
      if (owns(previous) || owns(event.data.location)) seen.add(event.id);
      locations.set(sessionID, { ...event.data.location });
      locationSince.set(sessionID, event.durable.seq);
      return;
    }
    const location =
      event.type === "session.created"
        ? event.data.location
        : (event.location ?? locations.get(sessionID));
    if (
      event.type === "session.created" &&
      event.location &&
      !owns(event.location)
    )
      return;
    if (!owns(location)) return; // No content retained, even temporarily, before this check.
    // A queued envelope from before a move must not restore the old owner.
    const known = locations.get(sessionID);
    if (known && !owns(known) && event.type !== "session.created") return;
    seen.add(event.id);
    if (location && !known) {
      locations.set(sessionID, { ...location });
      if ("durable" in event) locationSince.set(sessionID, event.durable.seq);
    }
    const session = getSession(sessionID);
    switch (event.type) {
      case "session.created": {
        session.title = event.data.title
          ? redactor.redact(event.data.title)
          : undefined;
        session.parentSession = event.data.parentID;
        const parent = event.data.parentID
          ? sessions.get(event.data.parentID)
          : undefined;
        // Only an observed spawning response establishes an edge; parentID alone doesn't.
        if (parent?.assistant && !session.spawningGeneration) {
          session.spawningGeneration = stableOpencodeGenerationId(
            event.data.parentID as string,
            parent.assistant.id,
          );
          session.conversationId = parent.assistant.conversationId;
        }
        return;
      }
      case "session.renamed":
        session.title = redactor.redact(event.data.title);
        return;
      case "session.inbox.enqueued":
        session.inbox.set(event.data.inboxID, structuredClone(event.data.item));
        return;
      case "session.inbox.cancelled":
        session.inbox.delete(event.data.inboxID);
        return;
      case "session.inbox.delivered": {
        const item = session.inbox.get(event.data.inboxID);
        if (item) session.history.push(...deliver(item));
        session.inbox.delete(event.data.inboxID);
        return;
      }
      case "session.synthetic":
      case "session.skill.activated":
        session.history.push(textMessage(event.data.text));
        return;
      case "session.instructions.updated":
        // Instruction notices are not the model's composed system prompt.
        return;
      case "session.compaction.started": {
        const seq = event.durable.seq;
        if (seq <= (group.completedSeq.get(sessionID) ?? -1)) return;
        const reserved = group.owners.get(sessionID)?.get(seq);
        if (reserved !== undefined && reserved !== handleEvent) return;
        releaseCompaction(sessionID);
        let reservations = group.owners.get(sessionID);
        if (!reservations) {
          reservations = new Map();
          group.owners.set(sessionID, reservations);
        }
        reservations.set(seq, handleEvent);
        session.compaction = {
          seq,
          startedAt: event.created,
          input: structuredClone(session.history),
          parent: session.assistant
            ? stableOpencodeGenerationId(sessionID, session.assistant.id)
            : (session.lastGeneration ?? session.spawningGeneration),
        };
        return;
      }
      case "session.compaction.ended":
      case "session.compaction.failed":
        settleCompaction(event, session);
        if (event.type === "session.compaction.ended") {
          // This is an observed checkpoint, not a claim of the final provider request.
          // Opaque native providerContext is deliberately not decoded/reconstructed.
          session.history = [textMessage(event.data.text)];
          if (event.data.recent !== undefined)
            session.history.push(textMessage(event.data.recent));
        }
        if (draining && !session.assistant && !session.compaction)
          dropSession(sessionID);
        return;
      case "session.step.started": {
        const id = stableOpencodeGenerationId(
          sessionID,
          event.data.assistantMessageID,
        );
        if (settled.has(id)) return;
        if (session.assistant?.id === event.data.assistantMessageID) {
          // Keep the first observed request/time for a logical step's retries.
          session.assistant.streamedAt = undefined;
          return;
        }
        settle(sessionID, session, event.created, "superseded");
        if (draining) return;
        session.assistant = {
          id: event.data.assistantMessageID,
          agent: event.data.agent,
          model: { ...event.data.model },
          startedAt: event.data.started,
          input: structuredClone(session.history),
          systemPrompt: session.systemPrompt,
          tools: session.tools,
          blocks: [],
          toolObservations: new Map(),
          parent: session.lastGeneration ?? session.spawningGeneration,
          subagent: session.parentSession !== undefined,
          conversationId: session.conversationId,
          title:
            session.conversationId === sessionID ? session.title : undefined,
          lineage: session.parentSession
            ? {
                "opencode.parent_session_id": session.parentSession,
                ...(session.conversationId !== sessionID && {
                  "opencode.child_session_id": sessionID,
                }),
              }
            : undefined,
        };
        // Only consume here: older async terminal/retry events can follow the next context hook.
        session.systemPrompt = undefined;
        session.tools = undefined;
        return;
      }
      case "session.execution.succeeded":
      case "session.execution.failed":
      case "session.execution.interrupted":
        settle(
          sessionID,
          session,
          event.created,
          event.type.slice("session.".length),
        );
        return;
      case "session.deleted":
        settle(sessionID, session, event.created, "deleted");
        releaseCompaction(sessionID);
        dropSession(sessionID);
        locations.delete(sessionID);
        return;
    }
    if (!("assistantMessageID" in event.data)) return;
    const assistant = session.assistant;
    if (!assistant || assistant.id !== event.data.assistantMessageID) return;
    switch (event.type) {
      case "session.step.streamed":
        assistant.streamedAt = event.created;
        return;
      case "session.step.ended":
      case "session.step.failed":
        settle(
          sessionID,
          session,
          event.created,
          event.type.slice("session.".length),
          event.data,
        );
        return;
      case "session.text.started":
      case "session.text.delta":
      case "session.text.ended":
      case "session.reasoning.started":
      case "session.reasoning.delta":
      case "session.reasoning.ended": {
        const type = event.type.startsWith("session.text.")
          ? "text"
          : "reasoning";
        let block = assistant.blocks.find(
          (entry) =>
            entry.type === type && entry.ordinal === event.data.ordinal,
        );
        if (!block) {
          block = { type, ordinal: event.data.ordinal, text: "", ended: false };
          assistant.blocks.push(block);
        }
        if (block.type === "tool") return;
        if ("text" in event.data) {
          block.text = event.data.text;
          block.ended = true;
        } else if ("delta" in event.data && !block.ended)
          block.text += event.data.delta;
        if (
          ("text" in event.data || "delta" in event.data) &&
          assistant.firstAt === undefined
        )
          assistant.firstAt = event.created;
        return;
      }
      case "session.tool.input.started":
        if (!tool(assistant, event.data.id))
          assistant.blocks.push({
            type: "tool",
            id: event.data.id,
            name: event.data.name,
          });
        if (assistant.firstAt === undefined) assistant.firstAt = event.created;
        return;
      case "session.tool.input.ended": {
        const call = tool(assistant, event.data.id);
        if (call) call.rawInput = event.data.text;
        return;
      }
      case "session.tool.called": {
        const call = tool(assistant, event.data.id);
        if (call && call.calledAt === undefined) {
          call.input = structuredClone(event.data.input);
          call.calledAt = event.created;
        }
        return;
      }
      case "session.tool.success":
      case "session.tool.failed": {
        const call = tool(assistant, event.data.id);
        if (!call || call.completedAt !== undefined) return;
        call.completedAt = event.created;
        const texts = (event.data.content ?? []).flatMap((content) =>
          content.type === "text" ? [content.text] : [],
        );
        // Keep block boundaries until export: a JSON string can span blocks,
        // or each block may be a separate document.
        call.output = texts.length > 1 ? texts : (texts[0] ?? "");
        if (event.type === "session.tool.failed") {
          call.isError = true;
          call.errorType = event.data.error.type;
          call.output ||= event.data.error.message;
        } else if (
          call.name === "invalid" ||
          (call.name === "bash" &&
            typeof event.data.metadata?.exit === "number" &&
            event.data.metadata.exit !== 0)
        ) {
          call.isError = true;
          call.errorType = "tool.exit";
        }
        return;
      }
    }
  }
  function observeSystemPrompt(sessionID: string, systemPrompt: string): void {
    if (closed || draining || config.contentCapture === "metadata_only") return;
    // Pinned hosts call context before step.started; test-hosts.mjs guards this ordering.
    getSession(sessionID).systemPrompt = systemPrompt;
  }
  function observeToolDefinitions(sessionID: string, tools: unknown): void {
    if (closed || draining || config.contentCapture === "metadata_only") return;
    // Same ordering as observeSystemPrompt: context runs before step.started.
    getSession(sessionID).tools = copyOfferedTools(tools);
  }
  function observeToolExecution(observation: NativeToolObservation): void {
    if (closed || !observingTools) return;
    const { sessionID, messageID, id, tool, agent, skillName } = observation;
    if (
      ![sessionID, messageID, id, tool, agent].every(
        (value) => typeof value === "string" && value.length > 0,
      ) ||
      !owns(locations.get(sessionID))
    )
      return;
    const assistant = sessions.get(sessionID)?.assistant;
    if (!assistant || assistant.id !== messageID || assistant.agent !== agent)
      return;
    assistant.toolObservations.set(JSON.stringify([id, tool]), skillName);
  }
  function stopObservingTools(): void {
    observingTools = false;
  }
  async function drain(): Promise<void> {
    while (tasks.size) await Promise.all([...tasks]);
  }
  function shutdown(): Promise<void> {
    if (shutdownTask) return shutdownTask;
    closed = true;
    stopObservingTools();
    const at = Date.now();
    for (const [id, session] of sessions) settle(id, session, at, "shutdown");
    for (const sessionID of group.owners.keys()) releaseCompaction(sessionID);
    if (--group.users === 0) compactionGroups.delete(groupKey);
    sessions.clear();
    locations.clear();
    seen.clear();
    shutdownTask = drain();
    return shutdownTask;
  }
  return {
    handleEvent,
    observeSystemPrompt,
    observeToolDefinitions,
    observeToolExecution,
    stopObservingTools,
    shutdown,
    drain,
  };
}

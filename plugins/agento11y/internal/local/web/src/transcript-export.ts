import { buildTranscript, promptWithoutPreamble } from './detail';
import { isSubagent } from './shell';
import type { ConversationDetail } from './types';

export const TRANSCRIPT_FILENAME = 'transcript.md';

/** One message the Markdown export keeps, in transcript order. */
export interface ExportMessage {
  /** The exported turn number, counted over turns that kept a message. */
  turn: number;
  role: 'user' | 'assistant';
  text: string;
}

/**
 * The speaker text a transcript export may contain: each turn's prompt
 * without its harness preamble, and the top-level agent's assistant text,
 * one entry per output message. Tool activity, reasoning, errors, media,
 * subagent runs and session metadata never reach the result.
 */
export function transcriptMessages(detail: ConversationDetail | null | undefined): ExportMessage[] {
  if (!detail) return [];
  const children = new Set(detail.child_generation_ids || []);
  // Children are dropped before the turns are built, so a sidechain that only
  // a tag marks can neither open a turn nor contribute a reply.
  const topLevel = (detail.generations || []).filter(
    (gen) => !children.has(gen.generation_id) && !isSubagent(gen.agent_name),
  );
  const out: ExportMessage[] = [];
  let turn = 0;
  for (const source of buildTranscript(topLevel)) {
    const kept: Omit<ExportMessage, 'turn'>[] = [];
    const prompt = promptWithoutPreamble(source.userText);
    if (prompt.trim()) kept.push({ role: 'user', text: prompt });
    let replyKey = '';
    for (const block of source.blocks) {
      if (block.kind !== 'prose' || block.role !== 'assistant') continue;
      const key = `${block.genId}\u0000${block.messageIndex}`;
      const last = kept[kept.length - 1];
      if (key === replyKey && last) {
        last.text = `${last.text}\n\n${block.text}`;
        continue;
      }
      replyKey = key;
      kept.push({ role: 'assistant', text: block.text });
    }
    if (kept.length === 0) continue;
    turn++;
    for (const message of kept) out.push({ turn, ...message });
  }
  return out;
}

// A fence longer than every backtick run in the body cannot be closed by
// the body, so embedded fences, HTML and image references stay literal.
function fence(body: string): string {
  // A loop, because spreading one argument per run overflows the call stack
  // on a large message.
  let longest = 0;
  for (const match of body.matchAll(/`+/g)) longest = Math.max(longest, match[0].length);
  const marker = '`'.repeat(Math.max(3, longest + 1));
  return `${marker}text\n${body.endsWith('\n') ? body : `${body}\n`}${marker}`;
}

/**
 * Formats the messages as Markdown. texts replaces each message's text in
 * order, which is how a redacted copy is laid out.
 */
export function formatTranscript(messages: ExportMessage[], texts: string[] = messages.map((m) => m.text)): string {
  if (texts.length !== messages.length) throw new Error('one text is required for each message');
  const lines: string[] = [];
  let turn = 0;
  messages.forEach((message, index) => {
    if (message.turn !== turn) {
      turn = message.turn;
      lines.push(`## Turn ${turn}`, '');
    }
    lines.push(message.role === 'user' ? '### You' : '### Agent', '', fence(texts[index] ?? ''), '');
  });
  return lines.join('\n');
}

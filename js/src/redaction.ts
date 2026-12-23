import { type EnvPair, envRedactInputMessages, envTrimmed } from './config.js';
import {
  emailPattern as generatedEmailPattern,
  structuredKeys,
  tier1Patterns,
  tier2Patterns,
} from './redaction-patterns.generated.js';
import type { Agento11yLogger, GenerationSanitizer, Message, MessagePart } from './types.js';
import { cloneGeneration } from './utils.js';

/**
 * Secret redaction engine for agento11y content capture.
 *
 * The patterns come from the shared table in `redaction/patterns.json` through
 * `redaction-patterns.generated.ts`, so all SDKs and plugins redact the same
 * strings. Two tiers:
 *   - Tier 1: definite secret formats — used by both redact() and redactLightweight()
 *   - Tier 2: heuristic key/value patterns — used only by redact()
 *
 * To add a pattern, edit `redaction/patterns.json` and run
 * `mise run generate:redaction`.
 */

interface SecretPattern {
  id: string;
  regex: RegExp;
}

/** Options for the string-level redaction helpers. */
export interface SecretTextRedactionOptions {
  /**
   * Redact generic email addresses. Defaults to `true`, matching the generation
   * sanitizer and Go's `RedactSecretText`.
   */
  redactEmailAddresses?: boolean;
}

export interface SecretRedactionOptions {
  /**
   * Redact user input messages in addition to assistant/tool content.
   * Defaults to `false`; assistant and tool content is redacted either way.
   */
  redactInputMessages?: boolean;
  /**
   * Redact generic email addresses.
   * Defaults to `true`. Set to `false` to opt out when company policy allows
   * email-like content.
   */
  redactEmailAddresses?: boolean;
}

const tier1Ids: readonly string[] = tier1Patterns.map((pattern) => pattern.id);

/**
 * Alternating every tier 1 pattern into one regex scans each input once instead
 * of once per pattern. Each pattern is wrapped in a capturing group; the matched
 * group index identifies which pattern fired. The generator rejects capturing
 * groups inside a tier 1 pattern, which would shift that mapping. Scanning once
 * is also what keeps this output identical to the other SDKs': with per-pattern
 * passes an earlier pattern can rewrite text a later one would have matched.
 */
const tier1Combined = new RegExp(tier1Patterns.map((pattern) => `(${pattern.source})`).join('|'), 'g');

const emailPattern: SecretPattern = {
  id: generatedEmailPattern.id,
  regex: new RegExp(generatedEmailPattern.source, generatedEmailPattern.flags),
};

const compiledTier2 = tier2Patterns.map((pattern) => ({
  regex: new RegExp(pattern.source, pattern.flags),
  replacement: pattern.replacement,
}));

const fieldMarker = '[REDACTED:json-secret-field]';
const fieldPattern = tier2Patterns.find((pattern) => pattern.id === 'json-secret-field');
if (!fieldPattern) throw new Error('Missing json-secret-field pattern');
const secretField = new RegExp(fieldPattern.source, 'i');

function sensitiveKey(key: string): boolean {
  const parts = key
    .replace(/([\p{Ll}\p{Nd}])(\p{Lu})/gu, '$1 $2')
    .replace(/(\p{Lu})(\p{Lu}\p{Ll})/gu, '$1 $2')
    .split(/[^\p{L}\p{Nd}]+/u)
    .filter(Boolean)
    .map((part) => part.toLowerCase());
  const normalized = parts.join('_');
  const compact = parts.join('');
  if (
    structuredKeys.exact.some((name) => name === normalized) ||
    structuredKeys.parts.some((word) => parts.includes(word)) ||
    structuredKeys.compact.some((needle) => compact.includes(needle))
  )
    return true;
  if (!parts.includes('token') && !parts.includes('tokens')) return false;
  return (
    !structuredKeys.metrics.some((word) => parts.includes(word)) &&
    !(parts.includes('tokens') && structuredKeys.pluralMetrics.some((word) => parts.includes(word)))
  );
}

const privateKeyPattern = tier1Patterns.find(({ id }) => id === 'private-key');
if (!privateKeyPattern) throw new Error('Missing private-key pattern');
const privateKey = new RegExp(privateKeyPattern.source, 'g');

// A PEM can span several JSON strings. Project each match back onto the
// decoded values so the delimiters, property names and adjacent text survive.
function pemFragments(raw: string): Map<number, string> {
  const changes = new Map<number, string>();
  if (!raw.includes('-') && !raw.includes('\\u')) return changes;
  const strings = [];
  let length = 0;
  for (const match of raw.matchAll(/"(?:[^"\\]|\\.)*"/g)) {
    if (/^\s*:/.test(raw.slice(match.index + match[0].length))) continue;
    const value: string = JSON.parse(match[0]);
    strings.push({ offset: match.index, start: length, value });
    length += value.length;
  }
  const joined = strings.map(({ value }) => value).join('');
  const matches = joined.matchAll(privateKey);
  let match = matches.next().value;
  for (const { offset, start, value } of strings) {
    if (!match) break;
    if (!value) continue;
    let copied = 0;
    let clean = '';
    while (match && match.index < start + value.length) {
      const end = match.index + match[0].length - start;
      // A self-contained key may be inside a text block's own JSON document.
      if (match.index < start || end > value.length) {
        clean += `${value.slice(copied, Math.max(0, match.index - start))}[REDACTED:private-key]`;
        copied = end;
      }
      if (end > value.length) break;
      match = matches.next().value;
    }
    if (copied) changes.set(offset, clean + value.slice(copied));
  }
  return changes;
}

// Validate first, then splice only changed tokens. Serializing the parsed object
// would discard repeated keys and round integers outside the safe range.
function redactDocument(raw: string, parsed: unknown, redactor: SecretRedactor, wrapped = false): string {
  if (typeof parsed === 'string' && !wrapped) {
    const inner = redactPayload(parsed, redactor, true);
    return inner === parsed ? raw : JSON.stringify(inner);
  }
  const fragments = pemFragments(raw);
  let key: string | undefined;
  let maskedDepth = 0;
  return raw.replace(/"(?:[^"\\]|\\.)*"|[{}[\],:]|\s+|[^\s{}[\],:"]+/g, (token, offset: number) => {
    const opens = token === '{' || token === '[';
    if (maskedDepth) {
      if (opens) maskedDepth++;
      if (token === '}' || token === ']') maskedDepth--;
      return '';
    }
    if (token === ':' || /^\s/.test(token)) return token;
    const parentKey = key;
    key = undefined;
    const value: string | undefined = token.startsWith('"') ? JSON.parse(token) : undefined;
    if (parentKey && redactor.pluginKeys && sensitiveKey(parentKey)) {
      if (token === 'null' || value?.trim() === '' || (opens && /^\s*[}\]]/.test(raw.slice(offset + 1)))) return token;
      if (opens) maskedDepth = 1;
      return JSON.stringify(fieldMarker);
    }
    if (value === undefined) return token;
    if (/^\s*:/.test(raw.slice(offset + token.length))) key = value;
    if (!redactor.pluginKeys && parentKey && value.trim() && secretField.test(`${JSON.stringify(parentKey)}:"x"`)) {
      return JSON.stringify(fieldMarker);
    }
    const text = fragments.get(offset) ?? value;
    const sanitized =
      !wrapped && Array.isArray(parsed) && (parentKey === 'text' || (!key && !parentKey && /^\s*[[{"]/.test(text)))
        ? redactPayload(text, redactor, true)
        : redactor.redact(text);
    return sanitized === value ? token : JSON.stringify(sanitized);
  });
}

function redactPayload(raw: string, redactor: SecretRedactor, wrapped = false): string {
  const clean = tryRedactDocument(raw, redactor, wrapped);
  if (clean !== undefined) return clean;
  if (!raw.includes('\n')) return redactor.redact(raw);
  return redactMixedText(raw, redactor, wrapped);
}

function tryRedactDocument(raw: string, redactor: SecretRedactor, wrapped = false): string | undefined {
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch (error) {
    return error instanceof SyntaxError ? undefined : fieldMarker;
  }
  try {
    return redactDocument(raw, parsed, redactor, wrapped);
  } catch {
    return fieldMarker;
  }
}

// Pi and OpenAI also export the blocks joined with newlines. Keep complete
// documents out of the prose regexes, which can consume JSON escape characters.
function redactMixedText(raw: string, redactor: SecretRedactor, wrapped: boolean): string {
  const lines = raw.split('\n');
  const ends = new Map<number, number>();
  const stack: number[] = [];
  for (const [i, line] of lines.entries()) {
    const trimmed = line.trim();
    if (trimmed.startsWith('"')) ends.set(i, i + 1);
    for (const token of trimmed.matchAll(/"(?:[^"\\]|\\.)*"|[[{\]}]/g)) {
      if (token[0] === '[' || token[0] === '{') stack.push(token.index === 0 ? i : -1);
      if (token[0] === ']' || token[0] === '}') {
        const start = stack.pop() ?? -1;
        if (start >= 0 && /^\s*,?$/.test(trimmed.slice(token.index + 1))) ends.set(start, i + 1);
      }
    }
  }
  const output: string[] = [];
  let prose = 0;
  for (let i = 0; i < lines.length; i++) {
    const end = ends.get(i);
    if (end === undefined) continue;
    const block = lines.slice(i, end).join('\n');
    const suffix = /,\s*$/.exec(block)?.[0] ?? '';
    const clean = tryRedactDocument(block.slice(0, block.length - suffix.length), redactor, wrapped);
    if (clean === undefined) continue;
    if (i > prose) output.push(redactor.redact(lines.slice(prose, i).join('\n')));
    output.push(clean + suffix);
    prose = end;
    i = end - 1;
  }
  if (prose < lines.length) output.push(redactor.redact(lines.slice(prose).join('\n')));
  return output.join('\n');
}

/** Redact exported coding-agent tool data using the launcher's sensitive-key policy. */
export function redactToolPayload(
  payload: string | readonly string[],
  options: SecretTextRedactionOptions = {},
): string {
  const redactor = new SecretRedactor(options.redactEmailAddresses ?? true, true);
  if (typeof payload === 'string') return redactPayload(payload, redactor);
  if (payload.length < 2) return redactPayload(payload[0] ?? '', redactor);
  const joined = payload.join('\n');
  const clean = tryRedactDocument(joined, redactor);
  if (clean !== undefined) return clean;
  // Only strings and containers can split inside a quoted token. Joining
  // independent numbers without a separator would change their values.
  if (/^\s*[[{"]/.test(joined)) {
    const contiguous = tryRedactDocument(payload.join(''), redactor);
    if (contiguous !== undefined) return contiguous;
  }
  return redactMixedText(joined, redactor, false);
}

class SecretRedactor {
  private readonly includeEmailAddresses: boolean;

  constructor(
    includeEmailAddresses: boolean,
    readonly pluginKeys = false,
  ) {
    this.includeEmailAddresses = includeEmailAddresses;
  }

  /** Full redaction: tier 1 + tier 2. Use for tool call args and tool results. */
  redact(text: string): string {
    return applyTier2Patterns(this.redactLightweight(text));
  }

  /** Lightweight redaction: tier 1 only. Use for assistant text and reasoning. */
  redactLightweight(text: string): string {
    let result = applyTier1(text);
    if (this.includeEmailAddresses) {
      result = applyPattern(result, emailPattern);
    }
    return result;
  }
}

/**
 * Redacts known secret formats from arbitrary text: tier 1, optional email, and
 * the heuristic tier 2 key/value patterns. Mirrors Go's `RedactSecretText` and
 * Python's `redact_secret_text`.
 *
 * The experiments surface calls this for score explanations, artifact text, and
 * telemetry strings.
 */
export function redactSecretText(text: string, options: SecretTextRedactionOptions = {}): string {
  if (text.length === 0) {
    return text;
  }
  return new SecretRedactor(options.redactEmailAddresses ?? true).redact(text);
}

/**
 * Redacts only the high-confidence formats and, when enabled, email addresses.
 * Use for assistant text and reasoning, where the tier 2 heuristics produce too
 * many false positives.
 */
export function redactSecretTextLightweight(text: string, options: SecretTextRedactionOptions = {}): string {
  return new SecretRedactor(options.redactEmailAddresses ?? true).redactLightweight(text);
}

/**
 * Build a generation sanitizer that redacts known secret formats.
 *
 * `redactInputMessages` resolves as: explicit option > `AGENTO11Y_REDACT_INPUT_MESSAGES`
 * (with `SIGIL_REDACT_INPUT_MESSAGES` fallback; accepts `1/0`, `true/false`,
 * `yes/no`, `on/off`, case-insensitive) > `false`. An unrecognised env value is
 * warned through `logger` and falls back to `false`, so a typo cannot silently
 * flip redaction.
 */
export function createSecretRedactionSanitizer(
  options: SecretRedactionOptions = {},
  env: Record<string, string | undefined> = readProcessEnv(),
  logger: Agento11yLogger = consoleLogger,
): GenerationSanitizer {
  const redactor = new SecretRedactor(options.redactEmailAddresses ?? true);
  const redactInputMessages = options.redactInputMessages ?? parseEnvBool(env, envRedactInputMessages, logger) ?? false;

  return (generation) => {
    const sanitized = cloneGeneration(generation);

    // A system prompt is assembled content, not model prose: it carries tool
    // definitions, environment dumps and pasted config, so it gets full
    // redaction like tool payloads do.
    if (sanitized.systemPrompt !== undefined) {
      sanitized.systemPrompt = redactor.redact(sanitized.systemPrompt);
    }
    if (sanitized.conversationTitle !== undefined) {
      sanitized.conversationTitle = redactor.redactLightweight(sanitized.conversationTitle);
    }
    if (sanitized.callError !== undefined) {
      sanitized.callError = redactor.redactLightweight(sanitized.callError);
    }

    for (const tool of sanitized.tools ?? []) {
      if (tool.description !== undefined) {
        tool.description = redactor.redact(tool.description);
      }
      if (tool.inputSchemaJSON !== undefined) {
        try {
          const schema = tool.inputSchemaJSON;
          tool.inputSchemaJSON = redactDocument(schema, JSON.parse(schema), redactor);
        } catch {
          delete tool.inputSchemaJSON;
        }
      }
    }

    for (const message of sanitized.input ?? []) {
      sanitizeMessage(
        message,
        redactor,
        message.role === 'user'
          ? redactInputMessages
            ? 'full'
            : 'none'
          : message.role === 'assistant'
            ? 'light'
            : message.role === 'tool'
              ? 'full'
              : 'none',
      );
    }
    for (const message of sanitized.output ?? []) {
      sanitizeMessage(
        message,
        redactor,
        message.role === 'assistant' ? 'light' : message.role === 'tool' ? 'full' : 'none',
      );
    }

    return sanitized;
  };
}

/**
 * Redacts secrets in every string reachable from `value`, rebuilding arrays and
 * objects. Matches Python's `redact_secret_value`.
 *
 * Every non-array object is walked, including a class instance and a
 * `null`-prototype object. Missing a secret matters more here than preserving an
 * exotic shape, and Python's `isinstance(item, dict)` covers subclasses the same
 * way. A Date, Map, Set, RegExp, Error, or typed array passes through unchanged.
 */
export function redactSecretValue<T>(value: T): T {
  if (typeof value === 'string') {
    return redactSecretText(value) as unknown as T;
  }
  if (Array.isArray(value)) {
    return value.map((entry) => redactSecretValue(entry)) as unknown as T;
  }
  if (isWalkableObject(value)) {
    const out: Record<string, unknown> = {};
    for (const [key, entry] of Object.entries(value)) {
      out[key] = redactSecretValue(entry);
    }
    return out as unknown as T;
  }
  return value;
}

/**
 * Whether `value` is an object whose own string properties should be walked.
 *
 * A built-in wrapper (Date, Map, Set, RegExp, Error, a typed array) is left alone:
 * rebuilding it as a plain object would change the payload's shape, and its
 * secrets, if any, are not in its own enumerable string properties.
 */
function isWalkableObject(value: unknown): value is Record<string, unknown> {
  if (typeof value !== 'object' || value === null) {
    return false;
  }
  if (value instanceof Date || value instanceof RegExp || value instanceof Error) {
    return false;
  }
  if (value instanceof Map || value instanceof Set || ArrayBuffer.isView(value)) {
    return false;
  }
  return true;
}

function sanitizeMessage(message: Message, redactor: SecretRedactor, defaultTextMode: 'none' | 'light' | 'full'): void {
  const parts = message.parts ?? [];
  const renderCalls = () =>
    parts
      .flatMap((part) => (part.type === 'tool_call' ? [`${part.toolCall.name}(${part.toolCall.inputJSON ?? ''})`] : []))
      .join('\n');
  const generated = message.role === 'assistant' && !!message.content && message.content === renderCalls();
  for (const part of parts) {
    sanitizePart(part, redactor, defaultTextMode);
  }
  if (typeof message.content === 'string') {
    if (message.role === 'tool') message.content = redactPayload(message.content, redactor);
    else if (generated) message.content = renderCalls();
    else message.content = redactString(message.content, redactor, defaultTextMode);
  }
}

function sanitizePart(part: MessagePart, redactor: SecretRedactor, defaultTextMode: 'none' | 'light' | 'full'): void {
  switch (part.type) {
    case 'text':
      part.text = redactString(part.text, redactor, defaultTextMode);
      break;
    case 'thinking':
      if (defaultTextMode !== 'none') {
        part.thinking = redactor.redactLightweight(part.thinking);
      }
      break;
    case 'tool_call':
      if (defaultTextMode !== 'none' && typeof part.toolCall.inputJSON === 'string') {
        part.toolCall.inputJSON = redactPayload(part.toolCall.inputJSON, redactor);
      }
      break;
    case 'tool_result':
      if (defaultTextMode !== 'none') {
        if (typeof part.toolResult.content === 'string') {
          part.toolResult.content = redactPayload(part.toolResult.content, redactor);
        }
        if (typeof part.toolResult.contentJSON === 'string') {
          part.toolResult.contentJSON = redactPayload(part.toolResult.contentJSON, redactor);
        }
      }
      break;
  }
}

function redactString(value: string, redactor: SecretRedactor, mode: 'none' | 'light' | 'full'): string {
  switch (mode) {
    case 'full':
      return redactor.redact(value);
    case 'light':
      return redactor.redactLightweight(value);
    default:
      return value;
  }
}

function applyTier1(text: string): string {
  tier1Combined.lastIndex = 0;
  return text.replace(tier1Combined, (...args: unknown[]) => {
    // replace() passes the match, then one argument per capturing group. Exactly
    // one group of the alternation participates in a match.
    for (let group = 0; group < tier1Ids.length; group++) {
      if (args[group + 1] !== undefined) {
        return `[REDACTED:${tier1Ids[group]}]`;
      }
    }
    return String(args[0]);
  });
}

function applyPattern(text: string, pattern: SecretPattern): string {
  pattern.regex.lastIndex = 0;
  return text.replace(pattern.regex, `[REDACTED:${pattern.id}]`);
}

function applyTier2Patterns(text: string): string {
  let result = text;
  for (const pattern of compiledTier2) {
    pattern.regex.lastIndex = 0;
    result = result.replace(pattern.regex, pattern.replacement);
  }
  return result;
}

const TRUE_VALUES = new Set(['1', 'true', 'yes', 'on']);
const FALSE_VALUES = new Set(['0', 'false', 'no', 'off']);

function parseEnvBool(
  env: Record<string, string | undefined>,
  pair: EnvPair,
  logger: Agento11yLogger,
): boolean | undefined {
  const selected = envTrimmed(env, pair);
  if (selected === undefined) return undefined;
  const normalized = selected.value.toLowerCase();
  if (TRUE_VALUES.has(normalized)) return true;
  if (FALSE_VALUES.has(normalized)) return false;
  logger.warn?.(`agento11y: ignoring invalid ${selected.key}: ${selected.value}`);
  return undefined;
}

function readProcessEnv(): Record<string, string | undefined> {
  if (typeof process !== 'undefined' && process.env !== undefined) {
    return process.env;
  }
  return {};
}

const consoleLogger: Agento11yLogger = {
  warn(message: string, ...args: unknown[]) {
    console.warn(message, ...args);
  },
};

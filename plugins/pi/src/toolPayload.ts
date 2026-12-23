import { type Generation, redactSecretText } from "@grafana/agento11y";

const maxToolInputBytes = 4096;
const maxToolResultBytes = 1 << 20;

// The SDK measures JSON-encoded bytes, including control-character escapes.
function boundText(text: string): string {
  if (text.length * 6 <= maxToolResultBytes) return text;
  let bytes = 0;
  let end = 0;
  for (const character of text) {
    const code = character.charCodeAt(0);
    const escaped =
      code < 0x20 ||
      character === '"' ||
      character === "\\" ||
      (character.length === 1 && code >= 0xd800 && code <= 0xdfff);
    const size = escaped
      ? JSON.stringify(character).length - 2
      : Buffer.byteLength(character);
    if (bytes + size > maxToolResultBytes)
      return `${text.slice(0, end)} [truncated]`;
    bytes += size;
    end += character.length;
  }
  return text;
}

function boundJSON(raw: string, quote = false): string {
  if (Buffer.byteLength(raw) <= maxToolInputBytes)
    return quote ? JSON.stringify(raw) : raw;
  const bytes = Buffer.from(raw.slice(0, maxToolInputBytes + 1));
  let end = maxToolInputBytes;
  while ((bytes.readUInt8(end) & 0xc0) === 0x80) end--;
  return JSON.stringify(
    `${bytes.subarray(0, end).toString("utf8")} [truncated]`,
  );
}

// Pi labels post-execution input separately from the model's proposal.
const observation = '{"observation":"tool_result.input","input":';
const quotedObservation = JSON.stringify(observation).slice(0, -1);
function spanArguments(raw: string): string {
  // When redaction breaks an escape, the SDK quotes the whole observation.
  // Only the inner input needs to stay a string in that case.
  const quoted = raw.startsWith(quotedObservation);
  let wrapper = raw;
  if (quoted) {
    try {
      wrapper = JSON.parse(raw);
    } catch {
      return boundJSON(raw, true);
    }
  }
  if (!wrapper.startsWith(observation) || !wrapper.endsWith("}"))
    return boundJSON(raw);
  return `${observation}${boundJSON(wrapper.slice(observation.length, -1), quoted)}}`;
}

// The SDK has already serialized span results. Keep fitting JSON as supplied,
// including whitespace, duplicate keys and numbers outside JS precision.
function spanResult(raw: string): string {
  const quoted = raw.startsWith('"') && raw.endsWith('"');
  if (Buffer.byteLength(raw) <= maxToolResultBytes + (quoted ? 2 : 0))
    return raw;
  if (quoted) {
    try {
      const decoded: string = JSON.parse(raw);
      return JSON.stringify(boundText(redactSecretText(decoded)));
    } catch {
      // Redaction can invalidate an escape. Use only the sanitized prefix.
    }
  }
  return JSON.stringify(boundText(raw));
}

export function limitToolPayloads(sanitized: Generation): Generation {
  const span = sanitized.operationName === "execute_tool";
  for (const messages of [sanitized.input, sanitized.output]) {
    for (const message of messages ?? []) {
      for (const part of message.parts ?? []) {
        if (
          part.type === "tool_call" &&
          part.toolCall.inputJSON !== undefined
        ) {
          const raw = part.toolCall.inputJSON;
          part.toolCall.inputJSON = span ? spanArguments(raw) : boundJSON(raw);
        } else if (
          part.type === "tool_result" &&
          part.toolResult.content !== undefined
        ) {
          const raw = part.toolResult.content;
          part.toolResult.content =
            span && !part.toolResult.isError ? spanResult(raw) : boundText(raw);
        }
      }
    }
  }
  return sanitized;
}

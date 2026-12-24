const maxToolInputBytes = 4096;
const maxToolResultBytes = 1 << 20;

// The SDK measures JSON-encoded bytes, including control-character escapes.
export function boundText(text: string): string {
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

export function boundJSON(raw: string): string {
  if (Buffer.byteLength(raw) <= maxToolInputBytes) return raw;
  const bytes = Buffer.from(raw.slice(0, maxToolInputBytes + 1));
  let end = maxToolInputBytes;
  while ((bytes[end] & 0xc0) === 0x80) end--;
  return JSON.stringify(
    `${bytes.subarray(0, end).toString("utf8")} [truncated]`,
  );
}

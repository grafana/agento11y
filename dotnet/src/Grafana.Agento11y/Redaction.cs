using System.IO;
using System.Text;
using System.Text.Json;
using System.Text.RegularExpressions;

namespace Grafana.Agento11y;

/// <summary>
/// Mutates a normalized generation before export. Sanitizers may redact strings
/// and byte payloads, but should preserve message and part structure.
/// </summary>
public delegate Generation GenerationSanitizer(Generation generation);

/// <summary>Options for the built-in secret redaction sanitizer.</summary>
public sealed class SecretRedactionOptions
{
    /// <summary>
    /// Redact user messages in <see cref="Generation.Input"/>. <c>null</c>
    /// falls back to <c>AGENTO11Y_REDACT_INPUT_MESSAGES</c> (legacy
    /// <c>SIGIL_REDACT_INPUT_MESSAGES</c>), then <c>false</c>.
    /// Assistant and tool messages in input are always sanitized.
    /// </summary>
    public bool? RedactInputMessages { get; set; }

    /// <summary>
    /// Redact generic email addresses. Defaults to <c>true</c>.
    /// </summary>
    public bool RedactEmailAddresses { get; set; } = true;
}

/// <summary>Factory for the built-in regex-based secrets redactor.</summary>
public static class SecretRedactionSanitizer
{
    private static readonly EnvPair EnvRedactInputMessages = new(
        "AGENTO11Y_REDACT_INPUT_MESSAGES",
        "SIGIL_REDACT_INPUT_MESSAGES"
    );
    private static readonly HashSet<string> TrueTokens = new(StringComparer.OrdinalIgnoreCase)
    {
        "1", "true", "yes", "on",
    };
    private static readonly HashSet<string> FalseTokens = new(StringComparer.OrdinalIgnoreCase)
    {
        "0", "false", "no", "off",
    };

    /// <summary>
    /// Alternating every tier 1 pattern into one regex scans each input once
    /// instead of once per pattern. Each pattern is wrapped in a capturing group;
    /// the matched group index identifies which pattern fired. The generator
    /// rejects capturing groups inside a tier 1 pattern, which would shift that
    /// mapping. Scanning once is also what keeps this output identical to the
    /// other SDKs': with per-pattern passes an earlier pattern can rewrite text a
    /// later one would have matched.
    /// </summary>
    private static readonly Regex Tier1Combined = new(
        string.Join("|", RedactionPatterns.Tier1.Select((p) => $"({p.Source})")),
        RedactionPatterns.BaseOptions
    );

    /// <summary>
    /// Returns a reusable generation sanitizer that redacts known secret formats.
    /// </summary>
    public static GenerationSanitizer Create(SecretRedactionOptions? options = null)
    {
        return Create(options, Environment.GetEnvironmentVariable, null);
    }

    internal static GenerationSanitizer Create(
        SecretRedactionOptions? options,
        Func<string, string?> envLookup,
        Action<string>? logger
    )
    {
        var resolved = options ?? new SecretRedactionOptions();
        var redactInputs = ResolveRedactInputMessages(resolved.RedactInputMessages, envLookup, logger);
        var includeEmail = resolved.RedactEmailAddresses;

        return generation =>
        {
            if (!string.IsNullOrEmpty(generation.SystemPrompt))
            {
                generation.SystemPrompt = RedactFull(generation.SystemPrompt, includeEmail);
            }

            if (!string.IsNullOrEmpty(generation.ConversationTitle))
            {
                generation.ConversationTitle = RedactLight(generation.ConversationTitle, includeEmail);
            }

            if (!string.IsNullOrEmpty(generation.CallError))
            {
                generation.CallError = RedactLight(generation.CallError, includeEmail);
            }

            foreach (var message in generation.Input)
            {
                SanitizeMessage(message, InputTextMode(message.Role, redactInputs), includeEmail);
            }

            foreach (var message in generation.Output)
            {
                SanitizeMessage(message, OutputTextMode(message.Role), includeEmail);
            }

            return generation;
        };
    }

    internal static string RedactFull(string value, bool includeEmail)
    {
        var result = RedactLight(value, includeEmail);
        foreach (var pattern in RedactionPatterns.Tier2)
        {
            result = pattern.Regex.Replace(result, pattern.Replacement);
        }

        return result;
    }

    internal static string RedactLight(string value, bool includeEmail)
    {
        var result = RedactTier1(value);
        if (includeEmail)
        {
            result = RedactionPatterns.Email.Replace(result, $"[REDACTED:{RedactionPatterns.EmailId}]");
        }

        return result;
    }

    private static readonly Regex JsonSecretField = RedactionPatterns.Tier2.Single(p => p.Id == "json-secret-field").Regex;

    private static readonly Regex PrivateKey = new(
        RedactionPatterns.Tier1.Single(p => p.Id == "private-key").Source, RedactionPatterns.BaseOptions);

    private static byte[] RedactToolPayload(byte[] value, bool includeEmail)
    {
        try
        {
            return RedactToolDocument(value, includeEmail, allowWrapper: true);
        }
        catch (Exception)
        {
            // A valid document can still fail to decode (e.g. an unpaired surrogate).
            // Never fall back to scanning its encoded text or return a partial rewrite.
            return "\"[REDACTED]\""u8.ToArray();
        }
    }

    private static byte[] RedactJoinedToolText(byte[] value, bool includeEmail, bool allowWrapper)
    {
        int SkipSpaces(int index)
        {
            while (index < value.Length && " \t\r"u8.IndexOf(value[index]) >= 0)
            {
                index++;
            }
            return index;
        }

        var output = new StringBuilder();
        var prose = 0;
        var start = 0;
        while (start < value.Length)
        {
            var end = Array.IndexOf(value, (byte)'\n', start);
            end = end < 0 ? value.Length : end;
            var offset = SkipSpaces(start);
            start = end + 1;
            if (offset == end || "[{\""u8.IndexOf(value[offset]) < 0)
            {
                continue;
            }

            var reader = new Utf8JsonReader(value.AsSpan(offset), new JsonReaderOptions { MaxDepth = int.MaxValue });
            try
            {
                reader.Read();
                reader.Skip();
            }
            catch (JsonException)
            {
                continue;
            }
            var consumed = offset + (int)reader.BytesConsumed;
            var tail = SkipSpaces(consumed);
            if (tail < value.Length && value[tail] != '\n')
            {
                continue;
            }
            output.Append(RedactFull(Encoding.UTF8.GetString(value, prose, offset - prose), includeEmail));
            var block = value.AsSpan(offset, consumed - offset).ToArray();
            output.Append(Encoding.UTF8.GetString(RedactToolDocument(block, includeEmail, allowWrapper)));
            prose = consumed;
            start = tail + 1;
        }
        output.Append(RedactFull(Encoding.UTF8.GetString(value, prose, value.Length - prose), includeEmail));
        return Encoding.UTF8.GetBytes(output.ToString());
    }

    private static byte[] RedactToolDocument(byte[] value, bool includeEmail, bool allowWrapper)
    {
        var reader = new Utf8JsonReader(value, new JsonReaderOptions { MaxDepth = int.MaxValue });
        try
        {
            // Validate the entire input before processing any tokens, including trailing text.
            var validation = reader;
            validation.Read();
            validation.Skip();
            validation.Read();
        }
        catch (JsonException)
        {
            return RedactJoinedToolText(value, includeEmail, allowWrapper);
        }

        // Splice only changed string tokens. Object maps would collapse duplicate names,
        // and numeric conversions could lose precision or change exponent notation.
        using var output = new MemoryStream();
        var copied = 0;
        var secretField = false;
        var privateKey = FindPrivateKey(reader, value);
        var valueOffset = 0;
        while (reader.Read())
        {
            var isName = reader.TokenType == JsonTokenType.PropertyName;
            if (!isName && reader.TokenType != JsonTokenType.String)
            {
                secretField = false;
                continue;
            }

            var text = reader.GetString()!;
            var masked = text;
            if (!isName && privateKey.Success)
            {
                masked = MaskPrivateKeyFragments(text, valueOffset, ref privateKey);
                valueOffset += text.Length;
            }

            string replacement;
            if (secretField && text.Length != 0)
            {
                replacement = "[REDACTED:json-secret-field]";
            }
            else if (allowWrapper && reader.CurrentDepth == 0)
            {
                var inner = RedactToolDocument(Encoding.UTF8.GetBytes(text), includeEmail, allowWrapper: false);
                replacement = Encoding.UTF8.GetString(inner);
            }
            else
            {
                replacement = RedactFull(masked, includeEmail);
            }

            // Use the generated rule on a standalone member, not the escaped value.
            secretField = isName && JsonSecretField.IsMatch(JsonSerializer.Serialize(text) + ":\"x\"");
            if (replacement == text)
            {
                continue;
            }

            var start = (int)reader.TokenStartIndex;
            output.Write(value, copied, start - copied);
            var encoded = JsonSerializer.SerializeToUtf8Bytes(replacement);
            output.Write(encoded, 0, encoded.Length);
            copied = start + reader.ValueSpan.Length + 2; // Both quotes, not the property colon.
        }

        if (copied == 0)
        {
            return value;
        }
        output.Write(value, copied, value.Length - copied);
        return output.ToArray();
    }

    private static Match FindPrivateKey(Utf8JsonReader reader, ReadOnlySpan<byte> value)
    {
        // PEM lines can occupy separate JSON strings. Scan decoded values in order,
        // excluding member names and the outer wrapper (handled as its own document).
        // Both delimiters together require twenty dashes, possibly Unicode-escaped.
        var dashes = 0;
        foreach (var b in value)
        {
            if (b == '-' && ++dashes == 20)
            {
                break;
            }
        }
        if (dashes < 20 && value.IndexOf("\\u002D"u8) < 0 && value.IndexOf("\\u002d"u8) < 0)
        {
            return Match.Empty;
        }

        var joined = new StringBuilder();
        while (reader.Read())
        {
            if (reader.TokenType == JsonTokenType.String && reader.CurrentDepth > 0)
            {
                joined.Append(reader.GetString());
            }
        }
        return PrivateKey.Match(joined.ToString());
    }

    private static string MaskPrivateKeyFragments(string text, int offset, ref Match match)
    {
        // Project each match back onto the original strings, preserving text on either side.
        StringBuilder? result = null;
        var copied = 0;
        while (match.Success && match.Index < offset + text.Length && text.Length > 0)
        {
            var start = Math.Max(0, match.Index - offset);
            var end = match.Index + match.Length - offset;
            result ??= new StringBuilder();
            result.Append(text, copied, start - copied).Append("[REDACTED:private-key]");
            if (end > text.Length)
            {
                return result.ToString(); // The same match continues in the next value.
            }
            copied = end;
            match = match.NextMatch();
        }
        return result?.Append(text, copied, text.Length - copied).ToString() ?? text;
    }

    private static string RedactTier1(string value)
    {
        return Tier1Combined.Replace(
            value,
            (match) =>
            {
                for (var group = 1; group <= RedactionPatterns.Tier1.Length; group++)
                {
                    if (match.Groups[group].Success)
                    {
                        return $"[REDACTED:{RedactionPatterns.Tier1[group - 1].Id}]";
                    }
                }

                return match.Value;
            }
        );
    }

    private static void SanitizeMessage(Message message, TextMode mode, bool includeEmail)
    {
        if (mode == TextMode.Skip)
        {
            return;
        }

        foreach (var part in message.Parts)
        {
            switch (part.Kind)
            {
                case PartKind.Text:
                    part.Text = mode == TextMode.Full
                        ? RedactFull(part.Text, includeEmail)
                        : RedactLight(part.Text, includeEmail);
                    break;
                case PartKind.Thinking:
                    part.Thinking = RedactLight(part.Thinking, includeEmail);
                    break;
                case PartKind.ToolCall:
                    if (part.ToolCall?.InputJson is { Length: > 0 })
                    {
                        part.ToolCall.InputJson = RedactToolPayload(part.ToolCall.InputJson, includeEmail);
                    }
                    break;
                case PartKind.ToolResult:
                    if (part.ToolResult != null)
                    {
                        if (!string.IsNullOrEmpty(part.ToolResult.Content))
                        {
                            var content = Encoding.UTF8.GetBytes(part.ToolResult.Content);
                            part.ToolResult.Content = Encoding.UTF8.GetString(RedactToolPayload(content, includeEmail));
                        }
                        if (part.ToolResult.ContentJson.Length > 0)
                        {
                            part.ToolResult.ContentJson = RedactToolPayload(part.ToolResult.ContentJson, includeEmail);
                        }
                    }
                    break;
            }
        }
    }

    private static TextMode InputTextMode(MessageRole role, bool redactUserInput)
    {
        return role switch
        {
            MessageRole.User => redactUserInput ? TextMode.Full : TextMode.Skip,
            MessageRole.Assistant => TextMode.Light,
            MessageRole.Tool => TextMode.Full,
            _ => TextMode.Skip,
        };
    }

    private static TextMode OutputTextMode(MessageRole role)
    {
        return role switch
        {
            MessageRole.Assistant => TextMode.Light,
            MessageRole.Tool => TextMode.Full,
            _ => TextMode.Skip,
        };
    }

    private static bool ResolveRedactInputMessages(
        bool? explicitValue,
        Func<string, string?> envLookup,
        Action<string>? logger
    )
    {
        if (explicitValue.HasValue)
        {
            return explicitValue.Value;
        }

        var value = EnvConfig.EnvTrimmed(envLookup, EnvRedactInputMessages, out var key);
        if (value == null)
        {
            return false;
        }

        if (TrueTokens.Contains(value))
        {
            return true;
        }

        if (FalseTokens.Contains(value))
        {
            return false;
        }

        logger?.Invoke($"agento11y: ignoring invalid {key}: {value}");
        return false;
    }

    private enum TextMode
    {
        Skip,
        Light,
        Full,
    }
}

using System.Text;
using System.Text.Json;
using Xunit;

namespace Grafana.Agento11y.Tests;

public sealed class RedactionJsonUnicodeTests
{
    [Fact]
    public async Task GenerationExport_RedactsUnicodeEscapedToolJson()
    {
        var token = PlaceholderToken();
        var compact = EscapedToolJson(token, indented: false);
        var spaced = EscapedToolJson(token, indented: true);
        var plain = JsonSerializer.Serialize(ToolPayload(token));

        var exporter = new CapturingGenerationExporter();
        var config = TestHelpers.TestConfig(exporter);
        config.GenerationSanitizer = SecretRedactionSanitizer.Create();

        await using var client = new Agento11yClient(config);
        var recorder = client.StartGeneration(new GenerationStart
        {
            Id = "gen-json-unicode",
            Model = new ModelRef { Provider = "openai", Name = "gpt-5" },
        });
        recorder.SetResult(new Generation
        {
            Input =
            {
                new Message
                {
                    Role = MessageRole.Assistant,
                    Parts =
                    {
                        Part.ToolCallPart(new ToolCall
                        {
                            Id = "prior",
                            Name = "lookup",
                            InputJson = Encoding.UTF8.GetBytes(spaced),
                        }),
                    },
                },
                new Message
                {
                    Role = MessageRole.Tool,
                    Parts =
                    {
                        Part.ToolResultPart(new ToolResult
                        {
                            ToolCallId = "prior",
                            Name = "lookup",
                            Content = spaced,
                            ContentJson = Encoding.UTF8.GetBytes(spaced),
                        }),
                    },
                },
            },
            Output =
            {
                new Message
                {
                    Role = MessageRole.Assistant,
                    Parts =
                    {
                        Part.ToolCallPart(new ToolCall
                        {
                            Id = "call-1",
                            Name = "lookup",
                            InputJson = Encoding.UTF8.GetBytes(compact),
                        }),
                        Part.ToolCallPart(new ToolCall
                        {
                            Id = "call-plain",
                            Name = "lookup",
                            InputJson = Encoding.UTF8.GetBytes(plain),
                        }),
                        Part.ToolCallPart(new ToolCall
                        {
                            Id = "call-text",
                            Name = "lookup",
                            InputJson = Encoding.UTF8.GetBytes("not json " + token),
                        }),
                    },
                },
                new Message
                {
                    Role = MessageRole.Tool,
                    Parts =
                    {
                        Part.ToolResultPart(new ToolResult
                        {
                            ToolCallId = "call-1",
                            Name = "lookup",
                            Content = compact,
                            ContentJson = Encoding.UTF8.GetBytes(compact),
                        }),
                    },
                },
            },
        });
        recorder.End();

        var proto = ProtoMapping.ToProto(recorder.LastGeneration!);
        AssertRedacted(proto.Input[0].Parts[0].ToolCall.InputJson.ToByteArray(), token);
        AssertRedacted(proto.Input[1].Parts[0].ToolResult.Content, token);
        AssertRedacted(proto.Input[1].Parts[0].ToolResult.ContentJson.ToByteArray(), token);
        AssertRedacted(proto.Output[0].Parts[0].ToolCall.InputJson.ToByteArray(), token);
        AssertRedacted(proto.Output[0].Parts[1].ToolCall.InputJson.ToByteArray(), token);
        var fallback = proto.Output[0].Parts[2].ToolCall.InputJson.ToStringUtf8();
        Assert.DoesNotContain(token, fallback);
        Assert.Contains("[REDACTED:grafana-cloud-token]", fallback);
        AssertRedacted(proto.Output[1].Parts[0].ToolResult.Content, token);
        AssertRedacted(proto.Output[1].Parts[0].ToolResult.ContentJson.ToByteArray(), token);
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void ToolPayload_PreservesMembersNumbersAndWrapper(bool wrapped)
    {
        var payload = """
            {"\u0067lc_aaaaaaaaaaaaaaaaaaaaaaaa" : "first", "same": 90071992547409931234567890,
             "same": -1.234567890123456789e+400, "same": "\u0067lc_aaaaaaaaaaaaaaaaaaaaaaaa",
             "nested": [{"p\u0041ssword":"opaque\"tail", "authorization":"opaque", "token":""},
                        {"secret":{"label":"keep"}, "token":42, "ok":true, "missing":null}]}
            """;
        var raw = wrapped ? JsonSerializer.Serialize(payload) : payload;
        var result = SanitizeCopies(raw);
        Assert.Equal(result, SanitizeCopies(result));
        if (wrapped)
        {
            using var outer = JsonDocument.Parse(result);
            Assert.Equal(JsonValueKind.String, outer.RootElement.ValueKind);
            result = outer.RootElement.GetString()!;
        }

        using var parsed = JsonDocument.Parse(result);
        var members = parsed.RootElement.EnumerateObject().ToArray();
        Assert.Equal(new[] { "[REDACTED:grafana-cloud-token]", "same", "same", "same", "nested" }, members.Select(p => p.Name));
        Assert.Equal("first", members[0].Value.GetString());
        Assert.Equal("90071992547409931234567890", members[1].Value.GetRawText());
        Assert.Equal("-1.234567890123456789e+400", members[2].Value.GetRawText());
        Assert.Equal("[REDACTED:grafana-cloud-token]", members[3].Value.GetString());
        var nested = members[4].Value;
        Assert.Equal("[REDACTED:json-secret-field]", nested[0].GetProperty("pAssword").GetString());
        Assert.Equal("opaque", nested[0].GetProperty("authorization").GetString());
        Assert.Equal("", nested[0].GetProperty("token").GetString());
        Assert.Equal("keep", nested[1].GetProperty("secret").GetProperty("label").GetString());
        Assert.Equal(42, nested[1].GetProperty("token").GetInt32());
        Assert.True(nested[1].GetProperty("ok").GetBoolean());
        Assert.Equal(JsonValueKind.Null, nested[1].GetProperty("missing").ValueKind);
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void ToolPayload_RedactsSplitPrivateKeyWithoutLosingNeighbors(bool wrapped)
    {
        const string payload = """
            {"lines":["before","prefix -----BE\u0047IN PRIVATE KEY-----","placeholder","-----END PRIVATE KEY----- suffix","after"],"count":42}
            """;
        var result = SanitizeCopies(wrapped ? JsonSerializer.Serialize(payload) : payload);
        Assert.Equal(result, SanitizeCopies(result));
        using var parsed = JsonDocument.Parse(wrapped ? JsonSerializer.Deserialize<string>(result)! : result);
        const string mask = "[REDACTED:private-key]";
        Assert.Equal(new[] { "before", "prefix " + mask, mask, mask + " suffix", "after" },
            parsed.RootElement.GetProperty("lines").EnumerateArray().Select(line => line.GetString()));
        Assert.Equal(42, parsed.RootElement.GetProperty("count").GetInt32());
    }

    [Fact]
    public void ToolPayload_UsesFullTextForInvalidDocumentsAndHonorsEmailOption()
    {
        var raw = "{\"ok\":true} trailing TOKEN=opaque " + PlaceholderToken();
        Assert.Equal("{\"ok\":true} trailing TOKEN=[REDACTED:env-secret-value] [REDACTED:grafana-cloud-token]", SanitizeCopies(raw));
        const string email = "\"alice\\u0040example.org\"";
        var joined = $"before\n {{\n  \"note\": {email}\n}}  \n[{email}]";
        var expected = joined.Replace(email, "\"[REDACTED:email]\"", StringComparison.Ordinal);
        Assert.Equal(expected, SanitizeCopies(joined));
        Assert.Equal(expected, JsonSerializer.Deserialize<string>(SanitizeCopies(JsonSerializer.Serialize(joined))));
        Assert.Equal(email, SanitizeCopies(email, includeEmail: false));
        Assert.Equal("[REDACTED:email]", JsonSerializer.Deserialize<string>(SanitizeCopies(email)));
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void ToolPayload_DecodeFailureDiscardsEntireDocument(bool wrapped)
    {
        // Syntactically valid JSON, but GetString cannot decode the unpaired surrogate.
        const string payload = """["\u0067lc_aaaaaaaaaaaaaaaaaaaaaaaa", "\uD800", "keep"]""";
        using var parsed = JsonDocument.Parse(payload);
        Assert.Throws<InvalidOperationException>(() => parsed.RootElement[1].GetString());
        var result = SanitizeCopies(wrapped ? JsonSerializer.Serialize(payload) : payload);
        Assert.Equal("\"[REDACTED]\"", result);
    }

    private static string SanitizeCopies(string raw, bool includeEmail = true)
    {
        var generation = new Generation
        {
            Output =
            {
                new Message
                {
                    Role = MessageRole.Assistant,
                    Parts = { Part.ToolCallPart(new ToolCall { InputJson = Encoding.UTF8.GetBytes(raw) }) },
                },
                new Message
                {
                    Role = MessageRole.Tool,
                    Parts = { Part.ToolResultPart(new ToolResult { Content = raw, ContentJson = Encoding.UTF8.GetBytes(raw) }) },
                },
            },
        };
        var sanitize = SecretRedactionSanitizer.Create(new SecretRedactionOptions { RedactEmailAddresses = includeEmail });
        var output = sanitize(generation).Output;
        var result = output[1].Parts[0].ToolResult!;
        Assert.Equal(result.Content, Encoding.UTF8.GetString(result.ContentJson));
        Assert.Equal(result.Content, Encoding.UTF8.GetString(output[0].Parts[0].ToolCall!.InputJson));
        return result.Content;
    }

    private static string PlaceholderToken()
    {
        // Obvious placeholder. It matches the tier-1 grafana cloud token pattern.
        return "glc_" + new string('a', 24);
    }

    private static Dictionary<string, object> ToolPayload(string token)
    {
        return new Dictionary<string, object>
        {
            ["note"] = token,
            ["extra"] = new object[] { token },
            ["nested"] = new Dictionary<string, object> { ["value"] = "prefix " + token + " suffix" },
        };
    }

    private static string EscapedToolJson(string token, bool indented)
    {
        var json = JsonSerializer.Serialize(ToolPayload(token), new JsonSerializerOptions { WriteIndented = indented });
        var escaped = EscapeToken(json, token);
        using var parsed = JsonDocument.Parse(escaped);
        Assert.Contains(token, Walk(parsed.RootElement));
        Assert.DoesNotContain(token, escaped);
        return escaped;
    }

    private static string EscapeToken(string jsonText, string token)
    {
        var text = jsonText;
        var start = 0;
        while (start < text.Length)
        {
            var at = text.IndexOf(token, start, StringComparison.Ordinal);
            if (at < 0)
            {
                break;
            }

            var hex = ((int)text[at]).ToString("x4");
            text = text[..at] + "\\u" + hex + text[(at + 1)..];
            start = at + 6;
        }

        return text;
    }

    private static void AssertRedacted(byte[] raw, string token)
    {
        AssertRedacted(Encoding.UTF8.GetString(raw), token);
    }

    private static void AssertRedacted(string raw, string token)
    {
        Assert.False(string.IsNullOrEmpty(raw));
        using var parsed = JsonDocument.Parse(raw);
        Assert.DoesNotContain(Walk(parsed.RootElement), decoded => decoded.Contains(token, StringComparison.Ordinal));
        Assert.Contains("[REDACTED:", raw);
    }

    private static List<string> Walk(JsonElement element)
    {
        var found = new List<string>();
        Walk(element, found);
        return found;
    }

    private static void Walk(JsonElement element, List<string> found)
    {
        switch (element.ValueKind)
        {
            case JsonValueKind.String:
                found.Add(element.GetString() ?? "");
                break;
            case JsonValueKind.Array:
                foreach (var entry in element.EnumerateArray())
                {
                    Walk(entry, found);
                }
                break;
            case JsonValueKind.Object:
                foreach (var entry in element.EnumerateObject())
                {
                    Walk(entry.Value, found);
                }
                break;
        }
    }
}

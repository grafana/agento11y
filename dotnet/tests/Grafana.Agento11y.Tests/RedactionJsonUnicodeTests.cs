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

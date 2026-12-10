using System.Text;
using System.Text.Json;
using Agento11yProto = Agento11y.V1;
using Google.Protobuf;
using Xunit;

namespace Grafana.Agento11y.Tests;

/// <summary>
/// Secret redaction must survive a JSON parse of exported tool payloads.
/// A unicode escape in the raw JSON hides a token from the regex pass, and
/// any later parse of the exported bytes restores it.
/// </summary>
public sealed class RawJsonSecretRedactionTests
{
    [Fact]
    public async Task Export_RedactsUnicodeEscapedSecretsInToolJson()
    {
        var grafana = SecretFixtures.GrafanaCloudToken();
        var projectKey = SecretFixtures.OpenAiProjectKey();
        var bearer = SecretFixtures.BearerToken();
        var sensitive = "placeholder-value";
        var payload = SecretFixtures.ToolPayload(grafana, projectKey, bearer, sensitive);
        var rawBytes = SecretFixtures.RawJsonBytes(payload);
        var quoted = SecretFixtures.RawJsonBytes("\"" + SecretFixtures.EscapeFirst(grafana) + "\"");

        var exporter = new CapturingGenerationExporter();
        var config = TestHelpers.TestConfig(exporter);
        config.GenerationExport.BatchSize = 1;
        config.GenerationSanitizer = SecretRedactionSanitizer.Create();

        await using var client = new Agento11yClient(config);
        var recorder = client.StartGeneration(new GenerationStart
        {
            Id = "gen-raw-json",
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
                            Id = "prev-call",
                            Name = "lookup",
                            InputJson = rawBytes,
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
                            ToolCallId = "prev-call",
                            Name = "lookup",
                            Content = payload,
                            ContentJson = rawBytes,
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
                            InputJson = rawBytes,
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
                            Content = payload,
                            ContentJson = rawBytes,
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
                            ToolCallId = "call-2",
                            Name = "lookup",
                            Content = grafana,
                            ContentJson = quoted,
                        }),
                    },
                },
            },
            Usage = new TokenUsage { InputTokens = 1, OutputTokens = 1 },
        });
        recorder.End();

        await client.FlushAsync(TestContext.Current.CancellationToken);

        var exported = Assert.Single(exporter.Requests).Generations;
        var generation = Assert.Single(exported);
        var protoRequest = new Agento11yProto.ExportGenerationsRequest();
        protoRequest.Generations.Add(ProtoMapping.ToProto(generation));
        var httpBody = JsonFormatter.Default.Format(protoRequest);
        var roundTrip = JsonParser.Default.Parse<Agento11yProto.ExportGenerationsRequest>(httpBody);
        var proto = Assert.Single(roundTrip.Generations);

        AssertPayloadsRedacted(proto, grafana, projectKey, bearer, sensitive);
    }

    private static void AssertPayloadsRedacted(
        Agento11yProto.Generation proto,
        string grafana,
        string projectKey,
        string bearer,
        string sensitive
    )
    {
        var payloads = new List<byte[]>();
        var texts = new List<string>();
        foreach (var message in proto.Input.Concat(proto.Output))
        {
            foreach (var part in message.Parts)
            {
                if (part.PayloadCase == Agento11yProto.Part.PayloadOneofCase.ToolCall
                    && part.ToolCall.InputJson.Length > 0)
                {
                    payloads.Add(part.ToolCall.InputJson.ToByteArray());
                }

                if (part.PayloadCase == Agento11yProto.Part.PayloadOneofCase.ToolResult)
                {
                    if (part.ToolResult.ContentJson.Length > 0)
                    {
                        payloads.Add(part.ToolResult.ContentJson.ToByteArray());
                    }

                    if (!string.IsNullOrEmpty(part.ToolResult.Content))
                    {
                        texts.Add(part.ToolResult.Content);
                    }
                }
            }
        }

        Assert.NotEmpty(payloads);
        foreach (var payload in payloads)
        {
            SecretFixtures.AssertDecodedJsonRedacted(payload, grafana, projectKey, bearer, sensitive);
        }

        foreach (var text in texts)
        {
            Assert.DoesNotContain(grafana, text, StringComparison.Ordinal);
            Assert.DoesNotContain(projectKey, text, StringComparison.Ordinal);
            Assert.DoesNotContain(bearer, text, StringComparison.Ordinal);
            Assert.DoesNotContain(sensitive, text, StringComparison.Ordinal);
            if (text.StartsWith('{'))
            {
                SecretFixtures.AssertDecodedJsonRedacted(Encoding.UTF8.GetBytes(text), grafana, projectKey, bearer, sensitive);
            }
        }
    }
}

internal static class SecretFixtures
{
    public static string GrafanaCloudToken() => "glc_" + new string('a', 26);

    public static string OpenAiProjectKey() => "sk-proj-" + new string('b', 40);

    public static string BearerToken() => new string('c', 30);

    public static string EscapeFirst(string value)
    {
        return "\\u" + ((int)value[0]).ToString("x4") + value[1..];
    }

    public static string EscapeAt(string value, int index)
    {
        return value[..index] + "\\u" + ((int)value[index]).ToString("x4") + value[(index + 1)..];
    }

    public static string ToolPayload(string grafana, string projectKey, string bearer, string sensitive)
    {
        var escapedGrafana = EscapeFirst(grafana);
        var escapedProject = EscapeAt(projectKey, projectKey.IndexOf('b', StringComparison.Ordinal));
        var escapedBearer = "Bearer " + EscapeFirst(bearer);
        return "{"
            + Field("note", escapedGrafana) + ","
            + "\"nested\":[{" + Field("query", escapedProject) + "}],"
            + Field("header", escapedBearer) + ","
            + Field("plain", grafana) + ","
            + Field("token", sensitive)
            + "}";
    }

    public static byte[] RawJsonBytes(string json)
    {
        using var document = JsonDocument.Parse(json);
        return Encoding.UTF8.GetBytes(document.RootElement.GetRawText());
    }

    public static void AssertDecodedJsonRedacted(
        byte[] json,
        string grafana,
        string projectKey,
        string bearer,
        string sensitive
    )
    {
        var text = Encoding.UTF8.GetString(json);
        using var document = JsonDocument.Parse(text);
        var decoded = new List<string>();
        CollectStrings(document.RootElement, decoded);
        var decodedText = string.Join("\n", decoded);
        var fullObject = document.RootElement.ValueKind == JsonValueKind.Object;

        Assert.DoesNotContain(grafana, decodedText, StringComparison.Ordinal);
        Assert.DoesNotContain(grafana, text, StringComparison.Ordinal);
        Assert.Contains("[REDACTED:grafana-cloud-token]", text, StringComparison.Ordinal);
        if (!fullObject)
        {
            return;
        }

        Assert.DoesNotContain(projectKey, decodedText, StringComparison.Ordinal);
        Assert.DoesNotContain(bearer, decodedText, StringComparison.Ordinal);
        Assert.DoesNotContain("Bearer " + bearer, decodedText, StringComparison.Ordinal);
        Assert.DoesNotContain(sensitive, decodedText, StringComparison.Ordinal);
        Assert.DoesNotContain(projectKey, text, StringComparison.Ordinal);
        Assert.DoesNotContain(bearer, text, StringComparison.Ordinal);
        Assert.Contains("[REDACTED:openai-project-key]", text, StringComparison.Ordinal);
        Assert.Contains("[REDACTED:bearer-token]", text, StringComparison.Ordinal);
        Assert.Contains("[REDACTED:json-secret-field]", text, StringComparison.Ordinal);
    }

    private static string Field(string key, string rawValue)
    {
        return JsonSerializer.Serialize(key) + ":\"" + rawValue + "\"";
    }

    private static void CollectStrings(JsonElement element, List<string> decoded)
    {
        switch (element.ValueKind)
        {
            case JsonValueKind.Object:
                foreach (var property in element.EnumerateObject())
                {
                    CollectStrings(property.Value, decoded);
                }
                break;
            case JsonValueKind.Array:
                foreach (var item in element.EnumerateArray())
                {
                    CollectStrings(item, decoded);
                }
                break;
            case JsonValueKind.String:
                decoded.Add(element.GetString() ?? string.Empty);
                break;
        }
    }
}

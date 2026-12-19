using System.Text;
using System.Text.Json;
using Xunit;

namespace Grafana.Agento11y.Tests;

/// <summary>
/// Secret redaction is on and capture stays at the client default. Artifact
/// payloads that copy prompts and tool payloads must not leave on the export.
/// </summary>
public sealed class ArtifactRedactionExportTests
{
    // Obvious stand-in. The redactor matches the surrounding key, not this word.
    private const string SecretPlaceholder = "PLACEHOLDER";

    [Fact]
    public async Task DefaultCapture_ExportsNoArtifactCopyOfRedactedPromptOrToolPayload()
    {
        var systemPrompt = "Follow API_KEY=" + SecretPlaceholder + " exactly";
        var toolResult = "prefix API_KEY=" + SecretPlaceholder + " suffix";
        var toolArguments = "{\"api_key\":\"" + SecretPlaceholder + "\"}";
        var toolArgumentBytes = Encoding.UTF8.GetBytes(toolArguments);

        var input = new List<Message>
        {
            new()
            {
                Role = MessageRole.Tool,
                Parts =
                {
                    Part.ToolResultPart(new ToolResult
                    {
                        ToolCallId = "call_lookup",
                        Name = "lookup",
                        Content = toolResult,
                        ContentJson = toolArgumentBytes,
                    }),
                },
            },
        };
        var output = new List<Message>
        {
            new()
            {
                Role = MessageRole.Assistant,
                Parts =
                {
                    Part.ToolCallPart(new ToolCall
                    {
                        Id = "call_lookup",
                        Name = "lookup",
                        InputJson = toolArgumentBytes,
                    }),
                },
            },
        };
        var tools = new List<ToolDefinition>
        {
            new()
            {
                Name = "lookup",
                Description = "Look up a record",
                Type = "function",
                InputSchemaJson = Encoding.UTF8.GetBytes("{\"type\":\"object\"}"),
            },
        };

        using var ingest = new GrpcIngestServer();
        await using var client = new Agento11yClient(new Agento11yClientConfig
        {
            GenerationSanitizer = SecretRedactionSanitizer.Create(),
            GenerationExport = new GenerationExportConfig
            {
                Protocol = GenerationExportProtocol.Grpc,
                Endpoint = $"127.0.0.1:{ingest.Port}",
                Insecure = true,
                BatchSize = 10,
                QueueSize = 10,
                FlushInterval = TimeSpan.FromHours(1),
                MaxRetries = 0,
            },
        });

        var recorder = client.StartGeneration(new GenerationStart
        {
            Id = "gen-artifact-redaction",
            Model = new ModelRef { Provider = "openai", Name = "gpt-5" },
        });
        recorder.SetResult(new Generation
        {
            SystemPrompt = systemPrompt,
            Input = input,
            Output = output,
            Tools = tools,
            Artifacts =
            {
                Artifact.JsonArtifact(ArtifactKind.Request, "request", new
                {
                    model = "gpt-5",
                    system_prompt = systemPrompt,
                    input,
                }),
                Artifact.JsonArtifact(ArtifactKind.Response, "response", new
                {
                    output,
                }),
                Artifact.JsonArtifact(ArtifactKind.Tools, "tools", tools),
            },
            Usage = new TokenUsage { InputTokens = 1, OutputTokens = 1 },
        });
        recorder.End();
        await client.FlushAsync(TestContext.Current.CancellationToken);

        var exported = Assert.Single(Assert.Single(ingest.Requests).Request.Generations);
        Assert.Contains("Follow", exported.SystemPrompt);
        Assert.DoesNotContain(SecretPlaceholder, exported.SystemPrompt);

        var toolText = string.Join("\n", exported.Input.SelectMany(message => message.Parts)
            .Select(part => part.ToolResult?.Content ?? string.Empty));
        Assert.Contains("prefix", toolText);
        Assert.DoesNotContain(SecretPlaceholder, toolText);

        var captureMode = exported.Metadata.Fields[Agento11yClient.MetadataKeyContentCaptureMode].StringValue;
        Assert.NotEqual("metadata_only", captureMode);
        Assert.NotEmpty(exported.RawArtifacts);

        foreach (var artifact in exported.RawArtifacts)
        {
            Assert.False(
                PayloadContainsSecret(artifact.Payload.ToByteArray(), SecretPlaceholder),
                artifact.Name
            );
        }
    }

    private static bool PayloadContainsSecret(byte[] payload, string secret, int depth = 0)
    {
        var text = Encoding.UTF8.GetString(payload);
        if (text.Contains(secret, StringComparison.Ordinal))
        {
            return true;
        }

        if (depth >= 2 || text.Length == 0)
        {
            return false;
        }

        try
        {
            using var document = JsonDocument.Parse(text);
            return ElementContainsSecret(document.RootElement, secret, depth);
        }
        catch (JsonException)
        {
            return false;
        }
    }

    private static bool ElementContainsSecret(JsonElement element, string secret, int depth)
    {
        switch (element.ValueKind)
        {
            case JsonValueKind.String:
                var value = element.GetString() ?? string.Empty;
                if (value.Contains(secret, StringComparison.Ordinal))
                {
                    return true;
                }

                try
                {
                    var decoded = Convert.FromBase64String(value);
                    if (PayloadContainsSecret(decoded, secret, depth + 1))
                    {
                        return true;
                    }
                }
                catch (FormatException)
                {
                    // Not a nested byte field.
                }

                return false;
            case JsonValueKind.Object:
                foreach (var property in element.EnumerateObject())
                {
                    if (ElementContainsSecret(property.Value, secret, depth))
                    {
                        return true;
                    }
                }

                return false;
            case JsonValueKind.Array:
                foreach (var item in element.EnumerateArray())
                {
                    if (ElementContainsSecret(item, secret, depth))
                    {
                        return true;
                    }
                }

                return false;
            default:
                return false;
        }
    }
}

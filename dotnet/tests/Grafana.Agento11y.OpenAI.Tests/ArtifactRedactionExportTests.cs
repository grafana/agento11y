using System.Net;
using System.Text;
using System.Text.Json;
using OpenAI.Chat;
using Xunit;

namespace Grafana.Agento11y.OpenAI.Tests;

/// <summary>
/// Chat completions with raw artifacts enabled, secret redaction on, and the
/// client left on its default capture mode. Exported artifact bytes must not
/// still carry a prompt or tool payload the sanitizer removed.
/// </summary>
public sealed class ArtifactRedactionExportTests
{
    // Obvious stand-in. The redactor matches the surrounding key, not this word.
    private const string SecretPlaceholder = "PLACEHOLDER";

    [Fact]
    public async Task CompleteChat_WithRawArtifacts_DoesNotExportRedactedPromptOrToolPayload()
    {
        var systemPrompt = "Follow API_KEY=" + SecretPlaceholder + " exactly";
        var toolResult = "prefix API_KEY=" + SecretPlaceholder + " suffix";
        var toolArguments = "{\"api_key\":\"" + SecretPlaceholder + "\"}";

        var messages = new List<ChatMessage>
        {
            new SystemChatMessage(systemPrompt),
            new UserChatMessage("hello"),
            new ToolChatMessage("call_lookup", toolResult),
        };
        var options = new ChatCompletionOptions();
        options.Tools.Add(ChatTool.CreateFunctionTool(
            "lookup",
            "Look up a record",
            BinaryData.FromString("{\"type\":\"object\"}")
        ));
        var response = OpenAIChatModelFactory.ChatCompletion(
            id: "chatcmpl_artifact_redaction",
            finishReason: ChatFinishReason.ToolCalls,
            content: new ChatMessageContent("done"),
            toolCalls:
            [
                ChatToolCall.CreateFunctionToolCall(
                    "call_lookup",
                    "lookup",
                    BinaryData.FromString(toolArguments)
                ),
            ],
            role: ChatMessageRole.Assistant,
            model: "gpt-5"
        );

        using var capture = new ExportCapture();
        await using var client = NewClient(capture);
        await OpenAIRecorder.CompleteChatAsync(
            client,
            messages,
            (_, _, _) => Task.FromResult(response),
            options,
            new OpenAIAgento11yOptions { ModelName = "gpt-5" }.WithRawArtifacts(),
            TestContext.Current.CancellationToken
        );
        await client.FlushAsync(TestContext.Current.CancellationToken);

        var generation = ReadExportedGeneration(capture);
        AssertStructuredFieldsRedacted(generation);
        AssertArtifactsHideSecret(generation);
    }

    private static Agento11yClient NewClient(ExportCapture capture)
    {
        return new Agento11yClient(new Agento11yClientConfig
        {
            GenerationSanitizer = SecretRedactionSanitizer.Create(),
            GenerationExport = new GenerationExportConfig
            {
                Protocol = GenerationExportProtocol.Http,
                Endpoint = $"http://127.0.0.1:{capture.Port}/api/v1/generations:export",
                BatchSize = 10,
                QueueSize = 10,
                FlushInterval = TimeSpan.FromHours(1),
                MaxRetries = 0,
            },
        });
    }

    private static JsonElement ReadExportedGeneration(ExportCapture capture)
    {
        var body = Assert.Single(capture.Bodies);
        using var document = JsonDocument.Parse(body);
        var generations = RequireProperty(document.RootElement, "generations", "Generations");
        return Assert.Single(generations.EnumerateArray()).Clone();
    }

    private static void AssertStructuredFieldsRedacted(JsonElement generation)
    {
        var systemPrompt = RequireProperty(generation, "systemPrompt", "system_prompt").GetString() ?? string.Empty;
        Assert.Contains("Follow", systemPrompt);
        Assert.DoesNotContain(SecretPlaceholder, systemPrompt);

        var captureMode = MetadataString(generation, "agento11y.sdk.content_capture_mode");
        Assert.NotEqual("metadata_only", captureMode);

        var sawToolResult = false;
        foreach (var content in StructuredStrings(generation))
        {
            if (content.Contains("prefix", StringComparison.Ordinal))
            {
                sawToolResult = true;
            }

            Assert.DoesNotContain(SecretPlaceholder, content);
        }

        Assert.True(sawToolResult);
    }

    private static void AssertArtifactsHideSecret(JsonElement generation)
    {
        var artifacts = RequireProperty(generation, "rawArtifacts", "raw_artifacts");
        Assert.NotEmpty(artifacts.EnumerateArray());
        foreach (var artifact in artifacts.EnumerateArray())
        {
            var encoded = RequireProperty(artifact, "payload").GetString() ?? string.Empty;
            var payload = Convert.FromBase64String(encoded);
            var name = artifact.TryGetProperty("name", out var nameElement)
                ? nameElement.GetString()
                : string.Empty;
            Assert.False(PayloadContainsSecret(payload, SecretPlaceholder), name);
        }
    }

    private static IEnumerable<string> StructuredStrings(JsonElement generation)
    {
        foreach (var property in generation.EnumerateObject())
        {
            if (property.Name is "rawArtifacts" or "raw_artifacts")
            {
                continue;
            }

            foreach (var value in Strings(property.Value))
            {
                yield return value;
            }
        }
    }

    private static IEnumerable<string> Strings(JsonElement element)
    {
        switch (element.ValueKind)
        {
            case JsonValueKind.String:
                var value = element.GetString();
                if (!string.IsNullOrEmpty(value))
                {
                    yield return value;
                }

                break;
            case JsonValueKind.Object:
                foreach (var property in element.EnumerateObject())
                {
                    foreach (var nested in Strings(property.Value))
                    {
                        yield return nested;
                    }
                }

                break;
            case JsonValueKind.Array:
                foreach (var item in element.EnumerateArray())
                {
                    foreach (var nested in Strings(item))
                    {
                        yield return nested;
                    }
                }

                break;
        }
    }

    private static string MetadataString(JsonElement generation, string key)
    {
        if (!generation.TryGetProperty("metadata", out var metadata))
        {
            return string.Empty;
        }

        if (metadata.TryGetProperty(key, out var value) && value.ValueKind == JsonValueKind.String)
        {
            return value.GetString() ?? string.Empty;
        }

        return string.Empty;
    }

    private static JsonElement RequireProperty(JsonElement element, params string[] names)
    {
        foreach (var name in names)
        {
            if (element.TryGetProperty(name, out var value))
            {
                return value;
            }
        }

        throw new Xunit.Sdk.XunitException("missing " + string.Join(" or ", names));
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
                    if (PayloadContainsSecret(Convert.FromBase64String(value), secret, depth + 1))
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

    private sealed class ExportCapture : IDisposable
    {
        private readonly HttpListener _listener;
        private readonly CancellationTokenSource _cts = new();
        private readonly Task _loop;

        public int Port { get; }

        public List<byte[]> Bodies { get; } = [];

        public ExportCapture()
        {
            var tcp = new System.Net.Sockets.TcpListener(IPAddress.Loopback, 0);
            tcp.Start();
            Port = ((IPEndPoint)tcp.LocalEndpoint).Port;
            tcp.Stop();

            _listener = new HttpListener();
            _listener.Prefixes.Add($"http://127.0.0.1:{Port}/");
            _listener.Start();
            _loop = Task.Run(ListenAsync);
        }

        private async Task ListenAsync()
        {
            while (!_cts.IsCancellationRequested)
            {
                HttpListenerContext context;
                try
                {
                    context = await _listener.GetContextAsync().ConfigureAwait(false);
                }
                catch (Exception) when (_cts.IsCancellationRequested)
                {
                    break;
                }

                try
                {
                    using var stream = new MemoryStream();
                    await context.Request.InputStream.CopyToAsync(stream).ConfigureAwait(false);
                    lock (Bodies)
                    {
                        Bodies.Add(stream.ToArray());
                    }

                    var response = "{}"u8.ToArray();
                    context.Response.StatusCode = 200;
                    context.Response.ContentType = "application/json";
                    await context.Response.OutputStream.WriteAsync(response).ConfigureAwait(false);
                }
                finally
                {
                    context.Response.Close();
                }
            }
        }

        public void Dispose()
        {
            _cts.Cancel();
            _listener.Stop();
            _listener.Close();
            try
            {
                _loop.Wait(TimeSpan.FromSeconds(2));
            }
            catch (Exception)
            {
                // The listener is shutting down.
            }
        }
    }
}

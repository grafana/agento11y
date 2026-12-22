using System.Net;
using System.Text;
using System.Text.Json;
using Anthropic.Models.Messages;
using Xunit;
using AnthropicMessage = Anthropic.Models.Messages.Message;

namespace Grafana.Agento11y.Anthropic.Tests;

/// <summary>
/// Messages with raw artifacts enabled, secret redaction on, and the client
/// left on its default capture mode. Exported artifact bytes must not still
/// carry a prompt or tool payload the sanitizer removed.
/// </summary>
public sealed class ArtifactRedactionExportTests
{
    // Obvious stand-in. The redactor matches the surrounding key, not this word.
    private const string SecretPlaceholder = "PLACEHOLDER";

    [Fact]
    public async Task Message_WithRawArtifacts_DoesNotExportRedactedPromptOrToolPayload()
    {
        var systemPrompt = "Follow API_KEY=" + SecretPlaceholder + " exactly";
        var request = new MessageCreateParams
        {
            MaxTokens = 32,
            Model = Model.ClaudeSonnet4_5,
            System = systemPrompt,
            Messages =
            [
                new MessageParam
                {
                    Role = Role.User,
                    Content = "hello",
                },
            ],
        };
        var response = new AnthropicMessage
        {
            Container = default!,
            ID = "msg_artifact_redaction",
            Content =
            [
                new TextBlock
                {
                    Text = "done",
                    Citations = null,
                    Type = JsonSerializer.SerializeToElement("text"),
                },
            ],
            Model = Model.ClaudeSonnet4_5,
            StopReason = StopReason.EndTurn,
            StopSequence = null,
            Usage = new Usage
            {
                InputTokens = 1,
                OutputTokens = 1,
                CacheReadInputTokens = 0,
                CacheCreationInputTokens = 0,
                InferenceGeo = "us",
                CacheCreation = null,
                ServerToolUse = null,
                ServiceTier = null,
            },
        };

        using var capture = new ExportCapture();
        await using var client = NewClient(capture);
        await AnthropicRecorder.MessageAsync(
            client,
            request,
            (_, _) => Task.FromResult(response),
            new AnthropicAgento11yOptions { ModelName = "claude-sonnet-4-5" }.WithRawArtifacts(),
            TestContext.Current.CancellationToken
        );
        await client.FlushAsync(TestContext.Current.CancellationToken);

        var generation = ReadExportedGeneration(capture);
        var exportedSystemPrompt = RequireProperty(generation, "systemPrompt", "system_prompt").GetString() ?? string.Empty;
        Assert.Contains("Follow", exportedSystemPrompt);
        Assert.DoesNotContain(SecretPlaceholder, exportedSystemPrompt);

        var captureMode = MetadataString(generation, "agento11y.sdk.content_capture_mode");
        Assert.NotEqual("metadata_only", captureMode);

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
        var generations = RequireProperty(document.RootElement.Clone(), "generations", "Generations");
        return Assert.Single(generations.EnumerateArray()).Clone();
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

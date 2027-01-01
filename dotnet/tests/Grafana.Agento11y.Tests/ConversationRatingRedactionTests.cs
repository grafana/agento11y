using System.Text;
using System.Text.Json;
using Xunit;

namespace Grafana.Agento11y.Tests;

/// <summary>
/// Conversation ratings are telemetry. With the built-in secret sanitizer
/// installed, a comment that contains a recognized secret must not be posted
/// to the helper API in recoverable form. Metadata-only already drops the
/// comment; every other capture mode still sends it.
/// </summary>
public sealed class ConversationRatingRedactionTests
{
    // Stand-in for a tier-1 secret shape the built-in redactor already matches.
    // Not a credential.
    private static string PlaceholderSecret() => "glc_" + new string('x', 24);

    [Theory]
    [InlineData(ContentCaptureMode.Default)]
    [InlineData(ContentCaptureMode.NoToolContent)]
    [InlineData(ContentCaptureMode.Full)]
    [InlineData(ContentCaptureMode.FullWithMetadataSpans)]
    public async Task SubmitConversationRatingAsync_SanitizedClient_DoesNotUploadSecretInComment(
        ContentCaptureMode mode
    )
    {
        var placeholder = PlaceholderSecret();
        var comment = "copied from the tool result " + placeholder;
        AssertSanitizerRecognizes(comment, placeholder);

        await using var client = CreateSanitizedClient(mode, out var server);
        using (server)
        {
            await AssertGenerationExportDropsSecret(client, placeholder);
            var body = await SubmitRatingAsync(client, server, comment, metadata: null);
            AssertPostedRatingOmitsSecret(body, placeholder);
        }
    }

    [Fact]
    public async Task SubmitConversationRatingAsync_MetadataOnly_DoesNotUploadSecretInComment()
    {
        var placeholder = PlaceholderSecret();
        var comment = "copied from the tool result " + placeholder;

        await using var client = CreateSanitizedClient(ContentCaptureMode.MetadataOnly, out var server);
        using (server)
        {
            var body = await SubmitRatingAsync(client, server, comment, metadata: null);
            AssertPostedRatingOmitsSecret(body, placeholder);
        }
    }

    [Fact]
    public async Task SubmitConversationRatingAsync_ResolverSendsComment_DoesNotUploadSecret()
    {
        // Client capture would drop the comment. The per-call resolver selects
        // a mode that still sends it, which is the mode the request must honor.
        var placeholder = PlaceholderSecret();
        var comment = "copied from the tool result " + placeholder;
        AssertSanitizerRecognizes(comment, placeholder);

        await using var client = CreateSanitizedClient(
            ContentCaptureMode.MetadataOnly,
            out var server,
            metadata => metadata != null && metadata.ContainsKey("send-comment")
                ? ContentCaptureMode.Full
                : ContentCaptureMode.MetadataOnly
        );
        using (server)
        {
            var metadata = new Dictionary<string, object?>(StringComparer.Ordinal)
            {
                ["send-comment"] = true,
            };
            var body = await SubmitRatingAsync(client, server, comment, metadata);
            AssertPostedRatingOmitsSecret(body, placeholder);
        }
    }

    [Fact]
    public async Task SubmitConversationRatingAsync_ResolverStripsComment_DoesNotUploadSecret()
    {
        var placeholder = PlaceholderSecret();
        var comment = "copied from the tool result " + placeholder;

        await using var client = CreateSanitizedClient(
            ContentCaptureMode.Full,
            out var server,
            _ => ContentCaptureMode.MetadataOnly
        );
        using (server)
        {
            var body = await SubmitRatingAsync(client, server, comment, metadata: null);
            AssertPostedRatingOmitsSecret(body, placeholder);
        }
    }

    private static void AssertSanitizerRecognizes(string comment, string placeholder)
    {
        var recognized = SecretRedactionSanitizer.RedactFull(comment, includeEmail: false);
        Assert.DoesNotContain(placeholder, recognized);
    }

    private static async Task AssertGenerationExportDropsSecret(Agento11yClient client, string placeholder)
    {
        var recorder = client.StartGeneration(new GenerationStart
        {
            Id = "gen-rating-redaction",
            Model = new ModelRef { Provider = "openai", Name = "gpt-5" },
        });
        recorder.SetResult(new Generation
        {
            Output = { Message.AssistantTextMessage("assistant saw " + placeholder) },
            Usage = new TokenUsage { InputTokens = 1, OutputTokens = 1 },
        });
        recorder.End();

        var exported = recorder.LastGeneration?.Output.FirstOrDefault()?.Parts.FirstOrDefault()?.Text ?? string.Empty;
        Assert.DoesNotContain(placeholder, exported);
    }

    private static void AssertPostedRatingOmitsSecret(string body, string placeholder)
    {
        Assert.DoesNotContain(placeholder, body);
        using var document = JsonDocument.Parse(body);
        if (document.RootElement.TryGetProperty("comment", out var comment))
        {
            Assert.DoesNotContain(placeholder, comment.GetString() ?? string.Empty);
        }
    }

    private static async Task<string> SubmitRatingAsync(
        Agento11yClient client,
        RatingCaptureServer server,
        string comment,
        IDictionary<string, object?>? metadata
    )
    {
        var request = new SubmitConversationRatingRequest
        {
            RatingId = "rat-1",
            Rating = ConversationRatingValue.Bad,
            Comment = comment,
        };
        if (metadata != null)
        {
            request.Metadata = new Dictionary<string, object?>(metadata, StringComparer.Ordinal);
        }

        await client.SubmitConversationRatingAsync(
            "conv-rating",
            request,
            TestContext.Current.CancellationToken
        );

        Assert.True(server.Requests.TryDequeue(out var captured));
        Assert.EndsWith("/ratings", captured.Path, StringComparison.Ordinal);
        return Encoding.UTF8.GetString(captured.Body);
    }

    private static Agento11yClient CreateSanitizedClient(
        ContentCaptureMode mode,
        out RatingCaptureServer server,
        Func<IReadOnlyDictionary<string, object?>?, ContentCaptureMode>? resolver = null
    )
    {
        var captured = new RatingCaptureServer((_, _, _) =>
            (
                200,
                "application/json",
                Encoding.UTF8.GetBytes(
                    """
                    {
                      "rating":{
                        "rating_id":"rat-1",
                        "conversation_id":"conv-rating",
                        "rating":"CONVERSATION_RATING_VALUE_BAD",
                        "created_at":"2026-02-13T12:00:00Z"
                      },
                      "summary":{
                        "total_count":1,
                        "good_count":0,
                        "bad_count":1,
                        "latest_rating":"CONVERSATION_RATING_VALUE_BAD",
                        "latest_rated_at":"2026-02-13T12:00:00Z",
                        "has_bad_rating":true
                      }
                    }
                    """
                )
            )
        );
        server = captured;
        return new Agento11yClient(new Agento11yClientConfig
        {
            ContentCapture = mode,
            ContentCaptureResolver = resolver,
            GenerationSanitizer = SecretRedactionSanitizer.Create(),
            Api = new ApiConfig
            {
                Endpoint = $"http://127.0.0.1:{captured.Port}",
            },
            GenerationExport = new GenerationExportConfig
            {
                Protocol = GenerationExportProtocol.None,
                BatchSize = 1,
                FlushInterval = TimeSpan.FromMinutes(10),
                MaxRetries = 0,
            },
        });
    }
}

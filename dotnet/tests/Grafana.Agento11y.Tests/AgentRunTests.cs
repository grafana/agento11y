using System.Collections.Concurrent;
using System.Diagnostics;
using System.Text.Json;
using Xunit;

namespace Grafana.Agento11y.Tests;

public sealed class AgentRunTests
{
    private sealed class Harness : IAsyncDisposable
    {
        private readonly ActivityListener _listener;

        public Agento11yClient Client { get; }
        public ConcurrentQueue<Activity> Spans { get; } = new();

        public Harness(Action<Agento11yClientConfig>? configure = null)
        {
            _listener = new ActivityListener
            {
                ShouldListenTo = source => source.Name == "github.com/grafana/sigil/sdks/dotnet",
                Sample = static (ref _) => ActivitySamplingResult.AllDataAndRecorded,
                ActivityStopped = activity => Spans.Enqueue(activity),
            };
            ActivitySource.AddActivityListener(_listener);
            var config = TestHelpers.TestConfig(new CapturingGenerationExporter());
            configure?.Invoke(config);
            Client = new Agento11yClient(config);
        }

        public async ValueTask DisposeAsync()
        {
            await Client.ShutdownAsync();
            _listener.Dispose();
        }
    }

    private static JsonElement LoadFixture()
    {
        var directory = new DirectoryInfo(AppContext.BaseDirectory);
        while (directory != null)
        {
            var path = Path.Combine(directory.FullName, "conformance", "agent-runs", "cases.json");
            if (File.Exists(path))
            {
                using var document = JsonDocument.Parse(File.ReadAllText(path));
                var root = document.RootElement.Clone();
                Assert.Equal(1, root.GetProperty("version").GetInt32());
                return root;
            }
            directory = directory.Parent;
        }
        throw new FileNotFoundException("conformance/agent-runs/cases.json not found");
    }

    public static IEnumerable<object[]> Cases()
    {
        foreach (var testCase in LoadFixture().GetProperty("cases").EnumerateArray())
        {
            yield return new object[] { testCase.GetProperty("id").GetString()! };
        }
    }

    private static string StartField(JsonElement start, string name) =>
        start.TryGetProperty(name, out var value) ? value.GetString() ?? string.Empty : string.Empty;

    private static Dictionary<string, string> Tags(Activity activity) =>
        activity.TagObjects.ToDictionary(tag => tag.Key, tag => Convert.ToString(tag.Value, System.Globalization.CultureInfo.InvariantCulture) ?? string.Empty, StringComparer.Ordinal);

    [Theory]
    [MemberData(nameof(Cases))]
    public async Task AgentRunContract(string id)
    {
        var fixture = LoadFixture();
        var testCase = fixture.GetProperty("cases").EnumerateArray().Single(c => c.GetProperty("id").GetString() == id);
        var start = testCase.GetProperty("start");

        await using var harness = new Harness();
        var recorder = harness.Client.StartAgentRun(new AgentRunStart
        {
            AgentName = StartField(start, "agent_name"),
            AgentVersion = StartField(start, "agent_version"),
            ConversationId = StartField(start, "conversation_id"),
        });
        var hasError = testCase.TryGetProperty("error", out var error);
        if (hasError)
        {
            recorder.SetCallError(new InvalidOperationException(error.GetString()));
        }
        if (testCase.TryGetProperty("paused_seconds", out var pausedSeconds))
        {
            recorder.SetPausedDuration(TimeSpan.FromSeconds(pausedSeconds.GetDouble()));
        }
        recorder.End();

        var span = Assert.Single(harness.Spans);
        Assert.Equal(testCase.GetProperty("span_name").GetString(), span.DisplayName);
        Assert.Equal(ActivityKind.Internal, span.Kind);
        if (testCase.GetProperty("status").GetString() == "ERROR")
        {
            Assert.Equal(ActivityStatusCode.Error, span.Status);
            Assert.Equal(testCase.GetProperty("status_description").GetString(), span.StatusDescription);
        }
        else
        {
            Assert.Equal(ActivityStatusCode.Ok, span.Status);
        }

        var tags = Tags(span);
        Assert.True(tags.Remove("agento11y.sdk.name", out var sdkName));
        Assert.Equal("sdk-dotnet", sdkName);
        var expected = testCase.GetProperty("attributes").EnumerateObject()
            .ToDictionary(property => property.Name, property => property.Value.GetString()!, StringComparer.Ordinal);
        Assert.Equal(expected.OrderBy(pair => pair.Key, StringComparer.Ordinal), tags.OrderBy(pair => pair.Key, StringComparer.Ordinal));
        foreach (var key in fixture.GetProperty("forbidden_attributes").EnumerateArray())
        {
            Assert.False(tags.ContainsKey(key.GetString()!), $"{key.GetString()} must not be set");
        }
        if (hasError)
        {
            Assert.Empty(span.Events);
            Assert.DoesNotContain(tags.Values, value => value.Contains(error.GetString()!, StringComparison.Ordinal));
        }
    }

    [Fact]
    public async Task RunIsTheParentOfItsGenerationsAndToolsAndRestoresContext()
    {
        await using var harness = new Harness();
        var run = harness.Client.StartAgentRun(new AgentRunStart
        {
            AgentName = "GDPAgent",
            AgentVersion = "1.2.0",
            ConversationId = "conv-1",
        });
        harness.Client.StartGeneration(new GenerationStart { Model = new ModelRef { Provider = "openai", Name = "gpt-5" } }).End();
        harness.Client.StartToolExecution(new ToolExecutionStart { ToolName = "search" }).End();
        run.End();

        Assert.Null(Agento11yContext.AgentNameFromContext());
        Assert.Null(Agento11yContext.ConversationIdFromContext());

        var byOperation = harness.Spans.ToDictionary(span => Tags(span)["gen_ai.operation.name"], StringComparer.Ordinal);
        var runSpan = byOperation["invoke_agent"];
        foreach (var operation in new[] { "generateText", "execute_tool" })
        {
            var child = byOperation[operation];
            Assert.Equal(runSpan.SpanId, child.ParentSpanId);
            var tags = Tags(child);
            Assert.Equal("GDPAgent", tags["gen_ai.agent.name"]);
            Assert.Equal("1.2.0", tags["gen_ai.agent.version"]);
            Assert.Equal("conv-1", tags["gen_ai.conversation.id"]);
        }
    }

    [Fact]
    public async Task RunReadsIdentityFromContextThenClient()
    {
        await using var harness = new Harness(config =>
        {
            config.AgentName = "client-agent";
            config.AgentVersion = "client-version";
        });
        using (Agento11yContext.WithAgentName("context-agent"))
        using (Agento11yContext.WithConversationId("conv-ctx"))
        {
            harness.Client.StartAgentRun().End();
        }
        harness.Client.StartAgentRun(new AgentRunStart()).End();

        var spans = harness.Spans.ToArray();
        var first = Tags(spans[0]);
        var second = Tags(spans[1]);
        Assert.Equal("context-agent", first["gen_ai.agent.name"]);
        Assert.Equal("client-version", first["gen_ai.agent.version"]);
        Assert.Equal("conv-ctx", first["gen_ai.conversation.id"]);
        Assert.Equal("client-agent", second["gen_ai.agent.name"]);
        Assert.False(second.ContainsKey("gen_ai.conversation.id"));
    }

    [Fact]
    public async Task EndIsIdempotentAndCarriesClientTags()
    {
        await using var harness = new Harness(config => config.Tags = new Dictionary<string, string> { ["team"] = "obs" });
        using (var run = harness.Client.StartAgentRun(new AgentRunStart { AgentName = "planner" }))
        {
            run.End();
        }

        var span = Assert.Single(harness.Spans);
        Assert.Equal("obs", Tags(span)["agento11y.tag.team"]);
    }

    [Theory]
    [InlineData(-1, null)]
    [InlineData(0, null)]
    [InlineData(90_000, 90.0)]
    public async Task PausedDurationKeepsTheRealStart(int pausedMilliseconds, double? wantSeconds)
    {
        var startedAt = new DateTimeOffset(2026, 1, 2, 3, 4, 5, TimeSpan.Zero);
        await using var harness = new Harness();
        var recorder = harness.Client.StartAgentRun(new AgentRunStart { AgentName = "planner", StartedAt = startedAt });
        recorder.SetPausedDuration(TimeSpan.FromMilliseconds(pausedMilliseconds));
        recorder.End();

        var span = Assert.Single(harness.Spans);
        Assert.Equal(startedAt.UtcDateTime, span.StartTimeUtc);
        Assert.Equal(wantSeconds, span.GetTagItem("agento11y.agent_run.paused_duration") as double?);
    }
}

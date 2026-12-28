using System.IO.Compression;
using System.Net;
using System.Net.Sockets;
using OpenTelemetry;
using OpenTelemetry.Exporter;
using OpenTelemetry.Trace;
using Xunit;
using TraceProto = OpenTelemetry.Proto.Trace.V1;

namespace Grafana.Agento11y.Tests;

/// <summary>
/// Secret redaction configured on the client must cover tool and embedding
/// spans, which the OpenTelemetry exporter ships as trace data. These tests
/// fail while that text is copied onto the span without redaction.
/// </summary>
public sealed class SpanSecretRedactionTests
{
    // Obvious placeholder shaped like the grafana-cloud-token tier-1 pattern.
    // It is not a credential.
    private const string SecretPlaceholder = "glc_placeholderplaceholder";

    [Fact]
    public async Task ConfiguredSecretRedaction_DoesNotExportThePlaceholderOnToolOrEmbeddingSpans()
    {
        var spans = await ExportSurfaces(SecretRedactionSanitizer.Create());
        AssertNoPlaceholder(spans);
    }

    [Fact]
    public async Task FailedSecretRedaction_DoesNotExportThePlaceholderOnToolOrEmbeddingSpans()
    {
        var spans = await ExportSurfaces(_ => throw new InvalidOperationException("redaction failed"));
        AssertNoPlaceholder(spans);
    }

    private static async Task<IReadOnlyList<TraceProto.Span>> ExportSurfaces(GenerationSanitizer sanitizer)
    {
        using var capture = new LocalOtlpTraceCapture();
        using var provider = capture.BuildTracerProvider();

        var defaultConfig = TestHelpers.TestConfig(new CapturingGenerationExporter());
        defaultConfig.GenerationSanitizer = sanitizer;
        await using (var client = new Agento11yClient(defaultConfig))
        {
            var toolError = client.StartToolExecution(new ToolExecutionStart
            {
                ToolName = "lookup",
            });
            toolError.SetExecutionError(new InvalidOperationException("tool failed " + SecretPlaceholder));
            toolError.End();

#pragma warning disable CS0618 // IncludeContent is obsolete
            var toolContent = client.StartToolExecution(new ToolExecutionStart
            {
                ToolName = "search",
                IncludeContent = true,
            });
#pragma warning restore CS0618
            toolContent.SetResult(new ToolExecutionEnd
            {
                Arguments = new Dictionary<string, object?> { ["query"] = SecretPlaceholder },
                Result = "found " + SecretPlaceholder,
            });
            toolContent.End();

            var embeddingError = client.StartEmbedding(new EmbeddingStart
            {
                Model = new ModelRef { Provider = "openai", Name = "text-embedding-3-small" },
            });
            embeddingError.SetCallError(new InvalidOperationException("embed failed " + SecretPlaceholder));
            embeddingError.SetResult(new EmbeddingResult { InputCount = 1 });
            embeddingError.End();

            await client.ShutdownAsync(TestContext.Current.CancellationToken);
        }

        var fullConfig = TestHelpers.TestConfig(new CapturingGenerationExporter());
        fullConfig.GenerationSanitizer = sanitizer;
        fullConfig.ContentCapture = ContentCaptureMode.Full;
        await using (var client = new Agento11yClient(fullConfig))
        {
            var toolContent = client.StartToolExecution(new ToolExecutionStart
            {
                ToolName = "fetch",
            });
            toolContent.SetResult(new ToolExecutionEnd
            {
                Arguments = new Dictionary<string, object?> { ["query"] = SecretPlaceholder },
                Result = "fetched " + SecretPlaceholder,
            });
            toolContent.End();

            await client.ShutdownAsync(TestContext.Current.CancellationToken);
        }

        var embeddingConfig = TestHelpers.TestConfig(new CapturingGenerationExporter());
        embeddingConfig.GenerationSanitizer = sanitizer;
        embeddingConfig.EmbeddingCapture = new EmbeddingCaptureConfig { CaptureInput = true };
        await using (var client = new Agento11yClient(embeddingConfig))
        {
            var embedding = client.StartEmbedding(new EmbeddingStart
            {
                Model = new ModelRef { Provider = "openai", Name = "text-embedding-3-large" },
            });
            embedding.SetResult(new EmbeddingResult
            {
                InputCount = 1,
                InputTexts = ["embed " + SecretPlaceholder],
            });
            embedding.End();

            await client.ShutdownAsync(TestContext.Current.CancellationToken);
        }

        Assert.True(provider.ForceFlush(10_000));
        return capture.Spans();
    }

    private static readonly string[] ExportedSurfaceNames =
    [
        "execute_tool lookup",
        "execute_tool search",
        "execute_tool fetch",
        "embeddings text-embedding-3-small",
        "embeddings text-embedding-3-large",
    ];

    private static void AssertNoPlaceholder(IReadOnlyList<TraceProto.Span> spans)
    {
        var leaks = new List<string>();
        foreach (var spanName in ExportedSurfaceNames)
        {
            var span = spans.FirstOrDefault(candidate => candidate.Name == spanName);
            if (span == null)
            {
                leaks.Add(spanName + " missing");
                continue;
            }

            if (ExportedSpanText(span).Contains(SecretPlaceholder, StringComparison.Ordinal))
            {
                leaks.Add(spanName);
            }

            if (spanName is "execute_tool lookup" or "embeddings text-embedding-3-small")
            {
                if (span.Status.Code != TraceProto.Status.Types.StatusCode.Error)
                {
                    leaks.Add(spanName + " status");
                }
                else if ((span.Status.Message ?? string.Empty).Contains(SecretPlaceholder, StringComparison.Ordinal))
                {
                    leaks.Add(spanName + " status");
                }
            }
        }

        Assert.True(leaks.Count == 0, "placeholder reached the exported span: " + string.Join(", ", leaks));
    }

    private static string ExportedSpanText(TraceProto.Span span)
    {
        var parts = new List<string> { span.Name, span.Status?.Message ?? string.Empty };
        foreach (var attribute in span.Attributes)
        {
            parts.Add(attribute.Key);
            parts.Add(AnyValueText(attribute.Value));
        }

        foreach (var spanEvent in span.Events)
        {
            parts.Add(spanEvent.Name);
            foreach (var attribute in spanEvent.Attributes)
            {
                parts.Add(attribute.Key);
                parts.Add(AnyValueText(attribute.Value));
            }
        }

        return string.Join("\n", parts);
    }

    private static string AnyValueText(OpenTelemetry.Proto.Common.V1.AnyValue? value)
    {
        if (value == null)
        {
            return string.Empty;
        }

        return value.ValueCase switch
        {
            OpenTelemetry.Proto.Common.V1.AnyValue.ValueOneofCase.StringValue => value.StringValue,
            OpenTelemetry.Proto.Common.V1.AnyValue.ValueOneofCase.ArrayValue => string.Join(
                "\n",
                value.ArrayValue.Values.Select(AnyValueText)),
            OpenTelemetry.Proto.Common.V1.AnyValue.ValueOneofCase.KvlistValue => string.Join(
                "\n",
                value.KvlistValue.Values.Select(entry => entry.Key + "\n" + AnyValueText(entry.Value))),
            OpenTelemetry.Proto.Common.V1.AnyValue.ValueOneofCase.BytesValue => value.BytesValue.ToStringUtf8(),
            _ => string.Empty,
        };
    }

    private sealed class LocalOtlpTraceCapture : IDisposable
    {
        private readonly HttpListener _listener = new();
        private readonly CancellationTokenSource _stop = new();
        private readonly List<OpenTelemetry.Proto.Collector.Trace.V1.ExportTraceServiceRequest> _requests = [];
        private readonly Task _loop;

        public LocalOtlpTraceCapture()
        {
            var port = FreeTcpPort();
            Endpoint = new Uri($"http://127.0.0.1:{port}/v1/traces");
            _listener.Prefixes.Add($"http://127.0.0.1:{port}/");
            _listener.Start();
            _loop = Task.Run(ListenAsync);
        }

        public Uri Endpoint { get; }

        public TracerProvider BuildTracerProvider()
        {
            return Sdk.CreateTracerProviderBuilder()
                .SetSampler(new AlwaysOnSampler())
                .AddSource(Agento11yClient.InstrumentationName)
                .AddOtlpExporter(options =>
                {
                    options.Protocol = OtlpExportProtocol.HttpProtobuf;
                    options.Endpoint = Endpoint;
                    options.ExportProcessorType = ExportProcessorType.Simple;
                })
                .Build();
        }

        public IReadOnlyList<TraceProto.Span> Spans()
        {
            lock (_requests)
            {
                return _requests
                    .SelectMany(request => request.ResourceSpans)
                    .SelectMany(resource => resource.ScopeSpans)
                    .SelectMany(scope => scope.Spans)
                    .ToList();
            }
        }

        public void Dispose()
        {
            _stop.Cancel();
            _listener.Stop();
            _listener.Close();
            try
            {
                _loop.Wait(TimeSpan.FromSeconds(2));
            }
            catch (AggregateException)
            {
            }

            _stop.Dispose();
        }

        private async Task ListenAsync()
        {
            while (!_stop.IsCancellationRequested)
            {
                HttpListenerContext context;
                try
                {
                    context = await _listener.GetContextAsync();
                }
                catch (Exception) when (_stop.IsCancellationRequested || !_listener.IsListening)
                {
                    break;
                }

                try
                {
                    var body = await ReadBodyAsync(context.Request);
                    var request = OpenTelemetry.Proto.Collector.Trace.V1.ExportTraceServiceRequest.Parser.ParseFrom(body);
                    lock (_requests)
                    {
                        _requests.Add(request);
                    }

                    context.Response.StatusCode = (int)HttpStatusCode.OK;
                }
                catch
                {
                    context.Response.StatusCode = (int)HttpStatusCode.BadRequest;
                }
                finally
                {
                    context.Response.Close();
                }
            }
        }

        private static async Task<byte[]> ReadBodyAsync(HttpListenerRequest request)
        {
            using var buffer = new MemoryStream();
            await request.InputStream.CopyToAsync(buffer);
            var body = buffer.ToArray();
            if (!string.Equals(request.Headers["Content-Encoding"], "gzip", StringComparison.OrdinalIgnoreCase))
            {
                return body;
            }

            using var compressed = new MemoryStream(body);
            using var gzip = new GZipStream(compressed, CompressionMode.Decompress);
            using var decompressed = new MemoryStream();
            gzip.CopyTo(decompressed);
            return decompressed.ToArray();
        }

        private static int FreeTcpPort()
        {
            using var listener = new TcpListener(IPAddress.Loopback, 0);
            listener.Start();
            var port = ((IPEndPoint)listener.LocalEndpoint).Port;
            listener.Stop();
            return port;
        }
    }
}

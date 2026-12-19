using System.Diagnostics;
using System.Net;
using System.Net.Sockets;
using System.Text;
using Xunit;

namespace Grafana.Agento11y.Tests;

/// <summary>
/// A peer that can accept the SDK's HTTP export or rating connection must not be
/// able to force the hosting process to buffer an arbitrarily large response.
/// The generation request payload limit is the scale of a legitimate body; a
/// response many times larger has to be refused without allocating that body.
/// gRPC generation export is not covered: Grpc.Net.Client 2.76.0 defaults
/// <c>MaxReceiveMessageSize</c> to 4 MiB and <see cref="GrpcGenerationExporter"/>
/// does not raise it.
/// </summary>
public sealed class ExportResponseBoundsTests
{
    // Eight times the request payload limit is far past "on the order of" that
    // limit. Six times leaves room for a bounded read of about twice the limit
    // plus a UTF-16 copy of that prefix, and still rejects a full read.
    private const int OversizedMultiple = 8;
    private const int AllocationBudgetMultiple = 6;

    [Theory]
    [InlineData(200)]
    [InlineData(500)]
    public async Task HttpGenerationExport_DoesNotBufferOversizedLoopbackResponse(int statusCode)
    {
        var requestLimit = new GenerationExportConfig().PayloadMaxBytes;
        var offered = requestLimit * OversizedMultiple;
        var budget = (long)requestLimit * AllocationBudgetMultiple;

        var resolved = ConfigResolver.Resolve(
            new Agento11yClientConfig
            {
                GenerationExport = new GenerationExportConfig
                {
                    Protocol = GenerationExportProtocol.Http,
                },
            },
            static _ => null
        );
        Assert.Equal(GenerationExportProtocol.Http, resolved.GenerationExport.Protocol);
        Assert.Equal(EnvConfig.DefaultEndpoint, resolved.GenerationExport.Endpoint);
        Assert.Equal(TimeSpan.FromSeconds(30), resolved.GenerationExport.ExportTimeout);

        // Same default the unset endpoint resolves to: another local account can
        // bind it before a collector does. The client under test leaves the
        // endpoint empty and sets the HTTP protocol, matching that path.
        const int port = 4317;
        var small = await ExportGenerationAndMeasureAsync(statusCode, bodySize: 1, port);
        var large = await ExportGenerationAndMeasureAsync(statusCode, offered, port);

        Assert.True(large.SawRequest, "the HTTP exporter never posted to the squatted default export port");
        Assert.Equal("/api/v1/generations:export", large.Path);
        Assert.True(
            large.Allocated - small.Allocated < budget,
            $"status {statusCode}: buffering the {offered}-byte export response allocated {large.Allocated - small.Allocated} bytes "
            + $"above a {small.BodySize}-byte response (budget {budget}). "
            + $"The oversized read finished in {large.Elapsed.TotalSeconds:F2}s, inside the {resolved.GenerationExport.ExportTimeout.TotalSeconds:F0}s export timeout."
        );
    }

    [Theory]
    [InlineData(200)]
    [InlineData(500)]
    public async Task ConversationRating_DoesNotBufferOversizedLoopbackResponse(int statusCode)
    {
        var requestLimit = new GenerationExportConfig().PayloadMaxBytes;
        var offered = requestLimit * OversizedMultiple;
        var budget = (long)requestLimit * AllocationBudgetMultiple;

        var resolved = ConfigResolver.Resolve(new Agento11yClientConfig(), static _ => null);
        Assert.Equal("http://localhost:8080", resolved.Api.Endpoint);

        const int port = 8080;
        var small = await SubmitRatingAndMeasureAsync(statusCode, bodySize: 1, port);
        var large = await SubmitRatingAndMeasureAsync(statusCode, offered, port);

        Assert.True(large.SawRequest, "rating submission never posted to the default API port");
        Assert.Equal("/api/v1/conversations/conv-1/ratings", large.Path);
        Assert.True(
            large.Allocated - small.Allocated < budget,
            $"status {statusCode}: buffering the {offered}-byte rating response allocated {large.Allocated - small.Allocated} bytes "
            + $"above a {small.BodySize}-byte response (budget {budget}). "
            + $"The oversized read finished in {large.Elapsed.TotalSeconds:F2}s."
        );
    }

    private static async Task<ResponseRead> ExportGenerationAndMeasureAsync(int statusCode, int bodySize, int port)
    {
        var body = new byte[bodySize];
        body.AsSpan().Fill((byte)'x');

        using var server = new SquattedHttpServer(port, statusCode, body);
        var config = new Agento11yClientConfig
        {
            GenerationExport = new GenerationExportConfig
            {
                Protocol = GenerationExportProtocol.Http,
                BatchSize = 100,
                FlushInterval = TimeSpan.FromMinutes(10),
                MaxRetries = 0,
            },
        };

        await using var client = new Agento11yClient(config);
        var recorder = client.StartGeneration(TestHelpers.CreateSeedStart("gen-oversized-export"));
        recorder.SetResult(TestHelpers.CreateSeedResult("gen-oversized-export"));
        recorder.End();

        var allocated = await MeasureAsync(() => client.FlushAsync(TestContext.Current.CancellationToken));
        return new ResponseRead(server.SawRequest, server.Path, bodySize, allocated.Allocated, allocated.Elapsed);
    }

    private static async Task<ResponseRead> SubmitRatingAndMeasureAsync(int statusCode, int bodySize, int port)
    {
        var body = new byte[bodySize];
        body.AsSpan().Fill((byte)'x');

        using var server = new SquattedHttpServer(port, statusCode, body);
        var config = new Agento11yClientConfig
        {
            GenerationExport = new GenerationExportConfig
            {
                Protocol = GenerationExportProtocol.None,
                FlushInterval = TimeSpan.FromMinutes(10),
                MaxRetries = 0,
            },
        };

        await using var client = new Agento11yClient(config);
        var allocated = await MeasureAsync(() => client.SubmitConversationRatingAsync(
            "conv-1",
            new SubmitConversationRatingRequest
            {
                RatingId = "rat-1",
                Rating = ConversationRatingValue.Bad,
            },
            TestContext.Current.CancellationToken
        ));
        return new ResponseRead(server.SawRequest, server.Path, bodySize, allocated.Allocated, allocated.Elapsed);
    }

    private static async Task<(long Allocated, TimeSpan Elapsed)> MeasureAsync(Func<Task> operation)
    {
        var before = GC.GetTotalAllocatedBytes(precise: true);
        var started = Stopwatch.GetTimestamp();
        try
        {
            await operation().ConfigureAwait(false);
        }
        catch (Exception)
        {
            // An oversized body is not a successful export. The property under
            // test is that refusing it does not retain the attacker-sized body.
        }

        var elapsed = Stopwatch.GetElapsedTime(started);
        var allocated = GC.GetTotalAllocatedBytes(precise: true) - before;
        return (allocated, elapsed);
    }

    private readonly record struct ResponseRead(
        bool SawRequest,
        string? Path,
        int BodySize,
        long Allocated,
        TimeSpan Elapsed
    );

    /// <summary>
    /// Accepts HTTP/1.1 on loopback and answers with a fixed body. Listens on
    /// both IPv4 and IPv6 loopback because <c>localhost</c> resolves to either.
    /// </summary>
    private sealed class SquattedHttpServer : IDisposable
    {
        private readonly List<TcpListener> _listeners = [];
        private readonly CancellationTokenSource _cts = new();
        private readonly Task _loop;
        private readonly byte[] _body;
        private readonly byte[] _responseHead;

        public bool SawRequest { get; private set; }
        public string? Path { get; private set; }

        public SquattedHttpServer(int port, int statusCode, byte[] body)
        {
            _body = body;
            _responseHead = Encoding.ASCII.GetBytes(
                $"HTTP/1.1 {statusCode} {(statusCode == 200 ? "OK" : "Error")}\r\n"
                + "Content-Type: application/json\r\n"
                + $"Content-Length: {body.Length}\r\n"
                + "Connection: close\r\n"
                + "\r\n"
            );

            AddListener(new TcpListener(IPAddress.Loopback, port));
            try
            {
                var v6 = new TcpListener(IPAddress.IPv6Loopback, port);
                v6.Server.DualMode = false;
                AddListener(v6);
            }
            catch (SocketException)
            {
                // IPv6 loopback can be missing. The request assertion catches a
                // client that then has nowhere to connect.
            }

            if (_listeners.Count == 0)
            {
                throw new InvalidOperationException($"could not listen on loopback port {port}");
            }

            _loop = Task.WhenAll(_listeners.Select(AcceptLoopAsync));
        }

        private void AddListener(TcpListener listener)
        {
            listener.Start();
            _listeners.Add(listener);
        }

        private async Task AcceptLoopAsync(TcpListener listener)
        {
            while (!_cts.IsCancellationRequested)
            {
                TcpClient client;
                try
                {
                    client = await listener.AcceptTcpClientAsync(_cts.Token).ConfigureAwait(false);
                }
                catch (Exception) when (_cts.IsCancellationRequested)
                {
                    break;
                }

                try
                {
                    using (client)
                    await using (var stream = client.GetStream())
                    {
                        var header = await ReadHeaderAsync(stream).ConfigureAwait(false);
                        if (header == null)
                        {
                            continue;
                        }

                        var firstLine = header.Split("\r\n", 2)[0];
                        var parts = firstLine.Split(' ');
                        if (parts.Length >= 2)
                        {
                            Path = parts[1];
                        }

                        SawRequest = true;
                        await stream.WriteAsync(_responseHead).ConfigureAwait(false);
                        await stream.WriteAsync(_body).ConfigureAwait(false);
                        await stream.FlushAsync().ConfigureAwait(false);
                    }
                }
                catch (Exception)
                {
                    // The client may close once it stops reading.
                }
            }
        }

        private static async Task<string?> ReadHeaderAsync(NetworkStream stream)
        {
            using var buffer = new MemoryStream();
            var tmp = new byte[2048];
            while (buffer.Length < 1024 * 1024)
            {
                var read = await stream.ReadAsync(tmp).ConfigureAwait(false);
                if (read == 0)
                {
                    break;
                }

                buffer.Write(tmp, 0, read);
                var text = Encoding.ASCII.GetString(buffer.GetBuffer(), 0, (int)buffer.Length);
                var end = text.IndexOf("\r\n\r\n", StringComparison.Ordinal);
                if (end >= 0)
                {
                    return text[..end];
                }
            }

            return null;
        }

        public void Dispose()
        {
            _cts.Cancel();
            foreach (var listener in _listeners)
            {
                try
                {
                    listener.Stop();
                }
                catch (Exception)
                {
                    // Ignore shutdown exceptions.
                }
            }

            try
            {
                _loop.Wait(TimeSpan.FromSeconds(2));
            }
            catch (Exception)
            {
                // Ignore shutdown exceptions.
            }

            _cts.Dispose();
        }
    }
}

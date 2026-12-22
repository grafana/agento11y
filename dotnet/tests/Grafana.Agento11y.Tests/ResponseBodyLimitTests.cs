using System.Diagnostics;
using System.Globalization;
using System.Net;
using System.Net.Sockets;
using System.Text;
using Xunit;

namespace Grafana.Agento11y.Tests;

/// <summary>
/// A helper or export response may be at most <see cref="MaxResponseBytes"/> bytes.
/// Larger bodies must fail the call before the client buffers the rest: a peer that
/// sends one byte past the cap and then withholds the remainder must surface
/// "response body exceeds 2097152 bytes" well inside the HTTP timeout.
/// A body of exactly <see cref="MaxResponseBytes"/> stays valid.
/// </summary>
public sealed class ResponseBodyLimitTests
{
    internal const int MaxResponseBytes = 2 * 1024 * 1024;

    internal const string SizeLimitText = "response body exceeds 2097152 bytes";

    [Fact]
    public void ApiEndpoint_DefaultsToLocalhostHelper()
    {
        var resolved = ConfigResolver.Resolve(new Agento11yClientConfig());
        Assert.Equal("http://localhost:8080", resolved.Api.Endpoint);
    }

    [Fact]
    public async Task SubmitConversationRatingAsync_AcceptsResponseAtSizeCap()
    {
        var body = ValidRatingJson(MaxResponseBytes);
        Assert.Equal(MaxResponseBytes, body.Length);

        using var server = new RatingCaptureServer((_, _, _) => (200, "application/json", body));
        await using var client = NewRatingClient(server.Port);

        var response = await client.SubmitConversationRatingAsync(
            "conv-1",
            GoodRatingRequest(),
            TestContext.Current.CancellationToken
        );

        Assert.Equal("rat-1", response.Rating.RatingId);
        Assert.False(response.Summary.HasBadRating);
    }

    [Fact]
    public async Task SubmitConversationRatingAsync_RejectsOversizedChunkedResponse()
    {
        using var server = new ChunkedStallServer(200, MaxResponseBytes + (64 * 1024));
        await using var client = NewRatingClient(server.Port);

        await AssertSizeLimitAsync(() => client.SubmitConversationRatingAsync(
            "conv-1",
            GoodRatingRequest(),
            TestContext.Current.CancellationToken
        ));
    }

    [Fact]
    public async Task SubmitConversationRatingAsync_RejectsOversizedChunkedErrorResponse()
    {
        using var server = new ChunkedStallServer(500, MaxResponseBytes + (64 * 1024));
        await using var client = NewRatingClient(server.Port);

        await AssertSizeLimitAsync(() => client.SubmitConversationRatingAsync(
            "conv-1",
            GoodRatingRequest(),
            TestContext.Current.CancellationToken
        ));
    }

    [Fact]
    public async Task GenerationHttpTransport_RejectsOversizedChunkedResponse()
    {
        using var server = new ChunkedStallServer(200, MaxResponseBytes + (64 * 1024));
        var exporter = new HttpGenerationExporter(
            $"http://127.0.0.1:{server.Port}/api/v1/generations:export",
            new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase),
            TimeSpan.FromSeconds(10)
        );

        try
        {
            await AssertSizeLimitAsync(() => exporter.ExportGenerationsAsync(
                new ExportGenerationsRequest
                {
                    Generations = [TestHelpers.CreateSeedResult("gen-oversized-response")],
                },
                TestContext.Current.CancellationToken
            ));
        }
        finally
        {
            await exporter.ShutdownAsync(CancellationToken.None);
        }
    }

    private static async Task AssertSizeLimitAsync(Func<Task> call)
    {
        var stopwatch = Stopwatch.StartNew();
        Exception? error = null;
        try
        {
            await call().ConfigureAwait(false);
        }
        catch (Exception ex)
        {
            error = ex;
        }

        stopwatch.Stop();
        Assert.NotNull(error);
        Assert.True(
            stopwatch.Elapsed < TimeSpan.FromSeconds(3),
            $"oversized response was not rejected before the client read timed out, took {stopwatch.Elapsed}: {error}"
        );
        Assert.Contains(SizeLimitText, error.ToString(), StringComparison.Ordinal);
    }

    private static Agento11yClient NewRatingClient(int port)
    {
        return new Agento11yClient(new Agento11yClientConfig
        {
            Api = new ApiConfig
            {
                Endpoint = $"http://127.0.0.1:{port}",
            },
            GenerationExport = new GenerationExportConfig
            {
                Protocol = GenerationExportProtocol.Grpc,
                Endpoint = "localhost:4317",
                BatchSize = 1,
                FlushInterval = TimeSpan.FromMinutes(10),
                MaxRetries = 0,
            },
        });
    }

    private static SubmitConversationRatingRequest GoodRatingRequest()
    {
        return new SubmitConversationRatingRequest
        {
            RatingId = "rat-1",
            Rating = ConversationRatingValue.Good,
        };
    }

    internal static byte[] ValidRatingJson(int totalBytes)
    {
        const string Prefix =
            "{\"rating\":{\"rating_id\":\"rat-1\",\"conversation_id\":\"conv-1\",\"rating\":\"CONVERSATION_RATING_VALUE_GOOD\",\"created_at\":\"2026-02-13T12:00:00Z\"},\"summary\":{\"total_count\":1,\"good_count\":1,\"bad_count\":0,\"latest_rating\":\"CONVERSATION_RATING_VALUE_GOOD\",\"latest_rated_at\":\"2026-02-13T12:00:00Z\",\"has_bad_rating\":false},\"pad\":\"";
        const string Suffix = "\"}";
        var pad = totalBytes - Encoding.UTF8.GetByteCount(Prefix) - Encoding.UTF8.GetByteCount(Suffix);
        if (pad < 0)
        {
            throw new InvalidOperationException($"rating fixture prefix exceeds {totalBytes} bytes");
        }

        var json = new StringBuilder(Prefix.Length + pad + Suffix.Length);
        json.Append(Prefix);
        json.Append('x', pad);
        json.Append(Suffix);
        return Encoding.UTF8.GetBytes(json.ToString());
    }
}

/// <summary>
/// Speaks one HTTP/1.1 request, answers with a single chunked body, and then
/// holds the connection open. A client that keeps reading until EOF waits here
/// until its own timeout. A client that stops at the size cap returns immediately.
/// </summary>
internal sealed class ChunkedStallServer : IDisposable
{
    private readonly TcpListener _listener;
    private readonly CancellationTokenSource _cts = new();
    private readonly Task _loop;
    private TcpClient? _client;

    public int Port { get; }

    public ChunkedStallServer(int statusCode, int bytesBeforeStall)
    {
        _listener = new TcpListener(IPAddress.Loopback, 0);
        _listener.Start();
        Port = ((IPEndPoint)_listener.LocalEndpoint).Port;
        _loop = Task.Run(() => Serve(statusCode, bytesBeforeStall));
    }

    public void Dispose()
    {
        _cts.Cancel();
        _listener.Stop();
        try
        {
            _client?.Close();
        }
        catch (ObjectDisposedException)
        {
            // The accept loop already closed it.
        }

        try
        {
            _loop.Wait(TimeSpan.FromSeconds(5));
        }
        catch (AggregateException)
        {
            // The accept loop ends when the listener closes.
        }
    }

    private void Serve(int statusCode, int bytesBeforeStall)
    {
        try
        {
            _client = _listener.AcceptTcpClient();
            _client.NoDelay = true;
            using var stream = _client.GetStream();
            stream.ReadTimeout = 5000;
            ReadHttpRequest(stream);

            var reason = statusCode == 200 ? "OK" : "Error";
            var header = Encoding.ASCII.GetBytes(
                $"HTTP/1.1 {statusCode.ToString(CultureInfo.InvariantCulture)} {reason}\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n"
            );
            stream.Write(header);

            var payload = new byte[bytesBeforeStall];
            Array.Fill(payload, (byte)'x');
            stream.Write(Encoding.ASCII.GetBytes(bytesBeforeStall.ToString("x", CultureInfo.InvariantCulture) + "\r\n"));
            stream.Write(payload);
            stream.Write(Encoding.ASCII.GetBytes("\r\n"));
            stream.Flush();

            while (!_cts.IsCancellationRequested)
            {
                Thread.Sleep(50);
            }
        }
        catch (Exception) when (_cts.IsCancellationRequested)
        {
            // Shutdown.
        }
        catch (IOException)
        {
            // The client closed the socket while the remainder was withheld.
        }
        catch (SocketException)
        {
            // The listener was stopped before a client arrived.
        }
    }

    private static void ReadHttpRequest(NetworkStream stream)
    {
        using var buffer = new MemoryStream();
        var chunk = new byte[4096];
        var headerLength = -1;
        while (headerLength < 0)
        {
            var read = stream.Read(chunk, 0, chunk.Length);
            if (read == 0)
            {
                throw new IOException("client closed before the request headers arrived");
            }

            buffer.Write(chunk, 0, read);
            headerLength = IndexOfHeaderEnd(buffer.GetBuffer(), (int)buffer.Length);
        }

        var headerText = Encoding.ASCII.GetString(buffer.GetBuffer(), 0, headerLength);
        var contentLength = 0;
        foreach (var line in headerText.Split("\r\n"))
        {
            if (line.StartsWith("Content-Length:", StringComparison.OrdinalIgnoreCase))
            {
                contentLength = int.Parse(line.AsSpan(line.IndexOf(':') + 1).Trim(), CultureInfo.InvariantCulture);
            }
        }

        var bodyReceived = (int)buffer.Length - (headerLength + 4);
        while (bodyReceived < contentLength)
        {
            var read = stream.Read(chunk, 0, Math.Min(chunk.Length, contentLength - bodyReceived));
            if (read == 0)
            {
                throw new IOException("client closed before the request body arrived");
            }

            bodyReceived += read;
        }
    }

    private static int IndexOfHeaderEnd(byte[] data, int length)
    {
        for (var i = 0; i + 3 < length; i++)
        {
            if (data[i] == '\r' && data[i + 1] == '\n' && data[i + 2] == '\r' && data[i + 3] == '\n')
            {
                return i;
            }
        }

        return -1;
    }
}

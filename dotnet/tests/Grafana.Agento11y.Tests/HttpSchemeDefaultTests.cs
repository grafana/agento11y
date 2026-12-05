using System.Net;
using System.Net.Sockets;
using System.Text;
using Xunit;

namespace Grafana.Agento11y.Tests;

/// <summary>
/// The HTTP generation exporter must apply the same scheme rule as
/// <see cref="GrpcGenerationExporter"/> and the Go URL normalizer: a
/// schemeless endpoint is https unless the resolved insecure flag is true.
/// An explicit http:// or https:// URL keeps the scheme the caller wrote.
/// </summary>
public sealed class HttpSchemeDefaultTests
{
    private const string PromptMarker = "PROMPT-MARKER";
    private const string ToolOutputMarker = "TOOL-OUTPUT-MARKER";
    private const string PlaceholderUser = "placeholder-user";
    private const string PlaceholderToken = "placeholder-token";

    [Fact]
    public async Task SchemelessEndpoint_InsecureFalse_UsesTls()
    {
        var capture = await CaptureExportAsync(port => Config(
            $"127.0.0.1:{port}",
            insecure: false,
            auth: BearerAuth()));

        AssertUsesTls(capture);
    }

    [Fact]
    public async Task SchemelessEndpoint_InsecureUnset_UsesTls()
    {
        var capture = await CaptureExportAsync(port => Config(
            $"127.0.0.1:{port}",
            insecure: null,
            auth: BearerAuth()));

        AssertUsesTls(capture);
    }

    [Fact]
    public async Task SchemelessEndpoint_LeadingWhitespace_InsecureFalse_UsesTls()
    {
        var capture = await CaptureExportAsync(port => Config(
            $"  127.0.0.1:{port}  ",
            insecure: false,
            auth: BearerAuth()));

        AssertUsesTls(capture);
    }

    [Fact]
    public async Task SchemelessEndpointWithExportPath_InsecureFalse_UsesTls()
    {
        var capture = await CaptureExportAsync(port => Config(
            $"127.0.0.1:{port}/api/v1/generations:export",
            insecure: false,
            auth: BearerAuth()));

        AssertUsesTls(capture);
    }

    [Fact]
    public async Task SchemelessEndpoint_DefaultContentCapture_InsecureFalse_UsesTls()
    {
        var capture = await CaptureExportAsync(port => Config(
            $"127.0.0.1:{port}",
            insecure: false,
            auth: BearerAuth(),
            contentCapture: ContentCaptureMode.Default));

        AssertUsesTls(capture);
    }

    [Fact]
    public async Task EnvSchemelessEndpoint_HttpProtocol_InsecureUnset_UsesTls()
    {
        string[] keys =
        {
            "AGENTO11Y_ENDPOINT",
            "AGENTO11Y_PROTOCOL",
            "AGENTO11Y_INSECURE",
            "AGENTO11Y_AUTH_MODE",
            "AGENTO11Y_AUTH_TENANT_ID",
            "AGENTO11Y_AUTH_TOKEN",
            "AGENTO11Y_CONTENT_CAPTURE_MODE",
        };
        foreach (var key in keys)
        {
            Environment.SetEnvironmentVariable(key, null);
        }

        try
        {
            var capture = await CaptureExportAsync(
                port =>
                {
                    Environment.SetEnvironmentVariable("AGENTO11Y_ENDPOINT", $"127.0.0.1:{port}");
                    Environment.SetEnvironmentVariable("AGENTO11Y_PROTOCOL", "http");
                    Environment.SetEnvironmentVariable("AGENTO11Y_AUTH_MODE", "basic");
                    Environment.SetEnvironmentVariable("AGENTO11Y_AUTH_TENANT_ID", PlaceholderUser);
                    Environment.SetEnvironmentVariable("AGENTO11Y_AUTH_TOKEN", PlaceholderToken);
                    Environment.SetEnvironmentVariable("AGENTO11Y_CONTENT_CAPTURE_MODE", "full");
                    return TransportConfig(endpoint: "", insecure: null, auth: new AuthConfig(), contentCapture: ContentCaptureMode.Default);
                });

            AssertUsesTls(capture, ExpectBasicAuthorization);
        }
        finally
        {
            foreach (var key in keys)
            {
                Environment.SetEnvironmentVariable(key, null);
            }
        }
    }

    [Fact]
    public async Task SchemelessEndpoint_InsecureTrue_StaysCleartextWithCredentialAndBody()
    {
        var capture = await CaptureExportAsync(port => Config(
            $"127.0.0.1:{port}",
            insecure: true,
            auth: BasicAuth()));

        AssertCleartextGenerationExport(capture, ExpectBasicAuthorization);
    }

    [Fact]
    public async Task ExplicitHttpEndpoint_InsecureFalse_StaysCleartext()
    {
        var capture = await CaptureExportAsync(port => Config(
            $"http://127.0.0.1:{port}",
            insecure: false,
            auth: BearerAuth()));

        AssertCleartextGenerationExport(capture, ExpectBearerAuthorization);
    }

    [Fact]
    public async Task ExplicitHttpsEndpoint_InsecureFalse_UsesTls()
    {
        var capture = await CaptureExportAsync(port => Config(
            $"https://127.0.0.1:{port}",
            insecure: false,
            auth: BearerAuth()));

        Assert.True(capture.IsTlsClientHello, capture.Describe());
    }

    private static void AssertUsesTls(WireCapture capture, Action<WireCapture>? expectAuthorization = null)
    {
        if (capture.IsTlsClientHello)
        {
            return;
        }

        if (capture.IsCleartextHttp)
        {
            Assert.Equal("/api/v1/generations:export", capture.Path);
            Assert.True(capture.HasAuthorization, capture.Describe());
            expectAuthorization?.Invoke(capture);
            Assert.Contains(PromptMarker, capture.BodyText, StringComparison.Ordinal);
            Assert.Contains(ToolOutputMarker, capture.BodyText, StringComparison.Ordinal);
        }

        Assert.Fail(
            "A schemeless endpoint must open TLS when insecure is false or unset. " + capture.Describe());
    }

    private static void AssertCleartextGenerationExport(WireCapture capture, Action<WireCapture> expectAuthorization)
    {
        Assert.False(capture.IsTlsClientHello, capture.Describe());
        Assert.True(capture.IsCleartextHttp, capture.Describe());
        Assert.Equal("POST", capture.Method);
        Assert.Equal("/api/v1/generations:export", capture.Path);
        expectAuthorization(capture);
        Assert.Contains(PromptMarker, capture.BodyText, StringComparison.Ordinal);
        Assert.Contains(ToolOutputMarker, capture.BodyText, StringComparison.Ordinal);
        Assert.Null(capture.ExportError);
    }

    private static void ExpectBearerAuthorization(WireCapture capture)
    {
        Assert.True(capture.Headers.TryGetValue("Authorization", out var authorization), capture.Describe());
        Assert.Equal("Bearer " + PlaceholderToken, authorization);
    }

    private static void ExpectBasicAuthorization(WireCapture capture)
    {
        Assert.True(capture.Headers.TryGetValue("Authorization", out var authorization), capture.Describe());
        Assert.StartsWith("Basic ", authorization, StringComparison.Ordinal);
        var encoded = authorization["Basic ".Length..];
        var decoded = Encoding.UTF8.GetString(Convert.FromBase64String(encoded));
        Assert.Equal(PlaceholderUser + ":" + PlaceholderToken, decoded);
    }

    private static AuthConfig BearerAuth()
    {
        return new AuthConfig
        {
            Mode = ExportAuthMode.Bearer,
            BearerToken = PlaceholderToken,
        };
    }

    private static AuthConfig BasicAuth()
    {
        return new AuthConfig
        {
            Mode = ExportAuthMode.Basic,
            BasicUser = PlaceholderUser,
            BasicPassword = PlaceholderToken,
        };
    }

    private static Agento11yClientConfig Config(
        string endpoint,
        bool? insecure,
        AuthConfig auth,
        ContentCaptureMode contentCapture = ContentCaptureMode.Full)
    {
        return TransportConfig(endpoint, insecure, auth, contentCapture);
    }

    private static Agento11yClientConfig TransportConfig(
        string endpoint,
        bool? insecure,
        AuthConfig auth,
        ContentCaptureMode contentCapture)
    {
        return new Agento11yClientConfig
        {
            ContentCapture = contentCapture,
            GenerationExport = new GenerationExportConfig
            {
                Protocol = string.IsNullOrEmpty(endpoint) ? null : GenerationExportProtocol.Http,
                Endpoint = endpoint,
                Insecure = insecure,
                Auth = auth,
                BatchSize = 100,
                QueueSize = 10,
                FlushInterval = TimeSpan.FromHours(1),
                MaxRetries = 0,
                InitialBackoff = TimeSpan.FromMilliseconds(1),
                MaxBackoff = TimeSpan.FromMilliseconds(1),
                ExportTimeout = TimeSpan.FromSeconds(5),
            },
        };
    }

    private static async Task<WireCapture> CaptureExportAsync(Func<int, Agento11yClientConfig> configure)
    {
        using var listener = new TcpListener(IPAddress.Loopback, 0);
        listener.Start();
        var port = ((IPEndPoint)listener.LocalEndpoint).Port;
        var config = configure(port);

        var acceptTask = listener.AcceptTcpClientAsync();
        await using var client = new Agento11yClient(config);
        var recorder = client.StartGeneration(TestHelpers.CreateSeedStart("gen-scheme"));
        recorder.SetResult(MarkedResult());
        recorder.End();

        var flushTask = client.FlushAsync(TestContext.Current.CancellationToken);
        var completed = await Task.WhenAny(acceptTask, flushTask).ConfigureAwait(false);
        if (completed == flushTask && !acceptTask.IsCompleted)
        {
            await flushTask.ConfigureAwait(false);
            throw new Xunit.Sdk.XunitException("generation export finished without opening a TCP connection");
        }

        using var tcp = await acceptTask.WaitAsync(TimeSpan.FromSeconds(8), TestContext.Current.CancellationToken)
            .ConfigureAwait(false);
        tcp.NoDelay = true;
        var stream = tcp.GetStream();
        var captured = await ReadExchangeAsync(stream, TestContext.Current.CancellationToken).ConfigureAwait(false);
        if (!captured.IsCleartextHttp)
        {
            tcp.Close();
        }

        Exception? exportError = null;
        try
        {
            await flushTask.WaitAsync(TimeSpan.FromSeconds(8), TestContext.Current.CancellationToken)
                .ConfigureAwait(false);
        }
        catch (Exception ex)
        {
            exportError = ex;
        }

        captured.ExportError = exportError;
        return captured;
    }

    private static Generation MarkedResult()
    {
        var result = TestHelpers.CreateSeedResult("gen-scheme");
        result.SystemPrompt = PromptMarker;
        result.Input[0].Parts[0].Text = PromptMarker;
        result.Output[1].Parts[0].ToolResult!.Content = ToolOutputMarker;
        return result;
    }

    private static async Task<WireCapture> ReadExchangeAsync(NetworkStream stream, CancellationToken cancellationToken)
    {
        using var timeout = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
        timeout.CancelAfter(TimeSpan.FromSeconds(8));
        var buffer = new MemoryStream();
        var chunk = new byte[4096];
        while (buffer.Length < 1024 * 1024)
        {
            if (ExchangeComplete(buffer.GetBuffer(), (int)buffer.Length))
            {
                break;
            }

            int read;
            try
            {
                read = await stream.ReadAsync(chunk.AsMemory(0, chunk.Length), timeout.Token).ConfigureAwait(false);
            }
            catch (OperationCanceledException) when (!cancellationToken.IsCancellationRequested)
            {
                break;
            }

            if (read == 0)
            {
                break;
            }

            buffer.Write(chunk, 0, read);
        }

        var bytes = buffer.ToArray();
        var capture = WireCapture.FromBytes(bytes);
        if (capture.IsCleartextHttp && capture.RequestComplete)
        {
            var response = "HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"u8.ToArray();
            await stream.WriteAsync(response, cancellationToken).ConfigureAwait(false);
            await stream.FlushAsync(cancellationToken).ConfigureAwait(false);
        }

        return capture;
    }

    private static bool ExchangeComplete(byte[] data, int length)
    {
        if (length >= 6 && data[0] == 0x16 && data[1] == 0x03)
        {
            return true;
        }

        return TryParseHttp(data, length, out _, out _, out _, out _, out var complete) && complete;
    }

    private static bool TryParseHttp(
        byte[] data,
        int length,
        out string method,
        out string path,
        out Dictionary<string, string> headers,
        out string body,
        out bool complete)
    {
        method = string.Empty;
        path = string.Empty;
        headers = new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase);
        body = string.Empty;
        complete = false;

        var headerEnd = IndexOf(data, length, "\r\n\r\n"u8);
        if (headerEnd < 0)
        {
            return length >= 4 && data[0] == (byte)'P';
        }

        var head = Encoding.ASCII.GetString(data, 0, headerEnd);
        var lines = head.Split("\r\n");
        if (lines.Length == 0)
        {
            return false;
        }

        var request = lines[0].Split(' ');
        if (request.Length < 2)
        {
            return false;
        }

        method = request[0];
        path = request[1];
        for (var i = 1; i < lines.Length; i++)
        {
            var separator = lines[i].IndexOf(':');
            if (separator <= 0)
            {
                continue;
            }

            headers[lines[i][..separator].Trim()] = lines[i][(separator + 1)..].Trim();
        }

        if (!headers.TryGetValue("Content-Length", out var lengthText)
            || !int.TryParse(lengthText, out var contentLength)
            || contentLength < 0)
        {
            return true;
        }

        var bodyStart = headerEnd + 4;
        if (length - bodyStart < contentLength)
        {
            return true;
        }

        body = Encoding.UTF8.GetString(data, bodyStart, contentLength);
        complete = true;
        return true;
    }

    private static int IndexOf(byte[] data, int length, ReadOnlySpan<byte> needle)
    {
        var limit = length - needle.Length;
        for (var i = 0; i <= limit; i++)
        {
            var matched = true;
            for (var j = 0; j < needle.Length; j++)
            {
                if (data[i + j] != needle[j])
                {
                    matched = false;
                    break;
                }
            }

            if (matched)
            {
                return i;
            }
        }

        return -1;
    }

    private sealed class WireCapture
    {
        public byte[] Bytes { get; private init; } = [];
        public bool IsTlsClientHello { get; private init; }
        public bool IsCleartextHttp { get; private init; }
        public bool RequestComplete { get; private init; }
        public string Method { get; private init; } = string.Empty;
        public string Path { get; private init; } = string.Empty;
        public Dictionary<string, string> Headers { get; private init; } = new(StringComparer.OrdinalIgnoreCase);
        public string BodyText { get; private init; } = string.Empty;
        public Exception? ExportError { get; set; }

        public bool HasAuthorization =>
            Headers.TryGetValue("Authorization", out var value) && !string.IsNullOrWhiteSpace(value);

        public static WireCapture FromBytes(byte[] bytes)
        {
            var tls = bytes.Length >= 6
                && bytes[0] == 0x16
                && bytes[1] == 0x03
                && bytes[5] == 0x01;
            var parsed = TryParseHttp(bytes, bytes.Length, out var method, out var path, out var headers, out var body, out var complete);
            var http = parsed && method == "POST";
            return new WireCapture
            {
                Bytes = bytes,
                IsTlsClientHello = tls,
                IsCleartextHttp = http && !tls,
                RequestComplete = complete,
                Method = method,
                Path = path,
                Headers = headers,
                BodyText = body,
            };
        }

        public string Describe()
        {
            if (IsTlsClientHello)
            {
                return "wire opened with a TLS ClientHello";
            }

            if (IsCleartextHttp)
            {
                return "wire was cleartext "
                    + Method
                    + " "
                    + Path
                    + "; Authorization header present: "
                    + HasAuthorization.ToString()
                    + "; prompt marker present: "
                    + BodyText.Contains(PromptMarker, StringComparison.Ordinal).ToString()
                    + "; tool output marker present: "
                    + BodyText.Contains(ToolOutputMarker, StringComparison.Ordinal).ToString()
                    + "; export error: "
                    + (ExportError?.GetType().Name ?? "none");
            }

            var prefixLength = Math.Min(Bytes.Length, 8);
            var prefix = Convert.ToHexString(Bytes.AsSpan(0, prefixLength));
            return "wire was neither TLS nor an HTTP POST (" + Bytes.Length + " bytes, prefix " + prefix + ")";
        }
    }
}

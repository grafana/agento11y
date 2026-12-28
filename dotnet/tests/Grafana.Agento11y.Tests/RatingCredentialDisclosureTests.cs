using System.Collections.Concurrent;
using System.Net;
using System.Text;
using Xunit;

namespace Grafana.Agento11y.Tests;

/// <summary>
/// Spec for generation-export credentials on conversation ratings.
/// A rating must not present that credential to the default helper listener
/// on port 8080 when export was configured for a different host and the helper
/// endpoint was left unset. The listener below is plain HTTP, which is the
/// scheme of the default helper URL.
/// </summary>
public sealed class RatingCredentialDisclosureTests
{
    private const string PlaceholderToken = "placeholder-token";
    private const string PlaceholderTenant = "placeholder-tenant";
    private const string PlaceholderUser = "placeholder-user";

    internal const string RatingResponseBody =
        """
        {
          "rating":{
            "rating_id":"rat-1",
            "conversation_id":"conv-1",
            "rating":"CONVERSATION_RATING_VALUE_GOOD",
            "created_at":"2026-02-13T12:00:00Z"
          },
          "summary":{
            "total_count":1,
            "good_count":1,
            "bad_count":0,
            "latest_rating":"CONVERSATION_RATING_VALUE_GOOD",
            "latest_rated_at":"2026-02-13T12:00:00Z",
            "has_bad_rating":false
          }
        }
        """;

    [Fact]
    public async Task SubmitConversationRating_EnvBearerDoesNotDiscloseExportCredentialOnDefaultHelper()
    {
        using var configuredExport = new LoopbackCapture();
        using var env = new EnvScope(
            ("AGENTO11Y_ENDPOINT", configuredExport.HttpEndpoint),
            ("AGENTO11Y_AUTH_MODE", "bearer"),
            ("AGENTO11Y_AUTH_TOKEN", PlaceholderToken),
            ("AGENTO11Y_INSECURE", null),
            ("SIGIL_ENDPOINT", null),
            ("SIGIL_AUTH_MODE", null),
            ("SIGIL_AUTH_TOKEN", null),
            ("SIGIL_INSECURE", null)
        );

        await AssertDefaultHelperDoesNotReceiveCredential(null, PlaceholderToken);
    }

    [Fact]
    public async Task SubmitConversationRating_EnvBasicDoesNotDiscloseExportCredentialOnDefaultHelper()
    {
        using var configuredExport = new LoopbackCapture();
        using var env = new EnvScope(
            ("AGENTO11Y_ENDPOINT", configuredExport.HttpEndpoint),
            ("AGENTO11Y_AUTH_MODE", "basic"),
            ("AGENTO11Y_AUTH_TOKEN", PlaceholderToken),
            ("AGENTO11Y_AUTH_TENANT_ID", PlaceholderTenant),
            ("AGENTO11Y_INSECURE", "false"),
            ("SIGIL_ENDPOINT", null),
            ("SIGIL_AUTH_MODE", null),
            ("SIGIL_AUTH_TOKEN", null),
            ("SIGIL_AUTH_TENANT_ID", null),
            ("SIGIL_INSECURE", null)
        );

        await AssertDefaultHelperDoesNotReceiveCredential(null, PlaceholderToken);
    }

    [Fact]
    public async Task SubmitConversationRating_LegacyEnvBearerDoesNotDiscloseExportCredentialOnDefaultHelper()
    {
        using var configuredExport = new LoopbackCapture();
        using var env = new EnvScope(
            ("AGENTO11Y_ENDPOINT", null),
            ("AGENTO11Y_AUTH_MODE", null),
            ("AGENTO11Y_AUTH_TOKEN", null),
            ("AGENTO11Y_INSECURE", null),
            ("SIGIL_ENDPOINT", configuredExport.HttpEndpoint),
            ("SIGIL_AUTH_MODE", "bearer"),
            ("SIGIL_AUTH_TOKEN", PlaceholderToken),
            ("SIGIL_INSECURE", "0")
        );

        await AssertDefaultHelperDoesNotReceiveCredential(null, PlaceholderToken);
    }

    [Fact]
    public async Task SubmitConversationRating_EnvAuthorizationHeaderDoesNotDiscloseExportCredentialOnDefaultHelper()
    {
        using var configuredExport = new LoopbackCapture();
        using var env = new EnvScope(
            ("AGENTO11Y_ENDPOINT", configuredExport.HttpEndpoint),
            ("AGENTO11Y_AUTH_MODE", null),
            ("AGENTO11Y_AUTH_TOKEN", null),
            ("AGENTO11Y_HEADERS", "Authorization=Bearer " + PlaceholderToken),
            ("AGENTO11Y_INSECURE", "false"),
            ("SIGIL_ENDPOINT", null),
            ("SIGIL_AUTH_MODE", null),
            ("SIGIL_AUTH_TOKEN", null),
            ("SIGIL_HEADERS", null),
            ("SIGIL_INSECURE", null)
        );

        await AssertDefaultHelperDoesNotReceiveCredential(null, PlaceholderToken);
    }

    [Fact]
    public async Task SubmitConversationRating_ConfiguredExportLeavesDefaultHelperWithoutExportCredential()
    {
        using var configuredExport = new LoopbackCapture();
        using var env = new EnvScope(
            ("AGENTO11Y_ENDPOINT", null),
            ("AGENTO11Y_AUTH_MODE", null),
            ("AGENTO11Y_AUTH_TOKEN", null),
            ("AGENTO11Y_HEADERS", null),
            ("AGENTO11Y_INSECURE", null),
            ("SIGIL_ENDPOINT", null),
            ("SIGIL_AUTH_MODE", null),
            ("SIGIL_AUTH_TOKEN", null),
            ("SIGIL_HEADERS", null),
            ("SIGIL_INSECURE", null)
        );

        var config = new Agento11yClientConfig
        {
            GenerationExport = new GenerationExportConfig
            {
                Protocol = GenerationExportProtocol.Http,
                Endpoint = configuredExport.HttpEndpoint,
                Insecure = false,
                Auth = new AuthConfig
                {
                    Mode = ExportAuthMode.Basic,
                    BasicUser = PlaceholderUser,
                    BasicPassword = PlaceholderToken,
                },
                BatchSize = 1,
                FlushInterval = TimeSpan.FromMinutes(10),
                MaxRetries = 0,
            },
        };

        await AssertDefaultHelperDoesNotReceiveCredential(config, PlaceholderToken);
    }

    private static async Task AssertDefaultHelperDoesNotReceiveCredential(
        Agento11yClientConfig? config,
        string placeholder
    )
    {
        // The default helper URL is http://localhost:8080, so the listener prefix
        // has to be that host. A 127.0.0.1-only prefix accepts the TCP connection
        // and answers 404 without exposing the request to the test.
        using var helper = new LoopbackCapture(port: 8080, "localhost");
        await using var client = new Agento11yClient(config);
        using var timeout = new CancellationTokenSource(TimeSpan.FromSeconds(15));
        using var linked = CancellationTokenSource.CreateLinkedTokenSource(
            timeout.Token,
            TestContext.Current.CancellationToken
        );

        try
        {
            await client.SubmitConversationRatingAsync(
                "conv-1",
                new SubmitConversationRatingRequest
                {
                    RatingId = "rat-1",
                    Rating = ConversationRatingValue.Good,
                },
                linked.Token
            );
        }
        catch (RatingTransportException)
        {
            // A client that sends the rating to the configured export host, or
            // refuses the default helper, surfaces a transport failure here.
            // The listener on port 8080 is what decides the credential check.
        }

        var disclosed = helper.Requests.Where(request => RequestDisclosesPlaceholder(request, placeholder)).ToArray();
        Assert.True(
            disclosed.Length == 0,
            "generation-export credential was presented to the default helper at "
                + string.Join(", ", disclosed.Select(request => $"{request.LocalEndpoint} {request.Path}"))
        );
    }

    private static bool RequestDisclosesPlaceholder(CapturedHttpRequest request, string placeholder)
    {
        foreach (var value in request.Headers.Values)
        {
            if (value.Contains(placeholder, StringComparison.Ordinal))
            {
                return true;
            }

            const string basicPrefix = "Basic ";
            if (!value.StartsWith(basicPrefix, StringComparison.OrdinalIgnoreCase))
            {
                continue;
            }

            var encoded = value[basicPrefix.Length..].Trim();
            try
            {
                var decoded = Encoding.UTF8.GetString(Convert.FromBase64String(encoded));
                if (decoded.Contains(placeholder, StringComparison.Ordinal))
                {
                    return true;
                }
            }
            catch (FormatException)
            {
                // Not a basic credential. Keep scanning other headers.
            }
        }

        return false;
    }

    private sealed class EnvScope : IDisposable
    {
        private readonly (string Key, string? Previous)[] _previous;

        public EnvScope(params (string Key, string? Value)[] assignments)
        {
            _previous = assignments
                .Select(assignment => (assignment.Key, Environment.GetEnvironmentVariable(assignment.Key)))
                .ToArray();
            foreach (var (key, value) in assignments)
            {
                Environment.SetEnvironmentVariable(key, value);
            }
        }

        public void Dispose()
        {
            foreach (var (key, previous) in _previous)
            {
                Environment.SetEnvironmentVariable(key, previous);
            }
        }
    }
}

internal sealed record CapturedHttpRequest(
    string Path,
    string LocalEndpoint,
    Dictionary<string, string> Headers
);

internal sealed class LoopbackCapture : IDisposable
{
    private readonly CancellationTokenSource _cts = new();
    private readonly List<HttpListener> _listeners = [];
    private readonly List<Task> _loops = [];

    public int Port { get; }

    public string HttpEndpoint => $"http://127.0.0.1:{Port}";

    public ConcurrentQueue<CapturedHttpRequest> Requests { get; } = new();

    public LoopbackCapture(int port = 0, params string[] hosts)
    {
        Port = port == 0 ? ReservePort() : port;
        var bindHosts = hosts.Length == 0 ? new[] { "127.0.0.1" } : hosts;
        foreach (var host in bindHosts)
        {
            Start(Port, host);
        }
    }

    public void Dispose()
    {
        _cts.Cancel();
        foreach (var listener in _listeners)
        {
            listener.Close();
        }

        foreach (var loop in _loops)
        {
            try
            {
                loop.GetAwaiter().GetResult();
            }
            catch
            {
                // Ignore shutdown exceptions.
            }
        }

        _cts.Dispose();
    }

    private void Start(int port, string host)
    {
        var listener = new HttpListener();
        listener.Prefixes.Add($"http://{host}:{port}/");
        listener.Start();
        _listeners.Add(listener);
        _loops.Add(Task.Run(() => ListenAsync(listener, _cts.Token)));
    }

    private async Task ListenAsync(HttpListener listener, CancellationToken cancellationToken)
    {
        while (!cancellationToken.IsCancellationRequested)
        {
            HttpListenerContext context;
            try
            {
                context = await listener.GetContextAsync().ConfigureAwait(false);
            }
            catch
            {
                if (cancellationToken.IsCancellationRequested)
                {
                    break;
                }

                throw;
            }

            try
            {
                var headers = new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase);
                foreach (var key in context.Request.Headers.AllKeys)
                {
                    if (key != null)
                    {
                        headers[key] = context.Request.Headers[key] ?? string.Empty;
                    }
                }

                Requests.Enqueue(
                    new CapturedHttpRequest(
                        context.Request.Url?.AbsolutePath ?? string.Empty,
                        context.Request.LocalEndPoint?.ToString() ?? string.Empty,
                        headers
                    )
                );

                var response = Encoding.UTF8.GetBytes(RatingCredentialDisclosureTests.RatingResponseBody);
                context.Response.StatusCode = 200;
                context.Response.ContentType = "application/json";
                await context.Response.OutputStream.WriteAsync(response, cancellationToken).ConfigureAwait(false);
            }
            finally
            {
                context.Response.Close();
            }
        }
    }

    private static int ReservePort()
    {
        var listener = new System.Net.Sockets.TcpListener(System.Net.IPAddress.Loopback, 0);
        listener.Start();
        var port = ((System.Net.IPEndPoint)listener.LocalEndpoint).Port;
        listener.Stop();
        return port;
    }
}

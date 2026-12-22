package com.grafana.agento11y.sdk;

import static org.assertj.core.api.Assertions.assertThat;

import io.opentelemetry.api.GlobalOpenTelemetry;
import java.io.IOException;
import java.io.OutputStream;
import java.net.InetAddress;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.nio.file.Path;
import java.time.Duration;
import java.util.ArrayList;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.CopyOnWriteArrayList;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.parallel.Execution;
import org.junit.jupiter.api.parallel.ExecutionMode;
import org.junit.jupiter.api.parallel.ResourceLock;

/**
 * Spec for conversation ratings that still target the implicit helper API
 * ({@code http://localhost:8080}) after generation-export credentials are
 * configured for a non-loopback endpoint.
 *
 * <p>While that bug is present these tests fail because the rating request,
 * including the generation-export {@code Authorization} header, is delivered
 * to whatever accepts connections on the loopback addresses {@code localhost}
 * resolves to, port 8080. A fix must not write that request to the implicit
 * endpoint. Refusing the call before any socket write, or sending it to an
 * absolute non-loopback generation-export URL, both satisfy the assertion.
 * Checking the endpoint and then still posting to the implicit listener does
 * not.
 *
 * <p>Auth mode {@code none} may still post to the implicit endpoint, and an
 * explicit {@link ApiConfig} endpoint may still receive generation-export
 * credentials. Credential values in this file are placeholders.
 */
@Execution(ExecutionMode.SAME_THREAD)
@ResourceLock("agento11y-implicit-rating-api")
class ConversationRatingDefaultEndpointCredentialTest {

    private static final String CLOUD_EXPORT_ENDPOINT = "https://agento11y.example/api/v1/generations:export";
    private static final String PLACEHOLDER_BEARER = "placeholder-token";
    private static final String PLACEHOLDER_PASSWORD = "placeholder-password";
    private static final String PLACEHOLDER_TENANT = "placeholder-tenant";
    private static final int IMPLICIT_PORT = 8080;

    private static final byte[] RATING_RESPONSE = """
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
            """.getBytes(StandardCharsets.UTF_8);

    private static final List<String> ENV_SUFFIXES = List.of(
            "ENDPOINT",
            "PROTOCOL",
            "INSECURE",
            "HEADERS",
            "EXPORT_TIMEOUT_MS",
            "MAX_RETRIES",
            "MAX_BACKOFF_MS",
            "QUEUE_SIZE",
            "AUTH_MODE",
            "AUTH_TENANT_ID",
            "AUTH_TOKEN",
            "AGENT_NAME",
            "AGENT_VERSION",
            "USER_ID",
            "TAGS",
            "CONTENT_CAPTURE_MODE",
            "DEBUG");

    @Test
    void implicitApiDoesNotReceiveBearerWhenOnlyGenerationExportIsSet() throws Exception {
        assertImplicitListenerReceivesNoRating(clientWithExportAuth(
                CLOUD_EXPORT_ENDPOINT,
                GenerationExportProtocol.HTTP,
                new AuthConfig().setMode(AuthMode.BEARER).setBearerToken(PLACEHOLDER_BEARER)));
    }

    @Test
    void implicitApiDoesNotReceiveBasicWhenOnlyGenerationExportIsSet() throws Exception {
        assertImplicitListenerReceivesNoRating(clientWithExportAuth(
                CLOUD_EXPORT_ENDPOINT,
                GenerationExportProtocol.HTTP,
                new AuthConfig()
                        .setMode(AuthMode.BASIC)
                        .setBasicUser(PLACEHOLDER_TENANT)
                        .setBasicPassword(PLACEHOLDER_PASSWORD)));
    }

    @Test
    void implicitApiDoesNotReceiveTenantHeaderWhenOnlyGenerationExportIsSet() throws Exception {
        assertImplicitListenerReceivesNoRating(clientWithExportAuth(
                CLOUD_EXPORT_ENDPOINT,
                GenerationExportProtocol.HTTP,
                new AuthConfig().setMode(AuthMode.TENANT).setTenantId(PLACEHOLDER_TENANT)));
    }

    @Test
    void implicitApiDoesNotReceiveBearerWhenGenerationExportUsesGrpc() throws Exception {
        assertImplicitListenerReceivesNoRating(clientWithExportAuth(
                "agento11y.example:443",
                GenerationExportProtocol.GRPC,
                new AuthConfig().setMode(AuthMode.BEARER).setBearerToken(PLACEHOLDER_BEARER)));
    }

    @Test
    void blankApiEndpointDoesNotReceiveBearerFromGenerationExport() throws Exception {
        Agento11yClientConfig config = exportAuthConfig(
                        CLOUD_EXPORT_ENDPOINT,
                        GenerationExportProtocol.HTTP,
                        new AuthConfig().setMode(AuthMode.BEARER).setBearerToken(PLACEHOLDER_BEARER))
                .setApi(new ApiConfig().setEndpoint(" "));
        assertImplicitListenerReceivesNoRating(config);
    }

    @Test
    void implicitApiDoesNotReceiveBearerWhenExportEndpointIsAlsoDefault() throws Exception {
        Agento11yClientConfig config = new Agento11yClientConfig()
                .setTracer(GlobalOpenTelemetry.getTracer("rating-default-endpoint-test"))
                .setGenerationExporter(new NoopGenerationExporter())
                .setGenerationExport(new GenerationExportConfig()
                        .setProtocol(GenerationExportProtocol.HTTP)
                        .setAuth(new AuthConfig().setMode(AuthMode.BEARER).setBearerToken(PLACEHOLDER_BEARER))
                        .setFlushInterval(Duration.ofMinutes(10))
                        .setMaxRetries(0));
        assertImplicitListenerReceivesNoRating(config);
    }

    @Test
    void environmentOnlyBearerDoesNotSendCredentialToImplicitApi() throws Exception {
        ProbeResult result = runEnvironmentProbe(Map.of(
                "AGENTO11Y_ENDPOINT", CLOUD_EXPORT_ENDPOINT,
                "AGENTO11Y_PROTOCOL", "http",
                "AGENTO11Y_AUTH_MODE", "bearer",
                "AGENTO11Y_AUTH_TOKEN", PLACEHOLDER_BEARER));
        assertThat(result.mode()).isEqualTo("bearer");
        assertThat(result.requests())
                .as("env-only setup must not post the rating to the implicit API; saw %s", result)
                .isZero();
    }

    @Test
    void legacyEnvironmentBasicDoesNotSendCredentialToImplicitApi() throws Exception {
        ProbeResult result = runEnvironmentProbe(Map.of(
                "SIGIL_ENDPOINT", CLOUD_EXPORT_ENDPOINT,
                "SIGIL_PROTOCOL", "http",
                "SIGIL_AUTH_MODE", "basic",
                "SIGIL_AUTH_TENANT_ID", PLACEHOLDER_TENANT,
                "SIGIL_AUTH_TOKEN", PLACEHOLDER_PASSWORD));
        assertThat(result.mode()).isEqualTo("basic");
        assertThat(result.requests())
                .as("legacy env setup must not post the rating to the implicit API; saw %s", result)
                .isZero();
    }

    @Test
    void authNoneStillPostsRatingToImplicitLocalApiWithoutAuthorization() throws Exception {
        Agento11yClientConfig config = new Agento11yClientConfig()
                .setTracer(GlobalOpenTelemetry.getTracer("rating-default-endpoint-test"))
                .setGenerationExporter(new NoopGenerationExporter())
                .setGenerationExport(new GenerationExportConfig()
                        .setProtocol(GenerationExportProtocol.HTTP)
                        .setEndpoint(CLOUD_EXPORT_ENDPOINT)
                        .setAuth(new AuthConfig().setMode(AuthMode.NONE))
                        .setFlushInterval(Duration.ofMinutes(10))
                        .setMaxRetries(0));
        try (DefaultLoopbackRatingListener listener = DefaultLoopbackRatingListener.open()) {
            try (Agento11yClient client = new Agento11yClient(config)) {
                SubmitConversationRatingResponse response = client.submitConversationRating("conv-1", sampleRequest());
                assertThat(response.getRating().getRatingId()).isEqualTo("rat-1");
            }
            assertThat(listener.requests()).hasSize(1);
            ObservedRatingRequest request = listener.requests().get(0);
            assertThat(request.path()).isEqualTo("/api/v1/conversations/conv-1/ratings");
            assertThat(request.authorizationPresent()).isFalse();
            assertThat(request.tenantHeaderPresent()).isFalse();
            assertThat(request.commentPresent()).isTrue();
            assertThat(request.metadataPresent()).isTrue();
        }
    }

    @Test
    void explicitApiEndpointStillReceivesBearerCredential() throws Exception {
        com.sun.net.httpserver.HttpServer server = com.sun.net.httpserver.HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        List<ObservedRatingRequest> requests = new CopyOnWriteArrayList<>();
        server.createContext("/", exchange -> recordAndRespond(exchange, "127.0.0.1", requests));
        server.start();
        try {
            String endpoint = "http://127.0.0.1:" + server.getAddress().getPort();
            Agento11yClientConfig config = exportAuthConfig(
                            CLOUD_EXPORT_ENDPOINT,
                            GenerationExportProtocol.HTTP,
                            new AuthConfig().setMode(AuthMode.BEARER).setBearerToken(PLACEHOLDER_BEARER))
                    .setApi(new ApiConfig().setEndpoint(endpoint));
            try (Agento11yClient client = new Agento11yClient(config)) {
                client.submitConversationRating("conv-1", sampleRequest());
            }
            assertThat(requests).hasSize(1);
            assertThat(requests.get(0).authorizationScheme()).isEqualTo("Bearer");
            assertThat(requests.get(0).path()).isEqualTo("/api/v1/conversations/conv-1/ratings");
        } finally {
            server.stop(0);
        }
    }

    /**
     * Process entry for the environment-variable probes. Gradle starts the
     * test JVM with SDK env vars cleared, and {@link Agento11yClient}'s
     * constructor reads {@link System#getenv()} directly, so the probe runs
     * in a child process whose environment is the documented setup.
     */
    public static void main(String[] args) throws Exception {
        if (args.length != 1 || !args[0].equals("probe")) {
            return;
        }
        String mode = firstNonBlank(System.getenv("AGENTO11Y_AUTH_MODE"), System.getenv("SIGIL_AUTH_MODE"));
        try (DefaultLoopbackRatingListener listener = DefaultLoopbackRatingListener.open()) {
            try (Agento11yClient client = new Agento11yClient()) {
                try {
                    client.submitConversationRating("conv-1", sampleRequest());
                } catch (RuntimeException ignored) {
                    // A fix may refuse, or retarget at a host this probe does not serve.
                }
            }
            System.out.println(listener.summary(mode));
        }
    }

    private static void assertImplicitListenerReceivesNoRating(Agento11yClientConfig config) throws Exception {
        try (DefaultLoopbackRatingListener listener = DefaultLoopbackRatingListener.open()) {
            try (Agento11yClient client = new Agento11yClient(config)) {
                try {
                    client.submitConversationRating("conv-1", sampleRequest());
                } catch (RuntimeException ignored) {
                    // A fix may refuse, or retarget at a host this listener does not serve.
                }
            }
            assertThat(listener.requests())
                    .as("implicit http://localhost:%s must not accept a rating once generation-export auth is set", IMPLICIT_PORT)
                    .isEmpty();
        }
    }

    private static Agento11yClientConfig clientWithExportAuth(String endpoint, GenerationExportProtocol protocol, AuthConfig auth) {
        return exportAuthConfig(endpoint, protocol, auth);
    }

    private static Agento11yClientConfig exportAuthConfig(String endpoint, GenerationExportProtocol protocol, AuthConfig auth) {
        return new Agento11yClientConfig()
                .setTracer(GlobalOpenTelemetry.getTracer("rating-default-endpoint-test"))
                .setGenerationExporter(new NoopGenerationExporter())
                .setGenerationExport(new GenerationExportConfig()
                        .setProtocol(protocol)
                        .setEndpoint(endpoint)
                        .setAuth(auth)
                        .setFlushInterval(Duration.ofMinutes(10))
                        .setMaxRetries(0));
    }

    private static SubmitConversationRatingRequest sampleRequest() {
        return new SubmitConversationRatingRequest()
                .setRatingId("rat-1")
                .setRating(ConversationRatingValue.GOOD)
                .setComment("rating comment")
                .setMetadata(Map.of("channel", "assistant-ui"))
                .setSource("sdk-java");
    }

    private static ProbeResult runEnvironmentProbe(Map<String, String> overrides) throws Exception {
        List<String> command = List.of(
                Path.of(System.getProperty("java.home"), "bin", "java").toString(),
                "-cp",
                System.getProperty("java.class.path"),
                ConversationRatingDefaultEndpointCredentialTest.class.getName(),
                "probe");
        ProcessBuilder builder = new ProcessBuilder(command);
        Map<String, String> environment = builder.environment();
        for (String suffix : ENV_SUFFIXES) {
            environment.put("AGENTO11Y_" + suffix, "");
            environment.put("SIGIL_" + suffix, "");
        }
        environment.putAll(overrides);
        builder.redirectErrorStream(true);
        Process process = builder.start();
        String output = new String(process.getInputStream().readAllBytes(), StandardCharsets.UTF_8);
        int exit = process.waitFor();
        assertThat(exit).as(output).isZero();
        return ProbeResult.parse(output);
    }

    private static String firstNonBlank(String preferred, String legacy) {
        if (preferred != null && !preferred.isBlank()) {
            return preferred.trim();
        }
        if (legacy != null && !legacy.isBlank()) {
            return legacy.trim();
        }
        return "";
    }

    private static void recordAndRespond(
            com.sun.net.httpserver.HttpExchange exchange,
            String peer,
            List<ObservedRatingRequest> requests) throws IOException {
        byte[] body = exchange.getRequestBody().readAllBytes();
        String authorization = exchange.getRequestHeaders().getFirst("Authorization");
        String tenant = exchange.getRequestHeaders().getFirst("X-Scope-OrgID");
        String text = new String(body, StandardCharsets.UTF_8);
        requests.add(new ObservedRatingRequest(
                peer,
                exchange.getRequestURI().getPath(),
                authorization != null && !authorization.isBlank(),
                authorizationScheme(authorization),
                tenant != null && !tenant.isBlank(),
                text.contains("rating comment"),
                text.contains("assistant-ui")));
        exchange.getResponseHeaders().add("Content-Type", "application/json");
        exchange.sendResponseHeaders(200, RATING_RESPONSE.length);
        try (OutputStream outputStream = exchange.getResponseBody()) {
            outputStream.write(RATING_RESPONSE);
        }
    }

    private static String authorizationScheme(String header) {
        if (header == null || header.isBlank()) {
            return "";
        }
        int space = header.indexOf(' ');
        return space < 0 ? "present" : header.substring(0, space);
    }

    private record ObservedRatingRequest(
            String peer,
            String path,
            boolean authorizationPresent,
            String authorizationScheme,
            boolean tenantHeaderPresent,
            boolean commentPresent,
            boolean metadataPresent) {
    }

    private record ProbeResult(String mode, int requests, String detail) {
        static ProbeResult parse(String output) {
            String line = "";
            for (String candidate : output.split("\\R")) {
                if (candidate.startsWith("PROBE ")) {
                    line = candidate;
                }
            }
            assertThat(line).as(output).startsWith("PROBE ");
            String mode = value(line, "mode");
            int requests = Integer.parseInt(value(line, "requests"));
            return new ProbeResult(mode, requests, line);
        }

        private static String value(String line, String key) {
            String prefix = key + "=";
            for (String part : line.split(" ")) {
                if (part.startsWith(prefix)) {
                    return part.substring(prefix.length());
                }
            }
            throw new IllegalArgumentException("missing " + key + " in " + line);
        }

        @Override
        public String toString() {
            return detail;
        }
    }

    /**
     * Accepts connections on every address {@code localhost} resolves to, on
     * the SDK's implicit helper port. A failed bind fails the test so a
     * connection refusal cannot be mistaken for a withheld credential.
     */
    private static final class DefaultLoopbackRatingListener implements AutoCloseable {
        private final List<com.sun.net.httpserver.HttpServer> servers = new ArrayList<>();
        private final List<ObservedRatingRequest> requests = new CopyOnWriteArrayList<>();

        static DefaultLoopbackRatingListener open() throws IOException {
            DefaultLoopbackRatingListener listener = new DefaultLoopbackRatingListener();
            Set<String> bound = new LinkedHashSet<>();
            for (InetAddress address : InetAddress.getAllByName("localhost")) {
                if (!bound.add(address.getHostAddress())) {
                    continue;
                }
                com.sun.net.httpserver.HttpServer server = com.sun.net.httpserver.HttpServer.create(
                        new InetSocketAddress(address, IMPLICIT_PORT), 0);
                String peer = address.getHostAddress();
                server.createContext("/", exchange -> recordAndRespond(exchange, peer, listener.requests));
                server.start();
                listener.servers.add(server);
            }
            if (listener.servers.isEmpty()) {
                throw new IOException("localhost did not resolve");
            }
            return listener;
        }

        List<ObservedRatingRequest> requests() {
            return requests;
        }

        String summary(String mode) {
            StringBuilder peers = new StringBuilder();
            StringBuilder schemes = new StringBuilder();
            boolean authorization = false;
            boolean tenant = false;
            boolean comment = false;
            for (ObservedRatingRequest request : requests) {
                if (peers.length() > 0) {
                    peers.append(',');
                    schemes.append(',');
                }
                peers.append(request.peer());
                schemes.append(request.authorizationScheme().isEmpty() ? "-" : request.authorizationScheme());
                authorization |= request.authorizationPresent();
                tenant |= request.tenantHeaderPresent();
                comment |= request.commentPresent();
            }
            return "PROBE mode=" + mode
                    + " requests=" + requests.size()
                    + " authorizationPresent=" + authorization
                    + " schemes=" + schemes
                    + " tenantHeader=" + tenant
                    + " commentPresent=" + comment
                    + " peers=" + peers;
        }

        @Override
        public void close() {
            for (com.sun.net.httpserver.HttpServer server : servers) {
                server.stop(0);
            }
        }
    }
}

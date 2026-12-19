package com.grafana.agento11y.sdk;

import static org.assertj.core.api.Assertions.assertThat;

import io.opentelemetry.api.GlobalOpenTelemetry;
import java.io.ByteArrayOutputStream;
import java.io.InputStream;
import java.net.InetSocketAddress;
import java.net.ServerSocket;
import java.net.Socket;
import java.net.SocketTimeoutException;
import java.nio.charset.StandardCharsets;
import java.time.Duration;
import java.util.List;
import java.util.Map;
import java.util.concurrent.atomic.AtomicReference;
import org.junit.jupiter.api.Test;

/**
 * Schemeless generation-export endpoints must follow the insecure flag.
 * Unset or false means TLS. Explicit http and https URLs stay as written.
 * These tests fail while a schemeless endpoint is still posted in cleartext.
 */
class SchemelessGenerationExportTlsTest {
    private static final String PROMPT_MARKER = "generation-prompt-marker";
    private static final String TOOL_RESULT_MARKER = "tool-result-marker";
    private static final String PLACEHOLDER_BEARER = "placeholder-token";
    private static final String PLACEHOLDER_USER = "placeholder-user";
    private static final String PLACEHOLDER_PASSWORD = "placeholder-password";

    @Test
    void clientPostsSchemelessEndpointWithUnsetInsecureOverTls() throws Exception {
        assertTlsWithoutSecrets(postThroughClient(null, bearerAuth(), false));
    }

    @Test
    void clientPostsSchemelessEndpointWithInsecureFalseOverTls() throws Exception {
        assertTlsWithoutSecrets(postThroughClient(Boolean.FALSE, basicAuth(), false));
    }

    @Test
    void clientPostsSchemelessEndpointWithInsecureTrueInCleartext() throws Exception {
        assertCleartextExport(postThroughClient(Boolean.TRUE, bearerAuth(), false), "Bearer " + PLACEHOLDER_BEARER);
    }

    @Test
    void explicitHttpUrlStaysCleartextWhenInsecureIsFalse() throws Exception {
        assertCleartextExport(postThroughClient(Boolean.FALSE, bearerAuth(), true), "Bearer " + PLACEHOLDER_BEARER);
    }

    @Test
    void explicitHttpsUrlStaysTlsWhenInsecureIsTrue() throws Exception {
        try (ServerSocket server = listen()) {
            byte[] captured = capture(server, () -> exportWithClient(httpsEndpoint(server), Boolean.TRUE, basicAuth()));
            assertTlsWithoutSecrets(captured);
        }
    }

    @Test
    void directExporterPostsSchemelessEndpointOverTls() throws Exception {
        try (ServerSocket server = listen()) {
            String endpoint = "127.0.0.1:" + server.getLocalPort();
            byte[] captured = capture(server, () -> {
                HttpGenerationExporter exporter = new HttpGenerationExporter(
                        endpoint,
                        Map.of("Authorization", "Bearer " + PLACEHOLDER_BEARER),
                        Duration.ofSeconds(1));
                try {
                    exporter.exportGenerations(new ExportGenerationsRequest()
                            .setGenerations(List.of(generationWithMarkers())));
                } catch (Exception ignored) {
                    // The peer accepts the TCP connection and does not complete a
                    // handshake or an HTTP response. The bytes already written are
                    // the assertion.
                }
            });
            assertTlsWithoutSecrets(captured);
        }
    }

    private static byte[] postThroughClient(Boolean insecure, AuthConfig auth, boolean explicitHttp) throws Exception {
        try (ServerSocket server = listen()) {
            String endpoint = explicitHttp ? httpEndpoint(server) : "127.0.0.1:" + server.getLocalPort();
            return capture(server, () -> exportWithClient(endpoint, insecure, auth));
        }
    }

    private static void exportWithClient(String endpoint, Boolean insecure, AuthConfig auth) {
        GenerationExportConfig export = new GenerationExportConfig()
                .setProtocol(GenerationExportProtocol.HTTP)
                .setEndpoint(endpoint)
                .setAuth(auth)
                .setInsecure(insecure)
                .setBatchSize(1)
                .setFlushInterval(Duration.ofMinutes(10))
                .setMaxRetries(0)
                .setExportTimeout(Duration.ofSeconds(1));
        Agento11yClientConfig config = new Agento11yClientConfig()
                .setTracer(GlobalOpenTelemetry.getTracer("schemeless-export-tls"))
                .setGenerationExport(export);
        try (Agento11yClient client = new Agento11yClient(config)) {
            GenerationResult result = TestFixtures.resultFixture().setSystemPrompt(PROMPT_MARKER);
            result.getOutput().get(1).getParts().get(0).getToolResult().setContent(TOOL_RESULT_MARKER);
            GenerationRecorder recorder = client.startGeneration(
                    TestFixtures.startFixture().setSystemPrompt(PROMPT_MARKER));
            recorder.setResult(result);
            recorder.end();
            client.shutdown();
        }
    }

    private static Generation generationWithMarkers() {
        Generation generation = new Generation().setId("gen-direct-1").setSystemPrompt(PROMPT_MARKER);
        generation.getInput().add(new Message()
                .setRole(MessageRole.USER)
                .setParts(List.of(MessagePart.text(PROMPT_MARKER))));
        generation.getOutput().add(new Message()
                .setRole(MessageRole.TOOL)
                .setParts(List.of(MessagePart.toolResult(
                        new ToolResultPart().setName("weather").setContent(TOOL_RESULT_MARKER)))));
        return generation;
    }

    private static AuthConfig bearerAuth() {
        return new AuthConfig().setMode(AuthMode.BEARER).setBearerToken(PLACEHOLDER_BEARER);
    }

    private static AuthConfig basicAuth() {
        return new AuthConfig()
                .setMode(AuthMode.BASIC)
                .setBasicUser(PLACEHOLDER_USER)
                .setBasicPassword(PLACEHOLDER_PASSWORD);
    }

    private static String httpEndpoint(ServerSocket server) {
        return "http://127.0.0.1:" + server.getLocalPort() + "/api/v1/generations:export";
    }

    private static String httpsEndpoint(ServerSocket server) {
        return "https://127.0.0.1:" + server.getLocalPort() + "/api/v1/generations:export";
    }

    private static ServerSocket listen() throws Exception {
        ServerSocket server = new ServerSocket();
        server.setReuseAddress(true);
        server.bind(new InetSocketAddress("127.0.0.1", 0));
        return server;
    }

    private static byte[] capture(ServerSocket server, Runnable export) throws Exception {
        AtomicReference<byte[]> captured = new AtomicReference<>();
        AtomicReference<Throwable> failure = new AtomicReference<>();
        Thread reader = new Thread(() -> {
            try (Socket socket = server.accept()) {
                captured.set(readAvailable(socket));
            } catch (Throwable throwable) {
                failure.set(throwable);
            }
        }, "schemeless-export-capture");
        reader.setDaemon(true);
        reader.start();
        try {
            export.run();
        } finally {
            reader.join(Duration.ofSeconds(5).toMillis());
            if (reader.isAlive()) {
                server.close();
                reader.join(Duration.ofSeconds(1).toMillis());
            }
        }
        if (failure.get() != null) {
            throw new AssertionError("capture failed", failure.get());
        }
        assertThat(captured.get()).as("export opened a connection to 127.0.0.1:%s", server.getLocalPort()).isNotNull();
        return captured.get();
    }

    private static byte[] readAvailable(Socket socket) throws Exception {
        socket.setSoTimeout(400);
        InputStream input = socket.getInputStream();
        ByteArrayOutputStream buffer = new ByteArrayOutputStream();
        byte[] chunk = new byte[4096];
        long deadline = System.nanoTime() + Duration.ofMillis(1200).toNanos();
        while (System.nanoTime() < deadline && buffer.size() < 1_000_000) {
            int read;
            try {
                read = input.read(chunk);
            } catch (SocketTimeoutException timedOut) {
                if (buffer.size() > 0) {
                    break;
                }
                continue;
            }
            if (read < 0) {
                break;
            }
            buffer.write(chunk, 0, read);
            byte[] bytes = buffer.toByteArray();
            if (bytes[0] == 0x16 && tlsRecordComplete(bytes)) {
                break;
            }
        }
        return buffer.toByteArray();
    }

    private static boolean tlsRecordComplete(byte[] bytes) {
        if (bytes.length < 5) {
            return false;
        }
        int length = ((bytes[3] & 0xff) << 8) | (bytes[4] & 0xff);
        return bytes.length >= 5 + length;
    }

    private static void assertTlsWithoutSecrets(byte[] captured) {
        String wire = new String(captured, StandardCharsets.ISO_8859_1);
        assertThat(captured).as("wire preview:%n%s", preview(wire)).isNotEmpty();
        assertThat(captured[0] & 0xff)
                .as(
                        "schemeless or explicit https export must start a TLS handshake; promptPresent=%s toolResultPresent=%s authorizationPresent=%s wire preview:%n%s",
                        wire.contains(PROMPT_MARKER),
                        wire.contains(TOOL_RESULT_MARKER),
                        wire.contains("Authorization"),
                        preview(wire))
                .isEqualTo(0x16);
        assertThat(wire).doesNotContain("Authorization");
        assertThat(wire).doesNotContain(PROMPT_MARKER);
        assertThat(wire).doesNotContain(TOOL_RESULT_MARKER);
        assertThat(wire).doesNotContain("POST /api/v1/generations:export");
    }

    private static void assertCleartextExport(byte[] captured, String authorizationValue) {
        String wire = new String(captured, StandardCharsets.ISO_8859_1);
        assertThat(wire).startsWith("POST /api/v1/generations:export HTTP/1.1");
        assertThat(wire).contains("Authorization: " + authorizationValue);
        assertThat(wire).contains(PROMPT_MARKER);
        assertThat(wire).contains(TOOL_RESULT_MARKER);
    }

    private static String preview(String wire) {
        String redacted = wire.replaceAll("(?i)Authorization:[^\\r\\n]*", "Authorization: <redacted>");
        String flattened = redacted.replace("\r", "\\r").replace("\n", "\\n");
        return flattened.length() <= 500 ? flattened : flattened.substring(0, 500);
    }
}

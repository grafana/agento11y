package com.grafana.agento11y.sdk;

import static org.assertj.core.api.Assertions.catchThrowable;

import com.sun.net.httpserver.HttpExchange;
import com.sun.net.httpserver.HttpServer;
import io.opentelemetry.api.GlobalOpenTelemetry;
import java.io.IOException;
import java.io.OutputStream;
import java.net.InetAddress;
import java.net.InetSocketAddress;
import java.time.Duration;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.IdentityHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.Timeout;

/**
 * Conversation ratings and HTTP generation export must not keep a response whose size is chosen by
 * the peer. The helper listens on the default API endpoint even when generation export is aimed at
 * another host, so a process that can accept that connection can offer a body large enough to
 * exhaust the caller.
 */
@Timeout(30)
class UnboundedHelperResponseTest {
    /** Larger than a fixed cap a response reader can apply without still tracking the peer's size. */
    private static final int OFFERED_BODY_BYTES = 20 * 1024 * 1024;

    private static final int DEFAULT_HELPER_PORT = 8080;

    @Test
    void submitConversationRatingDoesNotRetainOversizedDefaultHelperResponse() throws Exception {
        try (ResponsePeer peer = ResponsePeer.listenOnLocalhost(DEFAULT_HELPER_PORT)) {
            Agento11yClientConfig config = Agento11yEnvConfig.resolveFromEnv(
                            key -> switch (key) {
                                case Agento11yEnvConfig.ENV_ENDPOINT_PREFERRED -> "http://127.0.0.1:9";
                                case Agento11yEnvConfig.ENV_AUTH_MODE_PREFERRED -> "bearer";
                                case Agento11yEnvConfig.ENV_AUTH_TOKEN_PREFERRED -> "placeholder-token";
                                default -> null;
                            },
                            new Agento11yClientConfig().setTracer(GlobalOpenTelemetry.getTracer("test")))
                    .config();
            config.getGenerationExport().setFlushInterval(Duration.ofMinutes(10)).setMaxRetries(0);

            Throwable failure;
            try (Agento11yClient client = new Agento11yClient(config)) {
                failure = catchThrowable(() -> client.submitConversationRating(
                        "conv-1",
                        new SubmitConversationRatingRequest()
                                .setRatingId("rat-1")
                                .setRating(ConversationRatingValue.GOOD)));
            }

            assertResponseNotRetained(peer, failure);
        }
    }

    @Test
    void httpGenerationExportDoesNotRetainOversizedResponse() throws Exception {
        try (ResponsePeer peer = ResponsePeer.listen("127.0.0.1", 0)) {
            int port = peer.port();
            Agento11yClientConfig config = new Agento11yClientConfig()
                    .setTracer(GlobalOpenTelemetry.getTracer("test"))
                    .setGenerationExport(new GenerationExportConfig()
                            .setProtocol(GenerationExportProtocol.HTTP)
                            .setEndpoint("http://127.0.0.1:" + port)
                            .setFlushInterval(Duration.ofMinutes(10))
                            .setBatchSize(100)
                            .setMaxRetries(0));

            Throwable failure;
            try (Agento11yClient client = new Agento11yClient(config)) {
                GenerationRecorder recorder = client.startGeneration(TestFixtures.startFixture());
                recorder.setResult(TestFixtures.resultFixture());
                recorder.end();
                failure = catchThrowable(client::flush);
            }

            if (!peer.contacted()) {
                throw new AssertionError("generation export did not reach the configured endpoint: " + failureClass(failure));
            }
            assertResponseNotRetained(peer, failure);
        }
    }

    private static void assertResponseNotRetained(ResponsePeer peer, Throwable failure) throws InterruptedException {
        if (failure == null) {
            throw new AssertionError("oversized response was accepted");
        }
        peer.awaitHandlerSettled();
        long accepted = peer.acceptedBytes();
        int retained = retainedChars(failure);
        if (accepted >= OFFERED_BODY_BYTES || retained >= OFFERED_BODY_BYTES) {
            throw new AssertionError("response body was retained: acceptedBytes=" + accepted
                    + " retainedChars=" + retained
                    + " offeredBytes=" + OFFERED_BODY_BYTES
                    + " contacted=" + peer.contacted()
                    + " failure=" + failureClass(failure));
        }
    }

    private static int retainedChars(Throwable failure) {
        int retained = 0;
        Map<Throwable, Boolean> seen = new IdentityHashMap<>();
        List<Throwable> pending = new ArrayList<>();
        pending.add(failure);
        while (!pending.isEmpty()) {
            Throwable current = pending.remove(pending.size() - 1);
            if (current == null || seen.put(current, Boolean.TRUE) != null) {
                continue;
            }
            String message = current.getMessage();
            if (message != null) {
                retained = Math.max(retained, message.length());
            }
            pending.add(current.getCause());
            pending.addAll(Arrays.asList(current.getSuppressed()));
        }
        return retained;
    }

    private static String failureClass(Throwable failure) {
        if (failure == null) {
            return "none";
        }
        StringBuilder builder = new StringBuilder(failure.getClass().getName());
        Throwable cause = failure.getCause();
        if (cause != null) {
            builder.append(" caused by ").append(cause.getClass().getName());
        }
        return builder.toString();
    }

    /**
     * HTTP peer that offers a fixed oversized body and records how much of it the client accepted.
     * The handler completes when the write finishes or the client aborts the connection.
     */
    private static final class ResponsePeer implements AutoCloseable {
        private final AtomicBoolean contacted = new AtomicBoolean();
        private final AtomicLong accepted = new AtomicLong();
        private final AtomicInteger handlersInFlight = new AtomicInteger();
        private final ExecutorService executor = Executors.newCachedThreadPool(runnable -> {
            Thread thread = new Thread(runnable, "oversized-helper-response");
            thread.setDaemon(true);
            return thread;
        });
        private final List<HttpServer> servers = new ArrayList<>();

        static ResponsePeer listenOnLocalhost(int port) throws IOException {
            ResponsePeer peer = new ResponsePeer();
            try {
                for (InetAddress address : InetAddress.getAllByName("localhost")) {
                    peer.bind(address, port);
                }
                return peer;
            } catch (IOException exception) {
                peer.close();
                throw exception;
            }
        }

        static ResponsePeer listen(String host, int port) throws IOException {
            ResponsePeer peer = new ResponsePeer();
            try {
                peer.bind(InetAddress.getByName(host), port);
                return peer;
            } catch (IOException exception) {
                peer.close();
                throw exception;
            }
        }

        int port() {
            return servers.get(0).getAddress().getPort();
        }

        boolean contacted() {
            return contacted.get();
        }

        long acceptedBytes() {
            return accepted.get();
        }

        void awaitHandlerSettled() throws InterruptedException {
            if (!contacted.get()) {
                return;
            }
            // A client that stops reading leaves the write blocked. Waiting briefly lets every
            // handler that already finished record the last accepted chunk before the assertion.
            long deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(2);
            while (handlersInFlight.get() > 0 && System.nanoTime() < deadline) {
                Thread.sleep(20);
            }
        }

        private void bind(InetAddress address, int port) throws IOException {
            HttpServer server = HttpServer.create(new InetSocketAddress(address, port), 0);
            server.createContext("/", this::handle);
            server.setExecutor(executor);
            server.start();
            servers.add(server);
        }

        private void handle(HttpExchange exchange) throws IOException {
            handlersInFlight.incrementAndGet();
            contacted.set(true);
            try {
                exchange.getRequestBody().readAllBytes();
                byte[] chunk = new byte[8192];
                Arrays.fill(chunk, (byte) 'A');
                exchange.sendResponseHeaders(500, OFFERED_BODY_BYTES);
                try (OutputStream output = exchange.getResponseBody()) {
                    int remaining = OFFERED_BODY_BYTES;
                    while (remaining > 0) {
                        int count = Math.min(chunk.length, remaining);
                        output.write(chunk, 0, count);
                        output.flush();
                        accepted.addAndGet(count);
                        remaining -= count;
                    }
                }
            } catch (IOException ignored) {
                // The client stopped reading or closed the connection.
            } finally {
                exchange.close();
                handlersInFlight.decrementAndGet();
            }
        }

        @Override
        public void close() {
            for (HttpServer server : servers) {
                server.stop(0);
            }
            executor.shutdownNow();
        }
    }
}

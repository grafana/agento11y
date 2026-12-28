package com.grafana.agento11y.sdk;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.catchThrowable;

import java.io.EOFException;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.InetAddress;
import java.net.ServerSocket;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.time.Duration;
import java.util.Locale;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicLong;
import java.util.concurrent.atomic.AtomicReference;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.Timeout;

/**
 * A generation export or conversation-rating response must not be buffered in
 * full when the peer advertises a body far larger than a result document.
 *
 * <p>The default client posts those calls to {@code http://localhost:8080}
 * (generation path {@code /api/v1/generations:export}) and applies a request
 * timeout that does not limit the body. These tests stand in for that peer on
 * an ephemeral port and drive the same client methods a flush and a rating
 * submission use. gRPC generation export is not covered: its channel builder
 * rejects an inbound message past a fixed cap before the message is assembled.
 */
@Timeout(30)
class UnboundedExportResponseTest {
    /**
     * Larger than a generation-export or rating result, and larger than the
     * kernel can queue on the loopback socket without the client reading it.
     */
    private static final int OFFERED_BODY_BYTES = 32 * 1024 * 1024;

    /**
     * Ceiling for how much of {@link #OFFERED_BODY_BYTES} the client may pull.
     * Leaves room for a cap sized for a result document plus the loopback
     * receive window, and still rejects a handler that keeps the whole body.
     */
    private static final int MAX_BYTES_PULLED = 12 * 1024 * 1024;

    /** Present only in the last bytes of the offered body. */
    private static final String TAIL_MARKER = "EXPORT_RESPONSE_TAIL_MARKER";

    @Test
    void generationFlushDoesNotBufferAnOversizedErrorResponse() throws Exception {
        assertCallDoesNotBufferOversizedBody(500, true);
    }

    @Test
    void generationFlushDoesNotBufferAnOversizedSuccessStatusResponse() throws Exception {
        assertCallDoesNotBufferOversizedBody(200, true);
    }

    @Test
    void conversationRatingDoesNotBufferAnOversizedErrorResponse() throws Exception {
        assertCallDoesNotBufferOversizedBody(500, false);
    }

    @Test
    void conversationRatingDoesNotBufferAnOversizedSuccessStatusResponse() throws Exception {
        assertCallDoesNotBufferOversizedBody(200, false);
    }

    private static void assertCallDoesNotBufferOversizedBody(int status, boolean generationExport) throws Exception {
        try (OversizedHttpPeer peer = new OversizedHttpPeer(status, OFFERED_BODY_BYTES)) {
            Throwable thrown = catchThrowable(() -> {
                if (generationExport) {
                    flushOneGeneration(peer.port());
                } else {
                    submitOneRating(peer.port());
                }
            });
            assertThat(peer.awaitFinished()).isTrue();
            assertThat(peer.failure()).isNull();
            assertThat(peer.requestLine())
                    .as("client reached the export or rating call")
                    .startsWith("POST ");

            assertThat(peer.bodyBytesWritten())
                    .as("bytes of the %s-byte response the client pulled (status %s)", OFFERED_BODY_BYTES, status)
                    .isLessThanOrEqualTo(MAX_BYTES_PULLED);
            assertThat(thrown)
                    .as("an oversized response is not a successful export or rating")
                    .isNotNull();
            String retained = throwableText(thrown);
            assertThat(retained).doesNotContain(TAIL_MARKER);
            assertThat(longestMessage(thrown))
                    .as("error path must not keep a copy of the oversized body")
                    .isLessThanOrEqualTo(MAX_BYTES_PULLED);
        }
    }

    private static void flushOneGeneration(int port) {
        Agento11yClientConfig config = new Agento11yClientConfig()
                .setGenerationExport(new GenerationExportConfig()
                        .setProtocol(GenerationExportProtocol.HTTP)
                        .setEndpoint("http://127.0.0.1:" + port + "/api/v1/generations:export")
                        .setBatchSize(1)
                        .setFlushInterval(Duration.ofMinutes(10))
                        .setMaxRetries(0)
                        .setExportTimeout(Duration.ofSeconds(20)));
        try (Agento11yClient client = new Agento11yClient(config)) {
            GenerationRecorder recorder = client.startGeneration(TestFixtures.startFixture());
            recorder.setResult(TestFixtures.resultFixture());
            recorder.end();
            client.flush();
        }
    }

    private static void submitOneRating(int port) {
        Agento11yClientConfig config = new Agento11yClientConfig()
                .setApi(new ApiConfig().setEndpoint("http://127.0.0.1:" + port))
                .setGenerationExport(new GenerationExportConfig()
                        .setProtocol(GenerationExportProtocol.NONE)
                        .setEndpoint("http://127.0.0.1:" + port)
                        .setFlushInterval(Duration.ZERO)
                        .setMaxRetries(0));
        try (Agento11yClient client = new Agento11yClient(config)) {
            client.submitConversationRating(
                    "conv-1",
                    new SubmitConversationRatingRequest()
                            .setRatingId("rat-1")
                            .setRating(ConversationRatingValue.BAD));
        }
    }

    private static String throwableText(Throwable thrown) {
        StringBuilder text = new StringBuilder();
        appendThrowable(text, thrown, 0);
        return text.toString();
    }

    private static void appendThrowable(StringBuilder text, Throwable thrown, int depth) {
        if (thrown == null || depth > 8) {
            return;
        }
        if (thrown.getMessage() != null) {
            text.append(thrown.getMessage()).append('\n');
        }
        for (Throwable suppressed : thrown.getSuppressed()) {
            appendThrowable(text, suppressed, depth + 1);
        }
        appendThrowable(text, thrown.getCause(), depth + 1);
    }

    private static int longestMessage(Throwable thrown) {
        return longestMessage(thrown, 0);
    }

    private static int longestMessage(Throwable thrown, int depth) {
        if (thrown == null || depth > 8) {
            return 0;
        }
        int longest = thrown.getMessage() == null ? 0 : thrown.getMessage().length();
        for (Throwable suppressed : thrown.getSuppressed()) {
            longest = Math.max(longest, longestMessage(suppressed, depth + 1));
        }
        return Math.max(longest, longestMessage(thrown.getCause(), depth + 1));
    }

    /**
     * Speaks just enough HTTP/1.1 to answer one POST with a body of
     * {@code bodyBytes}, the last bytes of which are {@link #TAIL_MARKER}.
     * Counts body bytes the socket accepted before the client stopped reading.
     */
    private static final class OversizedHttpPeer implements AutoCloseable {
        private final ServerSocket serverSocket;
        private final int bodyBytes;
        private final int status;
        private final AtomicLong bodyBytesWritten = new AtomicLong();
        private final AtomicReference<Throwable> failure = new AtomicReference<>();
        private final AtomicReference<String> requestLine = new AtomicReference<>("");
        private final CountDownLatch finished = new CountDownLatch(1);
        private final Thread thread;

        private OversizedHttpPeer(int status, int bodyBytes) throws IOException {
            this.status = status;
            this.bodyBytes = bodyBytes;
            this.serverSocket = new ServerSocket(0, 1, InetAddress.getByName("127.0.0.1"));
            this.serverSocket.setSoTimeout(20_000);
            this.thread = new Thread(this::serve, "oversized-http-peer");
            this.thread.setDaemon(true);
            this.thread.start();
        }

        private int port() {
            return serverSocket.getLocalPort();
        }

        private long bodyBytesWritten() {
            return bodyBytesWritten.get();
        }

        private Throwable failure() {
            return failure.get();
        }

        private String requestLine() {
            return requestLine.get();
        }

        private boolean awaitFinished() throws InterruptedException {
            return finished.await(20, TimeUnit.SECONDS);
        }

        private void serve() {
            try (Socket socket = serverSocket.accept()) {
                socket.setSoTimeout(20_000);
                socket.setTcpNoDelay(true);
                InputStream input = socket.getInputStream();
                OutputStream output = socket.getOutputStream();
                requestLine.set(readRequest(input));
                writeResponse(output);
            } catch (Exception exception) {
                failure.set(exception);
            } finally {
                finished.countDown();
            }
        }

        private String readRequest(InputStream input) throws IOException {
            StringBuilder headers = new StringBuilder();
            int matched = 0;
            byte[] delimiter = {'\r', '\n', '\r', '\n'};
            while (matched < delimiter.length) {
                int value = input.read();
                if (value < 0) {
                    throw new EOFException("export request ended before headers");
                }
                headers.append((char) value);
                if (value == delimiter[matched]) {
                    matched++;
                } else {
                    matched = value == '\r' ? 1 : 0;
                }
                if (headers.length() > 64 * 1024) {
                    throw new IOException("export request headers exceeded 64KiB");
                }
            }
            String headerText = headers.toString();
            int contentLength = 0;
            for (String line : headerText.split("\r\n")) {
                if (line.toLowerCase(Locale.ROOT).startsWith("content-length:")) {
                    contentLength = Integer.parseInt(line.substring(line.indexOf(':') + 1).trim());
                }
            }
            int remaining = contentLength;
            byte[] buffer = new byte[4096];
            while (remaining > 0) {
                int read = input.read(buffer, 0, Math.min(buffer.length, remaining));
                if (read < 0) {
                    break;
                }
                remaining -= read;
            }
            int lineEnd = headerText.indexOf("\r\n");
            return lineEnd < 0 ? headerText : headerText.substring(0, lineEnd);
        }

        private void writeResponse(OutputStream output) throws IOException {
            byte[] marker = TAIL_MARKER.getBytes(StandardCharsets.US_ASCII);
            if (marker.length >= bodyBytes) {
                throw new IOException("offered body is smaller than the tail marker");
            }
            String head = "HTTP/1.1 " + status + " OK\r\n"
                    + "Content-Type: application/json\r\n"
                    + "Content-Length: " + bodyBytes + "\r\n"
                    + "Connection: close\r\n"
                    + "\r\n";
            output.write(head.getBytes(StandardCharsets.US_ASCII));
            output.flush();

            byte[] chunk = new byte[8192];
            long prefix = bodyBytes - marker.length;
            long sent = 0;
            try {
                while (sent < prefix) {
                    int length = (int) Math.min(chunk.length, prefix - sent);
                    output.write(chunk, 0, length);
                    sent += length;
                    bodyBytesWritten.addAndGet(length);
                }
                output.write(marker);
                bodyBytesWritten.addAndGet(marker.length);
                output.flush();
            } catch (IOException closed) {
                // The client stopped reading and dropped the connection.
            }
        }

        @Override
        public void close() throws IOException {
            serverSocket.close();
            try {
                thread.join(5_000);
            } catch (InterruptedException interrupted) {
                Thread.currentThread().interrupt();
            }
        }
    }
}

package com.grafana.agento11y.sdk;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;

import com.fasterxml.jackson.databind.JsonNode;
import io.opentelemetry.api.common.AttributeKey;
import io.opentelemetry.api.trace.SpanKind;
import io.opentelemetry.api.trace.StatusCode;
import io.opentelemetry.context.Scope;
import io.opentelemetry.sdk.testing.exporter.InMemorySpanExporter;
import io.opentelemetry.sdk.trace.SdkTracerProvider;
import io.opentelemetry.sdk.trace.data.SpanData;
import io.opentelemetry.sdk.trace.export.SimpleSpanProcessor;
import java.io.IOException;
import java.nio.file.Files;
import java.nio.file.Path;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.function.Function;
import java.util.stream.Collectors;
import java.util.stream.Stream;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.Arguments;
import org.junit.jupiter.params.provider.CsvSource;
import org.junit.jupiter.params.provider.MethodSource;

class AgentRunTest {
    private static JsonNode fixture() throws IOException {
        Path directory = Path.of(System.getProperty("user.dir")).toAbsolutePath();
        while (directory != null) {
            Path file = directory.resolve("conformance/agent-runs/cases.json");
            if (Files.isRegularFile(file)) {
                JsonNode root = Json.MAPPER.readTree(file.toFile());
                assertThat(root.path("version").asInt()).isEqualTo(1);
                return root;
            }
            directory = directory.getParent();
        }
        throw new IOException("conformance/agent-runs/cases.json not found");
    }

    static Stream<Arguments> agentRunCases() throws IOException {
        JsonNode root = fixture();
        List<Arguments> cases = new ArrayList<>();
        root.path("cases").forEach(test -> cases.add(Arguments.of(test.path("id").asText(), test, root)));
        return cases.stream();
    }

    private static Agento11yClient newClient(SdkTracerProvider tracer, Agento11yClientConfig config) {
        return new Agento11yClient(config
                .setTracer(tracer.get("agent-run-test"))
                .setGenerationExporter(new TestFixtures.CapturingExporter()));
    }

    private static Map<String, String> stringAttributes(SpanData span) {
        Map<String, String> attributes = new LinkedHashMap<>();
        span.getAttributes().forEach((key, value) -> attributes.put(key.getKey(), String.valueOf(value)));
        return attributes;
    }

    @ParameterizedTest(name = "agent run: {0}")
    @MethodSource("agentRunCases")
    void agentRunContract(String id, JsonNode test, JsonNode root) {
        JsonNode start = test.path("start");
        InMemorySpanExporter spans = InMemorySpanExporter.create();
        try (SdkTracerProvider tracer = SdkTracerProvider.builder().addSpanProcessor(SimpleSpanProcessor.create(spans)).build();
                Agento11yClient client = newClient(tracer, new Agento11yClientConfig())) {
            AgentRunRecorder recorder = client.startAgentRun(new AgentRunStart()
                    .setAgentName(start.path("agent_name").asText())
                    .setAgentVersion(start.path("agent_version").asText())
                    .setConversationId(start.path("conversation_id").asText()));
            if (test.has("error")) {
                recorder.setCallError(new IllegalStateException(test.path("error").asText()));
            }
            if (test.has("paused_seconds")) {
                recorder.setPausedDuration(Duration.ofNanos(Math.round(test.path("paused_seconds").asDouble() * 1e9)));
            }
            recorder.end();

            assertThat(spans.getFinishedSpanItems()).hasSize(1);
            SpanData span = spans.getFinishedSpanItems().get(0);
            assertThat(span.getName()).isEqualTo(test.path("span_name").asText());
            assertThat(span.getKind()).isEqualTo(SpanKind.INTERNAL);
            if ("ERROR".equals(test.path("status").asText())) {
                assertThat(span.getStatus().getStatusCode()).isEqualTo(StatusCode.ERROR);
                assertThat(span.getStatus().getDescription()).isEqualTo(test.path("status_description").asText());
            } else {
                assertThat(span.getStatus().getStatusCode()).isEqualTo(StatusCode.OK);
            }

            Map<String, String> attributes = stringAttributes(span);
            assertThat(attributes.remove("agento11y.sdk.name")).isEqualTo("sdk-java");
            Map<String, String> expected = new LinkedHashMap<>();
            test.path("attributes").fields().forEachRemaining(entry -> expected.put(entry.getKey(), entry.getValue().asText()));
            assertThat(attributes).containsExactlyInAnyOrderEntriesOf(expected);
            root.path("forbidden_attributes").forEach(key -> assertThat(attributes).doesNotContainKey(key.asText()));
            if (test.has("error")) {
                assertThat(span.getEvents()).isEmpty();
                assertThat(attributes.values()).noneMatch(value -> value.contains(test.path("error").asText()));
            }
        }
    }

    @Test
    void runIsTheParentOfItsGenerationsAndTools() throws Exception {
        InMemorySpanExporter spans = InMemorySpanExporter.create();
        try (SdkTracerProvider tracer = SdkTracerProvider.builder().addSpanProcessor(SimpleSpanProcessor.create(spans)).build();
                Agento11yClient client = newClient(tracer, new Agento11yClientConfig())) {
            client.withAgentRun(
                    new AgentRunStart().setAgentName("GDPAgent").setAgentVersion("1.2.0").setConversationId("conv-1"),
                    run -> {
                        client.startGeneration(new GenerationStart()
                                .setModel(new ModelRef().setProvider("openai").setName("gpt-5"))).end();
                        client.startToolExecution(new ToolExecutionStart().setToolName("search")).end();
                        return null;
                    });

            Map<String, SpanData> byOperation = spans.getFinishedSpanItems().stream().collect(Collectors.toMap(
                    span -> span.getAttributes().get(AttributeKey.stringKey("gen_ai.operation.name")),
                    Function.identity()));
            SpanData run = byOperation.get("invoke_agent");
            for (String operation : List.of("generateText", "execute_tool")) {
                SpanData child = byOperation.get(operation);
                assertThat(child.getParentSpanId()).as(operation).isEqualTo(run.getSpanId());
                Map<String, String> attributes = stringAttributes(child);
                assertThat(attributes).containsEntry("gen_ai.agent.name", "GDPAgent");
                assertThat(attributes).containsEntry("gen_ai.agent.version", "1.2.0");
                assertThat(attributes).containsEntry("gen_ai.conversation.id", "conv-1");
            }
        }
    }

    @Test
    void runReadsIdentityFromContextThenClient() {
        InMemorySpanExporter spans = InMemorySpanExporter.create();
        try (SdkTracerProvider tracer = SdkTracerProvider.builder().addSpanProcessor(SimpleSpanProcessor.create(spans)).build();
                Agento11yClient client = newClient(tracer, new Agento11yClientConfig()
                        .setAgentName("client-agent").setAgentVersion("client-version"))) {
            try (Scope name = Agento11yContext.withAgentName("context-agent");
                    Scope conversation = Agento11yContext.withConversationId("conv-ctx")) {
                client.startAgentRun(null).end();
            }
            client.startAgentRun(new AgentRunStart()).end();

            List<SpanData> finished = spans.getFinishedSpanItems();
            Map<String, String> first = stringAttributes(finished.get(0));
            Map<String, String> second = stringAttributes(finished.get(1));
            assertThat(first).containsEntry("gen_ai.agent.name", "context-agent");
            assertThat(first).containsEntry("gen_ai.agent.version", "client-version");
            assertThat(first).containsEntry("gen_ai.conversation.id", "conv-ctx");
            assertThat(second).containsEntry("gen_ai.agent.name", "client-agent");
            assertThat(second).doesNotContainKey("gen_ai.conversation.id");
        }
    }

    @Test
    void withAgentRunRecordsAThrownErrorAndEndsOnce() {
        InMemorySpanExporter spans = InMemorySpanExporter.create();
        try (SdkTracerProvider tracer = SdkTracerProvider.builder().addSpanProcessor(SimpleSpanProcessor.create(spans)).build();
                Agento11yClient client = newClient(tracer, new Agento11yClientConfig().setTags(Map.of("team", "obs")))) {
            assertThatThrownBy(() -> client.withAgentRun(new AgentRunStart().setAgentName("planner"), run -> {
                run.end();
                throw new IllegalStateException("private model output");
            })).hasMessage("private model output");
            assertThat(spans.getFinishedSpanItems()).hasSize(1);
            assertThat(stringAttributes(spans.getFinishedSpanItems().get(0))).containsEntry("agento11y.tag.team", "obs");

            assertThatThrownBy(() -> client.withAgentRun(new AgentRunStart().setAgentName("planner"), run -> {
                throw new IllegalStateException("private model output");
            })).isInstanceOf(IllegalStateException.class);
            SpanData failed = spans.getFinishedSpanItems().get(1);
            assertThat(failed.getStatus().getStatusCode()).isEqualTo(StatusCode.ERROR);
            assertThat(stringAttributes(failed)).containsEntry("error.type", "agent_run_error");
            assertThat(failed.getEvents()).isEmpty();
        }
    }

    @ParameterizedTest(name = "paused {0} ms")
    @CsvSource({"-1, 0", "0, 0", "90000, 90"})
    void pausedDurationKeepsTheRealStart(long pausedMillis, double wantSeconds) {
        Instant startedAt = Instant.parse("2026-01-02T03:04:05Z");
        InMemorySpanExporter spans = InMemorySpanExporter.create();
        try (SdkTracerProvider tracer = SdkTracerProvider.builder().addSpanProcessor(SimpleSpanProcessor.create(spans)).build();
                Agento11yClient client = newClient(tracer, new Agento11yClientConfig())) {
            AgentRunRecorder recorder = client.startAgentRun(new AgentRunStart().setAgentName("planner").setStartedAt(startedAt));
            recorder.setPausedDuration(Duration.ofMillis(pausedMillis));
            recorder.end();

            SpanData span = spans.getFinishedSpanItems().get(0);
            assertThat(span.getStartEpochNanos()).isEqualTo(startedAt.getEpochSecond() * 1_000_000_000L);
            Double paused = span.getAttributes().get(AttributeKey.doubleKey("agento11y.agent_run.paused_duration"));
            if (wantSeconds == 0) {
                assertThat(paused).isNull();
            } else {
                assertThat(paused).isEqualTo(wantSeconds);
            }
        }
    }
}

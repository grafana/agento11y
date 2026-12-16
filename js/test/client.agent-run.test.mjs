import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { context, SpanKind, SpanStatusCode } from '@opentelemetry/api';
import { AsyncLocalStorageContextManager } from '@opentelemetry/context-async-hooks';
import { BasicTracerProvider, InMemorySpanExporter, SimpleSpanProcessor } from '@opentelemetry/sdk-trace-base';
import { Agento11yClient, withAgentName, withConversationId } from '../.test-dist/index.js';

const __dirname = dirname(fileURLToPath(import.meta.url));
const fixture = JSON.parse(readFileSync(join(__dirname, '../../conformance/agent-runs/cases.json'), 'utf8'));
const contextManager = new AsyncLocalStorageContextManager();

// The application, not Agento11yClient, owns async context propagation.
test.before(() => {
  contextManager.enable();
  assert.equal(context.setGlobalContextManager(contextManager), true);
});
test.after(() => {
  context.disable();
  contextManager.disable();
});

function newHarness(config = {}) {
  const spanExporter = new InMemorySpanExporter();
  const traceProvider = new BasicTracerProvider({ spanProcessors: [new SimpleSpanProcessor(spanExporter)] });
  const client = new Agento11yClient({
    tracer: traceProvider.getTracer('agento11y-agent-run-test'),
    generationExport: { protocol: 'none', flushIntervalMs: 0 },
    ...config,
  });
  return { client, spanExporter, traceProvider };
}

async function shutdown(harness) {
  await harness.client.shutdown();
  await harness.traceProvider.shutdown();
}

for (const tc of fixture.cases) {
  test(`agent run conformance: ${tc.id}`, async () => {
    const harness = newHarness();
    try {
      const recorder = harness.client.startAgentRun({
        agentName: tc.start.agent_name,
        agentVersion: tc.start.agent_version,
        conversationId: tc.start.conversation_id,
      });
      if (tc.error !== undefined) {
        recorder.setCallError(new Error(tc.error));
      }
      if (tc.paused_seconds !== undefined) {
        recorder.setPausedDurationMs(tc.paused_seconds * 1000);
      }
      recorder.end();

      const spans = harness.spanExporter.getFinishedSpans();
      assert.equal(spans.length, 1);
      const [span] = spans;
      assert.equal(span.name, tc.span_name);
      assert.equal(span.kind, SpanKind.INTERNAL);
      if (tc.status === 'ERROR') {
        assert.equal(span.status.code, SpanStatusCode.ERROR);
        assert.equal(span.status.message, tc.status_description);
      } else {
        assert.equal(span.status.code, SpanStatusCode.OK);
      }

      const attributes = Object.fromEntries(
        Object.entries(span.attributes).map(([key, value]) => [key, String(value)]),
      );
      assert.equal(attributes['agento11y.sdk.name'], 'sdk-js');
      delete attributes['agento11y.sdk.name'];
      assert.deepEqual(attributes, tc.attributes);
      for (const key of fixture.forbidden_attributes) {
        assert.equal(key in attributes, false, `${key} must not be set`);
      }
      if (tc.error !== undefined) {
        assert.equal(span.events.length, 0);
        for (const value of Object.values(attributes)) {
          assert.equal(value.includes(tc.error), false);
        }
      }
    } finally {
      await shutdown(harness);
    }
  });
}

test('agent run callback makes the run the parent of its generations and tools', async () => {
  const harness = newHarness();
  try {
    await harness.client.startAgentRun(
      { agentName: 'GDPAgent', agentVersion: '1.2.0', conversationId: 'conv-1' },
      async () => {
        await Promise.resolve();
        const generation = harness.client.startGeneration({ model: { provider: 'openai', name: 'gpt-5' } });
        generation.end();
        const tool = harness.client.startToolExecution({ toolName: 'search' });
        tool.end();
      },
    );

    const byOperation = Object.fromEntries(
      harness.spanExporter.getFinishedSpans().map((span) => [span.attributes['gen_ai.operation.name'], span]),
    );
    const run = byOperation.invoke_agent;
    for (const operation of ['generateText', 'execute_tool']) {
      const child = byOperation[operation];
      assert.equal(child.parentSpanContext?.spanId, run.spanContext().spanId, `${operation} parent`);
      assert.equal(child.attributes['gen_ai.agent.name'], 'GDPAgent');
      assert.equal(child.attributes['gen_ai.agent.version'], '1.2.0');
      assert.equal(child.attributes['gen_ai.conversation.id'], 'conv-1');
    }
  } finally {
    await shutdown(harness);
  }
});

test('agent run reads identity from the context, then the client', async () => {
  const harness = newHarness({ agentName: 'client-agent', agentVersion: 'client-version' });
  try {
    withAgentName('context-agent', () => withConversationId('conv-ctx', () => harness.client.startAgentRun().end()));
    harness.client.startAgentRun().end();

    const [first, second] = harness.spanExporter.getFinishedSpans().map((span) => span.attributes);
    assert.equal(first['gen_ai.agent.name'], 'context-agent');
    assert.equal(first['gen_ai.agent.version'], 'client-version');
    assert.equal(first['gen_ai.conversation.id'], 'conv-ctx');
    assert.equal(second['gen_ai.agent.name'], 'client-agent');
    assert.equal('gen_ai.conversation.id' in second, false);
  } finally {
    await shutdown(harness);
  }
});

test('agent run callback records a thrown error and ends the span once', async () => {
  const harness = newHarness({ tags: { team: 'obs' } });
  try {
    await assert.rejects(
      harness.client.startAgentRun({ agentName: 'planner' }, async (recorder) => {
        recorder.end();
        throw new Error('private model output');
      }),
      /private model output/,
    );
    const spans = harness.spanExporter.getFinishedSpans();
    assert.equal(spans.length, 1);
    assert.equal(spans[0].attributes['agento11y.tag.team'], 'obs');

    await assert.rejects(
      harness.client.startAgentRun({ agentName: 'planner' }, async () => {
        throw new Error('private model output');
      }),
    );
    const failed = harness.spanExporter.getFinishedSpans()[1];
    assert.equal(failed.status.code, SpanStatusCode.ERROR);
    assert.equal(failed.attributes['error.type'], 'agent_run_error');
    assert.equal(failed.events.length, 0);
  } finally {
    await shutdown(harness);
  }
});

test('agent run paused duration keeps the real start and skips no pause', async () => {
  const startedAt = new Date('2026-01-02T03:04:05Z');
  const cases = [
    { name: 'not paused', paused: undefined, want: undefined },
    { name: 'zero', paused: 0, want: undefined },
    { name: 'negative', paused: -1000, want: undefined },
    { name: 'later call replaces earlier', paused: [60_000, 90_000], want: 90 },
  ];
  for (const tc of cases) {
    const harness = newHarness();
    try {
      const recorder = harness.client.startAgentRun({ agentName: 'planner', startedAt });
      for (const paused of [tc.paused].flat()) {
        if (paused !== undefined) {
          recorder.setPausedDurationMs(paused);
        }
      }
      recorder.end();
      const [span] = harness.spanExporter.getFinishedSpans();
      assert.deepEqual(span.startTime, [Math.floor(startedAt.getTime() / 1000), 0], tc.name);
      assert.equal(span.attributes['agento11y.agent_run.paused_duration'], tc.want, tc.name);
    } finally {
      await shutdown(harness);
    }
  }
});

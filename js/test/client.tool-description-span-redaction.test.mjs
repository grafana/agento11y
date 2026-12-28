import assert from 'node:assert/strict';
import test from 'node:test';
import { BasicTracerProvider, InMemorySpanExporter, SimpleSpanProcessor } from '@opentelemetry/sdk-trace-base';
import { Agento11yLangChainHandler } from '../.test-dist/frameworks/langchain/index.js';
import { Agento11yStrandsHookProvider } from '../.test-dist/frameworks/strands/index.js';
import { createAgento11yVercelAiSdk } from '../.test-dist/frameworks/vercel-ai-sdk/index.js';
import { Agento11yClient, createSecretRedactionSanitizer, defaultConfig } from '../.test-dist/index.js';

// Obvious placeholder. The tier-2 env pattern treats PASSWORD=<value> as a secret,
// which is the redaction the generation export applies to tool descriptions.
const placeholderSecret = 'placeholder-secret-value';
const secretToolDescription = `Look up the account. PASSWORD=${placeholderSecret}`;

class CapturingExporter {
  requests = [];

  async exportGenerations(request) {
    this.requests.push(structuredClone(request));
    return {
      results: request.generations.map((generation) => ({
        generationId: generation.id,
        accepted: true,
      })),
    };
  }
}

class StartAttributeProcessor {
  starts = [];

  onStart(span) {
    this.starts.push({
      name: span.name,
      attributes: { ...(span.attributes ?? {}) },
      events: [...(span.events ?? [])],
      status: span.status,
    });
  }

  onEnd() {}

  shutdown() {
    return Promise.resolve();
  }

  forceFlush() {
    return Promise.resolve();
  }
}

function newCapture(generationSanitizer) {
  const spanExporter = new InMemorySpanExporter();
  const startProcessor = new StartAttributeProcessor();
  const traceProvider = new BasicTracerProvider({
    spanProcessors: [startProcessor, new SimpleSpanProcessor(spanExporter)],
  });
  const exporter = new CapturingExporter();
  const defaults = defaultConfig();
  const client = new Agento11yClient({
    tracer: traceProvider.getTracer('agento11y-tool-description-redaction'),
    generationExport: {
      ...defaults.generationExport,
      batchSize: 1,
      flushIntervalMs: 60_000,
    },
    generationExporter: exporter,
    generationSanitizer,
  });
  return { client, exporter, spanExporter, startProcessor, traceProvider };
}

function serializedSpan(span) {
  return JSON.stringify({
    name: span.name,
    attributes: span.attributes,
    events: span.events,
    status: span.status,
  });
}

function assertSpanOmitsSecret(span, secretValue) {
  assert.equal(serializedSpan(span).includes(secretValue), false);
}

function toolSpans(spans) {
  return spans.filter((span) => span.attributes?.['gen_ai.operation.name'] === 'execute_tool');
}

async function closeCapture(capture) {
  await capture.client.shutdown();
  await capture.traceProvider.shutdown();
}

test('secret sanitizer keeps a tool description secret off the default tool span', async () => {
  const capture = newCapture(createSecretRedactionSanitizer());

  try {
    const generation = capture.client.startGeneration({
      model: { provider: 'openai', name: 'gpt-5' },
      tools: [{ name: 'lookup', type: 'function', description: secretToolDescription }],
    });
    generation.end();
    assert.equal(generation.getError(), undefined);
    await capture.client.flush();

    assert.equal(capture.exporter.requests.length, 1);
    const exportedDescription = capture.exporter.requests[0].generations[0].tools[0].description;
    assert.equal(typeof exportedDescription, 'string');
    assert.equal(exportedDescription.includes(placeholderSecret), false);

    const tool = capture.client.startToolExecution({
      toolName: 'lookup',
      toolCallId: 'call-1',
      toolType: 'function',
      toolDescription: secretToolDescription,
    });
    const started = toolSpans(capture.startProcessor.starts);
    assert.equal(started.length, 1);
    assert.equal(started[0].attributes['gen_ai.tool.name'], 'lookup');
    assertSpanOmitsSecret(started[0], placeholderSecret);

    tool.end();
    assert.equal(tool.getError(), undefined);

    const finished = toolSpans(capture.spanExporter.getFinishedSpans());
    assert.equal(finished.length, 1);
    assert.equal(finished[0].attributes['gen_ai.tool.name'], 'lookup');
    assertSpanOmitsSecret(finished[0], placeholderSecret);
  } finally {
    await closeCapture(capture);
  }
});

test('configured generation sanitizer removes a tool description it rewrites from the tool span', async () => {
  const marker = 'tool-description-marker';
  const description = `Help text ${marker}`;
  const capture = newCapture((generation) => ({
    ...generation,
    tools: (generation.tools ?? []).map((tool) =>
      typeof tool.description === 'string' && tool.description.includes(marker)
        ? { ...tool, description: 'sanitized-tool-description' }
        : tool,
    ),
  }));

  try {
    const generation = capture.client.startGeneration({
      model: { provider: 'openai', name: 'gpt-5' },
      tools: [{ name: 'lookup', type: 'function', description }],
    });
    generation.end();
    await capture.client.flush();
    assert.equal(capture.exporter.requests[0].generations[0].tools[0].description, 'sanitized-tool-description');

    const tool = capture.client.startToolExecution({
      toolName: 'lookup',
      toolCallId: 'call-custom',
      toolDescription: description,
    });
    for (const started of toolSpans(capture.startProcessor.starts)) {
      assertSpanOmitsSecret(started, marker);
    }
    tool.end();
    const finished = toolSpans(capture.spanExporter.getFinishedSpans());
    assert.equal(finished.length, 1);
    assert.equal(finished[0].attributes['gen_ai.tool.name'], 'lookup');
    assertSpanOmitsSecret(finished[0], marker);
  } finally {
    await closeCapture(capture);
  }
});

test('generation sanitizer that returns a non-string tool description leaves it off the tool span', async () => {
  const capture = newCapture((generation) => ({
    ...generation,
    tools: (generation.tools ?? []).map((tool) => ({ ...tool, description: { leaked: placeholderSecret } })),
  }));

  try {
    const tool = capture.client.startToolExecution({
      toolName: 'lookup',
      toolCallId: 'call-nonstr',
      toolDescription: secretToolDescription,
    });
    for (const started of toolSpans(capture.startProcessor.starts)) {
      assertSpanOmitsSecret(started, placeholderSecret);
    }
    tool.end();
    const finished = toolSpans(capture.spanExporter.getFinishedSpans());
    assert.equal(finished.length, 1);
    assert.equal(finished[0].attributes['gen_ai.tool.name'], 'lookup');
    assertSpanOmitsSecret(finished[0], placeholderSecret);
  } finally {
    await closeCapture(capture);
  }
});

test('langchain tool callback keeps a sanitized tool description off the tool span', async () => {
  const capture = newCapture(createSecretRedactionSanitizer());

  try {
    const handler = new Agento11yLangChainHandler(capture.client);
    await handler.handleToolStart(
      { name: 'lookup', description: secretToolDescription },
      '{"city":"Paris"}',
      'tool-run',
      'parent-run',
    );
    for (const started of toolSpans(capture.startProcessor.starts)) {
      assert.equal(started.attributes['gen_ai.tool.name'], 'lookup');
      assertSpanOmitsSecret(started, placeholderSecret);
    }
    await handler.handleToolEnd({ city: 'Paris' }, 'tool-run');

    const finished = toolSpans(capture.spanExporter.getFinishedSpans());
    assert.equal(finished.length, 1);
    assert.equal(finished[0].attributes['gen_ai.tool.name'], 'lookup');
    assertSpanOmitsSecret(finished[0], placeholderSecret);
  } finally {
    await closeCapture(capture);
  }
});

test('strands tool hook keeps a sanitized tool description off the tool span and the generation export', async () => {
  const capture = newCapture(createSecretRedactionSanitizer());
  const agent = {
    name: 'lookup-agent',
    messages: [],
    systemPrompt: 'Be brief.',
    model: {
      getConfig() {
        return { modelId: 'gpt-4o-mini' };
      },
    },
    tools: [
      { name: 'lookup', description: secretToolDescription },
      { name: 'lookup_spec', toolSpec: { name: 'lookup_spec', description: secretToolDescription } },
    ],
  };

  try {
    const provider = new Agento11yStrandsHookProvider(capture.client, { provider: 'openai' });
    provider.beforeModelCall({ agent, model: agent.model });
    provider.afterModelCall({
      agent,
      model: agent.model,
      stopData: { stopReason: 'end_turn', message: { role: 'assistant', content: [{ text: 'done' }] } },
    });
    await capture.client.flush();

    const exportedTools = capture.exporter.requests[0].generations[0].tools;
    assert.equal(exportedTools.length, 2);
    for (const tool of exportedTools) {
      assert.equal(String(tool.description).includes(placeholderSecret), false);
    }

    provider.beforeToolCall({
      agent,
      toolUse: { name: 'lookup', toolUseId: 'tool-description', input: { account: 'a' } },
      tool: agent.tools[0],
    });
    provider.beforeToolCall({
      agent,
      toolUse: { name: 'lookup_spec', toolUseId: 'tool-spec', input: { account: 'b' } },
      tool: agent.tools[1],
    });
    for (const started of toolSpans(capture.startProcessor.starts)) {
      assertSpanOmitsSecret(started, placeholderSecret);
    }
    provider.afterToolCall({
      agent,
      toolUse: { name: 'lookup', toolUseId: 'tool-description' },
      tool: agent.tools[0],
      result: { status: 'success', content: [{ text: 'ok' }] },
    });
    provider.afterToolCall({
      agent,
      toolUse: { name: 'lookup_spec', toolUseId: 'tool-spec' },
      tool: agent.tools[1],
      result: { status: 'success', content: [{ text: 'ok' }] },
    });

    const finished = toolSpans(capture.spanExporter.getFinishedSpans());
    assert.equal(finished.length, 2);
    const names = finished.map((span) => span.attributes['gen_ai.tool.name']).sort();
    assert.deepEqual(names, ['lookup', 'lookup_spec']);
    for (const span of finished) {
      assertSpanOmitsSecret(span, placeholderSecret);
    }
  } finally {
    await closeCapture(capture);
  }
});

test('vercel ai sdk tool hook keeps a sanitized tool description off the tool span', async () => {
  const capture = newCapture(createSecretRedactionSanitizer());

  try {
    const hooks = createAgento11yVercelAiSdk(capture.client).generateTextHooks();
    hooks.experimental_onToolCallStart?.({
      stepNumber: 0,
      toolCall: {
        toolCallId: 'tool-vercel',
        toolName: 'lookup',
        type: 'function',
        description: secretToolDescription,
        input: { account: 'a' },
      },
    });
    for (const started of toolSpans(capture.startProcessor.starts)) {
      assert.equal(started.attributes['gen_ai.tool.name'], 'lookup');
      assertSpanOmitsSecret(started, placeholderSecret);
    }
    hooks.experimental_onToolCallFinish?.({
      stepNumber: 0,
      toolCall: { toolCallId: 'tool-vercel' },
      success: true,
      output: { ok: true },
    });

    const finished = toolSpans(capture.spanExporter.getFinishedSpans());
    assert.equal(finished.length, 1);
    assert.equal(finished[0].attributes['gen_ai.tool.name'], 'lookup');
    assertSpanOmitsSecret(finished[0], placeholderSecret);
  } finally {
    await closeCapture(capture);
  }
});

import assert from 'node:assert/strict';
import test from 'node:test';
import { BasicTracerProvider, InMemorySpanExporter, SimpleSpanProcessor } from '@opentelemetry/sdk-trace-base';
import { Agento11yClient, defaultConfig, gemini, openai } from '../.test-dist/index.js';

// Obvious placeholder. The configured generation sanitizer removes it from
// generation exports. Embedding spans must not keep it either.
const secretMarker = 'EMBED_SECRET_MARKER';
const secretPattern = /EMBED_SECRET_MARKER/;

const embeddingModel = { provider: 'openai', name: 'text-embedding-3-small' };

function redactSecrets(value) {
  if (typeof value === 'string') {
    return value.split(secretMarker).join('redacted');
  }
  if (Array.isArray(value)) {
    return value.map((entry) => redactSecrets(entry));
  }
  if (value instanceof Date) {
    return new Date(value.getTime());
  }
  if (value !== null && typeof value === 'object') {
    const redacted = {};
    for (const [key, entry] of Object.entries(value)) {
      redacted[key] = redactSecrets(entry);
    }
    return redacted;
  }
  return value;
}

function generationSanitizer(generation) {
  return redactSecrets(generation);
}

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

  async exportWorkflowSteps() {
    return { results: [] };
  }
}

function newCapture() {
  const spanExporter = new InMemorySpanExporter();
  const traceProvider = new BasicTracerProvider({
    spanProcessors: [new SimpleSpanProcessor(spanExporter)],
  });
  const generationExporter = new CapturingExporter();
  return { spanExporter, traceProvider, generationExporter };
}

function newClient(capture, options = {}) {
  const defaults = defaultConfig();
  return new Agento11yClient({
    tracer: capture.traceProvider.getTracer('agento11y-embedding-sanitizer-test'),
    generationSanitizer: options.generationSanitizer ?? generationSanitizer,
    generationExporter: capture.generationExporter,
    generationExport: {
      ...defaults.generationExport,
      batchSize: 1,
      flushIntervalMs: 60_000,
    },
    ...(options.contentCapture !== undefined ? { contentCapture: options.contentCapture } : {}),
    ...(options.contentCaptureResolver !== undefined
      ? { contentCaptureResolver: options.contentCaptureResolver }
      : {}),
    ...(options.embeddingCapture !== undefined ? { embeddingCapture: options.embeddingCapture } : {}),
  });
}

function recordGenerationWithSecret(client) {
  const recorder = client.startGeneration({
    model: { provider: 'openai', name: 'gpt-5' },
    systemPrompt: `system context ${secretMarker}`,
  });
  recorder.setCallError(new Error(`generation failed: ${secretMarker}`));
  recorder.end();
}

function recordEmbeddingWithSecret(client, inputTexts) {
  const recorder = client.startEmbedding({
    model: embeddingModel,
    metadata: { purpose: 'embed' },
  });
  if (inputTexts !== undefined) {
    recorder.setResult({ inputCount: inputTexts.length, inputTexts });
  }
  recorder.setCallError(new Error(`provider rejected the document: ${secretMarker}`));
  recorder.end();
}

function spanExportText(spanExporter) {
  return JSON.stringify(
    spanExporter.getFinishedSpans().map((span) => ({
      name: span.name,
      attributes: span.attributes,
      status: span.status,
      events: span.events,
    })),
  );
}

function assertEmbeddingExportedWithoutSecret(spanExporter, generationExporter) {
  const spans = spanExporter.getFinishedSpans();
  assert.ok(
    spans.some((span) => span.attributes['gen_ai.operation.name'] === 'embeddings'),
    'an embedding span must be exported',
  );
  assert.doesNotMatch(spanExportText(spanExporter), secretPattern);
  assert.doesNotMatch(JSON.stringify(generationExporter.requests), secretPattern);
}

async function withClient(options, body) {
  const capture = newCapture();
  const client = newClient(capture, options);
  try {
    await body(client, capture);
    await client.flush();
    assertEmbeddingExportedWithoutSecret(capture.spanExporter, capture.generationExporter);
  } finally {
    await client.shutdown();
    await capture.traceProvider.shutdown();
  }
}

test('default capture redacts a generation and must redact the embedding provider error', async () => {
  await withClient({}, async (client) => {
    recordGenerationWithSecret(client);
    recordEmbeddingWithSecret(client, [`private document ${secretMarker}`]);
  });
});

for (const contentCapture of ['default', 'no_tool_content', 'full']) {
  test(`embedding provider error stays off the span for content capture ${contentCapture}`, async () => {
    await withClient({ contentCapture }, async (client) => {
      recordGenerationWithSecret(client);
      recordEmbeddingWithSecret(client);
    });
  });
}

test('a resolver that keeps embedding content still drops the provider error', async () => {
  await withClient(
    {
      contentCapture: 'metadata_only',
      contentCaptureResolver: () => 'full',
    },
    async (client) => {
      recordGenerationWithSecret(client);
      recordEmbeddingWithSecret(client);
    },
  );
});

test('captured embedding input text is absent from the span when a generation sanitizer is set', async () => {
  await withClient({ embeddingCapture: { captureInput: true } }, async (client) => {
    recordGenerationWithSecret(client);
    recordEmbeddingWithSecret(client, [
      'plain document',
      `private document ${secretMarker}`,
      `second document ${secretMarker}`,
    ]);
  });
});

test('openai embeddings helper leaves a provider error off the span when a generation sanitizer is set', async () => {
  await withClient({}, async (client) => {
    recordGenerationWithSecret(client);
    await assert.rejects(
      openai.embeddings.create(
        client,
        {
          model: 'text-embedding-3-small',
          input: `private document ${secretMarker}`,
        },
        async () => {
          throw new Error(`openai rejected the request: ${secretMarker}`);
        },
      ),
    );
  });
});

test('gemini embeddings helper leaves a provider error off the span when a generation sanitizer is set', async () => {
  await withClient({}, async (client) => {
    recordGenerationWithSecret(client);
    await assert.rejects(
      gemini.models.embedContent(
        client,
        'gemini-embedding-001',
        [`private document ${secretMarker}`],
        undefined,
        async () => {
          throw new Error(`gemini rejected the request: ${secretMarker}`);
        },
      ),
    );
  });
});

test('openai embeddings helper drops captured input when a sanitizer is set', async () => {
  await withClient({ embeddingCapture: { captureInput: true } }, async (client) => {
    recordGenerationWithSecret(client);
    await openai.embeddings.create(
      client,
      {
        model: 'text-embedding-3-small',
        input: ['plain document', { text: `quoted document ${secretMarker}` }, `inline document ${secretMarker}`],
      },
      async () => ({
        model: 'text-embedding-3-small',
        data: [{ embedding: [0.1, 0.2] }],
      }),
    );
  });
});

test('gemini embeddings helper drops captured input when a sanitizer is set', async () => {
  await withClient({ embeddingCapture: { captureInput: true } }, async (client) => {
    recordGenerationWithSecret(client);
    await gemini.models.embedContent(
      client,
      'gemini-embedding-001',
      [
        'plain document',
        { role: 'user', parts: [{ text: `quoted document ${secretMarker}` }] },
        `inline document ${secretMarker}`,
      ],
      undefined,
      async () => ({
        embeddings: [{ values: [0.1, 0.2] }],
      }),
    );
  });
});

test('a throwing generation sanitizer leaves embedding error and input off the span', async () => {
  await withClient(
    {
      embeddingCapture: { captureInput: true },
      generationSanitizer: () => {
        throw new Error('sanitizer failed');
      },
    },
    async (client) => {
      recordEmbeddingWithSecret(client, [`private document ${secretMarker}`]);
    },
  );
});

for (const contentCapture of ['metadata_only', 'full_with_metadata_spans']) {
  test(`${contentCapture} keeps the embedding provider error and captured input off the span`, async () => {
    await withClient({ contentCapture, embeddingCapture: { captureInput: true } }, async (client) => {
      recordGenerationWithSecret(client);
      recordEmbeddingWithSecret(client, [`private document ${secretMarker}`]);
    });
  });
}

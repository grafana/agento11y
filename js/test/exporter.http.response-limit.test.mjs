import assert from 'node:assert/strict';
import http from 'node:http';
import test from 'node:test';

import { defaultGenerationExportConfig } from '../.test-dist/config.js';
import { HTTPGenerationExporter } from '../.test-dist/exporters/http.js';

// Larger than an export acknowledgement and larger than the response bound the
// experiment client already enforces. A bounded reader stops before this offer
// is fully accepted. An unbounded reader takes every byte.
const OFFERED_BYTES = 32 * 1024 * 1024;
const CHUNK_BYTES = 64 * 1024;

test('default generation export uses HTTP against localhost:8080', () => {
  assert.equal(defaultGenerationExportConfig.protocol, 'http');
  assert.equal(defaultGenerationExportConfig.endpoint, 'http://localhost:8080');
});

test('generation export reads a normal acknowledgement', async () => {
  const body = JSON.stringify({
    results: [{ generation_id: 'gen-ok', accepted: true }],
  });
  await withResponseServer(200, body, async (endpoint) => {
    const exporter = exporterFor(endpoint);
    try {
      const response = await exporter.exportGenerations({ generations: [sampleGeneration('gen-ok')] });
      assert.equal(response.results.length, 1);
      assert.equal(response.results[0]?.accepted, true);
      assert.equal(response.results[0]?.generationId, 'gen-ok');
    } finally {
      exporter.shutdown?.();
    }
  });
});

test('workflow step export reads a normal acknowledgement', async () => {
  const body = JSON.stringify({
    results: [{ step_id: 'step-ok', accepted: true }],
  });
  await withResponseServer(200, body, async (endpoint) => {
    const exporter = exporterFor(endpoint);
    try {
      const response = await exporter.exportWorkflowSteps({ workflowSteps: [sampleWorkflowStep('step-ok')] });
      assert.equal(response.results.length, 1);
      assert.equal(response.results[0]?.accepted, true);
      assert.equal(response.results[0]?.stepId, 'step-ok');
    } finally {
      exporter.shutdown?.();
    }
  });
});

for (const statusCode of [200, 500]) {
  test(`generation export abandons an oversized HTTP ${statusCode} response`, async () => {
    await assertOversizedResponseIsAbandoned(statusCode, 'generation');
  });

  test(`workflow step export abandons an oversized HTTP ${statusCode} response`, async () => {
    await assertOversizedResponseIsAbandoned(statusCode, 'workflow-step');
  });
}

async function assertOversizedResponseIsAbandoned(statusCode, kind) {
  const observed = { accepted: 0, path: '' };
  const endpoint = await listenFlood(statusCode, observed);
  const exporter = exporterFor(endpoint);
  let error;
  try {
    if (kind === 'generation') {
      await exporter.exportGenerations({ generations: [sampleGeneration('gen-overflow')] });
    } else {
      await exporter.exportWorkflowSteps({ workflowSteps: [sampleWorkflowStep('step-overflow')] });
    }
  } catch (caught) {
    error = caught;
  } finally {
    exporter.shutdown?.();
    await endpoint.close();
  }

  assert.ok(
    observed.path.includes(kind === 'generation' ? '/api/v1/generations:export' : '/api/v1/workflow-steps:export'),
    `export did not reach the default ingest path (saw ${observed.path})`,
  );
  assert.ok(
    observed.accepted < OFFERED_BYTES,
    `${kind} export accepted ${observed.accepted} bytes of a ${OFFERED_BYTES}-byte HTTP ${statusCode} response`,
  );
  if (error instanceof Error) {
    assert.ok(
      Buffer.byteLength(error.message) < OFFERED_BYTES,
      `${kind} export error retained the oversized HTTP ${statusCode} body (${Buffer.byteLength(error.message)} bytes)`,
    );
  }
}

function exporterFor(endpoint) {
  // Same constructor the default client uses when protocol is http
  // (createDefaultGenerationExporter).
  return new HTTPGenerationExporter(endpoint.url, undefined, 30_000);
}

function sampleGeneration(id) {
  const startedAt = new Date('2026-01-01T00:00:00.000Z');
  return {
    id,
    operationName: 'generateText',
    mode: 'SYNC',
    model: { provider: 'example', name: 'example-model' },
    startedAt,
    completedAt: new Date(startedAt.getTime() + 1_000),
  };
}

function sampleWorkflowStep(id) {
  return {
    id,
    conversationId: 'conv-overflow',
    stepName: 'plan',
  };
}

async function withResponseServer(statusCode, body, run) {
  const server = http.createServer((request, response) => {
    request.resume();
    response.writeHead(statusCode, {
      'content-type': 'application/json',
      'content-length': Buffer.byteLength(body),
    });
    response.end(body);
  });
  await listen(server);
  try {
    await run({ url: origin(server), close: closeServer(server) });
  } finally {
    await closeServer(server)();
  }
}

function listenFlood(statusCode, observed) {
  const chunk = Buffer.alloc(CHUNK_BYTES, 0x61);
  const server = http.createServer((request, response) => {
    observed.path = request.url ?? '';
    request.resume();
    let stopped = false;
    const stop = () => {
      stopped = true;
    };
    request.on('aborted', stop);
    response.on('close', stop);
    response.on('error', stop);
    response.writeHead(statusCode, {
      'content-type': statusCode === 200 ? 'application/json' : 'text/plain; charset=utf-8',
      connection: 'close',
    });

    const pump = () => {
      try {
        while (!stopped && observed.accepted < OFFERED_BYTES) {
          const wrote = response.write(chunk);
          observed.accepted += chunk.length;
          if (!wrote) {
            response.once('drain', pump);
            return;
          }
        }
        if (!stopped && !response.writableEnded) {
          response.end();
        }
      } catch {
        stopped = true;
      }
    };
    pump();
  });

  return listen(server).then(() => ({
    url: origin(server),
    close: closeServer(server),
  }));
}

function origin(server) {
  const address = server.address();
  if (address === null || typeof address === 'string') {
    throw new Error('test server did not bind a TCP port');
  }
  return `http://127.0.0.1:${address.port}`;
}

function listen(server) {
  return new Promise((resolve, reject) => {
    server.once('error', reject);
    server.listen(0, '127.0.0.1', () => {
      server.removeListener('error', reject);
      resolve();
    });
  });
}

function closeServer(server) {
  return () =>
    new Promise((resolve) => {
      server.closeAllConnections?.();
      server.close(() => resolve());
    });
}

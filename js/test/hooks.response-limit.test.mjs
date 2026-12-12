import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import test from 'node:test';
import { MAX_RESPONSE_BYTES } from '../.test-dist/experiments/transport.js';
import { HTTPGenerationExporter } from '../.test-dist/exporters/http.js';
import { Agento11yClient, mergeConfig } from '../.test-dist/index.js';

const CHUNK_BYTES = 64 * 1024;
// Localhost writes can sit in the socket buffer after the client cancels.
// Measured overshoot at this cap is about 2 MiB. 8 MiB of slack still leaves
// the server writing well past a client that keeps draining the body.
const SOCKET_SLACK_BYTES = 8 * 1024 * 1024;
const MAX_ACCEPTED_BYTES = MAX_RESPONSE_BYTES + SOCKET_SLACK_BYTES;
const MAX_ERROR_CHARS = 512;
const PLACEHOLDER_TOKEN = 'placeholder-token';

const hookRequest = {
  phase: 'preflight',
  context: { model: { provider: 'openai', name: 'gpt-4o' } },
  input: { messages: [{ role: 'user', content: 'hello' }] },
};

test('hook checks use the generation-export host when no helper URL is set', async () => {
  const fromEnv = mergeConfig(
    { hooks: { enabled: true } },
    {
      AGENTO11Y_ENDPOINT: 'https://agento11y.example.test',
      AGENTO11Y_AUTH_MODE: 'bearer',
      AGENTO11Y_AUTH_TOKEN: PLACEHOLDER_TOKEN,
    },
  );
  assert.equal(fromEnv.api.endpoint, 'https://agento11y.example.test');
  assert.equal(fromEnv.generationExport.endpoint, 'https://agento11y.example.test');
  assert.equal(fromEnv.generationExport.headers.Authorization, `Bearer ${PLACEHOLDER_TOKEN}`);

  const fromConfig = mergeConfig({
    hooks: { enabled: true },
    generationExport: {
      endpoint: 'https://agento11y.example.test',
      auth: { mode: 'bearer', bearerToken: PLACEHOLDER_TOKEN },
    },
  });
  assert.equal(fromConfig.api.endpoint, 'https://agento11y.example.test');

  const explicitHelper = mergeConfig({
    api: { endpoint: 'http://helper.example:9090' },
    generationExport: { endpoint: 'https://agento11y.example.test' },
  });
  assert.equal(explicitHelper.api.endpoint, 'http://helper.example:9090');
  assert.equal(explicitHelper.generationExport.endpoint, 'https://agento11y.example.test');

  const defaults = mergeConfig({ hooks: { enabled: true } }, {});
  assert.equal(defaults.api.endpoint, 'http://localhost:8080');

  const observed = await listen((request, response) => {
    response.writeHead(200, { 'content-type': 'application/json' });
    response.end(JSON.stringify({ action: 'allow', evaluations: [] }));
    return {
      path: request.url ?? '',
      authorization: request.headers.authorization,
    };
  });

  const client = newClient({
    hooks: { enabled: true, failOpen: false, timeoutMs: 2_000 },
    generationExport: {
      endpoint: observed.url,
      auth: { mode: 'bearer', bearerToken: PLACEHOLDER_TOKEN },
    },
  });
  try {
    const result = await client.evaluateHook(hookRequest);
    assert.equal(result.action, 'allow');
    const hit = await observed.hit;
    assert.equal(hit.path, '/api/v1/hooks:evaluate');
    assert.equal(hit.authorization, `Bearer ${PLACEHOLDER_TOKEN}`);
  } finally {
    await client.shutdown();
    await observed.close();
  }
});

test('evaluateHook abandons an oversized allow body before fail-open buffers it', async () => {
  const warnings = [];
  const outcome = await exercise(200, (url) => {
    const client = newClient({
      api: { endpoint: url },
      hooks: { enabled: true, failOpen: true, timeoutMs: 10_000 },
      generationExport: {
        endpoint: 'https://agento11y.example.test',
        headers: { Authorization: `Bearer ${PLACEHOLDER_TOKEN}` },
      },
      logger: {
        warn(message) {
          warnings.push(message);
        },
      },
    });
    return client.evaluateHook(hookRequest).finally(() => client.shutdown());
  });

  assert.equal(outcome.error, undefined);
  assert.equal(outcome.result.action, 'allow');
  assert.ok(
    warnings.every((message) => message.length <= MAX_ERROR_CHARS),
    `fail-open warning retained the response body (${warnings.map((message) => message.length).join(',')})`,
  );
});

test('evaluateHook abandons an oversized error body and fail-closed stays bounded', async () => {
  const outcome = await exercise(500, (url) => {
    const client = newClient({
      api: { endpoint: url },
      hooks: { enabled: true, failOpen: false, timeoutMs: 10_000 },
      generationExport: { endpoint: 'https://agento11y.example.test' },
    });
    return client.evaluateHook(hookRequest).finally(() => client.shutdown());
  });
  assertBoundedError(outcome.error, 'hook error');
});

test('submitConversationRating abandons an oversized helper body', async () => {
  const outcome = await exercise(200, (url) => {
    const client = newClient({
      api: { endpoint: url },
      generationExport: { endpoint: 'https://agento11y.example.test' },
    });
    return client
      .submitConversationRating('conv-123', {
        ratingId: 'rat-123',
        rating: 'CONVERSATION_RATING_VALUE_BAD',
      })
      .finally(() => client.shutdown());
  });
  assertBoundedError(outcome.error, 'rating error');
});

test('generation export abandons an oversized success body', async () => {
  await assertExportAbandoned('generations', 200);
});

test('generation export abandons an oversized error body', async () => {
  await assertExportAbandoned('generations', 500);
});

test('workflow step export abandons an oversized success body', async () => {
  await assertExportAbandoned('workflow', 200);
});

test('workflow step export abandons an oversized error body', async () => {
  await assertExportAbandoned('workflow', 500);
});

async function assertExportAbandoned(kind, statusCode) {
  const outcome = await exercise(statusCode, (url) => {
    const exporter = new HTTPGenerationExporter(url, { Authorization: `Bearer ${PLACEHOLDER_TOKEN}` }, 10_000);
    const pending =
      kind === 'generations'
        ? exporter.exportGenerations(generationRequest())
        : exporter.exportWorkflowSteps(workflowRequest());
    return pending.finally(() => exporter.shutdown());
  });
  assertBoundedError(outcome.error, `${kind} export error`);
}

function assertBoundedError(error, label) {
  assert.ok(error instanceof Error, `${label} was not raised`);
  assert.ok(error.message.length <= MAX_ERROR_CHARS, `${label} is ${error.message.length} characters`);
}

function generationRequest() {
  const now = new Date('2026-01-01T00:00:00.000Z');
  return {
    generations: [
      {
        id: 'gen-1',
        mode: 'SYNC',
        operationName: 'chat',
        model: { provider: 'openai', name: 'gpt-4o' },
        startedAt: now,
        completedAt: now,
      },
    ],
  };
}

function workflowRequest() {
  return {
    workflowSteps: [
      {
        id: 'step-1',
        conversationId: 'conv-1',
        stepName: 'plan',
      },
    ],
  };
}

/**
 * Serves one chunked body and resolves only after the client stops reading or
 * keeps going past the cap. The returned promise is the caller's result when
 * the client abandoned the body; otherwise this throws before yielding it.
 */
async function exercise(statusCode, call) {
  const chunk = Buffer.alloc(CHUNK_BYTES, 0x78);
  let sent = 0;
  let stopped = false;
  let wrotePastCap = false;
  const server = createServer((request, response) => {
    response.writeHead(statusCode, { 'content-type': 'application/json' });
    const markStopped = () => {
      stopped = true;
    };
    response.on('close', () => {
      if (!response.writableEnded) {
        markStopped();
      }
    });
    response.on('error', markStopped);
    request.on('aborted', markStopped);

    const pump = (target) => {
      if (stopped || sent >= target) {
        return;
      }
      let ok = true;
      try {
        while (!stopped && sent < target && ok) {
          ok = response.write(chunk);
          sent += chunk.length;
        }
      } catch {
        markStopped();
        return;
      }
      if (!stopped && sent < target) {
        response.once('drain', () => pump(target));
      }
    };

    pump(Number.POSITIVE_INFINITY);
    const watch = setInterval(() => {
      if (stopped) {
        clearInterval(watch);
        return;
      }
      if (sent > MAX_ACCEPTED_BYTES) {
        wrotePastCap = true;
        clearInterval(watch);
        response.end();
      }
    }, 10);
    response.on('close', () => clearInterval(watch));
  });

  await listenServer(server);
  const address = server.address();
  const url = `http://127.0.0.1:${address.port}`;
  let result;
  let error;
  try {
    result = await call(url);
  } catch (caught) {
    error = caught;
  } finally {
    await closeServer(server);
  }
  assert.equal(wrotePastCap, false, 'client kept reading after the response cap');
  assert.ok(stopped, 'client did not cancel the response stream');
  assert.ok(sent <= MAX_ACCEPTED_BYTES, `client accepted ${sent} bytes`);
  return { result, error };
}

function newClient(config) {
  return new Agento11yClient({
    ...config,
    generationExport: {
      protocol: 'http',
      insecure: true,
      flushIntervalMs: 0,
      batchSize: 1,
      maxRetries: 1,
      initialBackoffMs: 1,
      maxBackoffMs: 1,
      ...config.generationExport,
    },
    generationExporter: {
      async exportGenerations() {
        return { results: [] };
      },
      async exportWorkflowSteps() {
        return { results: [] };
      },
    },
  });
}

function listen(handler) {
  let resolveHit;
  const hit = new Promise((resolve) => {
    resolveHit = resolve;
  });
  const server = createServer((request, response) => {
    resolveHit(handler(request, response));
  });
  return listenServer(server).then((address) => ({
    url: `http://127.0.0.1:${address.port}`,
    hit,
    close: () => closeServer(server),
  }));
}

function listenServer(server) {
  return new Promise((resolve, reject) => {
    server.listen(0, '127.0.0.1', (error) => {
      if (error) {
        reject(error);
        return;
      }
      resolve(server.address());
    });
  });
}

function closeServer(server) {
  return new Promise((resolve, reject) => {
    server.close((error) => {
      if (error) {
        reject(error);
        return;
      }
      resolve(undefined);
    });
  });
}

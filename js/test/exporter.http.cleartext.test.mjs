import assert from 'node:assert/strict';
import net from 'node:net';
import test from 'node:test';

import { Agento11yClient, defaultConfig } from '../.test-dist/index.js';
import { createDefaultGenerationExporter } from '../.test-dist/exporters/default.js';

const PLACEHOLDER_TOKEN = 'placeholder-token';
const PROMPT_MARKER = 'prompt-marker';
const TOOL_RESULT_MARKER = 'tool-result-marker';
const STEP_STATE_MARKER = 'step-state-marker';
const GENERATION_PATH = '/api/v1/generations:export';
const WORKFLOW_PATH = '/api/v1/workflow-steps:export';

// Spec for the generation HTTP exporter: a schemeless endpoint uses https
// unless insecure is true, and an explicit http or https scheme is preserved.
// These tests fail while a schemeless endpoint is posted in cleartext.

test('client posts a schemeless endpoint over https when insecure is false', async () => {
  await withCleartextProbe(async ({ port, calls, hits }) => {
    const client = newClient({
      endpoint: `127.0.0.1:${port}`,
      insecure: false,
      protocol: 'http',
      auth: { mode: 'bearer', bearerToken: PLACEHOLDER_TOKEN },
    });
    try {
      recordGeneration(client);
      await client.flush();
      assertProtectedPost(calls, hits, {
        port,
        pathname: GENERATION_PATH,
        markers: [PROMPT_MARKER, TOOL_RESULT_MARKER],
      });
    } finally {
      await client.shutdown();
    }
  });
});

test('client posts a schemeless workflow-step export over https when insecure is false', async () => {
  await withCleartextProbe(async ({ port, calls, hits }) => {
    const client = newClient({
      endpoint: `127.0.0.1:${port}`,
      insecure: false,
      protocol: 'http',
      auth: { mode: 'bearer', bearerToken: PLACEHOLDER_TOKEN },
    });
    try {
      client.enqueueWorkflowStep({
        id: 'step-1',
        conversationId: 'conv-1',
        stepName: 'lookup',
        inputState: { note: STEP_STATE_MARKER },
      });
      await client.flush();
      assertProtectedPost(calls, hits, {
        port,
        pathname: WORKFLOW_PATH,
        markers: [STEP_STATE_MARKER],
      });
    } finally {
      await client.shutdown();
    }
  });
});

test('env-configured client posts a schemeless endpoint over https when insecure is unset', async () => {
  await withCleartextProbe(async ({ port, calls, hits }) => {
    await withEnv(
      {
        AGENTO11Y_ENDPOINT: `127.0.0.1:${port}`,
        AGENTO11Y_AUTH_MODE: 'bearer',
        AGENTO11Y_AUTH_TOKEN: PLACEHOLDER_TOKEN,
        AGENTO11Y_INSECURE: undefined,
        AGENTO11Y_PROTOCOL: undefined,
      },
      async () => {
        const defaults = defaultConfig();
        const client = new Agento11yClient({
          generationExport: {
            flushIntervalMs: 0,
            batchSize: 100,
            maxRetries: 0,
            timeoutMs: 5_000,
          },
          logger: defaults.logger,
        });
        try {
          recordGeneration(client);
          await client.flush();
          assertProtectedPost(calls, hits, {
            port,
            pathname: GENERATION_PATH,
            markers: [PROMPT_MARKER, TOOL_RESULT_MARKER],
          });
        } finally {
          await client.shutdown();
        }
      },
    );
  });
});

test('default exporter posts generations from a schemeless endpoint over https when insecure is false', async () => {
  await withCleartextProbe(async ({ port, calls, hits }) => {
    const exporter = createDefaultGenerationExporter(
      exportConfig({
        endpoint: `127.0.0.1:${port}`,
        insecure: false,
        protocol: 'http',
        headers: { Authorization: `Bearer ${PLACEHOLDER_TOKEN}` },
      }),
    );
    try {
      await exporter.exportGenerations({ generations: [sampleGeneration()] });
      assertProtectedPost(calls, hits, {
        port,
        pathname: GENERATION_PATH,
        markers: [PROMPT_MARKER, TOOL_RESULT_MARKER],
      });
    } finally {
      await exporter.shutdown?.();
    }
  });
});

test('default exporter posts workflow steps from a schemeless endpoint over https when insecure is false', async () => {
  await withCleartextProbe(async ({ port, calls, hits }) => {
    const exporter = createDefaultGenerationExporter(
      exportConfig({
        endpoint: `127.0.0.1:${port}`,
        insecure: false,
        protocol: 'http',
        headers: { Authorization: `Bearer ${PLACEHOLDER_TOKEN}` },
      }),
    );
    try {
      await exporter.exportWorkflowSteps({
        workflowSteps: [
          {
            id: 'step-1',
            conversationId: 'conv-1',
            stepName: 'lookup',
            inputState: { note: STEP_STATE_MARKER },
            startedAt: new Date('2026-01-01T00:00:00.000Z'),
            completedAt: new Date('2026-01-01T00:00:01.000Z'),
          },
        ],
      });
      assertProtectedPost(calls, hits, {
        port,
        pathname: WORKFLOW_PATH,
        markers: [STEP_STATE_MARKER],
      });
    } finally {
      await exporter.shutdown?.();
    }
  });
});

test('schemeless endpoint stays on cleartext http when insecure is true', async () => {
  await withCleartextProbe(async ({ port, calls, hits }) => {
    const client = newClient({
      endpoint: `127.0.0.1:${port}`,
      insecure: true,
      protocol: 'http',
      auth: { mode: 'bearer', bearerToken: PLACEHOLDER_TOKEN },
    });
    try {
      recordGeneration(client);
      await client.flush();
      assertCleartextPost(calls, hits, {
        port,
        pathname: GENERATION_PATH,
        markers: [PROMPT_MARKER, TOOL_RESULT_MARKER],
      });
    } finally {
      await client.shutdown();
    }
  });
});

test('explicit http scheme stays cleartext when insecure is false', async () => {
  await withCleartextProbe(async ({ port, calls, hits }) => {
    const client = newClient({
      endpoint: `http://127.0.0.1:${port}`,
      insecure: false,
      protocol: 'http',
      auth: { mode: 'bearer', bearerToken: PLACEHOLDER_TOKEN },
    });
    try {
      recordGeneration(client);
      await client.flush();
      assertCleartextPost(calls, hits, {
        port,
        pathname: GENERATION_PATH,
        markers: [PROMPT_MARKER, TOOL_RESULT_MARKER],
      });
    } finally {
      await client.shutdown();
    }
  });
});

test('explicit https scheme stays protected when insecure is false', async () => {
  await withCleartextProbe(async ({ port, calls, hits }) => {
    const client = newClient({
      endpoint: `https://127.0.0.1:${port}`,
      insecure: false,
      protocol: 'http',
      auth: { mode: 'bearer', bearerToken: PLACEHOLDER_TOKEN },
    });
    try {
      recordGeneration(client);
      await client.flush();
      assertProtectedPost(calls, hits, {
        port,
        pathname: GENERATION_PATH,
        markers: [PROMPT_MARKER, TOOL_RESULT_MARKER],
      });
    } finally {
      await client.shutdown();
    }
  });
});

test('explicit https scheme stays protected when insecure is true', async () => {
  await withCleartextProbe(async ({ port, calls, hits }) => {
    const client = newClient({
      endpoint: `https://127.0.0.1:${port}`,
      insecure: true,
      protocol: 'http',
      auth: { mode: 'bearer', bearerToken: PLACEHOLDER_TOKEN },
    });
    try {
      recordGeneration(client);
      await client.flush();
      assertProtectedPost(calls, hits, {
        port,
        pathname: GENERATION_PATH,
        markers: [PROMPT_MARKER, TOOL_RESULT_MARKER],
      });
    } finally {
      await client.shutdown();
    }
  });
});

function newClient(generationExport) {
  const defaults = defaultConfig();
  return new Agento11yClient({
    logger: defaults.logger,
    generationExport: {
      ...defaults.generationExport,
      flushIntervalMs: 0,
      batchSize: 100,
      maxRetries: 0,
      timeoutMs: 5_000,
      ...generationExport,
    },
  });
}

function exportConfig(overrides) {
  return {
    ...defaultConfig().generationExport,
    flushIntervalMs: 0,
    batchSize: 100,
    maxRetries: 0,
    timeoutMs: 5_000,
    ...overrides,
  };
}

function recordGeneration(client) {
  const recorder = client.startGeneration({
    id: 'gen-1',
    model: { provider: 'example', name: 'example-model' },
    systemPrompt: PROMPT_MARKER,
  });
  recorder.setResult({
    input: [{ role: 'user', content: PROMPT_MARKER }],
    output: [
      {
        role: 'tool',
        parts: [
          {
            type: 'tool_result',
            toolResult: { name: 'lookup', content: TOOL_RESULT_MARKER },
          },
        ],
      },
    ],
  });
  recorder.end();
  assert.equal(recorder.getError(), undefined);
}

function sampleGeneration() {
  return {
    id: 'gen-1',
    operationName: 'chat',
    mode: 'SYNC',
    model: { provider: 'example', name: 'example-model' },
    systemPrompt: PROMPT_MARKER,
    input: [{ role: 'user', content: PROMPT_MARKER }],
    output: [
      {
        role: 'tool',
        parts: [
          {
            type: 'tool_result',
            toolResult: { name: 'lookup', content: TOOL_RESULT_MARKER },
          },
        ],
      },
    ],
    startedAt: new Date('2026-01-01T00:00:00.000Z'),
    completedAt: new Date('2026-01-01T00:00:01.000Z'),
  };
}

function assertProtectedPost(calls, hits, expected) {
  const call = assertSingleCall(calls, expected);
  const hit = hits[0];
  assert.equal(
    call.url.protocol,
    'https:',
    `export ${call.method} ${call.url.href} authorization=${call.hasAuthorization} markers=${call.hasMarkers} ` +
      `cleartextHits=${hits.length} tls=${hit?.isTls ?? 'none'} wireAuthorization=${hit?.hasAuthorization ?? false} ` +
      `wireMarkers=${hit?.hasMarkers ?? false} requestLine=${JSON.stringify(hit?.requestLine ?? '')}`,
  );
  assert.equal(hits.length, 0);
}

function assertCleartextPost(calls, hits, expected) {
  const call = assertSingleCall(calls, expected);
  assert.equal(call.url.protocol, 'http:');
  assert.equal(hits.length, 1);
  const hit = hits[0];
  assert.equal(hit.isTls, false);
  assert.equal(hit.requestLine.startsWith(`POST ${expected.pathname} `), true);
  assert.equal(hit.hasAuthorization, true);
  assert.equal(hit.hasMarkers, true);
  assert.equal(hit.host, `127.0.0.1:${expected.port}`);
}

function assertSingleCall(calls, expected) {
  assert.equal(calls.length, 1);
  const call = calls[0];
  assert.equal(call.method, 'POST');
  assert.equal(call.url.hostname, '127.0.0.1');
  assert.equal(call.url.port, String(expected.port));
  assert.equal(call.url.pathname, expected.pathname);
  assert.equal(call.hasAuthorization, true);
  assert.equal(call.authorization, `Bearer ${PLACEHOLDER_TOKEN}`);
  for (const marker of expected.markers) {
    assert.equal(call.body.includes(marker), true, `export body missing ${marker}`);
  }
  call.hasMarkers = expected.markers.every((marker) => call.body.includes(marker));
  return call;
}

async function withCleartextProbe(fn) {
  const listener = await startCleartextListener();
  const probe = installFetchProbe();
  try {
    await fn({ port: listener.port, calls: probe.calls, hits: listener.hits });
  } finally {
    probe.restore();
    await listener.close();
  }
}

function installFetchProbe() {
  const original = globalThis.fetch;
  const calls = [];
  globalThis.fetch = async (input, init) => {
    const rawUrl =
      typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
    const url = new URL(rawUrl);
    const headers = headersFrom(init?.headers);
    const body = typeof init?.body === 'string' ? init.body : '';
    const authorization = headerValue(headers, 'authorization');
    calls.push({
      method: init?.method,
      url,
      body,
      authorization,
      hasAuthorization: authorization !== undefined,
    });
    if (url.protocol === 'http:') {
      return original(input, init);
    }
    const payload = url.pathname.includes('workflow-steps')
      ? { results: [{ step_id: 'step-1', accepted: true }] }
      : { results: [{ generation_id: 'gen-1', accepted: true }] };
    return new Response(JSON.stringify(payload), {
      status: 200,
      headers: { 'content-type': 'application/json' },
    });
  };
  return {
    calls,
    restore() {
      globalThis.fetch = original;
    },
  };
}

function headersFrom(headers) {
  if (headers === undefined) return {};
  if (!Array.isArray(headers) && typeof headers.entries === 'function') {
    return Object.fromEntries(headers.entries());
  }
  return { ...headers };
}

function headerValue(headers, name) {
  const target = name.toLowerCase();
  for (const [key, value] of Object.entries(headers)) {
    if (key.toLowerCase() === target) return value;
  }
  return undefined;
}

function startCleartextListener() {
  const hits = [];
  const sockets = new Set();
  const server = net.createServer((socket) => {
    sockets.add(socket);
    socket.on('close', () => sockets.delete(socket));
    const chunks = [];
    socket.on('data', (chunk) => {
      chunks.push(chunk);
      const buf = Buffer.concat(chunks);
      const hit = readHttpRequest(buf);
      if (hit === undefined) return;
      hits.push(hit);
      const payload = hit.requestLine.includes('workflow-steps')
        ? '{"results":[{"step_id":"step-1","accepted":true}]}'
        : '{"results":[{"generation_id":"gen-1","accepted":true}]}';
      const response =
        `HTTP/1.1 200 OK\r\n` +
        `content-type: application/json\r\n` +
        `content-length: ${Buffer.byteLength(payload)}\r\n` +
        `connection: close\r\n\r\n` +
        payload;
      socket.end(response);
    });
  });

  return new Promise((resolve, reject) => {
    server.once('error', reject);
    server.listen(0, '127.0.0.1', () => {
      const address = server.address();
      resolve({
        port: address.port,
        hits,
        close: () =>
          new Promise((done) => {
            for (const socket of sockets) socket.destroy();
            server.close(() => done());
          }),
      });
    });
  });
}

function readHttpRequest(buf) {
  if (buf.length === 0) return undefined;
  const isTls = buf[0] === 0x16 && buf[1] === 0x03;
  if (isTls) {
    return { isTls: true, requestLine: '', hasAuthorization: false, hasMarkers: false, host: '', body: '' };
  }
  const headerEnd = buf.indexOf('\r\n\r\n');
  if (headerEnd < 0) return undefined;
  const headerText = buf.subarray(0, headerEnd).toString('latin1');
  const contentLength = Number(headerText.match(/content-length:\s*(\d+)/i)?.[1] ?? 0);
  const bodyStart = headerEnd + 4;
  if (buf.length < bodyStart + contentLength) return undefined;
  const body = buf.subarray(bodyStart, bodyStart + contentLength).toString('utf8');
  const lines = headerText.split('\r\n');
  const requestLine = lines[0] ?? '';
  const authorization = lines.find((line) => line.toLowerCase().startsWith('authorization:'));
  const hostLine = lines.find((line) => line.toLowerCase().startsWith('host:'));
  const host = hostLine?.slice(hostLine.indexOf(':') + 1).trim() ?? '';
  const authorizationMatches =
    authorization !== undefined &&
    authorization.slice(authorization.indexOf(':') + 1).trim() === `Bearer ${PLACEHOLDER_TOKEN}`;
  return {
    isTls: false,
    requestLine,
    hasAuthorization: authorizationMatches,
    hasMarkers:
      body.includes(PROMPT_MARKER) || body.includes(TOOL_RESULT_MARKER) || body.includes(STEP_STATE_MARKER),
    host,
    body,
  };
}

async function withEnv(values, fn) {
  const previous = new Map();
  for (const [key, value] of Object.entries(values)) {
    previous.set(key, process.env[key]);
    if (value === undefined) delete process.env[key];
    else process.env[key] = value;
  }
  try {
    await fn();
  } finally {
    for (const [key, value] of previous) {
      if (value === undefined) delete process.env[key];
      else process.env[key] = value;
    }
  }
}
